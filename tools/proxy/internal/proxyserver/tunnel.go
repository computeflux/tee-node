package proxyserver

import (
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"github.com/computeflux/nodeproxy/internal/protocol"
	"github.com/computeflux/nodeproxy/internal/tunnelx"
	"github.com/libp2p/go-yamux/v5"
	"github.com/quic-go/quic-go"
)

// yamuxConfig TCP 隧道 session 配置（QUIC 参数见 tunnelx.DefaultQUICConfig）。
//
// ConnectionWriteTimeout 30s：国际链路（RTT ≈ 370ms）上 LLM 流式响应占满
// 上行时，反向的小帧（window update / 请求）可能停滞 >5s；旧值 5s 会误杀
// 整条隧道（实测每 30~90s 断一次，在途流全断）。放宽到 30s 容忍瞬时拥塞；
// 真死对端仍由 keepalive ping（空闲 10s 周期）与应用层心跳（15s/45s）兜底。
//
// MaxStreamWindowSize 1MB：限制慢链路上的在途数据量（4MB 远超 BDP，
// 会在中间设备堆深队列 → bufferbloat → 加剧写停滞）；LLM token 流是 KB/s
// 级，1MB 仍远大于需求。
func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.KeepAliveInterval = 10 * time.Second
	c.ConnectionWriteTimeout = 30 * time.Second
	c.MaxStreamWindowSize = 1024 * 1024
	c.AcceptBacklog = 256
	return c
}

// handleTunnel 处理一条 agent 拨入（TCP 路径）：mTLS → 校验证书 CN →
// yamux → serveAgent（注册/心跳/数据面与 QUIC 路径共用）。
func (s *Server) handleTunnel(raw net.Conn) {
	defer raw.Close()
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	remote := raw.RemoteAddr().String()

	_ = raw.SetDeadline(time.Now().Add(s.registerTimeout + 5*time.Second))
	tc := tls.Server(raw, s.tlsConf)
	if err := tc.Handshake(); err != nil {
		s.log.Warn("tunnel tls rejected", "remote", remote, "err", err)
		return
	}
	_ = raw.SetDeadline(time.Time{})

	peerCerts := tc.ConnectionState().PeerCertificates
	if len(peerCerts) == 0 {
		s.log.Warn("tunnel: no peer certificate", "remote", remote)
		return
	}
	nodeID := peerCerts[0].Subject.CommonName
	region, ok := s.reg.RegionOf(nodeID)
	if !ok {
		s.log.Warn("tunnel: unknown node id (not in server config)", "cn", nodeID, "remote", remote)
		return
	}

	sess, err := yamux.Server(tc, yamuxConfig(), nil)
	if err != nil {
		s.log.Error("tunnel yamux server", "node", nodeID, "err", err)
		return
	}

	s.serveAgent(tunnelx.WrapYamux(sess, tc), nodeID, region, remote)
}

// handleQUICConn 处理一条 agent 拨入（QUIC/UDP 路径）：TLS1.3 + mTLS 握手
// 已由 quic-go 在 Listener.Accept 完成 → 校验证书 CN → serveAgent。
func (s *Server) handleQUICConn(qconn *quic.Conn) {
	// quic-go 无普通 Close()；异步 CloseWithError 保证各 return 路径都释放连接。
	defer func() { go qconn.CloseWithError(0, "handler exit") }()
	remote := qconn.RemoteAddr().String()

	peerCerts := qconn.ConnectionState().TLS.PeerCertificates
	if len(peerCerts) == 0 {
		s.log.Warn("tunnel udp: no peer certificate", "remote", remote)
		return
	}
	nodeID := peerCerts[0].Subject.CommonName
	region, ok := s.reg.RegionOf(nodeID)
	if !ok {
		s.log.Warn("tunnel udp: unknown node id (not in server config)", "cn", nodeID, "remote", remote)
		return
	}

	s.serveAgent(tunnelx.WrapQUIC(qconn), nodeID, region, remote)
}

