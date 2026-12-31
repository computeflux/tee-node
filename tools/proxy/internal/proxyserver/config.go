package proxyserver

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/computeflux/nodeproxy/internal/geo"
)

// NodeConfig server.yaml nodes[] 条目：nodeID → 地域的权威映射。
type NodeConfig struct {
	ID     string `yaml:"id"`
	Region string `yaml:"region"`
}

// VHostConfig server.yaml vhosts[] 条目：请求域名 → 可选节点白名单的权威映射。
// Host 精确命中时优先于 GeoIP 路由，且跨地域兜底同样限制在该域名的节点内
// （域名之间互不兜底）；未命中任何 vhost 的请求走原有全局 GeoIP 路由。
type VHostConfig struct {
	Domain string   `yaml:"domain"` // 精确域名（小写、不含端口；Resolve 会归一化大小写/首尾空白）
	Nodes  []string `yaml:"nodes"`  // 该域名可选的节点 ID（必须出现在 nodes[] 中）
}

// PolicyConfig 分流策略。
type PolicyConfig struct {
	// Fallback: 地域内无健康节点时 "cross"（跨地域兜底）或 "reject"（拒绝）。
	Fallback string `yaml:"fallback"`
	// AffinityTTL 预留（MVP 未实现，>0 会报错而非静默无效）。
	AffinityTTL int `yaml:"affinity_ttl"`
}

// LimitsConfig 入口防护。
type LimitsConfig struct {
	MaxConnsPerIP       int    `yaml:"max_conns_per_ip"`
	NewConnsPerIPPerSec int    `yaml:"new_conns_per_ip_per_sec"`
	MaxConnsTotal       int    `yaml:"max_conns_total"`
	IdleTimeout         string `yaml:"idle_timeout"` // 双向都无字节的收割时长
}

// TLSConfig agent 隧道 mTLS 材料（内部 CA 由 deploy/ca-init.sh 生成）。
type TLSConfig struct {
	CA   string `yaml:"ca"`
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// BusinessTLSConfig 业务口 TLS 终结（可选，独立于隧道 mTLS）。
// cert+key 同时给出时，客户端→VPS 段在业务口加密（TLS 握手只在客户端↔VPS
// 之间完成，不再端到端穿越隧道）；留空则业务口服务明文 HTTP。
type BusinessTLSConfig struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
	// Certs 多证书池（一个域名一对证书；Go TLS 栈按 SNI 自动选择，
	// 无 SNI/未命中时用第一对）。与 cert/key 互斥。
	Certs []CertPairConfig `yaml:"certs"`
}

// CertPairConfig 业务口多证书池中的一对 cert/key。
type CertPairConfig struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// PortForwardConfig 公网端口转发配置：
//   - protocol=tcp：监听公网 TCP，经既有 mTLS/yamux agent 隧道盲转到指定
//     节点的本机地址 local（node 必须在 nodes[] 中）。用于 token-client ↔
//     tee-node local_tunnel（:19000）。
//   - protocol=udp + mode=stun：proxy-server 直接作为 STUN-lite 反射服务
//     （返回观察到的客户端源地址，:19001/udp 打洞用）。不转发到节点：
//     经隧道转发后节点只能看到 VPS/agent 地址，无法用于 NAT 穿透。
type PortForwardConfig struct {
	Name     string `yaml:"name"`
	Listen   string `yaml:"listen"`
	Protocol string `yaml:"protocol"` // tcp | udp
	Mode     string `yaml:"mode"`     // udp 专用: stun
	Node     string `yaml:"node"`     // tcp 转发目标节点 id
	Local    string `yaml:"local"`    // tcp 转发的节点本机目标 host:port
}

// TimeoutsConfig 各超时（字符串 duration，空值走默认）。
type TimeoutsConfig struct {
	RegisterTimeout   string `yaml:"register_timeout"`
	HeartbeatTimeout  string `yaml:"heartbeat_timeout"`
	StreamDialTimeout string `yaml:"stream_dial_timeout"`
	WatchdogInterval  string `yaml:"watchdog_interval"`
}

