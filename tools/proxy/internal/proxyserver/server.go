// Package proxyserver 实现公网转发层：L7 HTTP 反代 + GeoIP 地域分流 +
// agent 隧道（mTLS；TCP+yamux 或 QUIC/UDP，见 internal/tunnelx）终结。
// 设计文档见 ../../design.md。
package proxyserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/computeflux/nodeproxy/internal/geo"
	"github.com/computeflux/nodeproxy/internal/registry"
	"github.com/computeflux/nodeproxy/internal/tunnelx"
	"github.com/quic-go/quic-go"
)

// Server 公网转发层实例。
type Server struct {
	cfg      Config
	ln       net.Listener
	extraLn  []net.Listener // listen_extra 额外业务口（与 ln 共享同一 httpSrv/路由/证书池）
	tunLn    net.Listener
	quicLn   *quic.Listener // QUIC(UDP) 隧道监听（nil = 未配置 tunnel_udp_listen）
	forwards []*forwardRuntime
	reg      *registry.Registry
	resolver geo.Resolver
	lim      *limiter
	tlsConf  *tls.Config
	log      *slog.Logger

	// 业务口 L7：http.Server + ReverseProxy（经 yamux 隧道回源）。
	httpSrv    *http.Server
	proxy      *httputil.ReverseProxy
	bizTLSConf *tls.Config                // 业务口 TLS 终结（nil = 明文 HTTP；多证书池按 SNI 自动选择）
	vhosts     map[string]map[string]bool // 域名 → 可选节点 ID 集合（空表 = 不按域名拆分，全走 GeoIP）

	publicIP   net.IP
	publicPort int

	registerTimeout   time.Duration
	heartbeatTimeout  time.Duration
	streamDialTimeout time.Duration
	watchdogInterval  time.Duration
	idleTimeout       time.Duration
	fallbackCross     bool

	// openFails 每节点连续开流失败计数；达阈值触发 session 自愈回收（见 noteOpenStreamResult）。
	openFails   map[string]int
	openFailsMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New 构建并立即绑定监听端口（fail-fast，测试可随即取实际地址）。
// resolver 由调用方构建注入（cmd 侧按 cfg.GeoIP 构建，测试可注入 stub）。
func New(cfg Config, resolver geo.Resolver, logger *slog.Logger) (*Server, error) {
	if err := cfg.Resolve(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}

	registerTimeout, err := parseDur(cfg.Timeouts.RegisterTimeout, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("register_timeout: %w", err)
	}
	heartbeatTimeout, err := parseDur(cfg.Timeouts.HeartbeatTimeout, 45*time.Second)
	if err != nil {
		return nil, fmt.Errorf("heartbeat_timeout: %w", err)
	}
	streamDialTimeout, err := parseDur(cfg.Timeouts.StreamDialTimeout, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("stream_dial_timeout: %w", err)
	}
	watchdogInterval, err := parseDur(cfg.Timeouts.WatchdogInterval, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("watchdog_interval: %w", err)
	}
	idleTimeout, err := parseDur(cfg.Limits.IdleTimeout, 10*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("limits.idle_timeout: %w", err)
	}

	// public_addr → 元数据帧 dst（启动时解析一次，失败即报错）
	host, portStr, err := net.SplitHostPort(cfg.PublicAddr)
	if err != nil {
		return nil, fmt.Errorf("public_addr %q: %w", cfg.PublicAddr, err)
	}
	publicIP := net.ParseIP(host)
	if publicIP == nil {
		addrs, err := net.ResolveIPAddr("ip", host)
		if err != nil {
			return nil, fmt.Errorf("resolve public_addr host %q: %w", host, err)
		}
		publicIP = addrs.IP
	}
	publicPort, perr := strconv.Atoi(portStr)
	if perr != nil || publicPort < 1 || publicPort > 65535 {
		return nil, fmt.Errorf("invalid public_addr port %q", portStr)
	}

	// mTLS：server 证书 + 内部 CA（校验 agent 客户端证书）
	cert, err := tls.LoadX509KeyPair(cfg.TLS.Cert, cfg.TLS.Key)
	if err != nil {
		return nil, fmt.Errorf("load server tls pair: %w", err)
	}
	caPEM, err := os.ReadFile(cfg.TLS.CA)
	if err != nil {
		return nil, fmt.Errorf("read tls ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("tls ca %s: no valid certificate", cfg.TLS.CA)
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}

	regionOf := make(map[string]string, len(cfg.Nodes))
	for _, n := range cfg.Nodes {
		regionOf[n.ID] = n.Region
	}

	// vhosts：域名 → 节点白名单（Resolve 已归一化小写 + 去重 + 校验节点存在）
	vhosts := make(map[string]map[string]bool, len(cfg.VHosts))
	for _, v := range cfg.VHosts {
		set := make(map[string]bool, len(v.Nodes))
		for _, id := range v.Nodes {
			set[id] = true
		}
		vhosts[v.Domain] = set
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	tunLn, err := net.Listen("tcp", cfg.TunnelListen)
	if err != nil {
		ln.Close()
		return nil, fmt.Errorf("listen %s: %w", cfg.TunnelListen, err)
	}

	// 业务口 TLS 终结（可选）：fail-fast 校验证书可读；支持多证书池
	// （一域名一对证书，Go TLS 栈按 SNI 自动选择，无 SNI/未命中用第一对）。
	var bizTLSConf *tls.Config
	if cfg.BusinessTLS.Cert != "" || len(cfg.BusinessTLS.Certs) > 0 {
		var pairs []tls.Certificate
		loadPair := func(certFile, keyFile string) error {
			p, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return err
			}
			pairs = append(pairs, p)
			return nil
		}
		if cfg.BusinessTLS.Cert != "" {
			if err := loadPair(cfg.BusinessTLS.Cert, cfg.BusinessTLS.Key); err != nil {
				ln.Close()
				tunLn.Close()
				return nil, fmt.Errorf("load business tls pair: %w", err)
			}
		}
		for i, cp := range cfg.BusinessTLS.Certs {
			if err := loadPair(cp.Cert, cp.Key); err != nil {
				ln.Close()
				tunLn.Close()
				return nil, fmt.Errorf("load business tls certs[%d]: %w", i, err)
			}
		}
		bizTLSConf = &tls.Config{
			Certificates: pairs,
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"h2", "http/1.1"},
		}
	}

	// 端口转发监听（19000/tcp、19001/udp 等）：启动时一次性绑定，fail-fast。
	forwards, err := bindForwards(cfg.PortForwards)
	if err != nil {
		ln.Close()
		tunLn.Close()
		return nil, err
	}

	// 额外业务口监听（listen_extra）：与主业务口共享同一 httpSrv/路由/证书池。
	var extraLn []net.Listener
	for _, addr := range cfg.ListenExtra {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			ln.Close()
			tunLn.Close()
			for _, rt := range forwards {
				rt.close()
			}
			return nil, fmt.Errorf("listen_extra %s: %w", addr, err)
		}
		extraLn = append(extraLn, l)
	}

	// QUIC(UDP) 隧道监听（可选）：与 TCP 隧道共用同一套 mTLS 材料（CA/server
	// 证书），强制 TLS1.3 + ALPN；参数见 tunnelx.DefaultQUICConfig。
	var quicLn *quic.Listener
	if cfg.TunnelUDPListen != "" {
		quicTLS := tlsConf.Clone()
		quicTLS.MinVersion = tls.VersionTLS13 // QUIC 强制 TLS 1.3（基础配置为 TCP 路径的 1.2）
		quicTLS.NextProtos = []string{tunnelx.ALPN}
		ql, err := quic.ListenAddr(cfg.TunnelUDPListen, quicTLS, tunnelx.DefaultQUICConfig())
		if err != nil {
			ln.Close()
			tunLn.Close()
			for _, l := range extraLn {
				l.Close()
			}
			for _, rt := range forwards {
				rt.close()
			}
			return nil, fmt.Errorf("listen udp %s: %w", cfg.TunnelUDPListen, err)
		}
		quicLn = ql
	}

	s := &Server{
		cfg:               cfg,
		ln:                ln,
		extraLn:           extraLn,
		tunLn:             tunLn,
		quicLn:            quicLn,
		forwards:          forwards,
		reg:               registry.New(regionOf, heartbeatTimeout),
		resolver:          resolver,
		lim:               newLimiter(cfg.Limits),
		tlsConf:           tlsConf,
		log:               logger,
		bizTLSConf:        bizTLSConf,
		vhosts:            vhosts,
		publicIP:          publicIP,
		publicPort:        publicPort,
		registerTimeout:   registerTimeout,
		heartbeatTimeout:  heartbeatTimeout,
		streamDialTimeout: streamDialTimeout,
		watchdogInterval:  watchdogInterval,
		idleTimeout:       idleTimeout,
		fallbackCross:     cfg.Policy.Fallback == "cross",
		openFails:         make(map[string]int),
	}
	s.proxy = s.buildProxy()
	// ReadTimeout / WriteTimeout 保持 0：支持大请求体上传与 SSE 长连接；
	// 只限请求头读取超时（防 slowloris）。
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.handleHTTP),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       idleTimeout,
	}
	if bizTLSConf != nil {
		// net/http 自动启用 h2 依赖 TLSConfig.NextProtos（ServeTLS 隐式做这件事，
		// 手动构造 tls.Config 时必须显式设置，否则只剩 HTTP/1.1）
		s.httpSrv.TLSConfig = bizTLSConf
	}
	return s, nil
}

