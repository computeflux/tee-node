package tunnelx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/computeflux/nodeproxy/internal/testutil"
	"github.com/libp2p/go-yamux/v5"
	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
)

// quicPair 起监听 + 拨号 + 等待 server accept，返回两端 Session。
func quicPair(t *testing.T) (clientSess, serverSess Session) {
	t.Helper()
	f := newQUICFixture(t)
	ln := f.listen(t)
	ch := make(chan Session, 1)
	go func() {
		qc, err := ln.Accept(context.Background())
		if err != nil {
			ch <- nil
			return
		}
		ch <- WrapQUIC(qc)
	}()
	cs := WrapQUIC(f.dial(t, ln.Addr().String()))
	ss := <-ch
	require.NotNil(t, ss, "server accept failed")
	return cs, ss
}

// TestQUICCloseUnblocksPeerWrite 是 2026-12-31 test-api 502 事故的回归测试：
// quic-go 的 Stream.Close() 只关写方向；若开流方 Close 后不收读方向，对端在途
// 大写入（超过流控窗口）会永久卡死 → 流永不完成 → MAX_STREAMS 额度永不回补
// → 长连接并发流预算耗尽、OpenStreamSync 全部超时。修复后的完全关闭
// （FIN+RESET）必须立即解锁对端写入。
func TestQUICCloseUnblocksPeerWrite(t *testing.T) {
	cs, ss := quicPair(t)

	// server 端：接受流后不读，直接大写入（3MB 远超 DefaultQUICConfig 的 1MB 流接收窗口）
	writeErr := make(chan error, 1)
	go func() {
		st, err := ss.AcceptStream()
		if err != nil {
			writeErr <- err
			return
		}
		buf := make([]byte, 3*1024*1024)
		for off := 0; off < len(buf); {
			n, werr := st.Write(buf[off:])
			if werr != nil {
				writeErr <- werr
				return
			}
			off += n
		}
		writeErr <- nil // 全部写完 = 既未阻塞也未被 reset（本场景不应发生）
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := cs.OpenStream(ctx)
	require.NoError(t, err)
	_ = st.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = st.Write([]byte("abort-test"))
	require.NoError(t, st.Close()) // 完全关闭（FIN+RESET），且本端不再读

	select {
	case err := <-writeErr:
		require.Error(t, err, "对端写入应被 RESET 解锁报错，而非静默完成")
		t.Logf("peer write aborted as expected: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("peer write stuck — Close 未传播 reset（2026-12-31 额度耗尽 bug 回归）")
	}
}

// TestQUICStreamBudgetReclaimed 验证每条完成的流都归还并发流额度：
// 串行开满 150 条（> quic-go 默认限制 DefaultMaxIncomingStreams=100），
// 每次 OpenStreamSync 都不得阻塞，且回声数据完整（完全关闭不得丢已送达数据）。
func TestQUICStreamBudgetReclaimed(t *testing.T) {
	cs, ss := quicPair(t)

	// server 端回声：读 8 字节 → 原样写回 → 等对端关闭后完全关闭本端
	go func() {
		for {
			st, err := ss.AcceptStream()
			if err != nil {
				return
			}
			buf := make([]byte, 8)
			if _, err := io.ReadFull(st, buf); err != nil {
				st.Close()
				continue
			}
			if _, err := st.Write(buf); err != nil {
				st.Close()
				continue
			}
			_, _ = io.Copy(io.Discard, st) // 等对端 FIN/RESET
			st.Close()
		}
	}()

	deadline := time.Now().Add(60 * time.Second)
	for i := 0; i < 150; i++ {
		require.True(t, time.Now().Before(deadline), "iteration %d: timeout", i)
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second) // 额度未归还 → 阻塞在此超时
		st, err := cs.OpenStream(sctx)
		scancel()
		require.NoError(t, err, "iteration %d: OpenStreamSync blocked — stream budget not reclaimed", i)
		_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
		payload := fmt.Sprintf("%08d", i)
		_, err = st.Write([]byte(payload))
		require.NoError(t, err)
		got := make([]byte, 8)
		_, err = io.ReadFull(st, got)
		require.NoError(t, err)
		require.Equal(t, payload, string(got), "iteration %d: echo corrupted", i)
		st.Close()
	}
}

// -------------------------------------------------
// yamux 适配器（TCP 信道）
// -------------------------------------------------

func TestYamuxAdapterStreams(t *testing.T) {
	c1, c2 := net.Pipe()
	client, err := yamux.Client(c1, yamux.DefaultConfig(), nil)
	require.NoError(t, err)
	server, err := yamux.Server(c2, yamux.DefaultConfig(), nil)
	require.NoError(t, err)

	cs := WrapYamux(client, c1)
	ss := WrapYamux(server, nil)
	require.Equal(t, "tcp", cs.Transport())
	require.False(t, cs.IsClosed())

	payload := make([]byte, 512*1024) // 512KB：覆盖流控窗口量级，验证分帧往返
	for i := range payload {
		payload[i] = byte(i)
	}

	echoErr := make(chan error, 1)
	go func() {
		st, err := ss.AcceptStream()
		if err != nil {
			echoErr <- err
			return
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(st, buf); err != nil {
			echoErr <- err
			return
		}
		_, err = st.Write(buf)
		st.Close()
		echoErr <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := cs.OpenStream(ctx)
	require.NoError(t, err)
	require.NotNil(t, st.LocalAddr())
	require.NoError(t, st.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = st.Write(payload)
	require.NoError(t, err)
	got := make([]byte, len(payload))
	_, err = io.ReadFull(st, got)
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.NoError(t, <-echoErr)

	// Close → IsClosed / Closed()（对端 Eventually 感知）
	require.NoError(t, cs.Close())
	select {
	case <-cs.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("Closed() not fired after Close")
	}
	st.Close()
	require.Eventually(t, ss.IsClosed, 5*time.Second, 100*time.Millisecond, "peer session should observe close")
}

func TestYamuxRegisterWindow(t *testing.T) {
	c1, c2 := net.Pipe()
	client, err := yamux.Client(c1, yamux.DefaultConfig(), nil)
	require.NoError(t, err)
	server, err := yamux.Server(c2, yamux.DefaultConfig(), nil)
	require.NoError(t, err)
	defer client.Close()
	defer server.Close()

	// server 侧带底层 conn：设置注册窗口后无人开流 → AcceptStream 应在窗口后报错
	sess := WrapYamux(server, c2)
	ss, ok := sess.(RegisterWindowSetter)
	require.True(t, ok, "yamux session must implement RegisterWindowSetter")
	ss.SetRegisterWindow(200 * time.Millisecond)
	start := time.Now()
	_, err = sess.AcceptStream()
	require.Error(t, err, "accept must fail after register window expires")
	require.Less(t, time.Since(start), 5*time.Second)
	t.Logf("yamux accept failed after %v: %v", time.Since(start), err)

	// 清除窗口不 panic；base=nil 的实例调用同样安全（no-op）
	ss.SetRegisterWindow(0)
	WrapYamux(client, nil).(RegisterWindowSetter).SetRegisterWindow(time.Second)
}

// -------------------------------------------------
// QUIC 适配器（UDP 信道）
// -------------------------------------------------

// quicFixture 一对测试 mTLS 材料（CA + server + agent-node-a），按生产同形态
// 构造两端 tls.Config（ALPN 必须一致，QUIC 强制 TLS1.3）。
type quicFixture struct {
	certs *testutil.CertFiles
	pool  *x509.CertPool
}

func newQUICFixture(t *testing.T) *quicFixture {
	t.Helper()
	certs := testutil.WriteCerts(t, t.TempDir(), []string{"IP:127.0.0.1"}, []string{"node-a"})
	caPEM, err := os.ReadFile(certs.CAFile)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))
	return &quicFixture{certs: certs, pool: pool}
}

func (f *quicFixture) listen(t *testing.T) *quic.Listener {
	t.Helper()
	srvPair, err := tls.LoadX509KeyPair(f.certs.ServerCertFile, f.certs.ServerKeyFile)
	require.NoError(t, err)
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    f.pool,
		ClientAuth:   tls.RequireAndVerifyClientCert, // 与生产一致：只接受持 agent 证书的拨入
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ALPN},
	}, DefaultQUICConfig())
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	return ln
}

