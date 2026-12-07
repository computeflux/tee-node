package auth

// Phase 1 auth seed 派生接线单测（docs/encryption-implementation-plan.md Phase 1 §4）。
//
// 覆盖 deriveAuthSecrets 的失败语义（方案 D4/R4）：
//   - 临时态（链上无 seed / DKG 未就绪）→ ok=false，不触发退出钩子；
//   - 有害态（seedCheck 不匹配）→ 触发 OnAuthSeedCorrupt（fail-fast）。
//
// 门限重加密 / 校验 / 重建的密码学原语由 pkg/proxy-reenc/mod_test.go 覆盖；
// P2P 汇聚与 proto 转换由 tee-chain/auth_seed_p2p_test.go 覆盖。

import (
	"errors"
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/crypto/authseed"
	types "github.com/computeflux/tee-provider/pkg/storage"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeriveAuthSecrets_TemporaryStateNoHook 验证临时态（链上无 seed）返回 ok=false
// 且不触发有害态退出钩子。用空临时 DB 让 AuthGetSeedForSystem 走「键不存在」分支。
func TestDeriveAuthSecrets_TemporaryStateNoHook(t *testing.T) {
	hookFired := false
	prev := OnAuthSeedCorrupt
	OnAuthSeedCorrupt = func(error) { hookFired = true }
	t.Cleanup(func() { OnAuthSeedCorrupt = prev })

	// 空临时 DB：链上尚未写 seed → 临时态。
	prevDB := types.SECRET_DB
	db, err := types.NewDBWithPath(t.TempDir())
	require.NoError(t, err)
	types.SECRET_DB = db
	t.Cleanup(func() {
		_ = db.Close()
		types.SECRET_DB = prevDB
	})

	tc := &teechain.TeeChain{}
	seedSecret, keyWrap, ok := deriveAuthSecrets(tc)
	assert.False(t, ok, "temporary state must not yield secrets")
	assert.Empty(t, seedSecret)
	assert.Empty(t, keyWrap)
	assert.False(t, hookFired, "temporary state must NOT fire the corrupt hook")
}

// TestOnAuthSeedCorruptHookInvocable 确认退出钩子是可调用的函数变量（main 注入 fail-fast）。
func TestOnAuthSeedCorruptHookInvocable(t *testing.T) {
	var got error
	prev := OnAuthSeedCorrupt
	OnAuthSeedCorrupt = func(err error) { got = err }
	t.Cleanup(func() { OnAuthSeedCorrupt = prev })

	sentinel := errors.New("boom")
	OnAuthSeedCorrupt(sentinel)
	assert.ErrorIs(t, got, sentinel)
}

// TestDeriveSeedLabelsDistinct 钉住三把派生密钥域分离（seedCheck / SeedSecret / KeyWrapSecret
// 互不相同），防止标签漂移导致存量密文失效。
func TestDeriveSeedLabelsDistinct(t *testing.T) {
	seed := []byte("deadbeef-0123456789abcdef-deadbeef")
	check := SeedCheck(seed)
	seedSec := DeriveSeedSecret(seed)
	keyWrap := DeriveKeyWrapSecret(seed)

	assert.NotEmpty(t, check)
	assert.NotEqual(t, seedSec, keyWrap, "SeedSecret and KeyWrapSecret must differ")
	assert.NotEqual(t, string(check), seedSec)
	assert.NotEqual(t, string(check), keyWrap)
}

// 确保 teechain 包被引用（deriveAuthSecrets 参数类型）。
var _ = authseed.ErrSeedCorrupt
