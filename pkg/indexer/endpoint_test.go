package indexer

import (
	"context"
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	"github.com/stretchr/testify/require"
)

func makeProvider(name string, active bool) cgateway.ProviderInfo {
	return cgateway.ProviderInfo{
		Name:     name,
		IsActive: active,
	}
}

func TestGatewayEndpointIndex_ResolveProviderModel(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 1,
			Model: cgateway.ModelInfoV2{
				Name: "MiniMax-M2.7",
				// ModelType 用非 EdgeRoute 的路由类型(共用的协议类型 OpenAI=1 恰好等于 EdgeRoute=1, 会误判为本地模型)
				ModelType:      cgateway.MiningPoolRoute,
				URIS:           `{"1":"https://api.minimax.test"}`,
				ProviderID:     100,
				IsActive:       true,
				MaxConcurrency: 5,
			},
			Provider: cgateway.ProviderInfo{Name: "Local", IsActive: true},
		},
		{
			ID: 2,
			Model: cgateway.ModelInfoV2{
				Name:           "MiniMax-M2.7",
				ModelType:      cgateway.MiningPoolRoute,
				URIS:           `{"1":"https://api.minimax.test"}`,
				ProviderID:     200,
				IsActive:       true,
				MaxConcurrency: 8,
			},
			Provider: cgateway.ProviderInfo{Name: "OpenAI", IsActive: true},
		},
	}
	// keyIDs：模型 1 → key 101；模型 2 → key 201、202（密文 keyID，不含明文）
	keyIDs := map[uint64][]uint64{1: {101}, 2: {201, 202}}
	require.NoError(t, idx.BuildFromData(models, nil, keyIDs))

	r, err := idx.Resolve(context.Background(), scheduler.ModelKey("MiniMax-M2.7"), scheduler.ProviderID("Local"))
	require.NoError(t, err)
	require.Len(t, r.Endpoints, 1)
	require.Equal(t, uint64(101), r.Endpoints[0].ProviderKeyID)
	require.Empty(t, r.Endpoints[0].KeyValue)

	// 按 provider + 模型名（而非 ModelID）查找：系统按 Name 建索引
	r2, err := idx.Resolve(context.Background(), scheduler.ModelKey("MiniMax-M2.7"), scheduler.ProviderID("OpenAI"))
	require.NoError(t, err)
	require.Len(t, r2.Endpoints, 2)
	require.Equal(t, uint64(201), r2.Endpoints[0].ProviderKeyID)
	require.Equal(t, uint64(202), r2.Endpoints[1].ProviderKeyID)

	// 未配置 key 的模型不出端点
	require.True(t, idx.KeyedModelIDs()[1])
	require.True(t, idx.KeyedModelIDs()[2])
}

func TestGatewayEndpointIndex_ResolveBareModel_NotSupported(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 1,
			Model: cgateway.ModelInfoV2{
				Name:           "gpt-4",
				ProviderID:     100,
				ModelType:      cgateway.MiningPoolRoute,
				IsActive:       true,
				MaxConcurrency: 1,
			},
			Provider: cgateway.ProviderInfo{Name: "OpenAI", IsActive: true},
		},
	}
	require.NoError(t, idx.BuildFromData(models, nil, nil))

	_, err := idx.Resolve(context.Background(), scheduler.ModelKey("gpt-4"), "")
	require.ErrorIs(t, err, scheduler.ErrModelNotFound)
}

func TestGatewayEndpointIndex_ResolveRoute(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 10,
			Model: cgateway.ModelInfoV2{
				Name:           "route-member",
				ProviderID:     1,
				ModelType:      cgateway.MiningPoolRoute,
				IsActive:       true,
				MaxConcurrency: 3,
			},
			Provider: cgateway.ProviderInfo{Name: "p1", IsActive: true},
		},
	}
	routes := []cgateway.ModelRouteWithID{
		{
			ID: 1,
			Data: cgateway.ModelRoute{
				Name:      "myroute",
				RouteType: cgateway.EdgeRoute,
				IsActive:  true,
				ModelIds:  []uint64{10},
			},
		},
	}
	require.NoError(t, idx.BuildFromData(models, routes, map[uint64][]uint64{10: {101}}))

	r, err := idx.Resolve(context.Background(), scheduler.ModelKey("Edge/myroute"), "")
	require.NoError(t, err)
	require.Len(t, r.Endpoints, 1)
	require.Contains(t, r.Endpoints[0].Models, scheduler.ModelKey("Edge/myroute"))
}

