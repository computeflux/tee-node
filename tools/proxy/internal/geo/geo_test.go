package geo

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCIDRResolver(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "cn.cidrs")
	content := "# comment\n\n1.0.1.0/24\n14.103.0.0/16\n127.0.0.0/8\n::1/128\n"
	require.NoError(t, os.WriteFile(list, []byte(content), 0o644))

	r, err := New(Config{Mode: "cidr", CIDRList: list, CNRegion: "cn", DefaultRegion: "other"})
	require.NoError(t, err)
	defer r.Close()

	require.Equal(t, "cn", r.RegionFor(net.ParseIP("1.0.1.5")))
	require.Equal(t, "cn", r.RegionFor(net.ParseIP("14.103.255.255")))
	require.Equal(t, "cn", r.RegionFor(net.ParseIP("127.0.0.1")))
	require.Equal(t, "cn", r.RegionFor(net.ParseIP("::1")))
	// 列表外 → default
	require.Equal(t, "other", r.RegionFor(net.ParseIP("8.8.8.8")))
	require.Equal(t, "other", r.RegionFor(nil))
	require.Contains(t, r.String(), "cidr(")
}

func TestCIDRResolverBadLine(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "bad.cidrs")
	require.NoError(t, os.WriteFile(list, []byte("garbage-line\n"), 0o644))

	_, err := New(Config{Mode: "cidr", CIDRList: list})
	require.Error(t, err) // 解析失败必须报错而不是静默全落 default
}

func TestCIDRResolverEmptyFile(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "empty.cidrs")
	require.NoError(t, os.WriteFile(list, []byte("# only comments\n"), 0o644))

	_, err := New(Config{Mode: "cidr", CIDRList: list})
	require.Error(t, err)
}

func TestGeoIP2MissingDB(t *testing.T) {
	_, err := New(Config{Mode: "geoip2", DB: filepath.Join(t.TempDir(), "nonexistent.mmdb")})
	require.Error(t, err)
}

func TestUnknownMode(t *testing.T) {
	_, err := New(Config{Mode: "xxx"})
	require.Error(t, err)
}

func TestDefaults(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "cn.cidrs")
	require.NoError(t, os.WriteFile(list, []byte("1.0.0.0/8\n"), 0o644))

	r, err := New(Config{Mode: "cidr", CIDRList: list}) // 不给 cn/default region
	require.NoError(t, err)
	defer r.Close()
	require.Equal(t, "cn", r.RegionFor(net.ParseIP("1.2.3.4")))
	require.Equal(t, "other", r.RegionFor(net.ParseIP("9.9.9.9")))
}
