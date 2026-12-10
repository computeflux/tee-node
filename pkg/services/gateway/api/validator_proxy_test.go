package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/computeflux/tee-provider/pkg/services/gateway/validatorproxy"
	"github.com/stretchr/testify/assert"
)

// ctxAlias 避免测试里重复写 context.Context（与生产代码签名一致）。
type ctxAlias = context.Context

func TestProxyRelayToValidator_ValidatorNodeNotProxied(t *testing.T) {
	// 验证者（有解析钩子）→ 不接管
	scheduler.SetEndpointKeyResolver(func(ctx ctxAlias, ep *scheduler.Endpoint) error { return nil })
	defer scheduler.SetEndpointKeyResolver(nil)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	assert.False(t, proxyRelayToValidator(w, r, []byte(`{}`), false))
}

func TestProxyRelayToValidator_NoProxyClientNotProxied(t *testing.T) {
	// 无钩子 + 无代理客户端 → 不接管（scheduler 后续 fail-closed）
	scheduler.SetEndpointKeyResolver(nil)
	validatorproxy.SetGlobal(nil)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	assert.False(t, proxyRelayToValidator(w, r, []byte(`{}`), false))
}

func TestProxyRelayToValidator_ProxiesWhenNonValidator(t *testing.T) {
	// 无钩子 + 有代理客户端 → 接管并代理
	scheduler.SetEndpointKeyResolver(nil)

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"proxied":true}`))
	}))
	defer srv.Close()

	t.Setenv("VALIDATOR_PROXY_URLS", srv.URL)
	validatorproxy.SetGlobal(validatorproxy.NewClient(0))
	defer validatorproxy.SetGlobal(nil)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer tee_key")

	taken := proxyRelayToValidator(w, r, []byte(`{"model":"gpt-4"}`), false)
	assert.True(t, taken, "non-validator with proxy client should take over")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, validatorproxy.DefaultProxyPath, gotPath)
	assert.Contains(t, w.Body.String(), "proxied")
}

func TestProxyRelayToValidator_ProxyErrorWritesBadGateway(t *testing.T) {
	scheduler.SetEndpointKeyResolver(nil)

	// 指向一个立即关闭的服务器 → Forward 失败
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // 立即关闭，连接被拒

	t.Setenv("VALIDATOR_PROXY_URLS", url)
	validatorproxy.SetGlobal(validatorproxy.NewClient(0))
	defer validatorproxy.SetGlobal(nil)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	taken := proxyRelayToValidator(w, r, []byte(`{}`), false)
	assert.True(t, taken)
	assert.Equal(t, http.StatusBadGateway, w.Code)
}
