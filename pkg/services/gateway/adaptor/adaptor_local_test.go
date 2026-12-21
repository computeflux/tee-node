package adaptor

import (
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/stretchr/testify/require"
)

func TestLocalTunnelModelName(t *testing.T) {
	// 合约 Name 与上游 UpstreamName 不同：隧道匹配必须用合约 Name。
	ep := &scheduler.Endpoint{
		ContractModelName: "deepseek-flash6",
		ModelName:         "deepseek-flash",
		Models:            []scheduler.ModelKey{"deepseek-flash6"},
	}
	require.Equal(t, "deepseek-flash6", localTunnelModelName(ep))

	// 兼容未设置 ContractModelName 的端点：回退 Models 首项。
	ep2 := &scheduler.Endpoint{
		ModelName: "deepseek-flash",
		Models:    []scheduler.ModelKey{"deepseek-flash6"},
	}
	require.Equal(t, "deepseek-flash6", localTunnelModelName(ep2))

	// 再回退 ModelName。
	ep3 := &scheduler.Endpoint{ModelName: "deepseek-flash"}
	require.Equal(t, "deepseek-flash", localTunnelModelName(ep3))

	require.Empty(t, localTunnelModelName(nil))
}
