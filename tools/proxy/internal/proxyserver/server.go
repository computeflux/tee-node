// Package proxyserver 实现公网转发层：L7 HTTP 反代 + GeoIP 地域分流 +
// agent 隧道（mTLS + yamux）终结。设计文档见 ../../design.md。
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
)

// Server 公网转发层实例。
type Server struct {
	cfg      Config
	ln       net.Listener
	tunLn    net.Listener
	forwards []*forwardRuntime
	reg      *registry.Registry
	resolver geo.Resolver
	lim      *limiter
	tlsConf  *tls.Config
	log      *slog.Logger

	// 业务口 L7：http.Server + ReverseProxy（经 yamux 隧道回源）。
	httpSrv *http.Server
	proxy   *httputil.ReverseProxy
	bizCert string // 业务口 TLS 证书路径（空 = 明文 HTTP）
	bizKey  string

	publicIP   net.IP
	publicPort int

	registerTimeout   time.Duration
	heartbeatTimeout  time.Duration
	streamDialTimeout time.Duration
	watchdogInterval  time.Duration
	idleTimeout       time.Duration
	fallbackCross     bool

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

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	tunLn, err := net.Listen("tcp", cfg.TunnelListen)
	if err != nil {
		ln.Close()
		return nil, fmt.Errorf("listen %s: %w", cfg.TunnelListen, err)
	}

	// 业务口 TLS 终结（可选）：fail-fast 校验证书可读（Resolve 已保证成对）。
	var bizCert, bizKey string
	if cfg.BusinessTLS.Cert != "" {
		if _, err := tls.LoadX509KeyPair(cfg.BusinessTLS.Cert, cfg.BusinessTLS.Key); err != nil {
			ln.Close()
			tunLn.Close()
			return nil, fmt.Errorf("load business tls pair: %w", err)
		}
		bizCert, bizKey = cfg.BusinessTLS.Cert, cfg.BusinessTLS.Key
	}

	// 端口转发监听（19000/tcp、19001/udp 等）：启动时一次性绑定，fail-fast。
	forwards, err := bindForwards(cfg.PortForwards)
	if err != nil {
		ln.Close()
		tunLn.Close()
		return nil, err
	}

	s := &Server{
		cfg:               cfg,
		ln:                ln,
		tunLn:             tunLn,
		forwards:          forwards,
		reg:               registry.New(regionOf, heartbeatTimeout),
		resolver:          resolver,
		lim:               newLimiter(cfg.Limits),
		tlsConf:           tlsConf,
		log:               logger,
		bizCert:           bizCert,
		bizKey:            bizKey,
		publicIP:          publicIP,
		publicPort:        publicPort,
		registerTimeout:   registerTimeout,
		heartbeatTimeout:  heartbeatTimeout,
		streamDialTimeout: streamDialTimeout,
		watchdogInterval:  watchdogInterval,
		idleTimeout:       idleTimeout,
		fallbackCross:     cfg.Policy.Fallback == "cross",
	}
	s.proxy = s.buildProxy()
	// ReadTimeout / WriteTimeout 保持 0：支持大请求体上传与 SSE 长连接；
	// 只限请求头读取超时（防 slowloris）。
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.handleHTTP),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       idleTimeout,
	}
	return s, nil
}

// BusinessAddr / TunnelAddr 返回已绑定的实际监听地址。
func (s *Server) BusinessAddr() string { return s.ln.Addr().String() }
func (s *Server) TunnelAddr() string   { return s.tunLn.Addr().String() }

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

// Run 启动业务口服务、隧道 accept 循环与看门狗，阻塞直到 ctx 取消后优雅退出。
func (s *Server) Run(ctx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(ctx)

	serveErr := make(chan error, 1)
	go func() {
		var err error
		if s.bizCert != "" {
			err = s.httpSrv.ServeTLS(s.ln, s.bizCert, s.bizKey)
		} else {
			err = s.httpSrv.Serve(s.ln)
		}
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	s.wg.Add(2)
	go s.acceptTunnel()
	go s.watchdog()
	s.startForwards()

	<-ctx.Done()
	s.log.Info("shutting down")
	s.tunLn.Close()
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
