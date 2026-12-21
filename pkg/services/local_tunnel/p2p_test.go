package localtunnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"
	"github.com/quic-go/quic-go"
)

// startTestStun 启动一个最小 STUN-lite 反射服务（测试用）：把观察到的
// 客户端 UDP 源地址编码成 XOR-MAPPED-ADDRESS 返回。
func startTestStun(t *testing.T) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("stun listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, src, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if resp, ok := testStunResponse(buf[:n], src); ok {
				_, _ = pc.WriteToUDP(resp, src)
			}
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

func testStunResponse(req []byte, src *net.UDPAddr) ([]byte, bool) {
	if len(req) < 20 ||
		binary.BigEndian.Uint16(req[0:2]) != 0x0001 ||
		binary.BigEndian.Uint32(req[4:8]) != p2pStunMagicCookie {
		return nil, false
	}
	v4 := src.IP.To4()
	if v4 == nil {
		return nil, false
	}
	resp := make([]byte, 20+4+8)
	binary.BigEndian.PutUint16(resp[0:2], 0x0101)
	binary.BigEndian.PutUint16(resp[2:4], 12)
	binary.BigEndian.PutUint32(resp[4:8], p2pStunMagicCookie)
	copy(resp[8:20], req[8:20])
	binary.BigEndian.PutUint16(resp[20:22], p2pStunAttrXorAddr)
	binary.BigEndian.PutUint16(resp[22:24], 8)
	resp[25] = 0x01 // family IPv4
	binary.BigEndian.PutUint16(resp[26:28], uint16(src.Port)^uint16(p2pStunMagicCookie>>16))
	cookie := make([]byte, 4)
	binary.BigEndian.PutUint32(cookie, p2pStunMagicCookie)
	for i := 0; i < 4; i++ {
		resp[28+i] = v4[i] ^ cookie[i]
	}
	return resp, true
}

