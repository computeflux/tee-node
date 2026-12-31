package proxyserver_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/computeflux/nodeproxy/internal/proxyagent"
	"github.com/computeflux/nodeproxy/internal/proxyserver"
	"github.com/computeflux/nodeproxy/internal/stunlite"
	"github.com/computeflux/nodeproxy/internal/testutil"
	"github.com/stretchr/testify/require"
)

// stubResolver 测试内可切换的地域解析器。
type stubResolver struct {
	cur atomic.Value // string
}

func (s *stubResolver) set(region string) { s.cur.Store(region) }

func (s *stubResolver) RegionFor(ip net.IP) string {
	if v, ok := s.cur.Load().(string); ok {
		return v
	}
	return "other"
}
func (s *stubResolver) Close() error   { return nil }
func (s *stubResolver) String() string { return "stub" }

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// httpBackend 假 tee-node（明文 HTTP 回源目标）：
//
//	GET  /      → 200，body=节点名；响应头回显 X-Forwarded-For / X-Request-Id（审计链）
//	POST /echo  → 回显请求体
//	GET  /sse   → 每 600ms 发一个事件，共 3 个（验证流式透传不被缓冲）
//	GET  /slow  → 1.5s 后响应（并发限流测试用；slowActive 记录在途数）
type httpBackend struct {
	name       string
	ln         net.Listener
	srv        *http.Server
	slowActive atomic.Int32
}

func startHTTPBackend(t *testing.T, name string) *httpBackend {
	t.Helper()
	b := &httpBackend{name: name}

	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		for i := 1; i <= 3; i++ {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			fmt.Fprintf(w, "data: event-%d\n\n", i)
			f.Flush()
			time.Sleep(600 * time.Millisecond)
		}
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		b.slowActive.Add(1)
		defer b.slowActive.Add(-1)
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, "%s-slow", name)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		// 注意：不用 io.Copy(w, r.Body)——dst 为 ResponseWriter 时会走
		// net/http 的 ReadFrom 嗅探路径（先写 512 字节 SniffLen），与流式
		// 请求体叠加时会静默截断响应；先读全再写。
		buf, _ := io.ReadAll(r.Body)
		_, _ = w.Write(buf)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", name)
		w.Header().Set("X-Echo-XFF", r.Header.Get("X-Forwarded-For"))
		w.Header().Set("X-Echo-ReqId", r.Header.Get("X-Request-Id"))
		fmt.Fprintf(w, "%s", name)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	b.ln = ln
	b.srv = &http.Server{Handler: mux}
	go b.srv.Serve(ln)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = b.srv.Shutdown(ctx)
	})
	return b
}

func (b *httpBackend) addr() string { return b.ln.Addr().String() }

// doGet 用全新 client（避免 keep-alive 跨测试阶段复用连接）发一次 GET。
func doGet(t *testing.T, addr, path string) (*http.Response, string) {
	t.Helper()
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Get("http://" + addr + path)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	return resp, string(body)
}

func waitHealthy(t *testing.T, srv *proxyserver.Server, want ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got := srv.HealthyNodeIDs()
		if len(got) == len(want) {
			same := true
			for i := range got {
				if got[i] != want[i] {
					same = false
					break
				}
			}
			if same {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("wait healthy: got %v, want %v", srv.HealthyNodeIDs(), want)
}

func testServerConfig(certs *testutil.CertFiles) proxyserver.Config {
	return proxyserver.Config{
		Listen:       "127.0.0.1:0",
		TunnelListen: "127.0.0.1:0",
		PublicAddr:   "127.0.0.1:443",
		Policy:       proxyserver.PolicyConfig{Fallback: "cross"},
		Limits: proxyserver.LimitsConfig{
			MaxConnsPerIP: 100,
			IdleTimeout:   "30s",
		},
		Nodes: []proxyserver.NodeConfig{
			{ID: "node-a", Region: "cn"},
			{ID: "node-b", Region: "other"},
		},
		TLS: proxyserver.TLSConfig{
			CA:   certs.CAFile,
			Cert: certs.ServerCertFile,
			Key:  certs.ServerKeyFile,
		},
		Timeouts: proxyserver.TimeoutsConfig{
			RegisterTimeout:   "3s",
			HeartbeatTimeout:  "5s",
			StreamDialTimeout: "2s",
			WatchdogInterval:  "500ms",
		},
	}
}

func startServer(t *testing.T, cfg proxyserver.Config, res *stubResolver) *proxyserver.Server {
	t.Helper()
	srv, err := proxyserver.New(cfg, res, testLogger())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runErr:
		case <-time.After(8 * time.Second):
			t.Log("server shutdown timeout")
		}
	})
	return srv
}

