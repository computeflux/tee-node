package proxyserver_test

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/computeflux/nodeproxy/internal/proxyserver"
	"github.com/computeflux/nodeproxy/internal/testutil"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestTunnelRegistrationTimeout 验证：完成 mTLS 握手但一直不注册/不开控制流的
// 连接会被 server 在注册超时内主动关闭（防 goroutine/fd 挂死泄漏），
// 以及无客户端证书的连接在 TLS 握手阶段即被拒绝。
func TestTunnelRegistrationTimeout(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"DNS:localhost", "IP:127.0.0.1"}, []string{"node-a"})

	res := &stubResolver{}
	res.set("cn")
	cfg := testServerConfig(certs)
	cfg.Timeouts.RegisterTimeout = "1s"
	srv := startServer(t, cfg, res)

	caPEM, err := os.ReadFile(certs.CAFile)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))

	// ① 合法 agent 证书，握手后保持沉默 → server 应在 ~registerTimeout 后关闭连接。
	// 注意：server 侧是 yamux 端点，握手后会立即收到 yamux 初始帧
	// （session 级 WindowUpdate，12 字节），故循环读到连接被关闭为止。
	agentCert, err := tls.LoadX509KeyPair(certs.Agents["node-a"].CertFile, certs.Agents["node-a"].KeyFile)
	require.NoError(t, err)
	conn, err := tls.Dial("tcp", srv.TunnelAddr(), &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{agentCert},
	})
	require.NoError(t, err) // mTLS 握手本身应成功
	defer conn.Close()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(8*time.Second)))
	start := time.Now()
	buf := make([]byte, 64)
	var lastErr error
	for {
		_, lastErr = conn.Read(buf)
		if lastErr != nil {
			break
		}
	}
	elapsed := time.Since(start)
	t.Logf("tunnel conn closed after %v: %v", elapsed, lastErr)
	require.Error(t, lastErr)                                // EOF / 连接被关闭，而非无限挂起
	require.GreaterOrEqual(t, elapsed, 800*time.Millisecond) // 至少等过注册窗口（1s）
	require.Less(t, elapsed, 4*time.Second)                  // 且远小于客户端 8s 兜底 deadline（未挂死）

	// ② 无客户端证书 → 服务端 RequireAndVerifyClientCert 校验失败。
	// 注意：TLS 1.3 客户端在发出自己的 Finished 后即认为握手完成，tls.Dial
	// 会乐观返回成功；服务端的拒绝（alert + 关闭连接）需在首次读时才被观察
	// 到，故 Dial 成功后必须再读一次。（TLS 1.2 下 tls.Dial 会在握手阶段直接
	// 报错，两种情况都算「无客户端证书被拒绝」。）
	noCert, err := tls.Dial("tcp", srv.TunnelAddr(), &tls.Config{RootCAs: pool})
	if err != nil {
		t.Logf("no-cert tls.Dial failed during handshake: %v", err)
		return
	}
	defer noCert.Close()
	require.NoError(t, noCert.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, rerr := noCert.Read(buf)
	require.Error(t, rerr) // 服务端 alert 或连接被关闭，而非可正常通信
}

// TestConfigResolveValidation 覆盖配置校验分支。
// TestTunnelUDPListenValidation 验证可选的 QUIC(UDP) 隧道口配置：
// 缺省空 = 仅 TCP；合法值通过并保留；非法值报错；YAML 字段名往返。
func TestTunnelUDPListenValidation(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})

	c := testServerConfig(certs)
	require.NoError(t, c.Resolve()) // 缺省空 = 仅 TCP 隧道

	c.TunnelUDPListen = "127.0.0.1:7001"
	require.NoError(t, c.Resolve())
	require.Equal(t, "127.0.0.1:7001", c.TunnelUDPListen)

	// 与 TCP tunnel_listen 同端口号合法（TCP/UDP 是独立 socket）
	c.TunnelUDPListen = c.TunnelListen
	require.NoError(t, c.Resolve())

	c.TunnelUDPListen = ":nope"
	require.Error(t, c.Resolve())

	var c2 proxyserver.Config
	require.NoError(t, yaml.Unmarshal([]byte("tunnel_udp_listen: \":7001\"\n"), &c2))
	require.Equal(t, ":7001", c2.TunnelUDPListen)
}