// BusinessAddr / TunnelAddr 返回已绑定的实际监听地址。
func (s *Server) BusinessAddr() string { return s.ln.Addr().String() }
func (s *Server) TunnelAddr() string   { return s.tunLn.Addr().String() }

// TunnelUDPAddr 返回 QUIC(UDP) 隧道的实际绑定地址（空串 = 未配置 tunnel_udp_listen）。
func (s *Server) TunnelUDPAddr() string {
	if s.quicLn == nil {
		return ""
	}
	return s.quicLn.Addr().String()
}

// ExtraAddrs 返回 listen_extra 额外业务口的实际绑定地址（供测试/运维观测）。
func (s *Server) ExtraAddrs() []string {
	out := make([]string, 0, len(s.extraLn))
	for _, l := range s.extraLn {
		out = append(out, l.Addr().String())
	}
	return out
}

// ForwardAddrs 返回所有已绑定端口转发的 name → 实际监听地址（含测试时的 :0 实际端口）。
func (s *Server) ForwardAddrs() map[string]string {
	out := make(map[string]string, len(s.forwards))
	for _, rt := range s.forwards {
		out[rt.cfg.Name] = rt.addr
	}
	return out
}

// ForwardAddr 返回指定名称端口转发的实际监听地址（不存在返回空串）。
func (s *Server) ForwardAddr(name string) string {
	for _, rt := range s.forwards {
		if rt.cfg.Name == name {
			return rt.addr
		}
	}
	return ""
}

