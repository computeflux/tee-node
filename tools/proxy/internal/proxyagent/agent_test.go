package proxyagent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfigResolveValidation(t *testing.T) {
	base := func() Config {
		return Config{
			ServerURLs:  []string{"127.0.0.1:7000"},
			NodeID:      "node-a",
			LocalTarget: "127.0.0.1:61000",
			CertFile:    "/nonexistent/c.pem", // Resolve 不读文件，仅校验非空
			KeyFile:     "/nonexistent/k.pem",
			CAFile:      "/nonexistent/ca.pem",
		}
	}

	c := base()
	require.NoError(t, c.Resolve())
	require.Equal(t, 15*time.Second, c.HeartbeatInterval) // 默认值
	require.Equal(t, 10*time.Minute, c.IdleTimeout)

	mut := func(f func(*Config)) Config {
		x := base()
		f(&x)
		return x
	}

	cases := map[string]func(*Config){
		"no server urls":  func(c *Config) { c.ServerURLs = nil },
		"url no port":     func(c *Config) { c.ServerURLs = []string{"no-port"} },
		"url bad port":    func(c *Config) { c.ServerURLs = []string{"host:abc"} },
		"url port range":  func(c *Config) { c.ServerURLs = []string{"host:99999"} },
		"no node id":      func(c *Config) { c.NodeID = "" },
		"no local target": func(c *Config) { c.LocalTarget = "" },
		"no cert files":   func(c *Config) { c.CertFile = "" },
		"bad forward target": func(c *Config) {
			c.AllowedForwardTargets = []string{"no-port"}
		},
	}
	for name, f := range cases {
		c := mut(f)
		require.Error(t, c.Resolve(), "case %q should fail", name)
	}
}

func TestSplitServerURL(t *testing.T) {
	okCases := []struct{ in, transport, addr string }{
		{"127.0.0.1:7000", "tcp", "127.0.0.1:7000"}, // 旧格式默认 TCP
		{"tcp://host.example:7000", "tcp", "host.example:7000"},
		{"quic://47.82.181.251:7000", "quic", "47.82.181.251:7000"},
		{"udp://[::1]:443", "quic", "[::1]:443"}, // udp:// 是 quic 别名
	}
	for _, c := range okCases {
		tr, addr, err := splitServerURL(c.in)
		require.NoError(t, err, c.in)
		require.Equal(t, c.transport, tr, c.in)
		require.Equal(t, c.addr, addr, c.in)
	}

	badCases := []string{"", "no-port", "host:abc", "host:99999", "quic://noport", "quic://host:abc", "http://h:1"}
	for _, u := range badCases {
		_, _, err := splitServerURL(u)
		require.Error(t, err, u)
	}
}

func TestConfigResolveWithTransportSchemes(t *testing.T) {
	c := Config{
		// 多信道混用互备：QUIC 优先，TCP 兜底
		ServerURLs:  []string{"quic://127.0.0.1:7000", "tcp://127.0.0.2:7001", "127.0.0.3:7002"},
		NodeID:      "node-a",
		LocalTarget: "127.0.0.1:61000",
		CertFile:    "/nonexistent/c.pem",
		KeyFile:     "/nonexistent/k.pem",
		CAFile:      "/nonexistent/ca.pem",
	}
	require.NoError(t, c.Resolve())
}

func TestValidateForwardTarget(t *testing.T) {
	for _, target := range []string{"127.0.0.1:19000", "localhost:19000", "[::1]:19000"} {
		require.NoError(t, validateForwardTarget(target, nil), target)
	}
	require.Error(t, validateForwardTarget("10.0.0.5:19000", nil))
	require.NoError(t, validateForwardTarget("10.0.0.5:19000", []string{"10.0.0.5:19000"}))
	require.Error(t, validateForwardTarget("127.0.0.1:notaport", nil))
	require.Error(t, validateForwardTarget("127.0.0.1", nil))
}

func TestBackoffWithJitter(t *testing.T) {
	for i := 0; i < 100; i++ {
		d := backoffWithJitter(2 * time.Second)
		require.GreaterOrEqual(t, d, 2*time.Second)
		require.Less(t, d, 3*time.Second) // 2s + [0, 1s) jitter
	}
	require.Equal(t, time.Duration(0), backoffWithJitter(0))
	require.Equal(t, time.Duration(0), backoffWithJitter(-time.Second))
}
