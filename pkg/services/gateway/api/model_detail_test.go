package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/computeflux/tee-provider/pkg/indexer"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	cstore "github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

// ── helpers ────────────────────────────────────────────────

// newGatewayTestRouter 构建真实路由（RegisterGatewayRoutes 全量注册），
// 用于验证路径挂载（含 /v1/models/* 通配与 /props 别名）与处理器行为。
func newGatewayTestRouter() *chi.Mux {
	r := chi.NewRouter()
	RegisterGatewayRoutes(r)
	return r
}

// visionModel 是带完整元数据的测试模型（视觉 + 思考 + meta 扩展声明）。
func visionModel() cgateway.ModelInfoWithProvider {
	return cgateway.ModelInfoWithProvider{
		ID: 1,
		Model: cgateway.ModelInfoV2{
			Name:            "gpt-4o",
			Owner:           cstore.UniAddr{T: 0, V: []byte{0x01}},
			ProviderID:      10,
			InputModalities: cgateway.ModalityText | cgateway.ModalityImage,
			ContextLength:   128000,
			Thinking:        true,
			Meta:            `{"maxOutputTokens":16384,"supportsTools":true}`,
			ModelType:       cgateway.MiningPoolRoute,
			URIS:            `{"1":"https://api.openai.test"}`,
			IsActive:        true,
			CreatedAt:       1700000000,
		},
		Provider: cgateway.ProviderInfo{
			Name: "openai", Owner: cstore.UniAddr{T: 0, V: []byte{0xaa}},
		},
	}
}

// ── GET /v1/models 扩展字段 ────────────────────────────────

func TestHandleListModels_ExtendedFields(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{visionModel()},
		map[uint64][]uint64{1: {101}})

	w := httptest.NewRecorder()
	HandleListModels(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var body struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Data, 1)

	m := body.Data[0]
	// 标准字段保持不变（向后兼容）
	assert.Equal(t, "list", body.Object)
	assert.Equal(t, "openai/gpt-4o", m["id"])
	assert.Equal(t, "model", m["object"])
	assert.Equal(t, float64(1700000000), m["created"])
	// 上下文与输出上限扩展字段
	assert.Equal(t, float64(128000), m["context_length"])
	assert.Equal(t, float64(128000), m["max_model_len"])
	assert.Equal(t, float64(16384), m["max_output_tokens"])
	// 能力标记扩展字段
	assert.Equal(t, true, m["supports_vision"])
	assert.Equal(t, true, m["supports_tools"])
	assert.Equal(t, true, m["supports_reasoning"])
}

func TestHandleListModels_ExtendedFieldsOmittedWhenUnset(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	// 未登记上下文/输出上限/工具声明的最小模型
	installModelsIndex(t, []cgateway.ModelInfoWithProvider{{
		ID: 2,
		Model: cgateway.ModelInfoV2{
			Name: "plain", Owner: cstore.UniAddr{T: 0, V: []byte{0x02}},
			ModelType: cgateway.MiningPoolRoute, URIS: `{"1":"https://x.test"}`,
			IsActive: true, CreatedAt: 1700000001,
		},
		Provider: cgateway.ProviderInfo{Name: "p2", Owner: cstore.UniAddr{T: 0, V: []byte{0xbb}}},
	}}, map[uint64][]uint64{2: {202}})

	w := httptest.NewRecorder()
	HandleListModels(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var body struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Data, 1)

	m := body.Data[0]
	// 未知上限不输出（避免客户端按 0 截断）
	assert.NotContains(t, m, "context_length")
	assert.NotContains(t, m, "max_model_len")
	assert.NotContains(t, m, "max_output_tokens")
	// 能力标记缺省为 false（fail-closed）
	assert.Equal(t, false, m["supports_vision"])
	assert.Equal(t, false, m["supports_tools"])
	assert.Equal(t, false, m["supports_reasoning"])
}

// ── GET /v1/models/{model}（单模型查询） ───────────────────

func TestRouteModelIDOf_NormalizesPrefix(t *testing.T) {
	r := cgateway.ModelRouteWithID{ID: 1, Data: cgateway.ModelRoute{
		Name: "Edge/my-route", RouteType: cgateway.EdgeRoute,
	}}
	assert.Equal(t, "Edge/my-route", routeModelIDOf(r))
	r.Data.Name = "pool-route"
	r.Data.RouteType = cgateway.MiningPoolRoute
	assert.Equal(t, "MiningPool/pool-route", routeModelIDOf(r))
}

func TestHandleGetModel_Route(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{visionModel()},
		map[uint64][]uint64{1: {101}},
		[]cgateway.ModelRouteWithID{
			{
				ID: 10,
				Data: cgateway.ModelRoute{
					Name: "my-route", RouteType: cgateway.EdgeRoute,
					ModelIds: []uint64{1}, IsActive: true, CreatedAt: 1700000100,
				},
			},
		})

	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models/Edge/my-route", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var obj map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &obj))
	assert.Equal(t, "Edge/my-route", obj["id"])
	assert.Equal(t, "model", obj["object"])
	assert.Equal(t, float64(1700000100), obj["created"])
}

func TestHandleGetModel_Found(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{visionModel()},
		map[uint64][]uint64{1: {101}})

	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models/openai/gpt-4o", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var obj map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &obj))
	assert.Equal(t, "openai/gpt-4o", obj["id"])
	assert.Equal(t, "model", obj["object"])
	// 与 /v1/models 列表对象完全一致（含扩展字段）
	assert.Equal(t, float64(128000), obj["context_length"])
	assert.Equal(t, float64(16384), obj["max_output_tokens"])
	assert.Equal(t, true, obj["supports_vision"])
	assert.Equal(t, true, obj["supports_reasoning"])
}

