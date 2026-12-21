package scheduler

import (
	"testing"

	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	"github.com/stretchr/testify/require"
)

func TestBuildEndpointsFromModelInfo_EdgeRouteUsesPersonalClient(t *testing.T) {
	// 本地模型在合约里通常没有上游 URL（URIS 为空）；端点必须携带
	// EdgeProviderType 哨兵，否则调度器会按 NativeProtocol()=0 去找 "provider-0"。
	cases := []struct {
		name string
		uris string
	}{
		{name: "empty URIS", uris: ""},
		{name: "URIs with protocol URL ignored", uris: `{"1":"http://unused.local"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eps := BuildEndpointsFromModelInfo(7, &cgateway.ModelInfoV2{
				Name:           "deepseek-flash6",
				UpstreamName:   "deepseek-flash",
				ModelType:      cgateway.EdgeRoute,
				URIS:           tc.uris,
				ProviderID:     0,
				IsActive:       true,
				MaxConcurrency: 1,
			}, &cgateway.ProviderInfo{Name: "DeepCat", IsActive: true}, nil)

			require.Len(t, eps, 1)
			ep := eps[0]
			require.Equal(t, uint64(7), ep.ModelID)
			require.Equal(t, uint64(0), ep.ContractProviderID)
			require.Equal(t, "deepseek-flash6", ep.ContractModelName)
			require.Equal(t, "deepseek-flash", ep.ModelName)
			require.Equal(t, "local-model-7", ep.KeyID)
			require.Equal(t, uint16(EdgeProviderType), ep.NativeProtocol())
			require.Equal(t, uint16(EdgeProviderType), ep.ProtocolForClient("openai"))
			require.Equal(t, uint16(EdgeProviderType), ep.ProtocolForClient("anthropic"))
			require.Equal(t, "personal", ClientTypeName(ep.ProtocolForClient("openai")))
			require.Contains(t, ep.ModelUrls, uint16(EdgeProviderType))
		})
	}
}
