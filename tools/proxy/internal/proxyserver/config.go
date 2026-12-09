package proxyserver

import (
	"errors"
	"fmt"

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

// TimeoutsConfig 各超时（字符串 duration，空值走默认）。
type TimeoutsConfig struct {
	RegisterTimeout   string `yaml:"register_timeout"`
	HeartbeatTimeout  string `yaml:"heartbeat_timeout"`
	StreamDialTimeout string `yaml:"stream_dial_timeout"`
	WatchdogInterval  string `yaml:"watchdog_interval"`
}

// Config 对应 server.yaml。
type Config struct {
	Listen       string            `yaml:"listen"`
	TunnelListen string            `yaml:"tunnel_listen"`
	PublicAddr   string            `yaml:"public_addr"`
	GeoIP        geo.Config        `yaml:"geoip"`
	Policy       PolicyConfig      `yaml:"policy"`
	Limits       LimitsConfig      `yaml:"limits"`
	Nodes        []NodeConfig      `yaml:"nodes"`
	TLS          TLSConfig         `yaml:"tls"`
	BusinessTLS  BusinessTLSConfig `yaml:"business_tls"`
	Timeouts     TimeoutsConfig    `yaml:"timeouts"`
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
