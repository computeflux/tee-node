package indexer

import (
	"context"
	"fmt"

	localtunnel "github.com/computeflux/tee-provider/pkg/services/local_tunnel"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
)

// ListModels 返回当前可调用的模型列表（与 GraphQL Models 查询同一数据路径）。
// 个人算力（9999）必须存在可用本地隧道连接才展示；第三方模型必须配置了加密 provider key。
func (idx *Indexer) ListModels(ctx context.Context, req GatewayModelSearchRequest) ([]cgateway.ModelInfoWithProvider, error) {
	modelIdxRaw, err := idx.Get(GatewayModelIndexName)
	if err != nil {
		return nil, err
	}
	modelIdx, ok := modelIdxRaw.(*GatewayModelIndex)
	if !ok {
		return nil, fmt.Errorf("invalid gateway model index type")
	}
	models, err := modelIdx.Search(ctx, req)
	if err != nil {
		return nil, err
	}

	// 端点索引提供「模型是否配置了加密 provider key」的可见性（keyID 列表）。
	keyedModels := idx.providerKeyedModels()

	pool := localtunnel.GetGlobalPool()
	out := make([]cgateway.ModelInfoWithProvider, 0, len(models))
	for _, item := range models {
		m := item.Model
		// 个人算力（ProviderType 9999）必须存在可用本地隧道连接才展示
		if m.ModelType == cgateway.EdgeRoute && !pool.HasEntry(m.ProviderID, m.Name) {
			continue
		}

		// 跳过没有配置加密 provider key 的模型（密文形态，不再读明文 APIKeys）
		if m.ModelType != cgateway.EdgeRoute && !keyedModels[item.ID] {
			continue
		}

		out = append(out, item)
	}
	return out, nil
}

// providerKeyedModels 返回配置了加密 provider key 的模型集合（modelID → true）。
// 端点索引不可用（未注册/未刷新）时返回 nil，此时第三方模型全部跳过（fail-closed）。
func (idx *Indexer) providerKeyedModels() map[uint64]bool {
	raw, err := idx.Get(GatewayEndpointIndexName)
	if err != nil {
		return nil
	}
	epi, ok := raw.(*GatewayEndpointIndex)
	if !ok {
		return nil
	}
	return epi.KeyedModelIDs()
}
