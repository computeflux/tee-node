package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/indexer"
	adaptor "github.com/computeflux/tee-provider/pkg/services/gateway/adaptor"
	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	types "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	cstore "github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── helpers ────────────────────────────────────────────────

func setupMockFns(t *testing.T) func() {
	// Save all mockable function pointers and restore on cleanup
	old := map[string]any{
		"findTokenCachedFn":  findTokenCachedFn,
		"getBridgeFn":        getBridgeFn,
		"gatewayGetCreditFn": gatewayGetCreditFn,
		"recordUsageAsyncFn": recordUsageAsyncFn,
	}

	// Reset global state
	providerMetrics = make(map[uint64]*providerMetric)
	indexer.SetGlobal(nil)

	return func() {
		findTokenCachedFn = old["findTokenCachedFn"].(func(string) *types.GatewayTokenInfo)
		getBridgeFn = old["getBridgeFn"].(func() *teechain.TeeChain)
		gatewayGetCreditFn = old["gatewayGetCreditFn"].(func(*teechain.TeeChain, chaintypes.UniAddr) (int64, error))
		recordUsageAsyncFn = old["recordUsageAsyncFn"].(func(chaintypes.UniAddr, uint64, *cgateway.ModelInfoWithID, uint64, uint64, uint64, uint64))
		scheduler.ResetGlobal()
	}
}

func makeTestToken(active bool) *types.GatewayTokenInfo {
	return &types.GatewayTokenInfo{
		ID:       1,
		Owner:    "test-owner",
		Addr:     cstore.UniAddr{T: 0, V: []byte{0xab, 0xcd}},
		Key:      "test-key",
		IsActive: active,
	}
}

func requestWithToken(token *types.GatewayTokenInfo, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	if token != nil {
		req.Header.Set("Authorization", "Bearer "+token.Key)
		req = req.WithContext(context.WithValue(req.Context(), ctxToken, token))
	}
	return req
}

// ── fake scheduler plumbing ────────────────────────────────

// fakeAdaptor 实现 scheduler.ProviderClient，回放预置的上游响应，
// 并记录收到的 body / 是否流式 / ctx 中的上游会话标识，供断言。
type fakeAdaptor struct {
	respBody           string
	respStatus         int
	gotBody            []byte
	gotPath            string
	gotStream          bool
	gotUpstreamSession string
}

func (f *fakeAdaptor) Do(ctx context.Context, ep *scheduler.Endpoint, body []byte) ([]byte, error) {
	sendBody, upstreamPath, err := scheduler.ResolveRequest(ctx, ep, body)
	if err != nil {
		return nil, &scheduler.UpstreamError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	f.gotBody = sendBody
	f.gotPath = upstreamPath
	f.gotStream = false
	f.gotUpstreamSession = adaptor.UpstreamSession(ctx)
	if f.respStatus >= 400 {
		return nil, &scheduler.UpstreamError{Status: f.respStatus, Message: f.respBody}
	}
	return []byte(f.respBody), nil
}

func (f *fakeAdaptor) Stream(ctx context.Context, ep *scheduler.Endpoint, body []byte) (scheduler.Stream, error) {
	sendBody, upstreamPath, err := scheduler.ResolveRequest(ctx, ep, body)
	if err != nil {
		return nil, &scheduler.UpstreamError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	f.gotBody = sendBody
	f.gotPath = upstreamPath
	f.gotStream = true
	f.gotUpstreamSession = adaptor.UpstreamSession(ctx)
	if f.respStatus >= 400 {
		return nil, &scheduler.UpstreamError{Status: f.respStatus, Message: f.respBody}
	}
	return &fakeStream{data: []byte(f.respBody)}, nil
}

// fakeStream 把预置响应体作为单个 chunk 返回，然后结束。
type fakeStream struct {
	data []byte
	sent bool
}

func (s *fakeStream) Next(ctx context.Context) (*scheduler.StreamChunk, error) {
	if !s.sent {
		s.sent = true
		return &scheduler.StreamChunk{Data: s.data, Index: 0}, nil
	}
	return &scheduler.StreamChunk{Index: 1, IsFinal: true}, nil
}

func (s *fakeStream) Close() error { return nil }

// installScheduler 构造一个挂着 fake provider client 的全局 scheduler，并注册一条
// 指向该 provider 的路由。返回后会在测试结束时 ResetGlobal。
func installScheduler(t *testing.T, providerName, modelKey, upstreamModel string, providerType uint16, fake scheduler.ProviderClient) {
	t.Helper()

	reg := scheduler.NewRegistry()
	reg.Replace([]*scheduler.ModelRoute{
		{
			Model: scheduler.ModelKey(modelKey),
			Endpoints: []*scheduler.Endpoint{
				{
					Provider:           scheduler.ProviderID(providerName),
					KeyID:              "k1",
					KeyValue:           "sk-test",
					Weight:             1,
					Enabled:            true,
					Models:             []scheduler.ModelKey{scheduler.ModelKey(modelKey), "*"},
					ModelID:            1,
					ContractProviderID: 1,
					ModelName:          upstreamModel,
					ModelUrls:          map[uint16]string{providerType: "https://upstream.test"},
				},
			},
		},
	})

	gw, err := scheduler.NewGatewayScheduler(reg)
	require.NoError(t, err)

	gw.RegisterProviders(map[string]scheduler.ProviderClient{providerName: fake})
	scheduler.SetRequestTransform(schedulerRequestTransform)
	gw.Start(context.Background())
	scheduler.SetGlobal(gw)
}

// ── TokenAuthMiddleware ────────────────────────────────────

func TestTokenAuthMiddleware_MissingKey(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := TokenAuthMiddleware(next)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	// No Authorization header
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "missing api key")
}

func TestTokenAuthMiddleware_ValidToken(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	token := makeTestToken(true)
	findTokenCachedFn = func(key string) *types.GatewayTokenInfo {
		if key == token.Key {
			return token
		}
		return nil
	}

	var ctxToken *types.GatewayTokenInfo
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxToken = GetTokenFromContext(r)
		w.WriteHeader(http.StatusOK)
	})

	mw := TokenAuthMiddleware(next)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+token.Key)
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	require.NotNil(t, ctxToken)
	assert.Equal(t, token.ID, ctxToken.ID)
	assert.Equal(t, token.Owner, ctxToken.Owner)
}

