// Package proxyagent 是节点侧 sidecar：主动外拨 proxy-server（mTLS），
// 注册节点、维持心跳与本地健康探测。L7 数据面：隧道里的每条 stream 是
// 一个「元数据帧 + HTTP/1.1」连接，由本端 http.Server 服务并经连接池
// 回源到本机 tee-node（明文 HTTP，127.0.0.1 回环）。对 tee-node 零改动、
// 零入站端口。
//
// 隧道信道可配置：NP_SERVER_URLS 条目支持 "host:port"（默认 TCP+yamux）
// 与 "quic://host:port"（QUIC over UDP，别名 udp://）。多地址按**偏好顺序**
// 使用：优先用排在前面的地址建会话，拨不通自动落到下一个；主信道恢复后
// 下次重连自动接管（如 "quic://primary,tcp-backup" = UDP 为主、TCP 兜底）。
package proxyagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/computeflux/nodeproxy/internal/protocol"
	"github.com/computeflux/nodeproxy/internal/tunnelx"
	"github.com/libp2p/go-yamux/v5"
	"github.com/quic-go/quic-go"
)

// ErrConfigRejected server 拒绝注册（nodeID 不在白名单 / 协议版本不匹配等），
// 属配置错误，重试无意义 → Run 直接返回。
var ErrConfigRejected = errors.New("agent: rejected by server")

// Config agent 配置（cmd 侧从 NP_* 环境变量构建）。
type Config struct {
	// ServerURLs 隧道地址，逗号分隔，按**偏好顺序**使用（排前面的优先；
	// 拨不通自动落到下一个，主信道恢复后下次重连自动接管）。
	// 条目可带信道 scheme："host:port"（默认 TCP+yamux）/ "tcp://host:port" /
	// "quic://host:port"（QUIC over UDP）。如 "quic://h:7000,h:7000" = UDP 为主 TCP 兜底。
	ServerURLs  []string
	NodeID      string // 必须与 server.yaml nodes[].id 及证书 CN 一致
	LocalTarget string // 本机 tee-node 地址（host:port，明文 HTTP 回源），如 127.0.0.1:30152
	CertFile    string
	KeyFile     string
	CAFile      string
	Version     string

	// AllowedForwardTargets 允许 server 通过元数据帧 Target TLV 指定的非回环
	// raw TCP 转发目标（host:port，NP_FORWARD_TARGETS 逗号分隔）。回环地址
	// （127.0.0.0/8、::1、localhost）始终允许，默认无需配置。
	AllowedForwardTargets []string

	HeartbeatInterval time.Duration // 默认 15s
	IdleTimeout       time.Duration // 默认 10m（业务口 keep-alive 空闲回收）

	// StatsAddr 统计端点监听地址（NP_STATS_ADDR，如 ":9601"）；空 = 不起
	//（零暴露默认）。开启后 GET /stats 返回隧道/连接/流量 JSON 快照，
	// 供 tee-node-loader 面板 Agent 页轮询。
	StatsAddr string
}

// Resolve 校验必填项并应用默认值。
func (c *Config) Resolve() error {
	if len(c.ServerURLs) == 0 {
		return errors.New("server_urls is required")
	}
	for _, u := range c.ServerURLs {
		if _, _, err := splitServerURL(u); err != nil {
			return fmt.Errorf("server_urls entry %q: %w", u, err)
		}
	}
	if c.NodeID == "" {
		return errors.New("node_id is required")
	}
	if c.LocalTarget == "" {
		return errors.New("local_target is required")
	}
	for _, t := range c.AllowedForwardTargets {
		host, port, err := net.SplitHostPort(t)
		if err != nil || host == "" || port == "" {
			return fmt.Errorf("forward_targets entry %q: want host:port", t)
		}
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("forward_targets entry %q: bad port", t)
		}
	}
	if c.CertFile == "" || c.KeyFile == "" || c.CAFile == "" {
		return errors.New("cert / key / ca files are required")
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 15 * time.Second
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 10 * time.Minute
	}
	return nil
}