func TestHandleGetModel_SlashInModelName(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	// HuggingFace 风格模型名自带 /，通配路由必须能整段取回
	installModelsIndex(t, []cgateway.ModelInfoWithProvider{{
		ID: 3,
		Model: cgateway.ModelInfoV2{
			Name: "meta-llama/Llama-3-70B", Owner: cstore.UniAddr{T: 0, V: []byte{0x03}},
			ModelType: cgateway.MiningPoolRoute, URIS: `{"1":"https://x.test"}`,
			ContextLength: 8192, IsActive: true, CreatedAt: 1700000002,
		},
		Provider: cgateway.ProviderInfo{Name: "hf", Owner: cstore.UniAddr{T: 0, V: []byte{0xcc}}},
	}}, map[uint64][]uint64{3: {303}})

	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models/hf/meta-llama/Llama-3-70B", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var obj map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &obj))
	assert.Equal(t, "hf/meta-llama/Llama-3-70B", obj["id"])
	assert.Equal(t, float64(8192), obj["context_length"])
}

func TestHandleGetModel_NotFound(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{visionModel()},
		map[uint64][]uint64{1: {101}})

	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models/openai/no-such-model", nil))
	require.Equal(t, http.StatusNotFound, w.Code)

	// OpenAI 错误格式：error.{message,type,code}，code=model_not_found
	var body struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "model_not_found", body.Error.Code)
	assert.Equal(t, "invalid_request_error", body.Error.Type)
	assert.Contains(t, body.Error.Message, "no-such-model")
}

func TestHandleGetModel_IndexNotReady(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	indexer.SetGlobal(nil) // setupMockFns 已重置，显式确保未注册
	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models/openai/gpt-4o", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// ── GET /props 与 /v1/props（llama.cpp 生态兼容） ─────────

func TestHandleProps_FromModelMetadata(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{
		visionModel(), // context 128000，视觉
		{
			ID: 4,
			Model: cgateway.ModelInfoV2{
				Name: "audio-model", Owner: cstore.UniAddr{T: 0, V: []byte{0x04}},
				InputModalities: cgateway.ModalityText | cgateway.ModalityAudio,
				ContextLength:   32000,
				ModelType:       cgateway.MiningPoolRoute, URIS: `{"1":"https://y.test"}`,
				IsActive: true, CreatedAt: 1700000003,
			},
			Provider: cgateway.ProviderInfo{Name: "p4", Owner: cstore.UniAddr{T: 0, V: []byte{0xdd}}},
		},
	}, map[uint64][]uint64{1: {101}, 4: {404}})

	r := newGatewayTestRouter()

	// /props 与 /v1/props 指向同一处理器，响应一致
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/props", nil))
	require.Equal(t, http.StatusOK, w1.Code)

	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/v1/props", nil))
	require.Equal(t, http.StatusOK, w2.Code)
	assert.JSONEq(t, w1.Body.String(), w2.Body.String())

	var body map[string]any
	require.NoError(t, json.Unmarshal(w1.Body.Bytes(), &body))

	// default_generation_settings：n_ctx 取可用模型最大上下文，采样参数齐全
	settings, ok := body["default_generation_settings"].(map[string]any)
	require.True(t, ok, "缺少 default_generation_settings")
	assert.Equal(t, float64(128000), settings["n_ctx"])
	for _, k := range []string{"n_predict", "temperature", "top_k", "top_p", "min_p", "repeat_penalty", "seed", "stop"} {
		assert.Contains(t, settings, k, "default_generation_settings 缺少 %s", k)
	}

	// modalities：可用模型模态并集（任一模型支持视觉即为 true）
	mods, ok := body["modalities"].(map[string]any)
	require.True(t, ok, "缺少 modalities")
	assert.Equal(t, true, mods["vision"])
	assert.Equal(t, true, mods["audio"])
	assert.Equal(t, false, mods["video"])

	// 不泄露上游真实配置：不得出现 model_path / build_info / total_slots 等字段
	for _, leak := range []string{"model_path", "build_info", "total_slots", "n_ctx_train", "hidden_size", "loading"} {
		assert.NotContains(t, body, leak, "/props 不得透传上游服务器信息（%s）", leak)
	}
}

func TestHandleProps_FallbackWhenNoIndex(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	indexer.SetGlobal(nil) // 索引未就绪：兜底默认值，200 不报错
	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/props", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	settings := body["default_generation_settings"].(map[string]any)
	assert.Equal(t, float64(propsFallbackCtx), settings["n_ctx"])
	mods := body["modalities"].(map[string]any)
	assert.Equal(t, false, mods["vision"])
}

func TestHandleProps_FallbackWhenNoModels(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, nil, nil) // 索引就绪但无可用模型
	r := newGatewayTestRouter()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/props", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	settings := body["default_generation_settings"].(map[string]any)
	assert.Equal(t, float64(propsFallbackCtx), settings["n_ctx"])
}

// ── POST /props 与 /v1/props 一律拒绝 ─────────────────────

func TestHandleProps_PostRejected(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	installModelsIndex(t, []cgateway.ModelInfoWithProvider{visionModel()},
		map[uint64][]uint64{1: {101}})

	r := newGatewayTestRouter()
	for _, path := range []string{"/props", "/v1/props"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, http.NoBody)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code, "POST %s 必须被拒绝", path)

		var body struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "POST %s 应返回 JSON 错误体", path)
		assert.Contains(t, body.Error.Message, "read-only")
	}
}