func TestTokenAuthMiddleware_InvalidToken(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	findTokenCachedFn = func(key string) *types.GatewayTokenInfo { return nil }

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := TokenAuthMiddleware(next)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer bad-key")
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "invalid api key")
}

func TestTokenAuthMiddleware_InactiveToken(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	token := makeTestToken(false) // inactive
	findTokenCachedFn = func(key string) *types.GatewayTokenInfo {
		return token
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := TokenAuthMiddleware(next)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+token.Key)
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "invalid api key")
}

// ── DistributeMiddleware ───────────────────────────────────
// 端点/模型解析已下沉到 scheduler；中间件只负责:读 body、解析 model 名、查积分。

func TestDistributeMiddleware_MissingModel(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := DistributeMiddleware(next)
	w := httptest.NewRecorder()
	req := requestWithToken(makeTestToken(true), `{}`)
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "model is null")
}

func TestDistributeMiddleware_PassesThrough(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	getBridgeFn = func() *teechain.TeeChain { return nil } // skip credit check

	var gotModel string
	var gotBody []byte
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotModel = GetModelNameFromContext(r)
		gotBody = GetBodyFromContext(r)
		w.WriteHeader(http.StatusOK)
	})

	mw := DistributeMiddleware(next)
	w := httptest.NewRecorder()
	req := requestWithToken(makeTestToken(true), `{"model":"openai/gpt-4"}`)
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "openai/gpt-4", gotModel)
	require.NotNil(t, gotBody)
	// body 里的 model 前缀被剥掉,发往上游的是裸模型名。
	assert.Contains(t, string(gotBody), `"model":"gpt-4"`)
	assert.NotContains(t, string(gotBody), `openai/gpt-4`)
}

func TestDistributeMiddleware_QueryStringModel(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	getBridgeFn = func() *teechain.TeeChain { return nil }

	var gotModel string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotModel = GetModelNameFromContext(r)
		w.WriteHeader(http.StatusOK)
	})

	mw := DistributeMiddleware(next)
	w := httptest.NewRecorder()
	req := requestWithToken(makeTestToken(true), `{}`)
	q := req.URL.Query()
	q.Set("model", "openai/gpt-4")
	req.URL.RawQuery = q.Encode()
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "openai/gpt-4", gotModel)
}