func TestConfigResolveValidation(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})

	base := testServerConfig(certs)

	ok := base
	require.NoError(t, ok.Resolve())
	require.Equal(t, "cross", ok.Policy.Fallback) // 默认值

	mut := func(f func(*proxyserver.Config)) proxyserver.Config {
		c := base
		f(&c)
		return c
	}

	cases := map[string]func(*proxyserver.Config){
		"missing listen":        func(c *proxyserver.Config) { c.Listen = "" },
		"missing tunnel listen": func(c *proxyserver.Config) { c.TunnelListen = "" },
		"missing public addr":   func(c *proxyserver.Config) { c.PublicAddr = "" },
		"no nodes":              func(c *proxyserver.Config) { c.Nodes = nil },
		"duplicate node id": func(c *proxyserver.Config) {
			c.Nodes = []proxyserver.NodeConfig{{ID: "dup", Region: "cn"}, {ID: "dup", Region: "other"}}
		},
		"node missing region": func(c *proxyserver.Config) {
			c.Nodes = []proxyserver.NodeConfig{{ID: "a"}}
		},
		"bad fallback":   func(c *proxyserver.Config) { c.Policy.Fallback = "bogus" },
		"affinity set":   func(c *proxyserver.Config) { c.Policy.AffinityTTL = 5 },
		"negative limit": func(c *proxyserver.Config) { c.Limits.MaxConnsPerIP = -1 },
		"missing tls ca": func(c *proxyserver.Config) { c.TLS.CA = "" },
		"business tls cert only": func(c *proxyserver.Config) {
			c.BusinessTLS.Cert = "/tmp/x.pem"
		},
		"business tls key only": func(c *proxyserver.Config) {
			c.BusinessTLS.Key = "/tmp/x.key"
		},
		"forward missing listen": func(c *proxyserver.Config) {
			c.PortForwards = []proxyserver.PortForwardConfig{{
				Name: "f", Protocol: "tcp", Node: "node-a", Local: "127.0.0.1:19000",
			}}
		},
		"forward unknown node": func(c *proxyserver.Config) {
			c.PortForwards = []proxyserver.PortForwardConfig{{
				Name: "f", Listen: ":19000", Protocol: "tcp", Node: "nope", Local: "127.0.0.1:19000",
			}}
		},
		"forward missing local": func(c *proxyserver.Config) {
			c.PortForwards = []proxyserver.PortForwardConfig{{
				Name: "f", Listen: ":19000", Protocol: "tcp", Node: "node-a",
			}}
		},
		"forward bad protocol": func(c *proxyserver.Config) {
			c.PortForwards = []proxyserver.PortForwardConfig{{
				Name: "f", Listen: ":19000", Protocol: "sctp",
			}}
		},
		"forward udp bad mode": func(c *proxyserver.Config) {
			c.PortForwards = []proxyserver.PortForwardConfig{{
				Name: "s", Listen: ":19001", Protocol: "udp", Mode: "forward",
			}}
		},
		"forward duplicate name": func(c *proxyserver.Config) {
			c.PortForwards = []proxyserver.PortForwardConfig{
				{Name: "dup", Listen: ":19000", Protocol: "tcp", Node: "node-a", Local: "127.0.0.1:19000"},
				{Name: "dup", Listen: ":19001", Protocol: "udp", Mode: "stun"},
			}
		},
	}
	for name, f := range cases {
		c := mut(f)
		require.Error(t, c.Resolve(), "case %q should fail", name)
	}
}

// TestConfigResolvePortForwards 验证 19000/tcp 与 19001/udp(stun) 配置合法。
func TestConfigResolvePortForwards(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	cfg := testServerConfig(certs)
	cfg.PortForwards = []proxyserver.PortForwardConfig{
		{Name: "local-tunnel", Listen: ":19000", Protocol: "tcp", Node: "node-a", Local: "127.0.0.1:19000"},
		{Name: "stun", Listen: ":19001", Protocol: "udp", Mode: "stun"},
	}
	require.NoError(t, cfg.Resolve())
}

// TestNewRejectsBadPublicAddrPort 验证 public_addr 端口非法时的报错质量
// （修复前：端口越界但可解析时错误信息打印 "<nil>"）。
func TestNewRejectsBadPublicAddrPort(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})

	base := testServerConfig(certs)

	base.PublicAddr = "127.0.0.1:99999"
	_, err := proxyserver.New(base, &stubResolver{}, testLogger())
	require.Error(t, err)
	require.Contains(t, err.Error(), "port")
	require.NotContains(t, err.Error(), "<nil>")

	base.PublicAddr = "127.0.0.1:notaport"
	_, err = proxyserver.New(base, &stubResolver{}, testLogger())
	require.Error(t, err)
}

