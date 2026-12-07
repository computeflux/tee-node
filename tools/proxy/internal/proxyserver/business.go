package proxyserver

import (
	"context"
	"encoding/hex"
	"net"
	"strconv"
	"time"

	"github.com/computeflux/nodeproxy/internal/pipe"
	"github.com/computeflux/nodeproxy/internal/protocol"
	"github.com/computeflux/nodeproxy/internal/registry"
	"github.com/libp2p/go-yamux/v5"
)

// handleBusiness 处理一条客户端连接：限流 → GeoIP 地域 → 选节点 →
// 写元数据帧 → 双向盲管道。全程不解析、不解密业务字节。
func (s *Server) handleBusiness(client net.Conn) {
	defer client.Close()
	if tcp, ok := client.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	hostStr, portStr, _ := net.SplitHostPort(client.RemoteAddr().String())
	ip := net.ParseIP(hostStr)
	port, _ := strconv.Atoi(portStr)

	if err := s.lim.tryAccept(hostStr); err != nil {
		s.log.Warn("reject", "client_ip", hostStr, "reason", err.Error())
		return
	}
	defer s.lim.release(hostStr)

	region := s.resolver.RegionFor(ip)

	connID := protocol.NewConnID()
	hexID := hex.EncodeToString(connID[:])

	node, stream := s.dialNode(region, connID)
	if node == nil {
		s.log.Warn("reject", "client_ip", hostStr, "region", region, "reason", "no_healthy_node")
		return
	}

	mf := protocol.MetaFrame{
		ConnID:    connID,
		Timestamp: time.Now(),
		SrcIP:     ip,
		SrcPort:   uint16(port),
		DstIP:     s.publicIP,
		DstPort:   uint16(s.publicPort),
	}
	if err := protocol.WriteMetaFrame(stream, mf); err != nil {
		s.log.Error("write meta frame", "conn", hexID, "node", node.ID, "err", err)
		stream.Close()
		return
	}

	s.log.Info("conn",
		"conn", hexID,
		"client_ip", hostStr,
		"client_port", port,
		"region", region,
		"node", node.ID,
		"fallback", node.Region != region,
	)

	node.IncrConns()
	start := time.Now()
	res := pipe.Bidir(s.ctx, client, stream, s.idleTimeout)
	node.DecrConns()
	stream.Close()

	s.log.Info("conn_close",
		"conn", hexID,
		"node", node.ID,
		"up_bytes", res.A2B, // 客户端 → 节点
		"down_bytes", res.B2A, // 节点 → 客户端
		"dur_ms", time.Since(start).Milliseconds(),
		"idle", res.Idle,
		"err", errString(res.Err),
	)
}

// dialNode 在目标地域选健康节点并开 yamux stream；OpenStream 失败时
// 排除该节点重试（最多 3 次）。返回 nil 表示无可用节点。
func (s *Server) dialNode(region string, connID [16]byte) (*registry.NodeState, *yamux.Stream) {
	exclude := make(map[string]bool)
	for attempt := 0; attempt < 3; attempt++ {
		node := s.reg.Pick(region, s.fallbackCross, exclude)
		if node == nil {
			return nil, nil
		}
		dctx, cancel := context.WithTimeout(s.ctx, s.streamDialTimeout)
		stream, err := node.Session.OpenStream(dctx)
		cancel()
		if err != nil {
			s.log.Warn("open stream failed",
				"conn", hex.EncodeToString(connID[:]),
				"node", node.ID, "attempt", attempt, "err", err)
			exclude[node.ID] = true
			continue
		}
		return node, stream
	}
	return nil, nil
}