func TestDistributeMiddleware_InsufficientCredit(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	getBridgeFn = func() *teechain.TeeChain { return &teechain.TeeChain{} } // non-nil bridge triggers credit check
	gatewayGetCreditFn = func(*teechain.TeeChain, chaintypes.UniAddr) (int64, error) { return 0, nil }

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := DistributeMiddleware(next)
	w := httptest.NewRecorder()
	req := requestWithToken(makeTestToken(true), `{"model":"openai/gpt-4"}`)
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusPaymentRequired, w.Code)
	assert.Contains(t, w.Body.String(), "insufficient credit")
}

// 回归测试：DistributeMiddleware 单独注册（漏掉 TokenAuthMiddleware）时
// 必须 401 而不是在 token.Addr 处 nil 解引用 panic。
func TestDistributeMiddleware_NoTokenInContext(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	getBridgeFn = func() *teechain.TeeChain { return &teechain.TeeChain{} }

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := DistributeMiddleware(next)
	w := httptest.NewRecorder()
	// 不带 token 的请求：requestWithToken(nil, ...) 不注入 ctxToken
	req := requestWithToken(nil, `{"model":"openai/gpt-4"}`)
	mw.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "authentication required")
}

// ── HandleListModels ───────────────────────────────────────

// installModelsIndex 用给定模型构建全局索引器（含可用性过滤所需的 APIKey 与
// 门限加密 provider key 可见性）。keyIDs 为 modelID → 该模型加密 provider key 的
// keyID 列表；ListModels fail-closed 要求第三方模型必须配置加密 key 才展示。
func installModelsIndex(t *testing.T, models []cgateway.ModelInfoWithProvider, keyIDs map[uint64][]uint64, routes ...[]cgateway.ModelRouteWithID) *indexer.Indexer {
	t.Helper()

	idx := indexer.NewIndexer(nil)
	modelIdx := indexer.NewGatewayModelIndex()
	require.NoError(t, modelIdx.BuildFromModels(models))
	require.NoError(t, idx.Register(modelIdx))

	epi := indexer.NewGatewayEndpointIndex()
	require.NoError(t, epi.BuildFromData(models, nil, keyIDs))
	require.NoError(t, idx.Register(epi))

	var routeList []cgateway.ModelRouteWithID
	if len(routes) > 0 {
		routeList = routes[0]
	}
	routerIdx := indexer.NewGatewayRouterIndex()
	require.NoError(t, routerIdx.BuildFromRoutes(routeList))
	require.NoError(t, idx.Register(routerIdx))

	indexer.SetGlobal(idx)
	return idx
}

func TestHandleListModels_WithModels(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{
		{
			ID: 1,
			Model: cgateway.ModelInfoV2{
				Name: "gpt-4", Owner: cstore.UniAddr{T: 0, V: []byte{0x01}},
				// OpenAI=1 恰好等于 EdgeRoute=1, 用 MiningPoolRoute 避免被当成无隧道不可用的本地模型
				ModelType: cgateway.MiningPoolRoute, URIS: `{"1":"https://api.openai.test"}`, IsActive: true,
				CreatedAt: 1700000000,
			},
			Provider: cgateway.ProviderInfo{Name: "openai", Owner: cstore.UniAddr{T: 0, V: []byte{0xaa}}},
		},
		{
			ID: 2,
			Model: cgateway.ModelInfoV2{
				Name: "claude-3", Owner: cstore.UniAddr{T: 0, V: []byte{0x02}},
				// ModelType 是路由类型；协议由 URIS 表示(Anthropic=2)
				ModelType: cgateway.MiningPoolRoute, URIS: `{"2":"https://api.anthropic.test"}`, IsActive: true,
				CreatedAt: 1700000001,
			},
			Provider: cgateway.ProviderInfo{Name: "anthropic", Owner: cstore.UniAddr{T: 0, V: []byte{0xbb}}},
		},
	}, map[uint64][]uint64{1: {101}, 2: {201}})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	HandleListModels(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var body map[string]any
	json.Unmarshal(w.Body.Bytes(), &body)
	data := body["data"].([]any)
	assert.Len(t, data, 2)
	assert.Equal(t, "openai/gpt-4", data[0].(map[string]any)["id"])
	assert.Equal(t, "anthropic/claude-3", data[1].(map[string]any)["id"])
	assert.Equal(t, float64(1700000000), data[0].(map[string]any)["created"])
	assert.Equal(t, float64(1700000001), data[1].(map[string]any)["created"])
	assert.Equal(t, "model", data[0].(map[string]any)["object"])
}

