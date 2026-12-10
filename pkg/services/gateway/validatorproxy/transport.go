package validatorproxy

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// newProxyTransport 构造代理转发用 Transport：与 gateway_relay 的上游 Transport
// 同组网络层超时；HTTP/2 全局禁用（与上游行为一致，避免 ALPN 协商差异）。
func newProxyTransport(headerTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 120 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(authority string, c *tls.Conn) http.RoundTripper{},
	}
}
