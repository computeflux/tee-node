package proxyserver

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/computeflux/nodeproxy/internal/pipe"
	"github.com/computeflux/nodeproxy/internal/protocol"
	"github.com/computeflux/nodeproxy/internal/stunlite"
)

// forwardRuntime 一个已绑定的 port_forwards 监听。
type forwardRuntime struct {
	cfg   PortForwardConfig
	addr  string
	tcpLn net.Listener
	udpPC net.PacketConn
}

// bindForwards 绑定所有 port_forwards 监听（fail-fast）。出错时关闭已绑定项。
func bindForwards(cfgs []PortForwardConfig) ([]*forwardRuntime, error) {
	out := make([]*forwardRuntime, 0, len(cfgs))
	cleanup := func() {
		for _, rt := range out {
			if rt.tcpLn != nil {
				_ = rt.tcpLn.Close()
			}
			if rt.udpPC != nil {
				_ = rt.udpPC.Close()
			}
		}
	}
	for _, cfg := range cfgs {
		rt := &forwardRuntime{cfg: cfg}
		switch cfg.Protocol {
		case "tcp":
			ln, err := net.Listen("tcp", cfg.Listen)
			if err != nil {
				cleanup()
				return nil, fmt.Errorf("port_forward %q listen tcp %s: %w", cfg.Name, cfg.Listen, err)
			}
			rt.tcpLn = ln
			rt.addr = ln.Addr().String()
		case "udp":
			pc, err := net.ListenPacket("udp", cfg.Listen)
			if err != nil {
				cleanup()
				return nil, fmt.Errorf("port_forward %q listen udp %s: %w", cfg.Name, cfg.Listen, err)
			}
			rt.udpPC = pc
			rt.addr = pc.LocalAddr().String()
		default:
			cleanup()
			return nil, fmt.Errorf("port_forward %q: unsupported protocol %q", cfg.Name, cfg.Protocol)
		}
		out = append(out, rt)
	}
	return out, nil
}

func (rt *forwardRuntime) close() {
	if rt.tcpLn != nil {
		_ = rt.tcpLn.Close()
	}
	if rt.udpPC != nil {
		_ = rt.udpPC.Close()
	}
}

// startForwards 启动所有端口转发的 accept / 收包循环（Run 中调用一次）。
func (s *Server) startForwards() {
	for _, rt := range s.forwards {
		rt := rt
		s.wg.Add(1)
		switch rt.cfg.Protocol {
		case "tcp":
			go func() {
				defer s.wg.Done()
				s.serveForwardTCP(rt)
			}()
		case "udp":
			go func() {
				defer s.wg.Done()
				s.serveForwardSTUN(rt)
			}()
		}
	}
}

func (s *Server) serveForwardTCP(rt *forwardRuntime) {
	for {
		conn, err := rt.tcpLn.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.log.Error("port_forward accept", "name", rt.cfg.Name, "err", err)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleForwardConn(conn, rt.cfg, rt.addr)
		}()
	}
}

// handleForwardConn 把公网 TCP 连接经 yamux 隧道盲转到目标节点的本机地址。
// 目标地址通过元数据帧 Target TLV 传给 agent（agent 侧限制回环/白名单）。
func (s *Server) handleForwardConn(client net.Conn, fwd PortForwardConfig, listenAddr string) {
	defer client.Close()
	if tcp, ok := client.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	host, portStr, _ := net.SplitHostPort(client.RemoteAddr().String())
	ip := net.ParseIP(host)
	port, _ := strconv.Atoi(portStr)

	// 与 L7 业务口共享 per-IP/总并发限额，避免公网端口被连接洪泛打爆。
	if err := s.lim.tryAccept(host); err != nil {
		s.log.Warn("port_forward reject", "name", fwd.Name, "client_ip", host, "reason", err.Error())
		return
	}
	defer s.lim.release(host)

	node := s.reg.Get(fwd.Node)
	if node == nil || !node.Healthy(s.heartbeatTimeout) {
		s.log.Warn("port_forward node unavailable", "name", fwd.Name, "node", fwd.Node, "client_ip", host)
		return
	}

	connID := protocol.NewConnID()
	hexID := hex.EncodeToString(connID[:])
	dctx, cancel := context.WithTimeout(s.ctx, s.streamDialTimeout)
	stream, err := node.Session.OpenStream(dctx)
	cancel()
	if err != nil {
		s.noteOpenStreamResult(fwd.Node, err) // 连续失败达阈值 → 自愈回收 session
		s.log.Warn("port_forward open stream failed", "conn", hexID, "name", fwd.Name, "node", node.ID, "err", err)
		return
	}
	s.noteOpenStreamResult(fwd.Node, nil)

	dstPort := uint16(0)
	if _, ps, err := net.SplitHostPort(listenAddr); err == nil {
		if n, err := strconv.Atoi(ps); err == nil && n >= 0 && n <= 65535 {
			dstPort = uint16(n)
		}
	}
	mf := protocol.MetaFrame{
		ConnID:    connID,
		Timestamp: time.Now(),
		SrcIP:     ip,
		SrcPort:   uint16(port),
		DstIP:     s.publicIP,
		DstPort:   dstPort,
		Target:    fwd.Local,
	}
	if err := protocol.WriteMetaFrame(stream, mf); err != nil {
		s.log.Error("port_forward write meta frame", "conn", hexID, "name", fwd.Name, "node", node.ID, "err", err)
		stream.Close()
		return
	}

	node.IncrConns()
	start := time.Now()
	s.log.Info("conn_open",
		"conn", hexID,
		"name", fwd.Name,
		"client_ip", host,
		"client_port", port,
		"node", node.ID,
		"target", fwd.Local,
		"mode", "port_forward",
	)
	res := pipe.Bidir(s.ctx, client, stream, s.idleTimeout)
	node.DecrConns()
	stream.Close()
	s.log.Info("conn_close",
		"conn", hexID,
		"name", fwd.Name,
		"node", node.ID,
		"up_bytes", res.A2B, // 客户端 → 节点
		"down_bytes", res.B2A, // 节点 → 客户端
		"dur_ms", time.Since(start).Milliseconds(),
		"idle", res.Idle,
		"err", errString(res.Err),
	)
}

// serveForwardSTUN 处理 UDP STUN-lite 请求：直接回复观察到的客户端源地址。
func (s *Server) serveForwardSTUN(rt *forwardRuntime) {
	buf := make([]byte, 1500)
	for {
		n, addr, err := rt.udpPC.ReadFrom(buf)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.log.Error("stun read", "name", rt.cfg.Name, "err", err)
			continue
		}
		resp, ok := stunlite.HandleRequest(buf[:n], addr)
		if !ok {
			continue
		}
		if _, err := rt.udpPC.WriteTo(resp, addr); err != nil {
			s.log.Debug("stun write", "name", rt.cfg.Name, "remote", addr.String(), "err", err.Error())
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
