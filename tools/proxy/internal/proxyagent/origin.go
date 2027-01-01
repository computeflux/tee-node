package proxyagent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/computeflux/nodeproxy/internal/pipe"
	"github.com/computeflux/nodeproxy/internal/protocol"
)

// streamListener 把一串隧道 stream（每条 = 一个客户端请求连接；TCP+yamux
// 或 QUIC 均可）适配成 http.Server 可 Serve 的 net.Listener。
// ch 只写不关（关闭用 done 信号），避免向已关闭 channel 发送导致 panic。
type streamListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
	addr streamAddr
}

// newStreamListener 构建监听器（transport 仅用于 Addr 日志标识：tcp/quic；
// ch / done 必须同时初始化，否则 Close 会 panic: close of nil channel）。
func newStreamListener(transport string) *streamListener {
	return &streamListener{
		ch:   make(chan net.Conn, 256),
		done: make(chan struct{}),
		addr: streamAddr{network: transport},
	}
}

func (l *streamListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case c := <-l.ch:
		return c, nil
	}
}

func (l *streamListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *streamListener) Addr() net.Addr { return l.addr }

type streamAddr struct{ network string }

func (a streamAddr) Network() string { return a.network }
func (a streamAddr) String() string  { return a.network + "-stream" }

// feedStream 读取元数据帧（真实客户端地址 + connID，与 server 侧审计日志
// 对账），然后把 stream 喂入 listener 交给 http.Server 服务。
// 若元数据帧带 Target（raw TCP 端口转发，如 19000），则不经 HTTP，
// 直接拨节点本机目标做双向盲管道。
// 移交后 stream 归 http.Server 所有（session 结束时随隧道一起关闭）。
func feedStream(ctx context.Context, st net.Conn, l *streamListener, cfg Config, stats *Stats, logger *slog.Logger) {
	mf, _, err := protocol.ReadMetaFrame(st)
	if err != nil {
		logger.Warn("bad meta frame", "err", err)
		st.Close()
		return
	}
	stats.ConnOpened()
	hexID := hex.EncodeToString(mf.ConnID[:])
	if mf.Target != "" {
		handleForwardStream(ctx, st, mf, hexID, cfg, stats, logger)
		return
	}
	logger.Info("conn_open",
		"conn", hexID,
		"client_ip", mf.SrcIP.String(),
		"client_port", mf.SrcPort,
	)
	select {
	case l.ch <- st:
	case <-l.done:
		st.Close()
	case <-ctx.Done():
		st.Close()
	}
}

// handleForwardStream 处理 raw TCP 端口转发流：校验目标 → 拨本机目标 →
// 双向盲管道。目标默认只允许回环，其他需在 NP_FORWARD_TARGETS 白名单中。
func handleForwardStream(ctx context.Context, st net.Conn, mf *protocol.MetaFrame, hexID string, cfg Config, stats *Stats, logger *slog.Logger) {
	defer st.Close()

	if err := validateForwardTarget(mf.Target, cfg.AllowedForwardTargets); err != nil {
		logger.Warn("forward target rejected", "conn", hexID, "target", mf.Target, "err", err)
		return
	}

	local, err := net.DialTimeout("tcp", mf.Target, 5*time.Second)
	if err != nil {
		logger.Error("forward dial failed",
			"conn", hexID, "client_ip", mf.SrcIP.String(), "target", mf.Target, "err", err)
		return
	}
	defer local.Close()
	if tcp, ok := local.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	logger.Info("conn_open",
		"conn", hexID,
		"client_ip", mf.SrcIP.String(),
		"client_port", mf.SrcPort,
		"target", mf.Target,
		"mode", "port_forward",
	)
	start := time.Now()
	stats.IncFwdActive()
	res := pipe.Bidir(ctx, local, st, cfg.IdleTimeout)
	stats.DecFwdActive()
	// 统计方向对齐日志语义：B2A = 客户端→节点（up），A2B = 节点→客户端（down）
	stats.NoteForward(res.B2A, res.A2B)
	logger.Info("conn_close",
		"conn", hexID,
		"target", mf.Target,
		"to_client_bytes", res.A2B, // 节点 → 客户端（local → stream）
		"from_client_bytes", res.B2A, // 客户端 → 节点（stream → local）
		"dur_ms", time.Since(start).Milliseconds(),
		"idle", res.Idle,
		"err", errString(res.Err),
	)
}