// Run 维持到 proxy-server 的会话，阻塞直到 ctx 取消。重连策略：每次从
// ServerURLs 头部按偏好顺序尝试（主信道优先、失败自动落兜底）；整轮全部
// 失败才指数退避（1s→30s 封顶）。
func Run(ctx context.Context, cfg Config, logger *slog.Logger) error {
	if err := cfg.Resolve(); err != nil {
		return err
	}
	if logger == nil {
		logger = slog.Default()
	}

	caPEM, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return fmt.Errorf("read ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("ca %s: no valid certificate", cfg.CAFile)
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return fmt.Errorf("load agent key pair: %w", err)
	}
	baseTLS := &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	stats := newStats()
	if addr := strings.TrimSpace(cfg.StatsAddr); addr != "" {
		go func() {
			if err := serveStats(ctx, addr, stats); err != nil && ctx.Err() == nil {
				logger.Warn("stats endpoint stopped", "addr", addr, "err", err)
			}
		}()
	}

	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		// 按偏好顺序尝试：第一个能建会话的 URL 即当前信道；会话结束后回到
		// 头部重试——主信道（如 QUIC）恢复后自动接管，无需人工干预。
		for _, url := range cfg.ServerURLs {
			err := runSession(ctx, url, baseTLS, cfg, stats, logger)
			stats.SessionEnded(errString(err)) // 拨号失败也记入 lastError，供面板展示
			if errors.Is(err, ErrConfigRejected) {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
			logger.Warn("session ended, trying next url", "server", url, "err", errString(err))
		}
		logger.Warn("all server urls failed, backing off", "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoffWithJitter(backoff)):
		}
		if backoff < maxBackoff {
			backoff *= 2
		}
	}
}

// runSession 建立一次会话：按信道拨号（TCP+yamux / QUIC）→ 注册 →
// 心跳/数据流循环。注册成功后返回 nil（会话结束即返回，由 Run 决定是否重连）。
func runSession(ctx context.Context, url string, baseTLS *tls.Config, cfg Config, stats *Stats, logger *slog.Logger) error {
	transport, addr, err := splitServerURL(url)
	if err != nil {
		return fmt.Errorf("bad server url %q: %w", url, err)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad server url %q: %w", url, err)
	}

	sess, err := dialSession(ctx, transport, addr, host, baseTLS)
	if err != nil {
		return err
	}
	defer sess.Close()

	// 控制流：agent 打开的第一条 stream（协议约定，server 同此认定）。
	ctrl, err := sess.OpenStream(ctx)
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	defer ctrl.Close()

	// 注册前先探测本地目标，结果随注册帧上报 → server 注册后立即可选。
	probeOK := probeLocal(cfg.LocalTarget)
	reg := protocol.ControlMessage{
		Type:     protocol.CtrlRegister,
		NodeID:   cfg.NodeID,
		ProtoVer: protocol.ProtoVersion,
		Version:  cfg.Version,
		ProbeOK:  probeOK,
		TS:       time.Now().UnixNano(),
	}
	if err := protocol.WriteControl(ctrl, reg); err != nil {
		return fmt.Errorf("write register: %w", err)
	}
	_ = ctrl.SetReadDeadline(time.Now().Add(10 * time.Second))
	ack, err := protocol.ReadControl(ctrl)
	_ = ctrl.SetReadDeadline(time.Time{})
	if err != nil {
		return fmt.Errorf("read ack: %w", err)
	}
	if ack.Type == protocol.CtrlError || ack.Status != "ok" {
		return fmt.Errorf("%w: %s", ErrConfigRejected, ack.Status)
	}
	logger.Info("registered to proxy-server", "server", url, "node", cfg.NodeID,
		"target", cfg.LocalTarget, "probe_ok", probeOK, "transport", sess.Transport())
	stats.SessionUp(url, sess.Transport())

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup

	// 心跳 + 本地健康探测（注册后立即发一次）
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(cfg.HeartbeatInterval)
		defer t.Stop()
		for {
			sendHeartbeat(ctrl, cfg)
			select {
			case <-sctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	// L7 数据面：每条隧道数据流先读元数据帧（审计），再喂入
	// streamListener；每 session 一个 http.Server 把所有 stream 当作连接
	// 服务，handler 经连接池回源本机 tee-node。
	listener := newStreamListener(sess.Transport())
	httpSrv := &http.Server{
		Handler:           logRequests(stats, logger, newOriginProxy(cfg, logger)),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       cfg.IdleTimeout,
		// ReadTimeout / WriteTimeout 保持 0：支持大请求体上传与 SSE 长连接。
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = httpSrv.Serve(listener)
	}()

	// 数据流 accept 循环
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go feedStream(sctx, st, listener, cfg, stats, logger)
		}
	}()

	// 控制流读循环：server 可能下发 error 消息；读失败 = 会话结束
	ctrlErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			msg, err := protocol.ReadControl(ctrl)
			if err != nil {
				ctrlErrCh <- err
				return
			}
			if msg.Type == protocol.CtrlError {
				logger.Warn("server error message", "status", msg.Status)
			}
		}
	}()

	select {
	case <-sess.Closed():
	case <-ctx.Done():
	case <-ctrlErrCh:
	}
	cancel()
	_ = listener.Close() // Accept 返回错误 → httpSrv.Serve 退出
	_ = httpSrv.Close()  // 立即关闭在途连接（隧道 stream）
	sess.Close()
	wg.Wait()
	return nil
}

