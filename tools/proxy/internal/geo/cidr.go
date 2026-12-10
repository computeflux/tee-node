package geo

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strings"
)

// cidrResolver 用静态 CN CIDR 列表判定地域；仅供开发/测试或零依赖兜底。
// 列表只读、并发安全。
type cidrResolver struct {
	nets []*net.IPNet
	cn   string
	def  string
}

func newCIDR(cfg Config) (*cidrResolver, error) {
	if cfg.CIDRList == "" {
		return nil, fmt.Errorf("geo: cidr mode requires cidr_list path (server.yaml geoip.cidr_list)")
	}
	f, err := os.Open(cfg.CIDRList)
	if err != nil {
		return nil, fmt.Errorf("geo: open cidr list: %w", err)
	}
	defer f.Close()

	r := &cidrResolver{cn: cfg.CNRegion, def: cfg.DefaultRegion}
	sc := bufio.NewScanner(f)
	for lineno := 1; sc.Scan(); lineno++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		_, n, err := net.ParseCIDR(line)
		if err != nil {
			return nil, fmt.Errorf("geo: cidr list %s:%d: %w", cfg.CIDRList, lineno, err)
		}
		r.nets = append(r.nets, n)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(r.nets) == 0 {
		return nil, fmt.Errorf("geo: cidr list %s is empty", cfg.CIDRList)
	}
	return r, nil
}

func (r *cidrResolver) RegionFor(ip net.IP) string {
	for _, n := range r.nets {
		if n.Contains(ip) {
			return r.cn
		}
	}
	return r.def
}

func (r *cidrResolver) Close() error { return nil }
func (r *cidrResolver) String() string {
	return fmt.Sprintf("cidr(%d nets,cn=%s,default=%s)", len(r.nets), r.cn, r.def)
}
