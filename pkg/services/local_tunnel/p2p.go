package localtunnel

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

// P2PConfig P2P 直连配置：token-client 与 tee-node 通过 VPS 上的 STUN 反射
// 获取公网候选，经 UDP 打洞后建立 QUIC 直连；VPS 不再承载模型数据。
type P2PConfig struct {
	StunServer     string        // 公网 STUN-lite 地址（如 VPS_IP:19001）；空 = 禁用
	PunchTimeout   time.Duration // 打洞探测超时（默认 3s）
	ConnectTimeout time.Duration // QUIC 握手 + 认证超时（默认 10s）
}

const (
	p2pALPN            = "tee-p2p/1"
	p2pMagicRequest    = "TEEP2P01"
	p2pMagicReply      = "TEEP2P02"
	p2pPunchInterval   = 100 * time.Millisecond
	p2pMaxCandidates   = 16
	p2pStunMagicCookie = uint32(0x2112A442)
	p2pStunAttrXorAddr = uint16(0x0020)
)

// p2pClientState 维护一个 relay 客户端连接的 P2P 直连状态。
type p2pClientState struct {
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	direct     Session
	attempting bool
	closed     bool
}

func (p *p2pClientState) beginAttempt() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.attempting || p.direct != nil {
		return false
	}
	p.attempting = true
	return true
}

func (p *p2pClientState) endAttempt() {
	p.mu.Lock()
	p.attempting = false
	p.mu.Unlock()
}

func newP2PClientState(parent context.Context) *p2pClientState {
	ctx, cancel := context.WithCancel(parent)
	return &p2pClientState{ctx: ctx, cancel: cancel}
}

func (p *p2pClientState) setDirect(s Session) bool {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = s.Close()
		return false
	}
	old := p.direct
	p.direct = s
	p.mu.Unlock()
	if old != nil && old != s {
		_ = old.Close()
	}
	return true
}

func (p *p2pClientState) getDirect() Session {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.direct
}

func (p *p2pClientState) clearDirect(s Session) {
	p.mu.Lock()
	if p.direct == s {
		p.direct = nil
	}
	p.mu.Unlock()
}

func (p *p2pClientState) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	d := p.direct
	p.direct = nil
	p.mu.Unlock()
	p.cancel()
	if d != nil {
		_ = d.Close()
	}
}

// quicSession 把 *quic.Conn 适配为 Session（node 作为 QUIC server 开流）。
type quicSession struct {
	conn    *quic.Conn
	closeCh chan struct{}
	once    sync.Once
}

func newQuicSession(conn *quic.Conn) *quicSession {
	s := &quicSession{conn: conn, closeCh: make(chan struct{})}
	go func() {
		<-conn.Context().Done()
		s.once.Do(func() { close(s.closeCh) })
	}()
	return s
}

func (s *quicSession) OpenStream(ctx context.Context) (Stream, error) {
	st, err := s.conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return &quicStream{Stream: st}, nil
}

func (s *quicSession) IsClosed() bool { return s.conn.Context().Err() != nil }

func (s *quicSession) CloseChan() <-chan struct{} { return s.closeCh }

func (s *quicSession) Close() error { return s.conn.CloseWithError(0, "closed") }

// quicStream 适配 *quic.Stream：Close 只半关闭发送方向，需要同时 CancelRead
// 释放接收方向与流控窗口。
type quicStream struct {
	*quic.Stream
}

func (s *quicStream) Close() error {
	err := s.Stream.Close()
	s.Stream.CancelRead(0)
	return err
}

func generateSelfSignedCert() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "tee-node-p2p"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(7 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	sum := sha256.Sum256(der)
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return cert, sum[:], nil
}

func (s *Server) p2pEnabled() bool {
	return s.config.P2P != nil && s.config.P2P.StunServer != "" && len(s.p2pFingerprint) > 0
}

func (s *Server) p2pTLSConfig() *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{s.p2pCert},
		NextProtos:   []string{p2pALPN},
		MinVersion:   tls.VersionTLS13,
	}
}

func p2pQUICConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:       60 * time.Second,
		KeepAlivePeriod:      10 * time.Second,
		HandshakeIdleTimeout: 5 * time.Second,
	}
}

// ── STUN-lite client ─────────────────────────────────────

func buildStunBindingRequest() ([]byte, [12]byte) {
	var tx [12]byte
	_, _ = rand.Read(tx[:])
	b := make([]byte, 20)
	binary.BigEndian.PutUint16(b[0:2], 0x0001) // Binding Request
	binary.BigEndian.PutUint32(b[4:8], p2pStunMagicCookie)
	copy(b[8:20], tx[:])
	return b, tx
}

