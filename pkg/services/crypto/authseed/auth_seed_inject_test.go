package authseed

// auth seed 一次性初始化单测（docs/encryption-design.md §4.1，GQL initAuthSeed
// 的实现核心 InitAuthSeed）。
//
// 覆盖失败语义：
//   - DKG 未就绪 = 临时态（ErrDKGNotReady），可重试；
//   - 创世门控逻辑（authSeedGenesisReady）的临时态/配置错误分类。
//
// 端到端密封/解密密码学原语由 pkg/proxy-reenc/mod_test.go 与
// auth_seed_p2p_test.go 覆盖；「已密封拒绝重复初始化」由合约
// SetSeed 的 existing != nil 分支保证（auth 合约测试覆盖）。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	teechain "github.com/computeflux/tee-provider/tee-chain"
)

// TestAuthSeedGenesisReady_DkgNotReady 验证 DKG 未就绪（无群公钥）时
// authSeedGenesisReady 返回 ErrDKGNotReady（临时态），而非其它错误。
func TestAuthSeedGenesisReady_DkgNotReady(t *testing.T) {
	chain := &teechain.TeeChain{}
	err := authSeedGenesisReady(chain)
	require.Error(t, err)
	assert.ErrorIs(t, err, teechain.ErrDKGNotReady)
	assert.NotErrorIs(t, err, ErrGenesisAnchorMismatch)
}

// TestInitAuthSeed_DkgNotReadyIsTemporary 验证 DKG 未就绪时 InitAuthSeed
// 返回可重试的 ErrDKGNotReady（而非误判为已密封或有害态）。
func TestInitAuthSeed_DkgNotReadyIsTemporary(t *testing.T) {
	chain := &teechain.TeeChain{}
	err := InitAuthSeed(chain)
	require.Error(t, err)
	assert.ErrorIs(t, err, teechain.ErrDKGNotReady)
	assert.NotErrorIs(t, err, ErrSeedAlreadySealed)
	assert.NotErrorIs(t, err, ErrGenesisAnchorMismatch)
}