func TestHandleListModels_Empty(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, nil, nil)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	HandleListModels(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var body map[string]any
	json.Unmarshal(w.Body.Bytes(), &body)
	data := body["data"].([]any)
	assert.Len(t, data, 0)
}

func TestHandleListModels_WithActiveRoutes(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{
		{
			ID: 1,
			Model: cgateway.ModelInfoV2{
				Name: "gpt-4", Owner: cstore.UniAddr{T: 0, V: []byte{0x01}},
				ModelType: cgateway.MiningPoolRoute, URIS: `{"1":"https://api.openai.test"}`,
				IsActive: true, CreatedAt: 1700000000,
			},
			Provider: cgateway.ProviderInfo{Name: "openai", Owner: cstore.UniAddr{T: 0, V: []byte{0xaa}}},
		},
	}, map[uint64][]uint64{1: {101}}, []cgateway.ModelRouteWithID{
		{
			ID: 10,
			Data: cgateway.ModelRoute{
				Name: "my-route", RouteType: cgateway.EdgeRoute, ModelIds: []uint64{1},
				IsActive: true, CreatedAt: 1700000100,
			},
		},
		{
			ID: 11,
			Data: cgateway.ModelRoute{
				Name: "inactive-route", RouteType: cgateway.EdgeRoute, ModelIds: []uint64{1},
				IsActive: false, CreatedAt: 1700000101,
			},
		},
		{
			ID: 12,
			Data: cgateway.ModelRoute{
				Name: "empty-route", RouteType: cgateway.EdgeRoute, IsActive: true,
				CreatedAt: 1700000102,
			},
		},
		{
			ID: 13,
			Data: cgateway.ModelRoute{
				Name: "no-backend-route", RouteType: cgateway.EdgeRoute, ModelIds: []uint64{999},
				IsActive: true, CreatedAt: 1700000103,
			},
		},
		{
			ID: 14,
			Data: cgateway.ModelRoute{
				Name: "pool-route", RouteType: cgateway.MiningPoolRoute, ModelIds: []uint64{1},
				IsActive: true, CreatedAt: 1700000104,
			},
		},
	})

	w := httptest.NewRecorder()
	HandleListModels(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Equal(t, http.StatusOK, w.Code)

	var body struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "list", body.Object)
	require.Len(t, body.Data, 3)

	byID := make(map[string]map[string]any, len(body.Data))
	for _, item := range body.Data {
		byID[item["id"].(string)] = item
	}
	assert.Contains(t, byID, "openai/gpt-4")
	assert.Contains(t, byID, "Edge/my-route")
	assert.Contains(t, byID, "MiningPool/pool-route")
	assert.NotContains(t, byID, "Edge/inactive-route")
	assert.NotContains(t, byID, "Edge/empty-route")
	assert.NotContains(t, byID, "Edge/no-backend-route")

	routeObj := byID["Edge/my-route"]
	assert.Equal(t, "model", routeObj["object"])
	assert.Equal(t, float64(1700000100), routeObj["created"])
	assert.Equal(t, "Edge", routeObj["owned_by"])
}

// ── HandleRelay ────────────────────────────────────────────

func TestHandleRelay_SchedulerNotReady(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	scheduler.ResetGlobal() // ensure no global

	w := httptest.NewRecorder()
	req := requestWithToken(makeTestToken(true), `{"model":"gpt-4"}`)
	req = req.WithContext(context.WithValue(req.Context(), ctxBody, []byte(`{"model":"gpt-4"}`)))
	req = req.WithContext(context.WithValue(req.Context(), ctxModelName, "openai/gpt-4"))
	HandleRelay(w, req)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "scheduler not ready")
}