func parseStunMappedAddr(resp []byte, tx [12]byte) (Candidate, error) {
	if len(resp) < 20 {
		return Candidate{}, errors.New("stun response too short")
	}
	if binary.BigEndian.Uint16(resp[0:2]) != 0x0101 {
		return Candidate{}, errors.New("not a binding success response")
	}
	if binary.BigEndian.Uint32(resp[4:8]) != p2pStunMagicCookie {
		return Candidate{}, errors.New("bad stun magic cookie")
	}
	if !bytes.Equal(resp[8:20], tx[:]) {
		return Candidate{}, errors.New("stun transaction id mismatch")
	}
	msgLen := int(binary.BigEndian.Uint16(resp[2:4]))
	end := 20 + msgLen
	if msgLen%4 != 0 || end > len(resp) {
		return Candidate{}, errors.New("bad stun message length")
	}

	off := 20
	for off+4 <= end {
		typ := binary.BigEndian.Uint16(resp[off : off+2])
		l := int(binary.BigEndian.Uint16(resp[off+2 : off+4]))
		off += 4
		if off+l > end {
			return Candidate{}, errors.New("truncated stun attribute")
		}
		if typ == p2pStunAttrXorAddr {
			if l < 4 {
				return Candidate{}, errors.New("short xor-mapped-address")
			}
			fam := resp[off+1]
			port := int(binary.BigEndian.Uint16(resp[off+2:off+4]) ^ uint16(p2pStunMagicCookie>>16))
			switch fam {
			case 0x01:
				if l < 8 {
					return Candidate{}, errors.New("short ipv4 xor-mapped-address")
				}
				cookie := make([]byte, 4)
				binary.BigEndian.PutUint32(cookie, p2pStunMagicCookie)
				b := make([]byte, 4)
				for i := 0; i < 4; i++ {
					b[i] = resp[off+4+i] ^ cookie[i]
				}
				return Candidate{IP: net.IP(b).String(), Port: port}, nil
			case 0x02:
				if l < 20 {
					return Candidate{}, errors.New("short ipv6 xor-mapped-address")
				}
				mask := make([]byte, 16)
				binary.BigEndian.PutUint32(mask[0:4], p2pStunMagicCookie)
				copy(mask[4:], tx[:])
				b := make([]byte, 16)
				for i := 0; i < 16; i++ {
					b[i] = resp[off+4+i] ^ mask[i]
				}
				return Candidate{IP: net.IP(b).String(), Port: port}, nil
			default:
				return Candidate{}, fmt.Errorf("unknown stun address family %d", fam)
			}
		}
		off += (l + 3) &^ 3
	}
	return Candidate{}, errors.New("xor-mapped-address not found")
}

func queryStun(conn *net.UDPConn, stunAddr *net.UDPAddr, timeout time.Duration) (Candidate, error) {
	req, tx := buildStunBindingRequest()
	deadline := time.Now().Add(timeout)
	if err := conn.SetDeadline(deadline); err != nil {
		return Candidate{}, err
	}
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	if _, err := conn.WriteToUDP(req, stunAddr); err != nil {
		return Candidate{}, err
	}
	buf := make([]byte, 1500)
	for time.Now().Before(deadline) {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return Candidate{}, err
		}
		if cand, perr := parseStunMappedAddr(buf[:n], tx); perr == nil {
			return cand, nil
		}
	}
	return Candidate{}, errors.New("stun query timeout")
}

func gatherLocalCandidates(udpConn *net.UDPConn) []Candidate {
	localAddr, ok := udpConn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return nil
	}
	port := localAddr.Port
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []Candidate
	add := func(ip net.IP) {
		v4 := ip.To4()
		if v4 == nil || v4.IsUnspecified() || v4.IsMulticast() {
			return
		}
		s := v4.String()
		key := net.JoinHostPort(s, strconv.Itoa(port))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, Candidate{IP: s, Port: port})
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			switch v := a.(type) {
			case *net.IPNet:
				add(v.IP)
			case *net.IPAddr:
				add(v.IP)
			}
		}
	}
	return out
}

