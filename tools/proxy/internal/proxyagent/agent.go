// Package proxyagent 是节点侧 sidecar：主动外拨 proxy-server（mTLS），
// 注册节点、维持心跳与本地健康探测，把隧道里的客户端连接盲转到本机
// tee-node（127.0.0.1 回环）。对 tee-node 零改动、零入站端口。
package proxyagent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/computeflux/nodeproxy/internal/pipe"
	"github.com/computeflux/nodeproxy/internal/protocol"
	"github.com/libp2p/go-yamux/v5"
)

// ErrConfigRejected server 拒绝注册（nodeID 不在白名单 / 协议版本不匹配等），
// 属配置错误，重试无意义 → Run 直接返回。
var ErrConfigRejected = errors.New("agent: rejected by server")

// Config agent 配置（cmd 侧从 NP_* 环境变量构建）。
type Config struct {
	ServerURLs  []string // "host:port"（TLS 隐含），逗号分隔多地址互备
	NodeID      string   // 必须与 server.yaml nodes[].id 及证书 CN 一致
	LocalTarget string   // 本机 tee-node 地址，如 127.0.0.1:61000
	CertFile    string
	KeyFile     string
	CAFile      string
	Version     string

	// ForwardProxyHeader 预留：tee-node 未来支持 PROXY protocol 后，
	// 把元数据帧原样写入目标连接（NP_FORWARD_PROXY_HEADER=1）。
	ForwardProxyHeader bool

	HeartbeatInterval time.Duration // 默认 15s
	IdleTimeout       time.Duration // 默认 10m
}

// Resolve 校验必填项并应用默认值。
func (c *Config) Resolve() error {
	if len(c.ServerURLs) == 0 {
		return errors.New("server_urls is required")
	}
	for _, u := range c.ServerURLs {
		host, port, err := net.SplitHostPort(u)
		if err != nil || host == "" || port == "" {
			return fmt.Errorf("server_urls entry %q: want host:port", u)
		}
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("server_urls entry %q: bad port", u)
		}
	}
	if c.NodeID == "" {
		return errors.New("node_id is required")
	}
	if c.LocalTarget == "" {
		return errors.New("local_target is required")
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

// Run 维持到 proxy-server 的会话，断线指数退避重连，阻塞直到 ctx 取消。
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

	backoff := time.Second
	const maxBackoff = 30 * time.Second
	urlIdx := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		url := cfg.ServerURLs[urlIdx%len(cfg.ServerURLs)]
		urlIdx++

		err := runSession(ctx, url, baseTLS, cfg, logger)
		if errors.Is(err, ErrConfigRejected) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		logger.Warn("session ended, reconnecting", "server", url, "err", errString(err), "backoff", backoff.String())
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

// runSession 建立一次会话：拨号 → mTLS → yamux → 注册 → 心跳/数据流循环。
// 注册成功后返回 nil（会话结束即返回，由 Run 决定是否重连）。
func runSession(ctx context.Context, url string, baseTLS *tls.Config, cfg Config, logger *slog.Logger) error {
	host, _, err := net.SplitHostPort(url)
	if err != nil {
		return fmt.Errorf("bad server url %q: %w", url, err)
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", url)
	if err != nil {
		return fmt.Errorf("dial %s: %w", url, err)
	}

	tlsConf := baseTLS.Clone()
	tlsConf.ServerName = host
	tc := tls.Client(conn, tlsConf)
	if err := tc.HandshakeContext(ctx); err != nil {
		conn.Close()
		return fmt.Errorf("tls handshake with %s: %w", url, err)
	}

	sess, err := yamux.Client(tc, yamuxConfig(), nil)
	if err != nil {
		tc.Close()
		return fmt.Errorf("yamux client: %w", err)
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
	logger.Info("registered to proxy-server", "server", url, "node", cfg.NodeID, "target", cfg.LocalTarget, "probe_ok", probeOK)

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

	// 数据流 accept 循环
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go handleStream(sctx, st, cfg, logger)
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
	case <-sess.CloseChan():
	case <-ctx.Done():
	case <-ctrlErrCh:
	}
	cancel()
	sess.Close()
	wg.Wait()
	return nil
}

// handleStream 处理一条客户端连接流：读元数据帧 → 审计日志 →
// 拨本地目标 → （可选转发 PP 帧）→ 双向盲管道。
func handleStream(ctx context.Context, stream *yamux.Stream, cfg Config, logger *slog.Logger) {
	defer stream.Close()

	mf, raw, err := protocol.ReadMetaFrame(stream)
	if err != nil {
		logger.Warn("bad meta frame", "err", err)
		return
	}
	hexID := hex.EncodeToString(mf.ConnID[:])

	local, err := net.DialTimeout("tcp", cfg.LocalTarget, 5*time.Second)
	if err != nil {
		logger.Error("dial local target failed",
			"conn", hexID, "client_ip", mf.SrcIP.String(), "target", cfg.LocalTarget, "err", err)
		return
	}
	defer local.Close()
	if tcp, ok := local.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	if cfg.ForwardProxyHeader {
		// 预留：tee-node 支持 PROXY protocol 后，原帧写入使 RemoteAddr 变真实 IP。
		if _, err := local.Write(raw); err != nil {
			logger.Error("forward proxy header failed", "conn", hexID, "err", err)
			return
		}
	}

	logger.Info("conn_open",
		"conn", hexID,
		"client_ip", mf.SrcIP.String(),
		"client_port", mf.SrcPort,
		"target", cfg.LocalTarget,
	)

	start := time.Now()
	res := pipe.Bidir(ctx, local, stream, cfg.IdleTimeout)
	logger.Info("conn_close",
		"conn", hexID,
		"to_client_bytes", res.A2B, // 节点 → 客户端
		"from_client_bytes", res.B2A, // 客户端 → 节点
		"dur_ms", time.Since(start).Milliseconds(),
		"idle", res.Idle,
		"err", errString(res.Err),
	)
}

func sendHeartbeat(ctrl *yamux.Stream, cfg Config) {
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

func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.KeepAliveInterval = 10 * time.Second
	c.ConnectionWriteTimeout = 5 * time.Second
	c.MaxStreamWindowSize = 4 * 1024 * 1024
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