// HealthyNodeIDs 当前健康节点（供测试/运维观测）。
func (s *Server) HealthyNodeIDs() []string { return s.reg.HealthyIDs() }

// NodeTransport 返回已注册节点的隧道信道名（"tcp" / "quic"；空串 = 未注册），
// 供测试/运维观测双信道混跑状态。
func (s *Server) NodeTransport(id string) string {
	if n := s.reg.Get(id); n != nil && n.Session != nil {
		return n.Session.Transport()
	}
	return ""
}

// recycleAfterOpenFails 连续开流失败达到此阈值即回收 session（自愈）。
// 健康会话上 OpenStream 是毫秒级本地操作，5s 超时几乎必为异常；QUIC 并发流
// 预算耗尽（2026-12-31 test-api 502 事故）的典型表现就是心跳正常但开流持续
// 超时——此时回收 session 让 agent 秒级重连，新会话额度清零，把小时级中断
// 压成秒级抖动。
const recycleAfterOpenFails = 2

// noteOpenStreamResult 记录一次开流结果：成功清零计数；失败累计，达阈值时
// 主动关闭该节点的隧道 session（幂等、异步），agent 侧断线后自动重连重注册。
func (s *Server) noteOpenStreamResult(nodeID string, err error) {
	s.openFailsMu.Lock()
	defer s.openFailsMu.Unlock()
	if err == nil {
		delete(s.openFails, nodeID)
		return
	}
	fails := s.openFails[nodeID] + 1
	if fails < recycleAfterOpenFails {
		s.openFails[nodeID] = fails
		return
	}
	delete(s.openFails, nodeID)
	if n := s.reg.Get(nodeID); n != nil && n.Session != nil {
		s.log.Error("recycling tunnel session: consecutive open-stream failures (stream budget exhausted?)",
			"node", nodeID, "fails", fails, "transport", n.Session.Transport())
		go n.Session.Close()
	}
}