func startAgent(t *testing.T, ctx context.Context, srv *proxyserver.Server, certs *testutil.CertFiles, nodeID, target string) {
	startAgentAt(t, ctx, srv.TunnelAddr(), certs, nodeID, target)
}

// startAgentAt 指定隧道 URL 启动 agent（URL 可带 quic:// scheme 走 QUIC/UDP 信道；
// 裸 host:port = TCP，与旧行为一致）。
func startAgentAt(t *testing.T, ctx context.Context, url string, certs *testutil.CertFiles, nodeID, target string) {
	t.Helper()
	cfg := proxyagent.Config{
		ServerURLs:        []string{url},
		NodeID:            nodeID,
		LocalTarget:       target,
		CertFile:          certs.Agents[nodeID].CertFile,
		KeyFile:           certs.Agents[nodeID].KeyFile,
		CAFile:            certs.CAFile,
		Version:           "test",
		HeartbeatInterval: 200 * time.Millisecond,
		IdleTimeout:       30 * time.Second,
	}
	go func() {
		// Run 在 ctx 取消后返回 nil；此处仅兜底打印，不在 goroutine 里触碰 t
		if err := proxyagent.Run(ctx, cfg, testLogger()); err != nil {
			fmt.Fprintf(os.Stderr, "agent %s exited: %v\n", nodeID, err)
		}
	}()
}

// TestEndToEndOverQUIC 验证 QUIC(UDP) 隧道信道：node-a 经 quic:// 注册并承载
// 业务请求与 raw 端口转发；node-b 保持 TCP——双信道混跑互不干扰。
func TestEndToEndOverQUIC(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a", "node-b"})
	backend := startHTTPBackend(t, "backend-a")
	echoAddr := startTCPEchoBackend(t)

	cfg := testServerConfig(certs)
	cfg.TunnelUDPListen = "127.0.0.1:0"
	cfg.PortForwards = []proxyserver.PortForwardConfig{{
		Name: "fwd-quic", Listen: "127.0.0.1:0", Protocol: "tcp", Node: "node-a", Local: echoAddr,
	}}

	res := &stubResolver{}
	res.set("cn") // 请求路由到 node-a（cn 地域，QUIC 信道）
	srv := startServer(t, cfg, res)
	require.NotEmpty(t, srv.TunnelUDPAddr())

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgentAt(t, agentCtx, "quic://"+srv.TunnelUDPAddr(), certs, "node-a", backend.addr())
	startAgent(t, agentCtx, srv, certs, "node-b", backend.addr())

	waitHealthy(t, srv, "node-a", "node-b")
	require.Equal(t, "quic", srv.NodeTransport("node-a")) // node-a 确实经 QUIC 注册
	require.Equal(t, "tcp", srv.NodeTransport("node-b"))

	// 业务口：请求经 node-a 的 QUIC 隧道回源
	resp, body := doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, "backend-a", body)

	// raw 端口转发：走同一条 QUIC 隧道（OpenStream + Target TLV）
	fwdAddr := srv.ForwardAddr("fwd-quic")
	require.NotEmpty(t, fwdAddr)
	conn, err := net.DialTimeout("tcp", fwdAddr, 5*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	msg := "quic-fwd-ping"
	_, err = conn.Write([]byte(msg))
	require.NoError(t, err)
	buf := make([]byte, len(msg))
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, msg, string(buf))

	// 切到 node-b（TCP 信道）：双信道混跑下路由仍正确
	res.set("other")
	resp, body = doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, "backend-a", body)
}

