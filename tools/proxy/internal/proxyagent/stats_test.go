package proxyagent

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStatsCounters(t *testing.T) {
	s := newStats()

	s.SessionUp("quic://1.2.3.4:7000", "quic")
	require.Equal(t, int64(1), s.Snapshot().Tunnel.Sessions)
	require.True(t, s.Snapshot().Tunnel.Connected)

	s.ConnOpened() // L7 流
	s.IncHTTPActive()
	s.NoteRequest(100, 4096)
	s.DecHTTPActive()

	s.ConnOpened() // 端口转发流
	s.IncFwdActive()
	s.NoteForward(2048, 8192) // up=客户端→节点, down=节点→客户端
	s.DecFwdActive()

	snap := s.Snapshot()
	require.Equal(t, int64(2), snap.Conns.Total)
	require.Equal(t, uint64(1), snap.Conns.Requests)
	require.Zero(t, snap.Conns.Active)
	// toNode = http 请求体 100 + 转发 up 2048；toClient = http 响应 4096 + 转发 down 8192
	require.Equal(t, uint64(2148), snap.Traffic.ToNodeBytes)
	require.Equal(t, uint64(12288), snap.Traffic.ToClientBytes)
	require.Equal(t, uint64(2048), snap.Traffic.FwdUpBytes)
	require.Equal(t, uint64(8192), snap.Traffic.FwdDownBytes)

	s.SessionEnded("dial fail")
	snap = s.Snapshot()
	require.False(t, snap.Tunnel.Connected)
	require.Empty(t, snap.Tunnel.Server) // 断开后不带当前会话信息
	require.Equal(t, "dial fail", snap.Tunnel.LastError)
	require.Equal(t, int64(1), snap.Tunnel.Sessions) // 累计注册数保留
}

func TestStatsSnapshotJSON(t *testing.T) {
	s := newStats()
	s.SessionUp("tcp://h:7000", "tcp")
	s.NoteRequest(1, 2)
	raw, err := json.Marshal(s.Snapshot())
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Contains(t, m, "started_at")
	require.Contains(t, m, "uptime_s")
	tun := m["tunnel"].(map[string]any)
	require.Equal(t, true, tun["connected"])
	require.Equal(t, "quic", func() string {
		s.SessionUp("quic://x:1", "quic")
		return s.Snapshot().Tunnel.Transport
	}())
	traf := m["traffic"].(map[string]any)
	require.InDelta(t, 1.0, traf["to_node_bytes"], 0.01)
	require.InDelta(t, 2.0, traf["to_client_bytes"], 0.01)
}

// serveStats 端点：/stats 返回 JSON、/healthz 返回 ok；ctx 取消后优雅退出。
func TestServeStatsRealPort(t *testing.T) {
	s := newStats()
	s.NoteRequest(7, 9)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addr := "127.0.0.1:39601"
	errCh := make(chan error, 1)
	go func() { errCh <- serveStats(ctx, addr, s) }()

	var resp *http.Response
	var err error
	for i := 0; i < 50; i++ {
		resp, err = http.Get("http://" + addr + "/stats")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var snap AgentSnapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&snap))
	require.Equal(t, uint64(7), snap.Traffic.ToNodeBytes)
	require.Equal(t, uint64(9), snap.Traffic.ToClientBytes)

	hz, err := http.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	defer hz.Body.Close()
	require.Equal(t, http.StatusOK, hz.StatusCode)

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("serveStats did not return after ctx cancel")
	}
}