func TestGatewayEndpointIndex_ResolveRoute_CaseInsensitive(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 10,
			Model: cgateway.ModelInfoV2{
				Name:           "route-member",
				ProviderID:     1,
				ModelType:      cgateway.MiningPoolRoute,
				IsActive:       true,
				MaxConcurrency: 3,
			},
			Provider: cgateway.ProviderInfo{Name: "p1", IsActive: true},
		},
	}
	routes := []cgateway.ModelRouteWithID{
		{
			ID: 1,
			Data: cgateway.ModelRoute{
				Name:      "myroute",
				RouteType: cgateway.MiningPoolRoute,
				IsActive:  true,
				ModelIds:  []uint64{10},
			},
		},
	}
	require.NoError(t, idx.BuildFromData(models, routes, map[uint64][]uint64{10: {101}}))

	for _, input := range []string{"MiningPool/myroute", "miningpool/myroute", "MININGPOOL/myroute"} {
		r, err := idx.Resolve(context.Background(), scheduler.ModelKey(input), "")
		require.NoError(t, err, "input=%s", input)
		require.Len(t, r.Endpoints, 1, "input=%s", input)
	}
}

func TestGatewayEndpointIndex_ResolveRoute_NameWithPrefix(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 10,
			Model: cgateway.ModelInfoV2{
				Name:           "route-member",
				ProviderID:     1,
				ModelType:      cgateway.MiningPoolRoute,
				IsActive:       true,
				MaxConcurrency: 3,
			},
			Provider: cgateway.ProviderInfo{Name: "p1", IsActive: true},
		},
	}
	// 模拟链上路由名被误写成带前缀的情况。
	routes := []cgateway.ModelRouteWithID{
		{
			ID: 1,
			Data: cgateway.ModelRoute{
				Name:      "MiningPool/myroute",
				RouteType: cgateway.MiningPoolRoute,
				IsActive:  true,
				ModelIds:  []uint64{10},
			},
		},
	}
	require.NoError(t, idx.BuildFromData(models, routes, map[uint64][]uint64{10: {101}}))

	r, err := idx.Resolve(context.Background(), scheduler.ModelKey("MiningPool/myroute"), "")
	require.NoError(t, err)
	require.Len(t, r.Endpoints, 1)
}

func TestGatewayEndpointIndex_RouteEndpointHasRouteID(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 10,
			Model: cgateway.ModelInfoV2{
				Name:           "route-member",
				ProviderID:     1,
				ModelType:      cgateway.MiningPoolRoute,
				IsActive:       true,
				MaxConcurrency: 3,
			},
			Provider: cgateway.ProviderInfo{Name: "p1", IsActive: true},
		},
	}
	routes := []cgateway.ModelRouteWithID{
		{
			ID: 42,
			Data: cgateway.ModelRoute{
				Name:      "myroute",
				RouteType: cgateway.MiningPoolRoute,
				IsActive:  true,
				ModelIds:  []uint64{10},
			},
		},
	}
	require.NoError(t, idx.BuildFromData(models, routes, map[uint64][]uint64{10: {101}}))

	r, err := idx.Resolve(context.Background(), scheduler.ModelKey("MiningPool/myroute"), "")
	require.NoError(t, err)
	require.Len(t, r.Endpoints, 1)
	require.Equal(t, uint64(42), r.Endpoints[0].RouteID)
}

func TestGatewayEndpointIndex_InactiveSkipped(t *testing.T) {
	idx := NewGatewayEndpointIndex()
	models := []cgateway.ModelInfoWithProvider{
		{
			ID: 1,
			Model: cgateway.ModelInfoV2{
				Name:       "off",
				ProviderID: 1,
				ModelType:  cgateway.MiningPoolRoute,
				IsActive:   false,
			},
			Provider: cgateway.ProviderInfo{Name: "p1", IsActive: true},
		},
	}
	require.NoError(t, idx.BuildFromData(models, nil, nil))

	_, err := idx.Resolve(context.Background(), scheduler.ModelKey("off"), scheduler.ProviderID("p1"))
	require.ErrorIs(t, err, scheduler.ErrModelNotFound)
}