// collectCandidates 通过 VPS STUN 获取公网候选 + 本机网卡候选；至少一个即返回。
func collectCandidates(udpConn *net.UDPConn, stunAddr *net.UDPAddr, timeout time.Duration) ([]Candidate, error) {
	seen := make(map[string]bool)
	var out []Candidate
	add := func(c Candidate) {
		if net.ParseIP(c.IP) == nil || c.Port < 1 || c.Port > 65535 {
			return
		}
		key := net.JoinHostPort(c.IP, strconv.Itoa(c.Port))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, c)
	}

	var stunErr error
	if stunAddr != nil {
		cand, err := queryStun(udpConn, stunAddr, timeout)
		if err != nil {
			stunErr = err
		} else {
			add(cand)
		}
	}
	for _, c := range gatherLocalCandidates(udpConn) {
		add(c)
	}
	if len(out) == 0 {
		if stunErr != nil {
			return nil, fmt.Errorf("no p2p candidates (stun: %v)", stunErr)
		}
		return nil, errors.New("no p2p candidates")
	}
	return out, nil
}

// ── Punch ────────────────────────────────────────────────

func punchPacket(magic string, nonce []byte) []byte {
	b := make([]byte, len(magic)+len(nonce))
	copy(b, magic)
	copy(b[len(magic):], nonce)
	return b
}

// punchLoop 向对端候选同时发 punch，收到请求/应答即返回对端实际源地址
// （对称 NAT 场景以实际源地址为准）。返回后调用方需清除 socket deadline
// 再把同一个 socket 交给 quic.Transport。
func punchLoop(ctx context.Context, conn *net.UDPConn, candidates []Candidate, nonce []byte, timeout time.Duration) (*net.UDPAddr, error) {
	reqPkt := punchPacket(p2pMagicRequest, nonce)
	replyPkt := punchPacket(p2pMagicReply, nonce)

	targets := make([]*net.UDPAddr, 0, len(candidates))
	for _, c := range candidates {
		addr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(c.IP, strconv.Itoa(c.Port)))
		if err == nil {
			targets = append(targets, addr)
		}
	}
	if len(targets) == 0 {
		return nil, errors.New("no valid p2p candidates")
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	buf := make([]byte, 1500)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, t := range targets {
			_, _ = conn.WriteToUDP(reqPkt, t)
		}
		_ = conn.SetReadDeadline(time.Now().Add(p2pPunchInterval))
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		data := buf[:n]
		if bytes.Equal(data, reqPkt) {
			// 收到对端请求：立即回几次 reply（同时打开本端朝向该地址的 pinhole）。
			for i := 0; i < 3; i++ {
				_, _ = conn.WriteToUDP(replyPkt, src)
			}
			return src, nil
		}
		if bytes.Equal(data, replyPkt) {
			return src, nil
		}
		// 忽略无关报文（例如早到的 QUIC 包）
	}
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ── Server side negotiation ──────────────────────────────

// handleP2POffer 在已认证的 yamux 控制流上处理 P2POffer：STUN 取候选 → 回
// P2PAnswer（含证书指纹 + token）→ 后台打洞并等待 QUIC 直连。
func (s *Server) handleP2POffer(stream net.Conn, handshake *Handshake, remoteAddr string, entries *[]*PoolEntry, entriesMu *sync.Mutex, p2p *p2pClientState, offer *P2POfferFrame) error {
	if !s.p2pEnabled() {
		return fmt.Errorf("p2p not enabled")
	}
	if p2p == nil {
		return fmt.Errorf("p2p state unavailable")
	}
	if !p2p.beginAttempt() {
		return fmt.Errorf("p2p negotiation already in progress or active")
	}
	negotiated := false
	defer func() {
		if !negotiated {
			p2p.endAttempt()
		}
	}()
	if len(offer.Candidates) == 0 || len(offer.Candidates) > p2pMaxCandidates {
		return fmt.Errorf("invalid p2p candidates count %d", len(offer.Candidates))
	}
	for _, c := range offer.Candidates {
		if net.ParseIP(c.IP) == nil || c.Port < 1 || c.Port > 65535 {
			return fmt.Errorf("invalid p2p candidate %q:%d", c.IP, c.Port)
		}
	}
	if len(offer.Nonce) == 0 || len(offer.Nonce) > 32 {
		return fmt.Errorf("invalid p2p nonce")
	}

	stunAddr, err := net.ResolveUDPAddr("udp4", s.config.P2P.StunServer)
	if err != nil {
		return fmt.Errorf("resolve p2p stun %q: %w", s.config.P2P.StunServer, err)
	}
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return fmt.Errorf("p2p udp listen: %w", err)
	}
	candidates, err := collectCandidates(udpConn, stunAddr, 2*time.Second)
	if err != nil {
		_ = udpConn.Close()
		return fmt.Errorf("p2p candidates: %w", err)
	}
	token, err := randomHex(16)
	if err != nil {
		_ = udpConn.Close()
		return fmt.Errorf("p2p token: %w", err)
	}

	answer := P2PAnswerFrame{
		Version:         1,
		Nonce:           offer.Nonce,
		Candidates:      candidates,
		CertFingerprint: s.p2pFingerprint,
		Token:           token,
	}
	if err := WriteJSONFrame(stream, FrameTypeP2PAnswer, answer); err != nil {
		_ = udpConn.Close()
		return fmt.Errorf("write p2p answer: %w", err)
	}

	punchTimeout := s.config.P2P.PunchTimeout
	if punchTimeout <= 0 {
		punchTimeout = 3 * time.Second
	}
	negotiated = true
	go s.runP2PAccept(p2p, udpConn, offer.Candidates, offer.Nonce, token, punchTimeout, handshake, remoteAddr, entries, entriesMu)
	return nil
}

