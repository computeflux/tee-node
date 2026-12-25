package module

import (
	"testing"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/computeflux/tee-provider/tee-chain/runtime/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuery_UnknownContract(t *testing.T) {
	rt := testutil.NewMockRuntime()
	data, err := Query(&store.InContractCall{Name: []byte("unknown"), Method: store.MethodToSelectorBytes("m")}, rt)
	require.NoError(t, err)
	assert.Nil(t, data)
}

func TestMutation_UnknownContract(t *testing.T) {
	rt := testutil.NewMockRuntime()
	err := Mutation(&store.InContractCall{Name: []byte("unknown"), Method: store.MethodToSelectorBytes("m")}, rt)
	require.NoError(t, err)
}

// 已知合约 + 未知方法选择器 → 返回错误（而不是静默成功）
func TestQuery_KnownContract_UnknownMethod(t *testing.T) {
	rt := testutil.NewMockRuntime()
	for _, name := range []string{"gov", "auth", "gateway", "batch"} {
		t.Run(name, func(t *testing.T) {
			_, err := Query(&store.InContractCall{Name: []byte(name), Method: store.MethodToSelectorBytes("nonexistent_method")}, rt)
			require.Error(t, err)
		})
	}
}

func TestMutation_KnownContract_UnknownMethod(t *testing.T) {
	rt := testutil.NewMockRuntime()
	for _, name := range []string{"gov", "auth", "gateway", "batch"} {
		t.Run(name, func(t *testing.T) {
			err := Mutation(&store.InContractCall{Name: []byte(name), Method: store.MethodToSelectorBytes("nonexistent_method")}, rt)
			require.Error(t, err)
		})
	}
}

func TestNativeVersion(t *testing.T) {
	// NativeVersion 必须与当前二进制的原生版本一致（WASM 路径选择依据）。
	// ae71f01 状态前缀整合（_contract_ scope）时重置为 1：旧 V14–V36 迁移已删除，
	// 未上线无存量数据，版本号从 1 重新计数（见 docs/encryption-implementation-plan.md）。
	// 当前 6：UpdateProvider 仅保留可编辑字段 + DeleteModel 补全关联数据清理
	// （链上当前 5，两项改动合并为下一次升级版本 6）。
	// 改动此常量必须同步：bump NativeVersion → go run ./tools/pin-contract-version
	// → 升级链上 → 更新本测试。
	assert.Equal(t, uint32(6), NativeVersion)
}
