// stats.go — agent 运行统计：隧道状态 + 连接数 + 流量字节数（线程安全）。
//
// 数据来源：runSession（注册成功/会话中断）、feedStream/handleForwardStream
// （端口转发流）、logRequests（L7 请求体/响应体计数）。字节数为应用层载荷
// （HTTP body + 盲管道字节），不含隧道帧/加密开销。
//
// 暴露方式：NP_STATS_ADDR 非空时 Run 内起 HTTP 端点（GET /stats JSON、
// GET /healthz），供 tee-node-loader 面板 Agent 页轮询；默认关闭（零暴露）。
package proxyagent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Stats agent 运行统计计数器。
type Stats struct {
	mu        sync.Mutex
	startedAt time.Time

	// 隧道状态（当前会话）
	connected    bool
	server       string
	transport    string // tcp / quic
	sessionSince time.Time
	sessions     int64 // 累计注册成功次数
	lastError    string

	// 连接数
	httpActive int64 // L7 在途请求（含 SSE 长连接）
	fwdActive  int64 // 端口转发盲管道在途
	totalConns int64 // 累计接入流数（L7 + 端口转发）
	requests   uint64

	// 流量（toNode = 客户端→节点；toClient = 节点→客户端）
	toNodeBytes   uint64
	toClientBytes uint64
	httpReqBytes  uint64
	httpRespBytes uint64
	fwdUpBytes    uint64 // 端口转发 客户端→节点（toNodeBytes 子集）
	fwdDownBytes  uint64 // 端口转发 节点→客户端（toClientBytes 子集）
}

func newStats() *Stats { return &Stats{startedAt: time.Now()} }

// SessionUp 标记隧道注册成功（runSession 收到 ACK ok 后调用）。
func (s *Stats) SessionUp(server, transport string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected = true
	s.server = server
	s.transport = transport
	s.sessionSince = time.Now()
	s.sessions++
}

// SessionEnded 标记会话结束/中断（connected 置 false；err 非空记入 lastError）。
func (s *Stats) SessionEnded(err string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected = false
	if err != "" {
		s.lastError = err
	}
}

// ConnOpened 记录一条接入流（L7 stream 或端口转发 stream，元数据帧读取成功后）。
func (s *Stats) ConnOpened() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.totalConns++
}

// IncHTTPActive / DecHTTPActive：L7 在途请求计数（logRequests 进出各一次）。
func (s *Stats) IncHTTPActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpActive++
}

func (s *Stats) DecHTTPActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpActive > 0 {
		s.httpActive--
	}
}

// NoteRequest 记录一条完成的 L7 请求（reqBytes=请求体，respBytes=响应体）。
func (s *Stats) NoteRequest(reqBytes, respBytes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	s.httpReqBytes += reqBytes
	s.httpRespBytes += respBytes
	s.toNodeBytes += reqBytes
	s.toClientBytes += respBytes
}

// IncFwdActive / DecFwdActive：端口转发盲管道在途计数。
func (s *Stats) IncFwdActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fwdActive++
}

func (s *Stats) DecFwdActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fwdActive > 0 {
		s.fwdActive--
	}
}

// NoteForward 记录一条结束的端口转发流（up=客户端→节点，down=节点→客户端）。
// pipe.Bidir 的计数为 int64，负值（异常）忽略。
func (s *Stats) NoteForward(up, down int64) {
	if up < 0 {
		up = 0
	}
	if down < 0 {
		down = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fwdUpBytes += uint64(up)
	s.fwdDownBytes += uint64(down)
	s.toNodeBytes += uint64(up)
	s.toClientBytes += uint64(down)
}

// ---- 快照（/stats JSON）----

type TunnelSnapshot struct {
	Connected    bool   `json:"connected"`
	Server       string `json:"server,omitempty"`
	Transport    string `json:"transport,omitempty"` // tcp / quic
	SessionSince string `json:"session_since,omitempty"`
	Sessions     int64  `json:"sessions"`
	LastError    string `json:"last_error,omitempty"`
}

type ConnsSnapshot struct {
	Active        int64  `json:"active"` // http_active + forward_active
	HTTPActive    int64  `json:"http_active"`
	ForwardActive int64  `json:"forward_active"`
	Total         int64  `json:"total"`
	Requests      uint64 `json:"requests"`
}

type TrafficSnapshot struct {
	ToNodeBytes   uint64 `json:"to_node_bytes"`   // 客户端 → 节点（HTTP 请求体 + 端口转发上行）
	ToClientBytes uint64 `json:"to_client_bytes"` // 节点 → 客户端（HTTP 响应体 + 端口转发下行）
	HTTPReqBytes  uint64 `json:"http_req_bytes"`
	HTTPRespBytes uint64 `json:"http_resp_bytes"`
	FwdUpBytes    uint64 `json:"fwd_up_bytes"`
	FwdDownBytes  uint64 `json:"fwd_down_bytes"`
}

type AgentSnapshot struct {
	StartedAt string          `json:"started_at"`
	UptimeS   int64           `json:"uptime_s"`
	Tunnel    TunnelSnapshot  `json:"tunnel"`
	Conns     ConnsSnapshot   `json:"connections"`
	Traffic   TrafficSnapshot `json:"traffic"`
}

// Snapshot 生成一致性快照（加锁读取全部计数）。
func (s *Stats) Snapshot() AgentSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := AgentSnapshot{
		StartedAt: s.startedAt.UTC().Format(time.RFC3339),
		UptimeS:   int64(time.Since(s.startedAt).Seconds()),
		Conns: ConnsSnapshot{
			Active:        s.httpActive + s.fwdActive,
			HTTPActive:    s.httpActive,
			ForwardActive: s.fwdActive,
			Total:         s.totalConns,
			Requests:      s.requests,
		},
		Traffic: TrafficSnapshot{
			ToNodeBytes:   s.toNodeBytes,
			ToClientBytes: s.toClientBytes,
			HTTPReqBytes:  s.httpReqBytes,
			HTTPRespBytes: s.httpRespBytes,
			FwdUpBytes:    s.fwdUpBytes,
			FwdDownBytes:  s.fwdDownBytes,
		},
	}
	if s.connected {
		snap.Tunnel = TunnelSnapshot{
			Connected:    true,
			Server:       s.server,
			Transport:    s.transport,
			SessionSince: s.sessionSince.UTC().Format(time.RFC3339),
			Sessions:     s.sessions,
			LastError:    s.lastError,
		}
	} else {
		snap.Tunnel = TunnelSnapshot{Sessions: s.sessions, LastError: s.lastError}
	}
	return snap
}

// serveStats 起统计 HTTP 端点，阻塞直到 ctx 取消（优雅关闭）。
func serveStats(ctx context.Context, addr string, s *Stats) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.Snapshot())
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return srv.Shutdown(shCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