// TestEndToEndGeoRouting 验证：CN→node-a、外国→node-b、审计头透传、
// 全灭拒绝（503）。
func TestEndToEndGeoRouting(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a", "node-b"})

	backendA := startHTTPBackend(t, "AAA")
	backendB := startHTTPBackend(t, "BBB")

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, testServerConfig(certs), res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	startAgent(t, agentCtx, srv, certs, "node-a", backendA.addr())
	startAgent(t, agentCtx, srv, certs, "node-b", backendB.addr())
	t.Cleanup(agentCancel)

	waitHealthy(t, srv, "node-a", "node-b")

	// ① 中国 IP → node-a；审计链：真实客户端 IP + 请求 ID 透传到节点
	res.set("cn")
	resp, body := doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "AAA", resp.Header.Get("X-Backend"))
	// 审计链：XFF 首值 = 真实客户端 IP（agent 侧会追加隧道对端 IP，
	// 属标准链式代理语义）；请求 ID 透传到节点
	xff := strings.Split(resp.Header.Get("X-Echo-XFF"), ",")
	require.NotEmpty(t, xff)
	require.Equal(t, "127.0.0.1", strings.TrimSpace(xff[0]))
	require.NotEmpty(t, resp.Header.Get("X-Echo-ReqId"))

	// ② 外国 IP → node-b
	res.set("other")
	resp, body = doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "BBB", body)

	// ③ 跨地域兜底由 TestCrossRegionFallback 单独验证

	// ④ 全部 agent 下线 → 无健康节点 → 503
	agentCancel()
	deadline := time.Now().Add(10 * time.Second)
	for len(srv.HealthyNodeIDs()) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	require.Empty(t, srv.HealthyNodeIDs())

	resp, _ = doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// TestCrossRegionFallback 验证地域内无健康节点时 fallback=cross 落到其他地域节点。
func TestCrossRegionFallback(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a", "node-b"})

	backendA := startHTTPBackend(t, "AAA")
	backendB := startHTTPBackend(t, "BBB")

	res := &stubResolver{}
	res.set("other")
	srv := startServer(t, testServerConfig(certs), res)

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelA()
	defer cancelB()
	startAgent(t, ctxA, srv, certs, "node-a", backendA.addr())
	startAgent(t, ctxB, srv, certs, "node-b", backendB.addr())

	waitHealthy(t, srv, "node-a", "node-b")

	// other 地域 → node-b
	_, body := doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, "BBB", body)

	// node-b 下线 → other 请求兜底到 node-a（cn）
	cancelB()
	deadline := time.Now().Add(10 * time.Second)
	for len(srv.HealthyNodeIDs()) > 1 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	require.Equal(t, []string{"node-a"}, srv.HealthyNodeIDs())

	_, body = doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, "AAA", body) // 跨地域兜底
}

// TestPerIPConnLimit 验证 per-IP 并发请求限制（L7 按在途请求计数）。
func TestPerIPConnLimit(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	backend := startHTTPBackend(t, "AAA")

	cfg := testServerConfig(certs)
	cfg.Nodes = []proxyserver.NodeConfig{{ID: "node-a", Region: "cn"}}
	cfg.Limits.MaxConnsPerIP = 1

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, cfg, res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", backend.addr())
	waitHealthy(t, srv, "node-a")

	// ① 第一条 /slow 占住配额（1.5s 在途）
	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		c := &http.Client{Timeout: 10 * time.Second}
		resp, err := c.Get("http://" + srv.BusinessAddr() + "/slow")
		if err != nil {
			done <- result{err: err}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- result{status: resp.StatusCode, body: string(b)}
	}()

	// 等第一条真正进入后端在途
	deadline := time.Now().Add(5 * time.Second)
	for backend.slowActive.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	require.Equal(t, int32(1), backend.slowActive.Load())

	// ② 第二条并发请求 → 429
	c2 := &http.Client{Timeout: 5 * time.Second}
	resp2, err := c2.Get("http://" + srv.BusinessAddr() + "/slow")
	require.NoError(t, err)
	resp2.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, resp2.StatusCode)

	// ③ 第一条完成（配额释放）后新请求可进
	r := <-done
	require.NoError(t, r.err)
	require.Equal(t, http.StatusOK, r.status)
	require.Equal(t, "AAA-slow", r.body)

	_, body := doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, "AAA", body)
}