// validateForwardTarget 只允许回环地址或显式白名单目标（防 server 侧
// 被利用做内网 SSRF）。
func validateForwardTarget(target string, allow []string) error {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("bad target %q: %w", target, err)
	}
	if port == "" {
		return errors.New("missing port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("bad port %q", port)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	for _, a := range allow {
		if a == target {
			return nil
		}
	}
	return fmt.Errorf("target %q not allowed (loopback or NP_FORWARD_TARGETS)", target)
}

// newOriginProxy 构建回源 ReverseProxy：经连接池（keep-alive 复用回环 TCP
// 连接）把请求转发到本机 tee-node 的明文 HTTP 端口。
func newOriginProxy(cfg Config, logger *slog.Logger) *httputil.ReverseProxy {
	target := cfg.LocalTarget
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		// 关闭透明解压：SSE/流式响应不被解压缓冲，上游 Content-Encoding 原样透传。
		DisableCompression: true,
		// 不设 ResponseHeaderTimeout：LLM 首 token 可能很慢，靠客户端取消兜底。
	}
	return &httputil.ReverseProxy{
		Director: func(outreq *http.Request) {
			outreq.URL.Scheme = "http"
			outreq.URL.Host = target
			outreq.Host = "" // Host 头改用 URL.Host（本机目标）
			// Connection / hop-by-hop 头无需手动处理：ReverseProxy 会在
			// Director 之后统一 removeHopByHopHeaders 并重置 outreq.Close=false，
			// 回环连接池可正常复用（server 侧每请求带 Connection: close 也不例外）。
		},
		Transport: transport,
		// 每写必 flush：SSE / 流式响应即时透传。
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Error("origin proxy error", "err", err.Error(),
				"target", target, "method", r.Method, "path", r.URL.Path)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

// logRequests 每请求日志 + 流量统计：req_id（与 server 侧对账）/ 真实客户端
// （X-Forwarded-For，mTLS 隧道内可信）/ 状态 / 耗时；并计数请求体/响应体字节。
// SSE 等长连接在 ServeHTTP 返回时才记账（active 计数实时、字节数滞后到连接结束）。
func logRequests(stats *Stats, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		stats.IncHTTPActive()
		defer stats.DecHTTPActive()
		var reqBody *countingBody
		if r.Body != nil {
			reqBody = &countingBody{ReadCloser: r.Body}
			r.Body = reqBody
		}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		var reqN uint64
		if reqBody != nil {
			reqN = reqBody.n.Load()
		}
		respN := sw.bytes.Load()
		stats.NoteRequest(reqN, respN)
		logger.Info("http",
			"req_id", r.Header.Get("X-Request-Id"),
			"client_ip", r.Header.Get("X-Forwarded-For"),
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"req_bytes", reqN,
			"resp_bytes", respN,
			"dur_ms", time.Since(start).Milliseconds(),
		)
	})
}

// countingBody 包装请求体计数（Read 可能发生在 ReverseProxy 内部，用原子计数）。
type countingBody struct {
	io.ReadCloser
	n atomic.Uint64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.n.Add(uint64(n))
	}
	return n, err
}

// statusWriter 捕获响应状态码与字节数供日志/统计使用。透传 Flush/Unwrap，
// 否则 ReverseProxy 对 SSE 的流式 flush 失效。
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  atomic.Uint64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.bytes.Add(uint64(n))
	}
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能穿透本包装找到 Flusher 等。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
