// Package geo 把客户端 IP 映射为地域标签（cn / other / 自定义）。
// 生产用 GeoLite2（mmdb），开发/测试可用静态 CN CIDR 列表兜底。
package geo

import (
	"fmt"
	"net"
)

// Resolver 把 IP 映射为地域标签。实现必须并发安全，
// 且永不返回空串（查询失败/未知 IP 一律落 DefaultRegion）。
type Resolver interface {
	RegionFor(ip net.IP) string
	Close() error
	String() string
}

// Config 对应 server.yaml 的 geoip 段。
type Config struct {
	// Mode: "geoip2"（GeoLite2 mmdb，生产推荐）或 "cidr"（CN CIDR 列表，开发/测试）。
	Mode          string `yaml:"mode"`
	DB            string `yaml:"db"`
	CIDRList      string `yaml:"cidr_list"`
	CNRegion      string `yaml:"cn_region"`
	DefaultRegion string `yaml:"default_region"`
}

func (c *Config) setDefaults() {
	if c.Mode == "" {
		c.Mode = "geoip2"
	}
	if c.CNRegion == "" {
		c.CNRegion = "cn"
	}
	if c.DefaultRegion == "" {
		c.DefaultRegion = "other"
	}
}

// New 按配置构建 Resolver。
func New(cfg Config) (Resolver, error) {
	cfg.setDefaults()
	switch cfg.Mode {
	case "geoip2":
		return newGeoIP2(cfg)
	case "cidr":
		return newCIDR(cfg)
	default:
		return nil, fmt.Errorf("geo: unknown mode %q (want geoip2|cidr)", cfg.Mode)
	}
}
