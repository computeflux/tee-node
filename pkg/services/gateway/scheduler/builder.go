package scheduler

import (
	"encoding/json"
	"fmt"

	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
)

// ClientTypeName 把合约的 ProviderType 转成调度器用的协议字符串名。
func ClientTypeName(pt uint16) string {
	switch pt {
	case cgateway.OpenAI:
		return "openai"
	case cgateway.Anthropic:
		return "anthropic"
	case cgateway.Gemini:
		return "gemini"
	case cgateway.OpenAIResponsesApi:
		return "openai-responses-api"
	case EdgeProviderType:
		return "personal"
	default:
		return fmt.Sprintf("provider-%d", pt)
	}
}

// upstreamModelName 返回发往上游的真实模型名：渠道模型名（UpstreamName）非空时用渠道名，
// 否则回落用展示名（Name）。请求侧/路由 key 始终用 Name，这里只决定上游 body 的 model。
func upstreamModelName(model *cgateway.ModelInfoV2) string {
	if model.UpstreamName != "" {
		return model.UpstreamName
	}
	return model.Name
}

// BuildEndpointsFromModelInfo 把单个 ModelInfoWithProvider 转成一组 Endpoint（每个加密 key 一个）。
// modelID 是合约里的 uint64 model id，用于计费。keyIDs 是该模型在链上门限加密的
// provider key id 列表（密文本身不落端点；明文由 providerkey.Resolver 按需解密）。
func BuildEndpointsFromModelInfo(modelID uint64, model *cgateway.ModelInfoV2, provider *cgateway.ProviderInfo, keyIDs []uint64) []*Endpoint {
	if model == nil || provider == nil {
		return nil
	}

	providerName := provider.Name
	if providerName == "" {
		providerName = fmt.Sprintf("provider-%x", provider.Owner)
	}

	urls := map[uint16]string{}
	json.Unmarshal([]byte(model.URIS), &urls)

	// 本地模型(个人算力)走反向隧道,不需要 APIKey,单端点即可。
	if model.ModelType == cgateway.EdgeRoute {
		// 本地模型没有上游直连 URL（合约 URIS 通常为空）；显式写入 EdgeProviderType
		// 哨兵，调度器才会选 `personal`（LocalAdaptor）客户端。否则 NativeProtocol()
		// 为 0 → ClientTypeName(0)="provider-0" → no client for protocol provider-0。
		return []*Endpoint{{
			Provider:           ProviderID(providerName),
			KeyID:              fmt.Sprintf("local-model-%d", modelID),
			ProviderKeyID:      0,
			Weight:             1.0,
			Enabled:            model.IsActive,
			Models:             []ModelKey{ModelKey(model.Name)},
			Concurrency:        int(model.MaxConcurrency),
			ModelID:            modelID,
			ContractProviderID: model.ProviderID,
			ContractModelName:  model.Name,
			ModelName:          upstreamModelName(model),
			ModelUrls:          map[uint16]string{EdgeProviderType: ""},
		}}
	}

	var endpoints []*Endpoint
	for _, kid := range keyIDs {
		endpoints = append(endpoints, &Endpoint{
			Provider:           ProviderID(providerName),
			KeyID:              fmt.Sprintf("%d-%d", modelID, kid),
			ProviderKeyID:      kid,
			Weight:             1.0, // 合约暂无权重，均分
			Enabled:            model.IsActive,
			Models:             []ModelKey{ModelKey(model.Name)},
			Concurrency:        int(model.MaxConcurrency),
			ModelID:            modelID,
			ContractProviderID: model.ProviderID,
			ContractModelName:  model.Name,
			ModelName:          upstreamModelName(model),
			ModelUrls:          urls,
		})
	}

	return endpoints
}

// BuildModelRoute 从单个模型构建直接调用的 ModelRoute。
func BuildModelRoute(m cgateway.ModelInfoWithProvider, keyIDs []uint64) *ModelRoute {
	return &ModelRoute{
		Model:          ModelKey(m.Model.Name),
		MaxConcurrency: int(m.Model.MaxConcurrency),
		Endpoints:      BuildEndpointsFromModelInfo(m.ID, &m.Model, &m.Provider, keyIDs),
	}
}

// rewriteBodyModel 把 JSON body 里的 "model" 字符串字段替换为 modelName。
// 解析失败、不是 JSON 或没有 model 字段时返回原 body，不报错。
func rewriteBodyModel(body []byte, modelName string) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, nil
	}

	raw, ok := doc["model"]
	if !ok {
		return body, nil
	}

	var current string
	if err := json.Unmarshal(raw, &current); err != nil {
		return body, nil
	}
	if current == modelName {
		return body, nil
	}

	doc["model"], _ = json.Marshal(modelName)
	return json.Marshal(doc)
}