// serveAgent 传输无关的隧道会话流程：注册窗口防挂死 → 控制流（协议约定
// session 的第一条双向流）→ 注册进 registry → 心跳读循环 / 拒绝多余流 →
// 等会话结束后注销。TCP(yamux) 与 QUIC 两路径在此汇合。
func (s *Server) serveAgent(sess tunnelx.Session, nodeID, region, remote string) {
	defer sess.Close()

	// 防挂死：已完成 mTLS 握手但始终不开控制流的连接（agent 故障/证书被盗用）
	// 不能永久占用 goroutine/fd。TCP 路径给底层 conn 设注册窗口 deadline
	// （yamux 内部读随之超时 → AcceptStream 报错）；QUIC 路径给 accept 挂
	// 临时期限 ctx（另有 MaxIdleTimeout 兜底）。拿到控制流后清除窗口。
	if w, ok := sess.(tunnelx.RegisterWindowSetter); ok {
		w.SetRegisterWindow(s.registerTimeout)
	}
	ctrl, err := sess.AcceptStream()
	if w, ok := sess.(tunnelx.RegisterWindowSetter); ok {
		w.SetRegisterWindow(0)
	}
	if err != nil {
		s.log.Warn("tunnel: control stream accept failed", "node", nodeID,
			"transport", sess.Transport(), "err", err)
		return
	}

	if err := s.registerAgent(ctrl, sess, nodeID); err != nil {
		protocol.WriteControl(ctrl, protocol.ControlMessage{
			Type:   protocol.CtrlError,
			Status: err.Error(),
		})
		s.log.Warn("tunnel register rejected", "node", nodeID, "reason", err.Error(), "remote", remote)
		return
	}
	s.log.Info("agent registered", "node", nodeID, "region", region, "remote", remote,
		"transport", sess.Transport())

	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.controlReadLoop(ctrl, nodeID) }()
	go func() { defer s.wg.Done(); s.rejectExtraStreams(sess, nodeID) }()

	select {
	case <-sess.Closed():
	case <-s.ctx.Done():
	}
	s.reg.UnregisterIf(nodeID, sess)
	ctrl.Close()
	s.log.Info("agent disconnected", "node", nodeID, "transport", sess.Transport())
}

// registerAgent 校验注册消息、登记 session、回 ack、并立即打一次心跳
// （携带注册帧里的本地探测结果，使节点注册后马上可被选择）。
func (s *Server) registerAgent(ctrl net.Conn, sess tunnelx.Session, nodeID string) error {
	_ = ctrl.SetReadDeadline(time.Now().Add(s.registerTimeout))
	msg, err := protocol.ReadControl(ctrl)
	_ = ctrl.SetReadDeadline(time.Time{})
	if err != nil {
		return err
	}
	if msg.Type != protocol.CtrlRegister {
		return errBadRegister("expected register, got %q", msg.Type)
	}
	if msg.NodeID != nodeID {
		return errBadRegister("node id mismatch: cert CN=%s, message=%s", nodeID, msg.NodeID)
	}
	if msg.ProtoVer != protocol.ProtoVersion {
		return errBadRegister("proto version mismatch: server=%d, agent=%d", protocol.ProtoVersion, msg.ProtoVer)
	}
	if err := s.reg.Register(nodeID, sess); err != nil {
		return err
	}
	if err := protocol.WriteControl(ctrl, protocol.ControlMessage{Type: protocol.CtrlAck, Status: "ok"}); err != nil {
		return err
	}
	s.reg.Heartbeat(nodeID, msg.ProbeOK)
	if msg.Version != "" {
		s.log.Info("agent version", "node", nodeID, "version", msg.Version)
	}
	return nil
}

// controlReadLoop 读控制流上的心跳/错误消息，直到 session 结束。
func (s *Server) controlReadLoop(ctrl net.Conn, nodeID string) {
	for {
		msg, err := protocol.ReadControl(ctrl)
		if err != nil {
			return
		}
		switch msg.Type {
		case protocol.CtrlHeartbeat:
			s.reg.Heartbeat(nodeID, msg.ProbeOK)
		case protocol.CtrlError:
			s.log.Warn("agent reported error", "node", nodeID, "status", msg.Status)
		}
	}
}

// rejectExtraStreams 关闭 agent 违规打开的额外 stream（协议约定只有控制流；
// 数据流一律由 server 侧发起）。
func (s *Server) rejectExtraStreams(sess tunnelx.Session, nodeID string) {
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		s.log.Warn("unexpected extra stream from agent, closing", "node", nodeID)
		st.Close()
	}
}

func errBadRegister(format string, args ...any) error {
	return &badRegisterError{msg: fmt.Sprintf(format, args...)}
}

type badRegisterError struct{ msg string }

func (e *badRegisterError) Error() string { return e.msg }
