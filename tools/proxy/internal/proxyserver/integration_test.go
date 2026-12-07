package proxyserver_test

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/computeflux/nodeproxy/internal/proxyagent"
	"github.com/computeflux/nodeproxy/internal/proxyserver"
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

// startBackend 假 tee-node：连上即写一行 name，随后逐行回显。
func startBackend(t *testing.T, name string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				fmt.Fprintf(c, "%s\n", name)
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					fmt.Fprintf(c, "%s\n", sc.Bytes())
				}
			}(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// roundTrip 经公网入口打一次完整请求：读问候行 + 发 "ping" 读回显。
func roundTrip(t *testing.T, addr string) (greeting, echo string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(8*time.Second)))
	br := bufio.NewReader(c)

	line, err := br.ReadString('\n')
	require.NoError(t, err)
	greeting = strings.TrimSpace(line)

	_, err = c.Write([]byte("ping\n"))
	require.NoError(t, err)
	line, err = br.ReadString('\n')
	require.NoError(t, err)
	echo = strings.TrimSpace(line)
	return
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
		case <-time.After(5 * time.Second):
			t.Log("server shutdown timeout")
		}
	})
	return srv
}

func startAgent(t *testing.T, ctx context.Context, srv *proxyserver.Server, certs *testutil.CertFiles, nodeID, target string) {
	t.Helper()
	cfg := proxyagent.Config{
		ServerURLs:        []string{srv.TunnelAddr()},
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

// TestEndToEndGeoRouting 验证：CN→node-a、外国→node-b、跨地域兜底、
// 全灭拒绝、per-IP 限连。
func TestEndToEndGeoRouting(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a", "node-b"})

	backendA := startBackend(t, "AAA")
	backendB := startBackend(t, "BBB")

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, testServerConfig(certs), res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	startAgent(t, agentCtx, srv, certs, "node-a", backendA)
	startAgent(t, agentCtx, srv, certs, "node-b", backendB)
	t.Cleanup(agentCancel)

	waitHealthy(t, srv, "node-a", "node-b")

	// ① 中国 IP → node-a
	res.set("cn")
	greeting, echo := roundTrip(t, srv.BusinessAddr())
	require.Equal(t, "AAA", greeting)
	require.Equal(t, "ping", echo)

	// ② 外国 IP → node-b
	res.set("other")
	greeting, echo = roundTrip(t, srv.BusinessAddr())
	require.Equal(t, "BBB", greeting)
	require.Equal(t, "ping", echo)

	// ③ 跨地域兜底由 TestCrossRegionFallback 单独验证

	// ④ 全部 agent 下线 → 无健康节点 → 拒绝（TCP 可连但立即被关闭，读不到问候行）
	agentCancel()
	deadline := time.Now().Add(10 * time.Second)
	for len(srv.HealthyNodeIDs()) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	require.Empty(t, srv.HealthyNodeIDs())

	c, err := net.DialTimeout("tcp", srv.BusinessAddr(), 2*time.Second)
	require.NoError(t, err) // listener 仍在，accept 成功后服务端立即关闭
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = bufio.NewReader(c).ReadString('\n')
	require.Error(t, err) // EOF / connection reset
}

// TestCrossRegionFallback 验证地域内无健康节点时 fallback=cross 落到其他地域节点。
func TestCrossRegionFallback(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a", "node-b"})

	backendA := startBackend(t, "AAA")
	backendB := startBackend(t, "BBB")

	res := &stubResolver{}
	res.set("other")
	srv := startServer(t, testServerConfig(certs), res)

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelA()
	defer cancelB()
	startAgent(t, ctxA, srv, certs, "node-a", backendA)
	startAgent(t, ctxB, srv, certs, "node-b", backendB)

	waitHealthy(t, srv, "node-a", "node-b")

	// other 地域 → node-b
	greeting, _ := roundTrip(t, srv.BusinessAddr())
	require.Equal(t, "BBB", greeting)

	// node-b 下线 → other 请求兜底到 node-a（cn）
	cancelB()
	deadline := time.Now().Add(10 * time.Second)
	for len(srv.HealthyNodeIDs()) > 1 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	require.Equal(t, []string{"node-a"}, srv.HealthyNodeIDs())

	greeting, echo := roundTrip(t, srv.BusinessAddr())
	require.Equal(t, "AAA", greeting) // 跨地域兜底
	require.Equal(t, "ping", echo)
}

// TestPerIPConnLimit 验证 per-IP 并发连接限制。
func TestPerIPConnLimit(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	backend := startBackend(t, "AAA")

	cfg := testServerConfig(certs)
	cfg.Nodes = []proxyserver.NodeConfig{{ID: "node-a", Region: "cn"}}
	cfg.Limits.MaxConnsPerIP = 1

	res := &stubResolver{}
	res.set("cn")
	srv := startServer(t, cfg, res)

	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	startAgent(t, agentCtx, srv, certs, "node-a", backend)
	waitHealthy(t, srv, "node-a")

	// 第一条连接占住配额（backend 保持连接存活）
	c1, err := net.DialTimeout("tcp", srv.BusinessAddr(), 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, c1.SetDeadline(time.Now().Add(5*time.Second)))
	line, err := bufio.NewReader(c1).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "AAA\n", line)

	// 第二条：TCP 可连但被立即关闭（读不到问候行）
	c2, err := net.DialTimeout("tcp", srv.BusinessAddr(), 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, c2.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = bufio.NewReader(c2).ReadString('\n')
	require.Error(t, err)
	c2.Close()

	// 释放 c1 后新连接可进
	c1.Close()
	time.Sleep(500 * time.Millisecond)
	greeting, echo := roundTrip(t, srv.BusinessAddr())
	require.Equal(t, "AAA", greeting)
	require.Equal(t, "ping", echo)
}