func TestP2PDirectConnect(t *testing.T) {
	stunAddr := startTestStun(t)

	srv := NewServer(ServerConfig{
		Addr:           "127.0.0.1:0",
		WarmupDuration: 0,
		ValidateKey: func(modelID, apiKey string) (uint64, bool) {
			if apiKey == "key" && modelID == "model-a" {
				return 1, true
			}
			return 0, false
		},
		P2P: &P2PConfig{
			StunServer:     stunAddr.String(),
			PunchTimeout:   2 * time.Second,
			ConnectTimeout: 5 * time.Second,
		},
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer func() { _ = srv.Shutdown(time.Second) }()

	srv.mu.Lock()
	relayAddr := srv.listener.Addr().String()
	srv.mu.Unlock()

	// 1) 建 relay yamux 会话并完成握手/注册（与 token-client 相同）
	relayConn, err := net.DialTimeout("tcp", relayAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer relayConn.Close()
	if err := WriteHandshake(relayConn, Handshake{
		Version: ProtocolVersion,
		ModelID: "model-a",
		APIKey:  "key",
		BaseURL: "http://127.0.0.1:1",
		Models:  []string{"model-a"},
	}); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	session, err := yamux.Client(relayConn, yamux.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("yamux client: %v", err)
	}
	defer session.Close()

	// 等预热完成（WarmupDuration=0）
	var entry *PoolEntry
	deadline := time.Now().Add(3 * time.Second)
	for {
		if e := srv.Pool().Pick(routeKey(1, "model-a")); e != nil {
			entry = e
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pool entry not available")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 2) 客户端 UDP socket + STUN + Offer
	ctx := context.Background()
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("udp listen: %v", err)
	}
	defer udpConn.Close()

	candidates, err := collectCandidates(udpConn, stunAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("collect candidates: %v", err)
	}
	nonce := []byte("12345678")

	ctrl, err := session.OpenStream(ctx)
	if err != nil {
		t.Fatalf("open p2p control stream: %v", err)
	}
	_ = ctrl.SetDeadline(time.Now().Add(10 * time.Second))
	if err := WriteJSONFrame(ctrl, FrameTypeP2POffer, P2POfferFrame{
		Version:    1,
		Nonce:      nonce,
		Candidates: candidates,
	}); err != nil {
		t.Fatalf("write p2p offer: %v", err)
	}
	ft, payload, err := ReadTypedFrame(ctrl)
	_ = ctrl.SetDeadline(time.Time{})
	_ = ctrl.Close()
	if err != nil {
		t.Fatalf("read p2p answer: %v", err)
	}
	if ft == FrameTypeError {
		var e ErrorFrame
		_ = json.Unmarshal(payload, &e)
		t.Fatalf("p2p rejected: %s", e.Message)
	}
	if ft != FrameTypeP2PAnswer {
		t.Fatalf("unexpected frame type %d", ft)
	}
	var answer P2PAnswerFrame
	if err := json.Unmarshal(payload, &answer); err != nil {
		t.Fatalf("decode p2p answer: %v", err)
	}
	if !bytes.Equal(answer.Nonce, nonce) {
		t.Fatalf("nonce mismatch: got %x", answer.Nonce)
	}
	if len(answer.Candidates) == 0 || len(answer.CertFingerprint) != sha256.Size || answer.Token == "" {
		t.Fatalf("incomplete p2p answer: cands=%d fp=%d token=%q",
			len(answer.Candidates), len(answer.CertFingerprint), answer.Token)
	}

	// 3) punch + QUIC dial + token 认证
	peerAddr, err := punchLoop(ctx, udpConn, answer.Candidates, nonce, 2*time.Second)
	_ = udpConn.SetDeadline(time.Time{})
	if err != nil {
		t.Fatalf("punch: %v", err)
	}
	if peerAddr == nil {
		peerAddr, err = net.ResolveUDPAddr("udp4", net.JoinHostPort(answer.Candidates[0].IP, fmt.Sprint(answer.Candidates[0].Port)))
		if err != nil {
			t.Fatalf("resolve peer candidate: %v", err)
		}
	}

	tr := &quic.Transport{Conn: udpConn}
	tlsConf := &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{p2pALPN},
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return fmt.Errorf("no server cert")
			}
			sum := sha256.Sum256(rawCerts[0])
			if !bytes.Equal(sum[:], answer.CertFingerprint) {
				return fmt.Errorf("fingerprint mismatch")
			}
			return nil
		},
	}
	qctx, qcancel := context.WithTimeout(ctx, 5*time.Second)
	qconn, err := tr.Dial(qctx, peerAddr, tlsConf, p2pQUICConfig())
	qcancel()
	if err != nil {
		_ = tr.Close()
		t.Fatalf("quic dial: %v", err)
	}
	defer func() {
		_ = qconn.CloseWithError(0, "test done")
		_ = tr.Close()
	}()

	authStream, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open auth stream: %v", err)
	}
	if err := WriteJSONFrame(authStream, FrameTypeP2PAuth, P2PAuthFrame{Token: answer.Token}); err != nil {
		t.Fatalf("write p2p auth: %v", err)
	}
	_ = authStream.Close()

	deadline = time.Now().Add(3 * time.Second)
	for {
		if d := entry.getDirect(); d != nil && !d.IsClosed() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("direct session not attached to pool entry")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 4) 验证请求流走直连：entry.OpenStream 开出的流能在 QUIC 客户端 AcceptStream
	type acceptRes struct {
		st  *quic.Stream
		err error
	}
	acceptCh := make(chan acceptRes, 1)
	go func() {
		st, err := qconn.AcceptStream(ctx)
		acceptCh <- acceptRes{st: st, err: err}
	}()
	stream, err := entry.OpenStream(ctx)
	if err != nil {
		t.Fatalf("entry.OpenStream: %v", err)
	}
	defer stream.Close()
	if err := WriteJSONFrame(stream, FrameTypeRequest, RequestFrame{
		ModelID: "model-a",
		Path:    "/v1/chat/completions",
		Method:  "POST",
	}); err != nil {
		t.Fatalf("write request frame: %v", err)
	}
	ar := <-acceptCh
	if ar.err != nil {
		t.Fatalf("direct accept stream: %v", ar.err)
	}
	defer ar.st.Close()
	ft, payload, err = ReadTypedFrame(ar.st)
	if err != nil || ft != FrameTypeRequest {
		t.Fatalf("client read request: ft=%d err=%v", ft, err)
	}
	var req RequestFrame
	if err := json.Unmarshal(payload, &req); err != nil || req.ModelID != "model-a" {
		t.Fatalf("unexpected request frame: %+v err=%v", req, err)
	}
	if err := WriteJSONFrame(ar.st, FrameTypeHeader, HeaderFrame{Status: 200}); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if err := WriteTypedFrame(ar.st, FrameTypeData, []byte("ok")); err != nil {
		t.Fatalf("write data: %v", err)
	}
	if err := WriteTypedFrame(ar.st, FrameTypeDone, nil); err != nil {
		t.Fatalf("write done: %v", err)
	}

	ft, _, err = ReadTypedFrame(stream)
	if err != nil || ft != FrameTypeHeader {
		t.Fatalf("node read header: ft=%d err=%v", ft, err)
	}
	ft, payload, err = ReadTypedFrame(stream)
	if err != nil || ft != FrameTypeData || string(payload) != "ok" {
		t.Fatalf("node read data: ft=%d payload=%q err=%v", ft, payload, err)
	}
	ft, _, err = ReadTypedFrame(stream)
	if err != nil || ft != FrameTypeDone {
		t.Fatalf("node read done: ft=%d err=%v", ft, err)
	}
}
