package geo

import (
	"fmt"
	"net"

	"github.com/oschwald/geoip2-golang"
)

// geoip2Resolver 用 MaxMind GeoLite2-Country 做国家级判定：CN → cnRegion，
// 其余（含查询失败/无记录/私有地址）→ defaultRegion。
type geoip2Resolver struct {
	db  *geoip2.Reader
	cn  string
	def string
}

func newGeoIP2(cfg Config) (*geoip2Resolver, error) {
	if cfg.DB == "" {
		return nil, fmt.Errorf("geo: geoip2 mode requires db path (server.yaml geoip.db)")
	}
	db, err := geoip2.Open(cfg.DB)
	if err != nil {
		return nil, fmt.Errorf("geo: open GeoLite2 db %s: %w（GeoLite2-Country.mmdb 需从 MaxMind 下载，见 design.md §7.3）", cfg.DB, err)
	}
	return &geoip2Resolver{db: db, cn: cfg.CNRegion, def: cfg.DefaultRegion}, nil
}

func (r *geoip2Resolver) RegionFor(ip net.IP) string {
	if ip == nil {
		return r.def
	}
	rec, err := r.db.Country(ip)
	if err != nil || rec == nil || rec.Country.IsoCode == "" {
		return r.def
	}
	if rec.Country.IsoCode == "CN" {
		return r.cn
	}
	return r.def
}

func (r *geoip2Resolver) Close() error   { return r.db.Close() }
func (r *geoip2Resolver) String() string { return "geoip2(cn=" + r.cn + ",default=" + r.def + ")" }