func (s *Server) runP2PAccept(p2p *p2pClientState, udpConn *net.UDPConn, peerCandidates []Candidate, nonce []byte, token string, punchTimeout time.Duration, handshake *Handshake, remoteAddr string, entries *[]*PoolEntry, entriesMu *sync.Mutex) {
	defer p2p.endAttempt()
	defer udpConn.Close()
	ctx := p2p.ctx

	peerAddr, err := punchLoop(ctx, udpConn, peerCandidates, nonce, punchTimeout)
	_ = udpConn.SetDeadline(time.Time{})
	if err != nil {
		fmt.Printf("[LOCAL-TUNNEL] p2p punch failed provider=%d remote=%s: %v\n", handshake.ProviderID, remoteAddr, err)
		return
	}

	tr := &quic.Transport{Conn: udpConn}
	ln, err := tr.Listen(s.p2pTLSConfig(), p2pQUICConfig())
	if err != nil {
		fmt.Printf("[LOCAL-TUNNEL] p2p quic listen failed: %v\n", err)
		_ = tr.Close()
		return
	}
	connectTimeout := s.config.P2P.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = 10 * time.Second
	}
	acceptCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	qconn, err := ln.Accept(acceptCtx)
	cancel()
	_ = ln.Close()
	if err != nil {
		fmt.Printf("[LOCAL-TUNNEL] p2p quic accept failed provider=%d peer=%s: %v\n",
			handshake.ProviderID, peerAddr, err)
		_ = tr.Close()
		return
	}

	authCtx, authCancel := context.WithTimeout(ctx, 5*time.Second)
	authStream, err := qconn.AcceptStream(authCtx)
	authCancel()
	if err != nil {
		fmt.Printf("[LOCAL-TUNNEL] p2p auth stream failed provider=%d: %v\n", handshake.ProviderID, err)
		_ = qconn.CloseWithError(1, "auth stream missing")
		_ = tr.Close()
		return
	}
	ft, payload, err := ReadTypedFrame(authStream)
	_ = authStream.Close()
	var auth P2PAuthFrame
	okAuth := err == nil && ft == FrameTypeP2PAuth &&
		json.Unmarshal(payload, &auth) == nil &&
		subtle.ConstantTimeCompare([]byte(auth.Token), []byte(token)) == 1
	if !okAuth {
		fmt.Printf("[LOCAL-TUNNEL] p2p auth failed provider=%d peer=%s\n", handshake.ProviderID, remoteAddr)
		_ = qconn.CloseWithError(1, "p2p auth failed")
		_ = tr.Close()
		return
	}

	direct := newQuicSession(qconn)
	if !p2p.setDirect(direct) {
		_ = tr.Close()
		return
	}
	entriesMu.Lock()
	for _, e := range *entries {
		if e.ProviderID == handshake.ProviderID {
			e.SetDirect(direct)
		}
	}
	entriesMu.Unlock()
	fmt.Printf("[LOCAL-TUNNEL] p2p direct connected provider=%d remote=%s peer=%s\n",
		handshake.ProviderID, remoteAddr, peerAddr)

	select {
	case <-qconn.Context().Done():
	case <-ctx.Done():
		_ = qconn.CloseWithError(0, "closed")
	}
	p2p.clearDirect(direct)
	entriesMu.Lock()
	for _, e := range *entries {
		e.ClearDirect(direct)
	}
	entriesMu.Unlock()
	_ = direct.Close()
	_ = tr.Close()
	fmt.Printf("[LOCAL-TUNNEL] p2p direct closed provider=%d remote=%s\n", handshake.ProviderID, remoteAddr)
}
