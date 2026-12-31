package proxyserver

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/computeflux/nodeproxy/internal/testutil"
	"github.com/stretchr/testify/require"
)

// stubResolverForTest 固定返回 cn 地域（内部测试用）。
type stubResolverForTest struct{}

func (stubResolverForTest) RegionFor(ip net.IP) string { return "cn" }
func (stubResolverForTest) Close() error               { return nil }
func (stubResolverForTest) String() string             { return "stub" }

// fakeSession 模拟隧道会话：OpenStream 永远失败（复开流超时场景），记录 Close。
type fakeSession struct {
	mu      sync.Mutex
	closed  bool
	closeCh chan struct{}
	once    sync.Once
}

func newFakeSession() *fakeSession {
	return &fakeSession{closeCh: make(chan struct{})}
}

func (f *fakeSession) OpenStream(ctx context.Context) (net.Conn, error) {
	return nil, errors.New("simulated open-stream failure")
}
func (f *fakeSession) AcceptStream() (net.Conn, error) {
	<-f.closeCh
	return nil, errors.New("session closed")
}
func (f *fakeSession) IsClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}
func (f *fakeSession) Close() error {
	f.once.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		close(f.closeCh)
	})
	return nil
}
func (f *fakeSession) Closed() <-chan struct{} { return f.closeCh }
func (f *fakeSession) Transport() string       { return "fake" }

// TestRecycleAfterConsecutiveOpenFails 验证自愈回收：连续开流失败达阈值
// （recycleAfterOpenFails）→ session 被关闭（agent 随之自动重连、额度清零）；
// 中间的成功会清零计数。对应 2026-12-31 QUIC 流额度耗尽事故的兜底机制。
func TestRecycleAfterConsecutiveOpenFails(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	cfg := Config{
		Listen:       "127.0.0.1:0",
		TunnelListen: "127.0.0.1:0",
		PublicAddr:   "127.0.0.1:8443",
		Policy:       PolicyConfig{Fallback: "cross"},
		Nodes:        []NodeConfig{{ID: "node-a", Region: "cn"}},
		TLS: TLSConfig{
			CA:   certs.CAFile,
			Cert: certs.ServerCertFile,
			Key:  certs.ServerKeyFile,
		},
	}
	srv, err := New(cfg, stubResolverForTest{}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		srv.ln.Close()
		srv.tunLn.Close()
	})

	// ① 第 1 次失败：不回收；第 2 次连续失败：回收 session
	f1 := newFakeSession()
	require.NoError(t, srv.reg.Register("node-a", f1))
	srv.noteOpenStreamResult("node-a", errors.New("context deadline exceeded"))
	require.False(t, f1.IsClosed(), "first failure must not recycle")
	srv.noteOpenStreamResult("node-a", errors.New("context deadline exceeded"))
	require.Eventually(t, f1.IsClosed, 2*time.Second, 20*time.Millisecond,
		"consecutive failures reaching threshold must recycle the session")

	// ② 成功清零计数：fail → success → fail 不触发回收
	f2 := newFakeSession()
	require.NoError(t, srv.reg.Register("node-a", f2)) // 替换旧会话
	require.Eventually(t, f1.IsClosed, time.Second, 20*time.Millisecond)
	srv.noteOpenStreamResult("node-a", errors.New("deadline"))
	srv.noteOpenStreamResult("node-a", nil)
	srv.noteOpenStreamResult("node-a", errors.New("deadline"))
	time.Sleep(100 * time.Millisecond)
	require.False(t, f2.IsClosed(), "success must reset the failure counter")

	// ③ 再来一次失败（计数到阈值）→ 回收
	srv.noteOpenStreamResult("node-a", errors.New("deadline"))
	require.Eventually(t, f2.IsClosed, 2*time.Second, 20*time.Millisecond)
}