// dialSession 按信道名建立底层会话：tcp = Dial+TLS1.2+yamux（既有默认，
// 行为不变）；quic = QUIC 拨号（TLS1.3+mTLS+ALPN，DialAddr 内部完成握手）。
func dialSession(ctx context.Context, transport, addr, host string, baseTLS *tls.Config) (tunnelx.Session, error) {
	switch transport {
	case "tcp":
		dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("dial %s: %w", addr, err)
		}
		// 隧道是高频小帧（header/window update/心跳）+ 370ms RTT：关 Nagle，
		// 否则小包被延迟ACK压着走，延迟毛刺明显（server 侧 accept 的 conn 同样设置）。
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetNoDelay(true)
		}

		tlsConf := baseTLS.Clone()
		tlsConf.ServerName = host
		tc := tls.Client(conn, tlsConf)
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("tls handshake with %s: %w", addr, err)
		}

		ys, err := yamux.Client(tc, yamuxConfig(), nil)
		if err != nil {
			tc.Close()
			return nil, fmt.Errorf("yamux client: %w", err)
		}
		return tunnelx.WrapYamux(ys, tc), nil

	case "quic":
		qtls := baseTLS.Clone()
		qtls.ServerName = host
		qtls.MinVersion = tls.VersionTLS13 // QUIC 强制 TLS 1.3（基础配置为 TCP 路径的 1.2）
		qtls.NextProtos = []string{tunnelx.ALPN}
		qc, err := quic.DialAddr(ctx, addr, qtls, tunnelx.DefaultQUICConfig())
		if err != nil {
			return nil, fmt.Errorf("quic dial %s: %w", addr, err)
		}
		return tunnelx.WrapQUIC(qc), nil

	default:
		return nil, fmt.Errorf("unknown transport %q", transport)
	}
}

// splitServerURL 解析带信道 scheme 的 server 地址："host:port"（默认 TCP，
// 兼容旧格式）/ "tcp://host:port" / "quic://host:port"（别名 "udp://"）。
// 返回信道名与裸 host:port。
func splitServerURL(u string) (transport, addr string, err error) {
	switch {
	case strings.HasPrefix(u, "quic://"):
		transport, addr = "quic", strings.TrimPrefix(u, "quic://")
	case strings.HasPrefix(u, "udp://"):
		transport, addr = "quic", strings.TrimPrefix(u, "udp://")
	case strings.HasPrefix(u, "tcp://"):
		transport, addr = "tcp", strings.TrimPrefix(u, "tcp://")
	default:
		transport, addr = "tcp", u
	}
	host, port, serr := net.SplitHostPort(addr)
	if serr != nil || host == "" || port == "" {
		return "", "", fmt.Errorf("want [scheme://]host:port")
	}
	if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("bad port")
	}
	return transport, addr, nil
}

func sendHeartbeat(ctrl net.Conn, cfg Config) {
	probeOK := probeLocal(cfg.LocalTarget)
	msg := protocol.ControlMessage{
		Type:    protocol.CtrlHeartbeat,
		NodeID:  cfg.NodeID,
		ProbeOK: probeOK,
		TS:      time.Now().UnixNano(),
	}
	if err := protocol.WriteControl(ctrl, msg); err != nil {
		// 写失败说明会话已死，读循环会负责收尾
		_ = err
	}
}

// probeLocal TCP 拨一下本地目标，报告 tee-node 端口可达性。
func probeLocal(target string) bool {
	c, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// yamuxConfig 与 server 侧（proxyserver/tunnel.go）保持一致：
// ConnectionWriteTimeout 30s（国际链路拥塞容忍，防误杀隧道），
// MaxStreamWindowSize 1MB（限制在途数据，防 bufferbloat）。改一处必改两处。
func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.KeepAliveInterval = 10 * time.Second
	c.ConnectionWriteTimeout = 30 * time.Second
	c.MaxStreamWindowSize = 1024 * 1024
	c.AcceptBacklog = 256
	return c
}

func backoffWithJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return d + time.Duration(rand.Int64N(int64(d/2)))
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