func TestHandleRelay_ModelNotConfigured(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installScheduler(t, "openai", "gpt-4", "gpt-4", cgateway.OpenAI, &fakeAdaptor{respBody: `{}`})

	w := httptest.NewRecorder()
	body := `{"model":"openai/unknown-model"}`
	req := requestWithToken(makeTestToken(true), body)
	req = req.WithContext(context.WithValue(req.Context(), ctxBody, []byte(body)))
	req = req.WithContext(context.WithValue(req.Context(), ctxModelName, "openai/unknown-model"))
	HandleRelay(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestHandleRelay_Success(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	var recorded bool
	recordUsageAsyncFn = func(user chaintypes.UniAddr, tokenID uint64, model *cgateway.ModelInfoWithID, routeID uint64, in uint64, out uint64, cached uint64) {
		recorded = true
		assert.Equal(t, uint64(10), in)
		assert.Equal(t, uint64(5), out)
	}

	fake := &fakeAdaptor{
		respBody: `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
	}
	installScheduler(t, "openai", "gpt-4", "gpt-4", cgateway.OpenAI, fake)

	w := httptest.NewRecorder()
	body := `{"model":"openai/gpt-4","messages":[{"role":"user","content":"hello"}]}`
	req := requestWithToken(makeTestToken(true), body)
	req.URL.Path = "/v1/chat/completions"
	req = req.WithContext(context.WithValue(req.Context(), ctxBody, []byte(body)))
	req = req.WithContext(context.WithValue(req.Context(), ctxModelName, "openai/gpt-4"))
	HandleRelay(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"chatcmpl-1"`)
	assert.True(t, recorded, "usage should be recorded")
	// 同协议透传:发往上游的 model 名应保持原样(由 reqBody 决定)
	assert.Equal(t, "/v1/chat/completions", fake.gotPath)
}

func TestHandleRelay_UpstreamError(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	fake := &fakeAdaptor{respStatus: http.StatusBadRequest, respBody: `{"error":{"message":"bad request"}}`}
	installScheduler(t, "openai", "gpt-4", "gpt-4", cgateway.OpenAI, fake)

	w := httptest.NewRecorder()
	body := `{"model":"openai/gpt-4"}`
	req := requestWithToken(makeTestToken(true), body)
	req = req.WithContext(context.WithValue(req.Context(), ctxBody, []byte(body)))
	req = req.WithContext(context.WithValue(req.Context(), ctxModelName, "openai/gpt-4"))
	HandleRelay(w, req)

	// 上游 4xx 被 scheduler 归类为 client error,映射回对应状态码。
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// installSchedulerWithRoute 构造挂着 fake provider client 的全局 scheduler，
// 端点带有指定的 RouteID，供路由结算断言。
func installSchedulerWithRoute(t *testing.T, providerName, modelKey, upstreamModel string, providerType uint16, routeID uint64, fake scheduler.ProviderClient) {
	t.Helper()

	reg := scheduler.NewRegistry()
	reg.Replace([]*scheduler.ModelRoute{
		{
			Model: scheduler.ModelKey(modelKey),
			Endpoints: []*scheduler.Endpoint{
				{
					Provider:           scheduler.ProviderID(providerName),
					KeyID:              "k1",
					KeyValue:           "sk-test",
					Weight:             1,
					Enabled:            true,
					Models:             []scheduler.ModelKey{scheduler.ModelKey(modelKey), "*"},
					ModelID:            1,
					ContractProviderID: 1,
					ModelName:          upstreamModel,
					ModelUrls:          map[uint16]string{providerType: "https://upstream.test"},
					RouteID:            routeID,
				},
			},
		},
	})

	gw, err := scheduler.NewGatewayScheduler(reg)
	require.NoError(t, err)

	gw.RegisterProviders(map[string]scheduler.ProviderClient{providerName: fake})
	scheduler.SetRequestTransform(schedulerRequestTransform)
	gw.Start(context.Background())
	scheduler.SetGlobal(gw)
}

func TestHandleRelay_RouteEndpointRecordsRouteID(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	var gotRouteID uint64
	recordUsageAsyncFn = func(user chaintypes.UniAddr, tokenID uint64, model *cgateway.ModelInfoWithID, routeID uint64, in uint64, out uint64, cached uint64) {
		gotRouteID = routeID
		assert.Equal(t, uint64(7), routeID)
	}

	fake := &fakeAdaptor{
		respBody: `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
	}
	installSchedulerWithRoute(t, "openai", "gpt-4", "gpt-4", cgateway.OpenAI, 7, fake)

	w := httptest.NewRecorder()
	body := `{"model":"openai/gpt-4","messages":[{"role":"user","content":"hello"}]}`
	req := requestWithToken(makeTestToken(true), body)
	req.URL.Path = "/v1/chat/completions"
	req = req.WithContext(context.WithValue(req.Context(), ctxBody, []byte(body)))
	req = req.WithContext(context.WithValue(req.Context(), ctxModelName, "openai/gpt-4"))
	HandleRelay(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, uint64(7), gotRouteID)
}

var _ = time.Now