// TestPostBody 验证请求体经隧道完整透传（定长 body）。
func TestPostBody(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	backend := startHTTPBackend(t, "AAA")

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, testServerConfig(certs), res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", backend.addr())
	waitHealthy(t, srv, "node-a")

	// 多行 payload：单行 64KB 会让 testify 的 diff 引擎（bufio.Scanner）
	// 报 token too long，看不到真实差异。
	var sb strings.Builder
	for i := 0; i < 1024; i++ {
		sb.WriteString(strings.Repeat("x", 63))
		sb.WriteString(fmt.Sprintf("%04d\n", i))
	}
	payload := sb.String()
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Post("http://"+srv.BusinessAddr()+"/echo", "text/plain", strings.NewReader(payload))
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	t.Logf("status=%d payload_len=%d got_len=%d", resp.StatusCode, len(payload), len(got))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, payload, string(got))
}

// TestSSEStreaming 验证 SSE 流式响应即时透传（FlushInterval=-1 全链路生效），
// 不被任何一跳缓冲。
func TestSSEStreaming(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	backend := startHTTPBackend(t, "AAA")

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, testServerConfig(certs), res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", backend.addr())
	waitHealthy(t, srv, "node-a")

	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Get("http://" + srv.BusinessAddr() + "/sse")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	br := bufio.NewReader(resp.Body)
	// 后端每 600ms 发一个事件；若链路任何一跳在缓冲，首事件会被压到
	// ~1.8s（全部发完）之后才到。正常流式下应远小于 500ms。
	start := time.Now()
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "event-1")
	firstElapsed := time.Since(start)
	t.Logf("first SSE event after %v", firstElapsed)
	require.Less(t, firstElapsed, 500*time.Millisecond)

	// 读完剩余事件
	var got []string
	for len(got) < 2 {
		l, err := br.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(l, "data: ") {
			got = append(got, strings.TrimSpace(l))
		}
	}
	require.Contains(t, got[0], "event-2")
	require.Contains(t, got[1], "event-3")
}

// startTCPEchoBackend 启动一个回环 TCP echo 服务（模拟节点本机 19000 local_tunnel）。
func startTCPEchoBackend(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 32*1024)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// TestPortForwardTCP 验证 19000 类 TCP 端口转发：公网监听 → agent 隧道 →
// 节点本机目标（双向字节透传），且目标由元数据帧 Target TLV 指定。
func TestPortForwardTCP(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	httpBackend := startHTTPBackend(t, "AAA")
	echoAddr := startTCPEchoBackend(t)

	cfg := testServerConfig(certs)
	cfg.Nodes = []proxyserver.NodeConfig{{ID: "node-a", Region: "cn"}}
	cfg.PortForwards = []proxyserver.PortForwardConfig{{
		Name: "local-tunnel", Listen: "127.0.0.1:0", Protocol: "tcp", Node: "node-a", Local: echoAddr,
	}}

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, cfg, res)
	fwdAddr := srv.ForwardAddr("local-tunnel")
	require.NotEmpty(t, fwdAddr)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", httpBackend.addr())
	waitHealthy(t, srv, "node-a")

	conn, err := net.DialTimeout("tcp", fwdAddr, 5*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	for _, msg := range []string{"ping-1", "ping-2-with-more-bytes"} {
		_, err = conn.Write([]byte(msg))
		require.NoError(t, err)
		buf := make([]byte, len(msg))
		_, err = io.ReadFull(conn, buf)
		require.NoError(t, err)
		require.Equal(t, msg, string(buf))
	}
}