// Config 对应 server.yaml。
type Config struct {
	Listen string `yaml:"listen"`
	// ListenExtra 额外的业务口监听（如 [":443"]）：多域名/多端口共用同一套
	// L7 路由、vhosts 与证书池；与 listen 同样做 TLS 终结。缺省空 = 单监听。
	ListenExtra []string `yaml:"listen_extra"`
	// TunnelListen agent 隧道口（TCP + mTLS + yamux）。
	TunnelListen string `yaml:"tunnel_listen"`
	// TunnelUDPListen 可选：QUIC(UDP) 隧道口。配置后在 tunnel_listen（TCP）之外
	// 同时监听 UDP 上的 QUIC 隧道（同一套 mTLS 材料）；agent 侧由 NP_SERVER_URLS
	// 的 scheme 选择信道（quic://host:port）。可与 tunnel_listen 同端口号
	// （TCP/UDP 是独立 socket，不冲突）。缺省空 = 仅 TCP。
	TunnelUDPListen string              `yaml:"tunnel_udp_listen"`
	PublicAddr      string              `yaml:"public_addr"`
	GeoIP           geo.Config          `yaml:"geoip"`
	Policy          PolicyConfig        `yaml:"policy"`
	Limits          LimitsConfig        `yaml:"limits"`
	Nodes           []NodeConfig        `yaml:"nodes"`
	VHosts          []VHostConfig       `yaml:"vhosts"`
	PortForwards    []PortForwardConfig `yaml:"port_forwards"`
	TLS             TLSConfig           `yaml:"tls"`
	BusinessTLS     BusinessTLSConfig   `yaml:"business_tls"`
	Timeouts        TimeoutsConfig      `yaml:"timeouts"`
}