// TestVHostConfigValidation 覆盖 vhosts 与 business_tls.certs 的校验/归一化分支。
func TestVHostConfigValidation(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a", "node-b"})
	base := testServerConfig(certs)

	// 合法 vhosts + 域名归一化（小写 / 去首尾空白）
	ok := base
	ok.VHosts = []proxyserver.VHostConfig{
		{Domain: " API.Example.com ", Nodes: []string{"node-a"}},
		{Domain: "test-api.example.com", Nodes: []string{"node-b", "node-a"}},
	}
	require.NoError(t, ok.Resolve())
	require.Equal(t, "api.example.com", ok.VHosts[0].Domain)

	mut := func(f func(*proxyserver.Config)) {
		c := base
		f(&c)
		require.Error(t, c.Resolve())
	}
	mut(func(c *proxyserver.Config) {
		c.VHosts = []proxyserver.VHostConfig{{Nodes: []string{"node-a"}}} // 空域名
	})
	mut(func(c *proxyserver.Config) {
		c.VHosts = []proxyserver.VHostConfig{{Domain: "a.com"}, {Domain: "A.COM"}} // 重复（大小写不敏感）
	})
	mut(func(c *proxyserver.Config) {
		c.VHosts = []proxyserver.VHostConfig{{Domain: "a.com"}} // 空 nodes
	})
	mut(func(c *proxyserver.Config) {
		c.VHosts = []proxyserver.VHostConfig{{Domain: "a.com", Nodes: []string{"node-z"}}} // 未知节点
	})
	mut(func(c *proxyserver.Config) {
		c.BusinessTLS = proxyserver.BusinessTLSConfig{
			Cert: certs.ServerCertFile, Key: certs.ServerKeyFile,
			Certs: []proxyserver.CertPairConfig{{Cert: certs.ServerCertFile, Key: certs.ServerKeyFile}},
		} // cert/key 与 certs 互斥
	})
	mut(func(c *proxyserver.Config) {
		c.BusinessTLS = proxyserver.BusinessTLSConfig{
			Certs: []proxyserver.CertPairConfig{{Cert: certs.ServerCertFile}}, // 缺 key
		}
	})

	// 合法多证书池
	good := base
	good.BusinessTLS = proxyserver.BusinessTLSConfig{Certs: []proxyserver.CertPairConfig{
		{Cert: certs.ServerCertFile, Key: certs.ServerKeyFile},
		{Cert: certs.ServerCertFile, Key: certs.ServerKeyFile},
	}}
	require.NoError(t, good.Resolve())
}

// TestListenExtraConfigValidation 覆盖 listen_extra 的校验分支。
func TestListenExtraConfigValidation(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})
	base := testServerConfig(certs)

	ok := base
	ok.ListenExtra = []string{"127.0.0.1:8443", ":9443"}
	require.NoError(t, ok.Resolve())

	bad := func(f func(*proxyserver.Config)) {
		c := base
		f(&c)
		require.Error(t, c.Resolve())
	}
	bad(func(c *proxyserver.Config) { c.ListenExtra = []string{c.Listen} }) // 与 listen 重复
	bad(func(c *proxyserver.Config) {
		c.ListenExtra = []string{"127.0.0.1:8443", "127.0.0.1:8443"} // 彼此重复
	})
	bad(func(c *proxyserver.Config) { c.ListenExtra = []string{"notanaddr"} })
	bad(func(c *proxyserver.Config) { c.ListenExtra = []string{"127.0.0.1:99999"} })
}

// TestConfigYAMLRoundTrip 用真实 YAML 文本验证 server.yaml 的 vhosts / listen_extra /
// business_tls.certs 字段能被 yaml.v3 正确解析进 Config 并通过 Resolve——防部署脚本
// 渲染结果与 Go 结构体 tag 脱节（如 vhost 条目误挂到 nodes 列表下）。
func TestConfigYAMLRoundTrip(t *testing.T) {
	dir := t.TempDir()
	certs := testutil.WriteCerts(t, dir, []string{"IP:127.0.0.1"}, []string{"node-a"})

	text := fmt.Sprintf(`
listen: "127.0.0.1:8443"
listen_extra:
  - ":443"
tunnel_listen: "127.0.0.1:7000"
public_addr: "api.example.com:8443"
business_tls:
  certs:
    - { cert: %s, key: %s }
    - { cert: %s, key: %s }
geoip:
  mode: cidr
policy:
  fallback: cross
nodes:
  - { id: node-a, region: cn }
  - { id: node-b, region: cn }

vhosts:
  - domain: api.example.com
    nodes: [node-a]
  - domain: test-api.example.com
    nodes: [node-b]

tls:
  ca:   %s
  cert: %s
  key:  %s
`, certs.ServerCertFile, certs.ServerKeyFile,
		certs.ServerCertFile, certs.ServerKeyFile,
		certs.CAFile, certs.ServerCertFile, certs.ServerKeyFile)

	var c proxyserver.Config
	require.NoError(t, yaml.Unmarshal([]byte(text), &c))
	require.NoError(t, c.Resolve())
	require.Equal(t, []string{":443"}, c.ListenExtra)
	require.Len(t, c.VHosts, 2)
	require.Equal(t, "api.example.com", c.VHosts[0].Domain)
	require.Equal(t, []string{"node-a"}, c.VHosts[0].Nodes)
	// 一域名一 agent：第二域名的流量去第二节点
	require.Equal(t, "test-api.example.com", c.VHosts[1].Domain)
	require.Equal(t, []string{"node-b"}, c.VHosts[1].Nodes)
	require.Len(t, c.BusinessTLS.Certs, 2)
}