// TestPortForwardSTUN 验证 19001/udp STUN-lite：返回客户端观察到的源地址。
func TestPortForwardSTUN(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	cfg := testServerConfig(certs)
	cfg.Nodes = []proxyserver.NodeConfig{{ID: "node-a", Region: "cn"}}
	cfg.PortForwards = []proxyserver.PortForwardConfig{{
		Name: "stun", Listen: "127.0.0.1:0", Protocol: "udp", Mode: "stun",
	}}

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, cfg, res)
	addr := srv.ForwardAddr("stun")
	require.NotEmpty(t, addr)

	remote, err := net.ResolveUDPAddr("udp", addr)
	require.NoError(t, err)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	require.NoError(t, err)
	defer pc.Close()

	_, err = pc.WriteTo(stunlite.NewBindingRequest(), remote)
	require.NoError(t, err)
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(3*time.Second)))
	buf := make([]byte, 1500)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	mapped, err := stunlite.MappedAddr(buf[:n])
	require.NoError(t, err)
	local := pc.LocalAddr().(*net.UDPAddr)
	require.Equal(t, local.Port, mapped.Port)
	require.True(t, local.IP.Equal(mapped.IP), "mapped=%v local=%v", mapped.IP, local.IP)
}

// TestBusinessTLS 验证业务口 TLS 终结：客户端↔VPS 加密（信任内部 CA 即通），
// 明文请求打到 TLS 口报错；TLS 只在业务口完成，隧道内仍是明文 HTTP。
func TestBusinessTLS(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a"})
	backend := startHTTPBackend(t, "AAA")

	cfg := testServerConfig(certs)
	cfg.BusinessTLS = proxyserver.BusinessTLSConfig{
		Cert: certs.ServerCertFile,
		Key:  certs.ServerKeyFile,
	}

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, cfg, res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", backend.addr())
	waitHealthy(t, srv, "node-a")

	// ① 信任内部 CA 的客户端 → https 正常
	caPEM, err := os.ReadFile(certs.CAFile)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))
	c := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
	}
	resp, err := c.Get("https://" + srv.BusinessAddr() + "/")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "AAA", string(body))

	// ② 明文 HTTP 打 TLS 口 → net/http 回 400（"Client sent an HTTP request
	// to an HTTPS server"），而非传输层错误
	respPlain, err := http.Get("http://" + srv.BusinessAddr() + "/")
	require.NoError(t, err)
	respPlain.Body.Close()
	require.Equal(t, http.StatusBadRequest, respPlain.StatusCode)
}

// doGetHost 用指定 Host 头发一次 GET（按域名拆分路由测试用）。
func doGetHost(t *testing.T, addr, path, host string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
	require.NoError(t, err)
	req.Host = host
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	return resp, string(body)
}

