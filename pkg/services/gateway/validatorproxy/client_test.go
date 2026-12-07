package validatorproxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/computeflux/tee-provider/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildForward_PassesMethodHeadersBody(t *testing.T) {
	t.Setenv("VALIDATOR_PROXY_URLS", "https://validator.example.com")

	c := NewClient(0)
	orig, err := http.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4"}`))
	require.NoError(t, err)
	orig.Header.Set("Authorization", "Bearer tee_test_key")
	orig.Header.Set("Content-Type", "application/json")

	fwd, err := c.BuildForward(orig, []byte(`{"model":"gpt-4"}`))
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, fwd.Method)
	assert.Equal(t, "https://validator.example.com"+DefaultProxyPath, fwd.URL.String())
	assert.Equal(t, "Bearer tee_test_key", fwd.Header.Get("Authorization"))
	assert.Equal(t, "application/json", fwd.Header.Get("Content-Type"))
}

func TestBuildForward_EnvOverrideWins(t *testing.T) {
	t.Setenv("VALIDATOR_PROXY_URLS", "http://127.0.0.1:9999,http://backup:1")

	c := NewClient(0)
	orig, _ := http.NewRequest(http.MethodPost, "/v1/models", nil)

	fwd, err := c.BuildForward(orig, nil)
	require.NoError(t, err)
	// 取第一个非空 URL
	assert.Equal(t, "http://127.0.0.1:9999"+DefaultProxyPath, fwd.URL.String())
}

func TestBuildForward_NoMainChainNoEnv(t *testing.T) {
	t.Setenv("VALIDATOR_PROXY_URLS", "")

	c := NewClient(0)
	orig, _ := http.NewRequest(http.MethodPost, "/v1/models", nil)

	_, err := c.BuildForward(orig, nil)
	assert.Error(t, err, "no env + no main chain should fail")
}

func TestForward_EndToEnd(t *testing.T) {
	// mock 验证者：回显请求 path + header + body
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		gotBody = string(buf)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	t.Setenv("VALIDATOR_PROXY_URLS", srv.URL)

	c := NewClient(0)
	orig, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4"}`))
	orig.Header.Set("Authorization", "Bearer tee_key_123")

	resp, err := c.Forward(orig.Context(), orig, false)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, DefaultProxyPath, gotPath)
	assert.Equal(t, "Bearer tee_key_123", gotAuth)
	assert.Equal(t, `{"model":"gpt-4"}`, gotBody)
}

func TestGetGlobal_DefaultNil(t *testing.T) {
	// 未注入时为 nil（调用方据此判断是否接管）
	assert.Nil(t, GetGlobal())
}

// 确保 util.GetEnv 行为符合预期（环境覆盖路径依赖它）。
func TestEnvHelper(t *testing.T) {
	t.Setenv("VP_TEST_KEY", "val")
	assert.Equal(t, "val", util.GetEnv("VP_TEST_KEY", ""))
	assert.Equal(t, "dflt", util.GetEnv("VP_TEST_MISSING", "dflt"))
}
