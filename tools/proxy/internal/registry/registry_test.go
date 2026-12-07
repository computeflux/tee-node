package registry

import (
	"net"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"
	"github.com/stretchr/testify/require"
)

// testSession 建一对真实 TCP 上的 yamux session（server 端），
// 客户端连接保持打开以维持 session 存活。
func testSession(t *testing.T) *yamux.Session {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	clientConn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	srvConn := <-accepted
	ln.Close()

	sess, err := yamux.Server(srvConn, yamux.DefaultConfig(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		sess.Close()
		clientConn.Close()
	})
	return sess
}

func newTestRegistry(t *testing.T, maxHBAge time.Duration) *Registry {
	t.Helper()
	return New(map[string]string{
		"node-a": "cn",
		"node-b": "other",
	}, maxHBAge)
}

func TestRegisterUnknownNode(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	require.ErrorIs(t, r.Register("node-z", testSession(t)), ErrUnknownNode)
}

func TestPickRequiresHealthy(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	sess := testSession(t)
	require.NoError(t, r.Register("node-a", sess))

	// 未心跳 → 不健康 → 选不中
	require.Nil(t, r.Pick("cn", false, nil))

	// 心跳且探测通过 → 可选
	r.Heartbeat("node-a", true)
	n := r.Pick("cn", false, nil)
	require.NotNil(t, n)
	require.Equal(t, "node-a", n.ID)

	// 探测失败 → 不可选
	r.Heartbeat("node-a", false)
	require.Nil(t, r.Pick("cn", false, nil))
}

func TestPickStaleHeartbeat(t *testing.T) {
	r := newTestRegistry(t, 50*time.Millisecond)
	sess := testSession(t)
	require.NoError(t, r.Register("node-a", sess))
	r.Heartbeat("node-a", true)

	time.Sleep(120 * time.Millisecond)
	require.Nil(t, r.Pick("cn", false, nil)) // 心跳过期
}

func TestPickLeastConnectionsAndRegionIsolation(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	sessA, sessB := testSession(t), testSession(t)
	require.NoError(t, r.Register("node-a", sessA))
	require.NoError(t, r.Register("node-b", sessB))
	r.Heartbeat("node-a", true)
	r.Heartbeat("node-b", true)

	// 地域隔离：cn 只能选到 node-a
	require.Equal(t, "node-a", r.Pick("cn", false, nil).ID)
	require.Equal(t, "node-b", r.Pick("other", false, nil).ID)

	// 最少连接：同地域两节点，在途连接少的优先
	r2 := New(map[string]string{"node-a": "cn", "node-a2": "cn"}, time.Minute)
	require.NoError(t, r2.Register("node-a", sessA))
	require.NoError(t, r2.Register("node-a2", sessB))
	r2.Heartbeat("node-a", true)
	r2.Heartbeat("node-a2", true)
	require.Equal(t, "node-a", r2.Pick("cn", false, nil).ID) // 平手按 ID
	na, ok := findNode(r2, "node-a")
	require.True(t, ok)
	na.IncrConns()
	require.Equal(t, "node-a2", r2.Pick("cn", false, nil).ID)
}

func TestPickFallbackCross(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	sessB := testSession(t)
	require.NoError(t, r.Register("node-b", sessB))
	r.Heartbeat("node-b", true)
	// node-a（cn）未注册

	require.Nil(t, r.Pick("cn", false, nil))
	n := r.Pick("cn", true, nil)
	require.NotNil(t, n)
	require.Equal(t, "node-b", n.ID)
}

func TestPickExclude(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	sessA, sessB := testSession(t), testSession(t)
	require.NoError(t, r.Register("node-a", sessA))
	require.NoError(t, r.Register("node-b", sessB))
	r.Heartbeat("node-a", true)
	r.Heartbeat("node-b", true)

	require.Equal(t, "node-b", r.Pick("cn", true, map[string]bool{"node-a": true}).ID)
	// 全部排除 → nil
	require.Nil(t, r.Pick("cn", true, map[string]bool{"node-a": true, "node-b": true}))
}

func TestUnregisterIfSessionIdentity(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	sess1 := testSession(t)
	sess2 := testSession(t)
	require.NoError(t, r.Register("node-a", sess1))

	// 重连后替换 session
	require.NoError(t, r.Register("node-a", sess2))
	// 旧 session 的清理协程不能误删新 session
	r.UnregisterIf("node-a", sess1)
	require.Len(t, r.Nodes(), 1)

	r.UnregisterIf("node-a", sess2)
	require.Len(t, r.Nodes(), 0)
}

func TestHealthyIDs(t *testing.T) {
	r := newTestRegistry(t, time.Minute)
	sessA, sessB := testSession(t), testSession(t)
	require.NoError(t, r.Register("node-a", sessA))
	require.NoError(t, r.Register("node-b", sessB))
	r.Heartbeat("node-a", true) // node-b 未心跳

	require.Equal(t, []string{"node-a"}, r.HealthyIDs())
}

func findNode(r *Registry, id string) (*NodeState, bool) {
	for _, n := range r.Nodes() {
		if n.ID == id {
			return n, true
		}
	}
	return nil, false
}