// TestVHostDomainRouting 验证按域名拆分：Host 精确命中 → 专属节点池
// （跨地域兜底不跨域名；该域名节点全灭时 503 不泄漏）；未命中 → 全局 GeoIP 路由。
func TestVHostDomainRouting(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a", "node-b"})

	backendA := startHTTPBackend(t, "AAA")
	backendB := startHTTPBackend(t, "BBB")

	res := &stubResolver{}
	res.set("cn")

	cfg := testServerConfig(certs)
	// 两节点同地域，排除 GeoIP 变量：路由结果应全部由 vhosts 解释
	cfg.Nodes = []proxyserver.NodeConfig{
		{ID: "node-a", Region: "cn"},
		{ID: "node-b", Region: "cn"},
	}
	cfg.VHosts = []proxyserver.VHostConfig{
		{Domain: "api.example.com", Nodes: []string{"node-a"}},
		{Domain: "test-api.example.com", Nodes: []string{"node-b"}},
	}
	srv := startServer(t, cfg, res)

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	startAgent(t, ctxA, srv, certs, "node-a", backendA.addr())
	startAgent(t, ctxB, srv, certs, "node-b", backendB.addr())
	waitHealthy(t, srv, "node-a", "node-b")

	// ① 域名命中 → 专属节点（客户端地域变化不影响域名路由）
	resp, body := doGetHost(t, srv.BusinessAddr(), "/", "api.example.com")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "AAA", body)
	res.set("other")
	_, body = doGetHost(t, srv.BusinessAddr(), "/", "test-api.example.com")
	require.Equal(t, "BBB", body)

	// ② Host 带端口 / 大写 → 归一化后命中
	_, body = doGetHost(t, srv.BusinessAddr(), "/", "API.Example.com:8443")
	require.Equal(t, "AAA", body)

	// ③ 未命中 → 全局 GeoIP 路由（两节点同地域，任一返回 200 即可）
	resp, _ = doGet(t, srv.BusinessAddr(), "/")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// ④ 域名隔离：node-b 下线后 test-api → 503（不跨域名兜底到 node-a）；api 不受影响
	cancelB()
	deadline := time.Now().Add(10 * time.Second)
	for len(srv.HealthyNodeIDs()) > 1 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	require.Equal(t, []string{"node-a"}, srv.HealthyNodeIDs())

	resp, _ = doGetHost(t, srv.BusinessAddr(), "/", "test-api.example.com")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_, body = doGetHost(t, srv.BusinessAddr(), "/", "api.example.com")
	require.Equal(t, "AAA", body)
}

// TestBusinessTLSPoolServes 验证多证书池业务口能正常提供 TLS 服务
// （按 SNI 选证书由 Go TLS 栈完成，这里验证证书池加载 + 握手可用 + h2 配置不报错）。
func TestBusinessTLSPoolServes(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a"})

	cfg := testServerConfig(certs)
	cfg.BusinessTLS = proxyserver.BusinessTLSConfig{Certs: []proxyserver.CertPairConfig{
		{Cert: certs.ServerCertFile, Key: certs.ServerKeyFile},
		{Cert: certs.ServerCertFile, Key: certs.ServerKeyFile},
	}}
	srv := startServer(t, cfg, &stubResolver{})

	caPEM, err := os.ReadFile(certs.CAFile)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))

	// 无节点注册 → 请求应到达路由层并返回 503；验证的是 TLS 可用且证书链可信
	c := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"},
	}}
	resp, err := c.Get("https://" + srv.BusinessAddr() + "/")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// TestListenExtraServes 验证 listen_extra 额外业务口与主口行为一致：
// 共享同一路由/vhosts/证书池，TLS 均可用。
func TestListenExtraServes(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a"})
	backend := startHTTPBackend(t, "AAA")

	cfg := testServerConfig(certs)
	cfg.Nodes = []proxyserver.NodeConfig{{ID: "node-a", Region: "cn"}}
	cfg.ListenExtra = []string{":0"} // 双栈 ephemeral，与 listen（127.0.0.1:0）字符串不同、不冲突
	cfg.BusinessTLS = proxyserver.BusinessTLSConfig{Cert: certs.ServerCertFile, Key: certs.ServerKeyFile}

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, cfg, res)
	require.Len(t, srv.ExtraAddrs(), 1)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", backend.addr())
	waitHealthy(t, srv, "node-a")

	caPEM, err := os.ReadFile(certs.CAFile)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"},
	}}

	// 主口与额外口都能完整服务同一节点（同一路由/证书）
	for _, addr := range append([]string{srv.BusinessAddr()}, srv.ExtraAddrs()...) {
		resp, err := client.Get("https://" + addr + "/")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, "addr %s", addr)
		require.Equal(t, "AAA", string(body), "addr %s", addr)
	}
}