// dial 与 proxyagent.dialSession 的 quic 分支同配置。
func (f *quicFixture) dial(t *testing.T, addr string) *quic.Conn {
	t.Helper()
	cliPair, err := tls.LoadX509KeyPair(f.certs.Agents["node-a"].CertFile, f.certs.Agents["node-a"].KeyFile)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(ctx, addr, &tls.Config{
		RootCAs:      f.pool,
		Certificates: []tls.Certificate{cliPair},
		ServerName:   "127.0.0.1", // 与生产一致：按 IP 拨号，证书带 IP SAN
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ALPN},
	}, DefaultQUICConfig())
	require.NoError(t, err)
	t.Cleanup(func() { go qc.CloseWithError(0, "test done") })
	return qc
}

func TestQUICAdapterLoopback(t *testing.T) {
	f := newQUICFixture(t)
	ln := f.listen(t)

	type acceptResult struct {
		sess Session
		err  error
	}
	ch := make(chan acceptResult, 1)
	go func() {
		qc, err := ln.Accept(context.Background())
		if err != nil {
			ch <- acceptResult{nil, err}
			return
		}
		ch <- acceptResult{WrapQUIC(qc), nil}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cs := WrapQUIC(f.dial(t, ln.Addr().String()))
	require.Equal(t, "quic", cs.Transport())
	require.False(t, cs.IsClosed())

	var ss Session
	select {
	case r := <-ch:
		require.NoError(t, r.err)
		ss = r.sess
	case <-ctx.Done():
		t.Fatal("server accept timeout")
	}

	// 双向回声 + 512KB 载荷 + deadline（控制流注册确认依赖 SetReadDeadline）
	payload := make([]byte, 512*1024)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	echoErr := make(chan error, 1)
	go func() {
		st, err := ss.AcceptStream()
		if err != nil {
			echoErr <- err
			return
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(st, buf); err != nil {
			echoErr <- err
			return
		}
		_, err = st.Write(buf)
		st.Close()
		echoErr <- err
	}()

	st, err := cs.OpenStream(ctx)
	require.NoError(t, err)
	// quic.Stream 缺 LocalAddr/RemoteAddr，由 wrapper 用连接地址补齐
	require.NotNil(t, st.LocalAddr())
	require.NotNil(t, st.RemoteAddr())
	require.NoError(t, st.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = st.Write(payload)
	require.NoError(t, err)
	got := make([]byte, len(payload))
	_, err = io.ReadFull(st, got)
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.NoError(t, <-echoErr)

	// Close → IsClosed / Closed() / 对端感知
	require.NoError(t, cs.Close())
	select {
	case <-cs.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("Closed() not fired after Close")
	}
	st.Close()
	require.Eventually(t, ss.IsClosed, 10*time.Second, 200*time.Millisecond, "peer should observe close")
}

func TestQUICRegisterWindow(t *testing.T) {
	f := newQUICFixture(t)
	ln := f.listen(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// 客户端完成握手但故意不开任何流（模拟挂死 agent / 证书被盗用探测）
	qc := f.dial(t, ln.Addr().String())

	sconn, err := ln.Accept(ctx)
	require.NoError(t, err)
	sess := WrapQUIC(sconn)
	ws, ok := sess.(RegisterWindowSetter)
	require.True(t, ok, "quic session must implement RegisterWindowSetter")

	// 注册窗口 300ms：窗口内无人开流 → AcceptStream 应报错返回（防挂死）
	ws.SetRegisterWindow(300 * time.Millisecond)
	start := time.Now()
	_, err = sess.AcceptStream()
	require.Error(t, err)
	require.Less(t, time.Since(start), 10*time.Second)
	t.Logf("quic accept failed after window: %v err=%v", time.Since(start), err)

	// 清除窗口恢复跟随连接生命周期，不应 panic；Close 幂等不阻塞
	ws.SetRegisterWindow(0)
	require.NoError(t, sess.Close())
	_ = qc
}
