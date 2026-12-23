package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/computeflux/tee-provider/pkg/indexer"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
)

// ── 模型对外 ID 与对象构造（/v1/models 与 /v1/models/{model} 共用） ──

// modelIDOf 构造模型对外 ID（providerName/modelName，与 /v1/models 列表一致，
// 可直接回填到后续推理请求的 model 字段）。provider 无名称时回落为 owner 哈希。
func modelIDOf(e cgateway.ModelInfoWithProvider) string {
	providerName := e.Provider.Name
	if providerName == "" {
		providerName = fmt.Sprintf("provider-%x", e.Provider.Owner)
	}
	return providerName + "/" + e.Model.Name
}

// modelMetaExtras 是模型 Meta JSON 中可选的扩展声明（供应商/运营按需填写，
// 目前仅消费 callers 之外的大小写无关字段；解析失败一律按未声明处理）。
type modelMetaExtras struct {
	MaxOutputTokens uint64 `json:"maxOutputTokens"`
	SupportsTools   bool   `json:"supportsTools"`
}

func parseModelMeta(metaStr string) modelMetaExtras {
	var out modelMetaExtras
	if metaStr == "" {
		return out
	}
	_ = json.Unmarshal([]byte(metaStr), &out) // 非法 JSON 不视为错误：按未声明降级
	return out
}

// buildModelObject 构造单个模型的对外对象：OpenAI 标准字段（id/object/created/owned_by）
// 之外，按模型元数据静态补充扩展字段，供客户端与聚合工具自动识别截断策略与 UI 开关：
//   - context_length / max_model_len：上下文上限（两者同值，后者为 llama.cpp/vLLM 生态别名）；
//     未登记（0）时不输出，避免客户端按 0 截断。
//   - max_output_tokens：Meta JSON 可选声明；未声明时不输出。
//   - supports_vision：输入模态位掩码含 Image。
//   - supports_tools：Meta JSON 可选声明（缺省 false，fail-closed）。
//   - supports_reasoning：模型登记的 Thinking 标记。
func buildModelObject(e cgateway.ModelInfoWithProvider) map[string]any {
	m := e.Model
	obj := map[string]any{
		"id":       modelIDOf(e),
		"object":   "model",
		"created":  m.CreatedAt,
		"owned_by": fmt.Sprintf("%x", m.Owner.V),
	}
	if m.ContextLength > 0 {
		obj["context_length"] = m.ContextLength
		obj["max_model_len"] = m.ContextLength
	}
	extras := parseModelMeta(m.Meta)
	if extras.MaxOutputTokens > 0 {
		obj["max_output_tokens"] = extras.MaxOutputTokens
	}
	obj["supports_vision"] = m.InputModalities&cgateway.ModalityImage != 0
	obj["supports_tools"] = extras.SupportsTools
	obj["supports_reasoning"] = m.Thinking
	return obj
}

// ── GET /v1/models/{model}（单模型查询） ──

// HandleGetModel 处理 GET /v1/models/{model}：复用 /v1/models 同一数据路径
// （Indexer.ListModels 可用性过滤）与同一对象构造，命中时返回与列表中
// 完全一致的模型对象；未命中按 OpenAI 格式返回 404 + model_not_found。
func HandleGetModel(w http.ResponseWriter, r *http.Request) {
	idx := indexer.GetGlobal()
	if idx == nil {
		writeProtocolError(w, r, http.StatusServiceUnavailable, "models index not ready", "server_error")
		return
	}

	name := strings.TrimPrefix(chi.URLParam(r, "*"), "/") // chi 通配参数可能含前导 /，剥离后与 modelIDOf 比较
	entries, err := idx.ListModels(r.Context(), indexer.GatewayModelSearchRequest{Offset: 0, Limit: 100000})
	if err != nil {
		GATEWAYLOG().Printf("[GATEWAY] get model failed | method=%s | path=%s | remote=%s | req_id=%s | err=%v",
			r.Method, r.URL.Path, r.RemoteAddr, requestIDFrom(r), err)
		writeProtocolError(w, r, http.StatusInternalServerError, "list models failed", "server_error")
		return
	}

	for _, e := range entries {
		if modelIDOf(e) == name {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(buildModelObject(e))
			return
		}
	}

	writeProtocolErrorWithCode(w, r, http.StatusNotFound,
		fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", name),
		"invalid_request_error", "model_not_found")
}

// ── GET /props 与 GET /v1/props（llama.cpp 生态兼容，只读） ──

// propsFallbackCtx 是模型索引不可用/无模型时 n_ctx 的兜底值（保守默认，
// 保证客户端连上来即可完成能力发现、不因 5xx 报错）。
const propsFallbackCtx = 4096

// HandleProps 处理 GET /props 与 GET /v1/props（两个路径指向本同一只读处理器，
// 因为部分客户端把 base_url 配成 https://域名/v1 后再拼 /props，部分则直接拼域名根）。
//
// 响应完全由中转站自身模型元数据拼装，**不透传上游真实响应**：不输出
// model_path / build_info / total_slots / 槽位数等上游服务器与内网结构信息。
// chat_template 不输出（中转站不持有模板，上游模型自带）。
func HandleProps(w http.ResponseWriter, r *http.Request) {
	nCtx, vision, audio, video := propsCapability(r)

	payload := map[string]any{
		// 中转站为多模型网关：n_ctx 取可用模型的最大上下文长度（保证客户端
		// 不会按更小值过度截断），无登记时兜底 propsFallbackCtx。
		// 采样参数为中性的默认值（llama.cpp 风格），不随模型变化。
		"default_generation_settings": map[string]any{
			"n_ctx":          nCtx,
			"n_predict":      -1,
			"temperature":    0.8,
			"top_k":          40,
			"top_p":          0.95,
			"min_p":          0.05,
			"repeat_penalty": 1.0,
			"seed":           -1,
			"stop":           []string{},
		},
		// 能力开关：可用模型输入模态的并集（任一可用模型支持即视为端点支持）。
		"modalities": map[string]any{
			"vision": vision,
			"audio":  audio,
			"video":  video,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(payload)
}

// propsCapability 从可用模型列表聚合 /props 暴露的上下文上限与模态能力（并集语义）。
// 索引不可用、查询失败或无模型时回落保守默认值（200 + 兜底 n_ctx），不报错。
func propsCapability(r *http.Request) (nCtx uint64, vision, audio, video bool) {
	nCtx = propsFallbackCtx
	idx := indexer.GetGlobal()
	if idx == nil {
		return
	}
	entries, err := idx.ListModels(r.Context(), indexer.GatewayModelSearchRequest{Offset: 0, Limit: 100000})
	if err != nil || len(entries) == 0 {
		return
	}
	nCtx = 0
	for _, e := range entries {
		if e.Model.ContextLength > nCtx {
			nCtx = e.Model.ContextLength
		}
		vision = vision || e.Model.InputModalities&cgateway.ModalityImage != 0
		audio = audio || e.Model.InputModalities&cgateway.ModalityAudio != 0
		video = video || e.Model.InputModalities&cgateway.ModalityVideo != 0
	}
	if nCtx == 0 {
		nCtx = propsFallbackCtx
	}
	return
}

// HandlePropsRejected 拒绝 /props 的写请求（POST 等）：中转站是多租户环境，
// 不允许单个请求修改全局默认生成参数。一律返回 405。
func HandlePropsRejected(w http.ResponseWriter, r *http.Request) {
	writeProtocolError(w, r, http.StatusMethodNotAllowed, "props endpoint is read-only", "invalid_request")
}
