package proxyserver

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/computeflux/nodeproxy/internal/protocol"
	"github.com/computeflux/nodeproxy/internal/registry"
)

// ErrNoHealthyNode 目标地域无健康节点（fallback 关闭或全部被排除）。
var ErrNoHealthyNode = errors.New("no healthy node")

// tunnelHost ReverseProxy 出站请求 URL 的占位地址。实际节点由 dialTunnel
// 按请求地域选择（DisableKeepAlives 无连接池，该值不参与路由）。
const tunnelHost = "nodeproxy.tunnel"

// -------------------------------------------------
// 请求级元数据（handleHTTP → director → dialTunnel 传递）
// -------------------------------------------------

type metaCtxKey struct{}

// reqMeta 请求级元数据：真实客户端地址 / 地域 / 请求 ID 等。
// nodeID 由 dialTunnel 选节点后回填（同一 goroutine 链，仅供日志读取）。
type reqMeta struct {
	clientIP   string
	srcIP      net.IP
	srcPort    uint16
	region     string
	scheme     string          // http / https（X-Forwarded-Proto）
	domain     string          // 请求 Host（小写、去端口）：vhost 匹配键 + 日志标识
	vhostNodes map[string]bool // vhost 命中 → 可选节点白名单（nil = 全局 GeoIP 路由）
	requestID  [16]byte
	nodeID     string
}

func withMeta(ctx context.Context, m *reqMeta) context.Context {
	return context.WithValue(ctx, metaCtxKey{}, m)
}

func metaFrom(ctx context.Context) *reqMeta {
	m, _ := ctx.Value(metaCtxKey{}).(*reqMeta)
	return m
}

// -------------------------------------------------
// L7 入口
// -------------------------------------------------

// handleHTTP 业务口 L7 入口：限流 → GeoIP 地域 → ReverseProxy（经 yamux
// 隧道到节点 agent）。TLS 终结由 http.Server 完成（配置 business_tls 时
// 走 ServeTLS），本函数只处理明文 HTTP 语义。
func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	host, portStr, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	port, _ := strconv.Atoi(portStr)

	// L7 限流按「在途请求」计：keep-alive 下一条 TCP 连接可承载多个请求，
	// 旧 L4 按连接计会低估。
	if err := s.lim.tryAccept(host); err != nil {
		s.log.Warn("reject", "client_ip", host, "reason", err.Error(),
			"method", r.Method, "path", r.URL.Path)
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	defer s.lim.release(host)

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}

	// 按域名拆分：Host 精确匹配（归一化小写、去端口）→ 限定本请求可选节点集；
	// 未命中任何 vhost → 走原有全局 GeoIP 路由（vhostNodes 保持 nil）。
	domain := strings.ToLower(strings.TrimSpace(r.Host))
	if h, _, err := net.SplitHostPort(domain); err == nil {
		domain = strings.ToLower(h)
	}
	meta := &reqMeta{
		clientIP:  host,
		srcIP:     ip,
		srcPort:   uint16(port),
		region:    s.resolver.RegionFor(ip),
		scheme:    scheme,
		domain:    domain,
		requestID: protocol.NewConnID(),
	}
	if nodes, ok := s.vhosts[domain]; ok {
		meta.vhostNodes = nodes
	}

	sw := &statusWriter{ResponseWriter: w}
	s.proxy.ServeHTTP(sw, r.WithContext(withMeta(r.Context(), meta)))

	s.log.Info("http",
		"conn", hex.EncodeToString(meta.requestID[:]),
		"client_ip", host,
		"domain", meta.domain,
		"method", r.Method,
		"path", r.URL.Path,
		"status", sw.status,
		"resp_bytes", sw.bytes,
		"dur_ms", time.Since(start).Milliseconds(),
		"node", meta.nodeID,
	)
}