// Run 启动业务口服务、隧道 accept 循环与看门狗，阻塞直到 ctx 取消后优雅退出。
func (s *Server) Run(ctx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(ctx)

	// 主业务口 + listen_extra 额外口共享同一个 httpSrv（Shutdown 会关闭其跟踪的全部 listener）。
	serveOne := func(l net.Listener) error {
		var err error
		if s.bizTLSConf != nil {
			err = s.httpSrv.Serve(tls.NewListener(l, s.bizTLSConf))
		} else {
			err = s.httpSrv.Serve(l)
		}
		if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			err = nil
		}
		return err
	}
	serveErr := make(chan error, 1+len(s.extraLn))
	go func() { serveErr <- serveOne(s.ln) }()
	for _, l := range s.extraLn {
		go func(l net.Listener) { serveErr <- serveOne(l) }(l)
	}

	s.wg.Add(1)
	go s.acceptTunnel()
	s.wg.Add(1)
	go s.watchdog()
	if s.quicLn != nil {
		s.wg.Add(1)
		go s.acceptQUIC()
	}
	s.startForwards()

	<-ctx.Done()
	s.log.Info("shutting down")
	s.tunLn.Close()
	if s.quicLn != nil {
		s.quicLn.Close()
	}
	for _, rt := range s.forwards {
		rt.close()
	}
	for _, n := range s.reg.Nodes() {
		n.Session.Close()
	}

	// 业务口：先停接新连接，给在途请求 5s 宽限，超时强制关闭
	// （LLM 长连接直接被断，由客户端重试）。
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := s.httpSrv.Shutdown(shutCtx); err != nil {
		s.log.Warn("business drain timeout, forcing close", "err", err.Error())
		_ = s.httpSrv.Close()
	}
	shutCancel()

	s.wg.Wait()
	s.cancel()
	return <-serveErr
}

func (s *Server) acceptTunnel() {
	defer s.wg.Done()
	for {
		conn, err := s.tunLn.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.log.Error("tunnel accept", "err", err)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleTunnel(conn)
		}()
	}
}

// acceptQUIC QUIC(UDP) 隧道 accept 循环（与 acceptTunnel TCP 路径平行）。
func (s *Server) acceptQUIC() {
	defer s.wg.Done()
	for {
		qconn, err := s.quicLn.Accept(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.log.Error("tunnel udp accept", "err", err)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleQUICConn(qconn)
		}()
	}
}

// watchdog 周期清理已断 session（心跳过期由 Healthy() 动态排除）。
func (s *Server) watchdog() {
	defer s.wg.Done()
	t := time.NewTicker(s.watchdogInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			for _, n := range s.reg.Nodes() {
				if n.Session.IsClosed() {
					s.reg.UnregisterIf(n.ID, n.Session)
					s.log.Warn("watchdog: removed closed session", "node", n.ID)
				}
			}
		}
	}
}

func parseDur(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	return time.ParseDuration(s)
}
