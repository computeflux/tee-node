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