// buildProxy 构建业务口 ReverseProxy（New 时调用一次）。
func (s *Server) buildProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Director:  s.director,
		Transport: s.tunnelTransport(),
		// 每写必 flush：SSE / 流式响应即时透传，不等缓冲攒满。
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			region := ""
			domain := ""
			if m := metaFrom(r.Context()); m != nil {
				region = m.region
				domain = m.domain
			}
			if errors.Is(err, ErrNoHealthyNode) {
				s.log.Warn("no healthy node", "region", region, "domain", domain,
					"method", r.Method, "path", r.URL.Path)
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
			s.log.Error("proxy error", "err", err.Error(), "region", region, "domain", domain,
				"method", r.Method, "path", r.URL.Path)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

// tunnelTransport 隧道侧 Transport：DialContext 把每个请求映射为一条
// yamux stream（见 dialTunnel）。
func (s *Server) tunnelTransport() *http.Transport {
	return &http.Transport{
		DialContext: s.dialTunnel,
		// 每请求一条 yamux stream：地域路由 / 跨节点重试的正确性优先于
		// stream 复用——所有 stream 仍复用同一条 mTLS 长连接
		// （= TCP 多路复用），开 stream 无需额外 RTT。
		DisableKeepAlives: true,
		// 关闭透明解压：否则 SSE/流式响应会被解压整体缓冲，
		// 且改变上游 Content-Encoding 语义。
		DisableCompression: true,
	}
}

// director 改写 ReverseProxy 出站请求：URL 指向隧道占位地址（dialTunnel
// 实际选节点），覆写 X-Forwarded-* / X-Request-Id（本层是边缘，不信任
// 客户端自带值）。
//
// X-Forwarded-For 不在这里 Set：Go 1.22+ 的 ReverseProxy 在 Director 模式
// 下会自动把入站客户端 IP 追加到 XFF（prior + clientIP）；这里先 Del 掉
// 客户端伪造值，自动追加后即为干净的「真实客户端 IP」。
func (s *Server) director(outreq *http.Request) {
	meta := metaFrom(outreq.Context())
	if meta == nil {
		return
	}
	outreq.URL.Scheme = "http"
	outreq.URL.Host = tunnelHost
	outreq.Header.Del("Forwarded")
	outreq.Header.Del("X-Forwarded-For")
	outreq.Header.Set("X-Request-Id", hex.EncodeToString(meta.requestID[:]))
	outreq.Header.Set("X-Forwarded-Proto", meta.scheme)
	outreq.Header.Set("X-Forwarded-Host", outreq.Host)
	outreq.Host = "" // 上游 Host 头改用 URL.Host（agent 侧会重置为本地目标）
}

// dialTunnel Transport 的 DialContext：按请求地域选健康节点并开隧道
// stream（失败排除该节点重试，最多 3 次，与旧 L4 dialNode 同语义）。
// 成功后先写元数据帧（真实客户端地址 + connID，供 agent 侧审计日志对账），
// 再把 stream 作为 net.Conn 交给 Transport 跑 HTTP/1.1。节点信道（TCP+yamux
// 或 QUIC）对调用方透明：registry 存的是 tunnelx.Session。
//
// 注意：Transport 拨号用的 ctx「保留请求 values 但脱离其取消信号」
// （net/http getConn 的 WithoutCancel 语义），故此处能读到请求元数据，
// 但客户端中途取消不会中断拨号；OpenStream 以 stream_dial_timeout 兜底。
func (s *Server) dialTunnel(ctx context.Context, network, addr string) (net.Conn, error) {
	meta := metaFrom(ctx)
	if meta == nil {
		return nil, errors.New("dialTunnel: request meta missing")
	}
	hexID := hex.EncodeToString(meta.requestID[:])

	exclude := make(map[string]bool)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		node := s.reg.PickIn(meta.vhostNodes, meta.region, s.fallbackCross, exclude)
		if node == nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("%w (region=%s domain=%s)", ErrNoHealthyNode, meta.region, meta.domain)
		}

		dctx, cancel := context.WithTimeout(ctx, s.streamDialTimeout)
		stream, err := node.Session.OpenStream(dctx)
		cancel()
		if err != nil {
			s.noteOpenStreamResult(node.ID, err) // 连续失败达阈值 → 自愈回收 session
			s.log.Warn("open stream failed", "conn", hexID,
				"node", node.ID, "attempt", attempt, "err", err)
			exclude[node.ID] = true
			lastErr = fmt.Errorf("open stream to %s: %w", node.ID, err)
			continue
		}
		s.noteOpenStreamResult(node.ID, nil)

		mf := protocol.MetaFrame{
			ConnID:    meta.requestID,
			Timestamp: time.Now(),
			SrcIP:     meta.srcIP,
			SrcPort:   meta.srcPort,
			DstIP:     s.publicIP,
			DstPort:   uint16(s.publicPort),
		}
		if err := protocol.WriteMetaFrame(stream, mf); err != nil {
			s.log.Error("write meta frame", "conn", hexID, "node", node.ID, "err", err)
			stream.Close()
			return nil, fmt.Errorf("write meta frame: %w", err)
		}

		meta.nodeID = node.ID
		node.IncrConns()
		return &nodeConn{Conn: stream, node: node}, nil
	}
	return nil, lastErr
}

// nodeConn 包装隧道 stream：Transport 用完 Close 时同步递减节点
// 在途连接数（Pick 的最少连接负载均衡依赖它）。
type nodeConn struct {
	net.Conn
	node *registry.NodeState
	once sync.Once
}

func (c *nodeConn) Close() error {
	c.once.Do(func() { c.node.DecrConns() })
	return c.Conn.Close()
}

// statusWriter 捕获响应状态码与字节数，供请求日志使用。
// 必须透传 Flush/Unwrap，否则 ReverseProxy 对 SSE 的流式 flush 失效。
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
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
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能穿透本包装找到 Flusher/Hijack 等。
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
