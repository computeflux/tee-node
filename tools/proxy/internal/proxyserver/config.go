package proxyserver

import (
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/computeflux/nodeproxy/internal/geo"
)

// NodeConfig server.yaml nodes[] 条目：nodeID → 地域的权威映射。
type NodeConfig struct {
	ID     string `yaml:"id"`
	Region string `yaml:"region"`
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
	Listen       string              `yaml:"listen"`
	TunnelListen string              `yaml:"tunnel_listen"`
	PublicAddr   string              `yaml:"public_addr"`
	GeoIP        geo.Config          `yaml:"geoip"`
	Policy       PolicyConfig        `yaml:"policy"`
	Limits       LimitsConfig        `yaml:"limits"`
	Nodes        []NodeConfig        `yaml:"nodes"`
	PortForwards []PortForwardConfig `yaml:"port_forwards"`
	TLS          TLSConfig           `yaml:"tls"`
	BusinessTLS  BusinessTLSConfig   `yaml:"business_tls"`
	Timeouts     TimeoutsConfig      `yaml:"timeouts"`
}

// Resolve 应用默认值并校验；就地修改 cfg。
func (c *Config) Resolve() error {
	if c.Listen == "" {
		return errors.New("listen is required")
	}
	if c.TunnelListen == "" {
		return errors.New("tunnel_listen is required")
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
	if (c.BusinessTLS.Cert == "") != (c.BusinessTLS.Key == "") {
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