// Resolve 应用默认值并校验；就地修改 cfg。
func (c *Config) Resolve() error {
	if c.Listen == "" {
		return errors.New("listen is required")
	}
	// listen_extra：格式校验 + 与 listen/彼此去重（字符串级；绑定冲突由 net.Listen fail-fast 兜底）
	seenListen := map[string]bool{c.Listen: true}
	for i, addr := range c.ListenExtra {
		if err := validateListenAddr(addr); err != nil {
			return fmt.Errorf("listen_extra[%d] %q: %w", i, addr, err)
		}
		if seenListen[addr] {
			return fmt.Errorf("listen_extra[%d]: duplicate listen address %q", i, addr)
		}
		seenListen[addr] = true
	}
	if c.TunnelListen == "" {
		return errors.New("tunnel_listen is required")
	}
	if c.TunnelUDPListen != "" {
		if err := validateListenAddr(c.TunnelUDPListen); err != nil {
			return fmt.Errorf("tunnel_udp_listen %q: %w", c.TunnelUDPListen, err)
		}
	}
	if c.PublicAddr == "" {
		return errors.New("public_addr is required")
	}
	if len(c.Nodes) == 0 {
		return errors.New("at least one node is required")
	}
	seen := make(map[string]bool, len(c.Nodes))
	for _, n := range c.Nodes {
		if n.ID == "" || n.Region == "" {
			return fmt.Errorf("node %q: id and region are required", n.ID)
		}
		if seen[n.ID] {
			return fmt.Errorf("duplicate node id %q", n.ID)
		}
		seen[n.ID] = true
	}
	vhostSeen := make(map[string]bool, len(c.VHosts))
	for i := range c.VHosts {
		v := &c.VHosts[i]
		v.Domain = strings.ToLower(strings.TrimSpace(v.Domain))
		if v.Domain == "" {
			return fmt.Errorf("vhosts[%d]: domain is required", i)
		}
		if vhostSeen[v.Domain] {
			return fmt.Errorf("duplicate vhost domain %q", v.Domain)
		}
		vhostSeen[v.Domain] = true
		if len(v.Nodes) == 0 {
			return fmt.Errorf("vhosts[%q]: nodes is required（全节点兜底请不配置该 vhost）", v.Domain)
		}
		for _, id := range v.Nodes {
			if !seen[id] {
				return fmt.Errorf("vhosts[%q]: unknown node %q", v.Domain, id)
			}
		}
	}
	forwardNames := make(map[string]bool, len(c.PortForwards))
	for i := range c.PortForwards {
		pf := &c.PortForwards[i]
		if pf.Protocol == "" {
			pf.Protocol = "tcp"
		}
		if pf.Name == "" {
			pf.Name = pf.Listen
		}
		if pf.Name == "" {
			return fmt.Errorf("port_forwards[%d]: listen is required", i)
		}
		if forwardNames[pf.Name] {
			return fmt.Errorf("duplicate port forward name %q", pf.Name)
		}
		forwardNames[pf.Name] = true
		if err := validateListenAddr(pf.Listen); err != nil {
			return fmt.Errorf("port_forwards[%q]: listen %q: %w", pf.Name, pf.Listen, err)
		}
		switch pf.Protocol {
		case "tcp":
			if pf.Mode != "" {
				return fmt.Errorf("port_forwards[%q]: mode is only valid for udp", pf.Name)
			}
			if pf.Node == "" {
				return fmt.Errorf("port_forwards[%q]: node is required for tcp forward", pf.Name)
			}
			if !seen[pf.Node] {
				return fmt.Errorf("port_forwards[%q]: unknown node %q", pf.Name, pf.Node)
			}
			if err := validateTargetAddr(pf.Local); err != nil {
				return fmt.Errorf("port_forwards[%q]: local %q: %w", pf.Name, pf.Local, err)
			}
		case "udp":
			if pf.Mode != "stun" {
				return fmt.Errorf("port_forwards[%q]: udp forward only supports mode=stun, got %q", pf.Name, pf.Mode)
			}
			if pf.Node != "" || pf.Local != "" {
				return fmt.Errorf("port_forwards[%q]: mode=stun does not use node/local", pf.Name)
			}
		default:
			return fmt.Errorf("port_forwards[%q]: protocol must be tcp|udp, got %q", pf.Name, pf.Protocol)
		}
	}
	if c.Policy.Fallback == "" {
		c.Policy.Fallback = "cross"
	}
	if c.Policy.Fallback != "cross" && c.Policy.Fallback != "reject" {
		return fmt.Errorf("policy.fallback must be cross|reject, got %q", c.Policy.Fallback)
	}
	if c.Policy.AffinityTTL != 0 {
		return errors.New("policy.affinity_ttl is not implemented yet (keep 0)")
	}
	for _, l := range []int{c.Limits.MaxConnsPerIP, c.Limits.NewConnsPerIPPerSec, c.Limits.MaxConnsTotal} {
		if l < 0 {
			return errors.New("limits must be >= 0")
		}
	}
	if c.TLS.CA == "" || c.TLS.Cert == "" || c.TLS.Key == "" {
		return errors.New("tls.ca / tls.cert / tls.key are required")
	}
	if len(c.BusinessTLS.Certs) > 0 {
		if c.BusinessTLS.Cert != "" || c.BusinessTLS.Key != "" {
			return errors.New("business_tls.cert/key and business_tls.certs are mutually exclusive")
		}
		for i, cp := range c.BusinessTLS.Certs {
			if (cp.Cert == "") != (cp.Key == "") {
				return fmt.Errorf("business_tls.certs[%d]: cert and key must be set together", i)
			}
		}
	} else if (c.BusinessTLS.Cert == "") != (c.BusinessTLS.Key == "") {
		return errors.New("business_tls.cert and business_tls.key must be set together")
	}
	return nil
}

func validateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	_ = host // listen 允许 ":19000" / "0.0.0.0:19000"
	if port == "" {
		return errors.New("port is required")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

func validateTargetAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" {
		return errors.New("host is required")
	}
	if port == "" {
		return errors.New("port is required")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}
