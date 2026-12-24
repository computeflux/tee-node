package gateway

import (
	"testing"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/computeflux/tee-provider/tee-chain/runtime/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testChainID 测试用主链 ID（与 relay 一致：chainID + nonce 唯一确定一笔跨链充值）
const testChainID uint32 = 420420417

func newTestGateway() (*Gateway, *testutil.MockRuntime) {
	rt := testutil.NewMockRuntime()
	return NewGateway(rt), rt
}

// seedProvider 先给当前调用者充值 deposit 积分，再注册 provider（质押从可用余额扣除），返回 providerID。
func seedProvider(t *testing.T, gw *Gateway, rt *testutil.MockRuntime, name string, deposit uint64) uint64 {
	t.Helper()
	user := rt.Caller
	rt.System = true
	require.NoError(t, GatewayMutation{Gateway: *gw}.Recharge(user, deposit, testChainID, 1))
	rt.System = false

	m := GatewayMutation{Gateway: *gw}
	require.NoError(t, m.CreateProvider(name, "", "", RegionAsiaEast, deposit))

	q := GatewayQuery{Gateway: *gw}
	provOpt, err := q.GetProviderByOwner()
	require.NoError(t, err)
	id, err := provOpt.UnWrap()
	require.NoError(t, err)
	return id
}

// ── Provider Tests ───────────────────────────────────────

func TestGateway_CreateProvider_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	rt.System = true
	require.NoError(t, m.Recharge(rt.Caller, 200_000_000, testChainID, 1))
	rt.System = false
	err := m.CreateProvider("AI Corp", "https://logo.png", "Best AI", RegionAsiaEast, 200_000_000)
	require.NoError(t, err)

	// Query back
	q := GatewayQuery{*gw}
	provOpt, err := q.GetProviderByOwner()
	require.NoError(t, err)
	require.True(t, provOpt.IsSome())

	provID, err := provOpt.UnWrap()
	require.NoError(t, err)
	prov, err := q.GetProvider(provID)
	require.NoError(t, err)
	require.NotNil(t, prov)
	assert.Equal(t, "AI Corp", prov.Name)
	assert.Equal(t, rt.Caller, prov.Owner)
	assert.Equal(t, uint64(200_000_000), prov.Deposit)
	assert.True(t, prov.IsActive)
}

func TestGateway_CreateProvider_DuplicateOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	err := m.CreateProvider("AI Corp 2", "", "", RegionAsiaEast, 200_000_000)
	assert.ErrorContains(t, err, "already exists")
}

func TestGateway_CreateProvider_DuplicateName(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)

	// Change caller to simulate different owner on same store
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x02}}
	err := m.CreateProvider("AI Corp", "", "", RegionAsiaEast, 200_000_000)
	assert.ErrorContains(t, err, "already exists")
}

func TestGateway_UpdateProvider_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	id, _ := provOpt.UnWrap()

	before, err := q.GetProvider(id)
	require.NoError(t, err)

	err = m.UpdateProvider(id, "New Name", "https://new-logo.png", "New Desc", RegionEurope)
	require.NoError(t, err)

	prov, err := q.GetProvider(id)
	require.NoError(t, err)
	assert.Equal(t, "New Name", prov.Name)
	assert.Equal(t, "https://new-logo.png", prov.LogoURL)
	assert.Equal(t, "New Desc", prov.Description)
	assert.Equal(t, uint8(RegionEurope), prov.Region)
	// 合约保护字段不受 UpdateProvider 影响
	assert.Equal(t, before.ModelIds, prov.ModelIds)
	assert.Equal(t, before.Deposit, prov.Deposit)
	assert.Equal(t, before.FeeRate, prov.FeeRate)
	assert.Equal(t, before.Priority, prov.Priority)
	assert.Equal(t, before.UptimeSLA, prov.UptimeSLA)
	assert.Equal(t, before.IsActive, prov.IsActive)
}

func TestGateway_UpdateProvider_NotOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	id, _ := provOpt.UnWrap()

	rt.Caller = store.UniAddr{T: 1, V: []byte{0x99}}
	err := m.UpdateProvider(id, "New Name", "", "", 0)
	assert.ErrorIs(t, err, ErrNotOwner)
}

func TestGateway_CreateProvider_ReservedName(t *testing.T) {
	gw, _ := newTestGateway()
	m := GatewayMutation{*gw}

	for _, name := range []string{"Edge", "edge", "MININGPOOL", "MiningPool", "tee", "TEE"} {
		err := m.CreateProvider(name, "", "", RegionAsiaEast, 200_000_000)
		assert.ErrorContains(t, err, "route prefix", "name=%q", name)
	}
}

func TestGateway_CreateProvider_StakesBalance(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	// 余额 500M，质押 200M → 可用余额 300M
	rt.System = true
	require.NoError(t, m.Recharge(rt.Caller, 500_000_000, testChainID, 1))
	rt.System = false
	require.NoError(t, m.CreateProvider("AI Corp", "", "", RegionAsiaEast, 200_000_000))

	q := GatewayQuery{*gw}
	cred, err := q.GetCredit(rt.Caller)
	require.NoError(t, err)
	assert.Equal(t, int64(300_000_000), cred)

	prov, err := q.GetProvider(0)
	require.NoError(t, err)
	assert.Equal(t, uint64(200_000_000), prov.Deposit)
}

func TestGateway_CreateProvider_InsufficientBalance(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	// 无余额 → ErrLowCredit
	assert.ErrorIs(t, m.CreateProvider("AI Corp", "", "", RegionAsiaEast, 200_000_000), ErrLowCredit)

	// 余额不足（100M < 200M）→ ErrLowCredit
	rt.System = true
	require.NoError(t, m.Recharge(rt.Caller, 100_000_000, testChainID, 1))
	rt.System = false
	assert.ErrorIs(t, m.CreateProvider("AI Corp", "", "", RegionAsiaEast, 200_000_000), ErrLowCredit)
}

func TestGateway_CloseProvider_RefundAndReopen(t *testing.T) {
	gw, rt := newTestGateway()
	q := GatewayQuery{*gw}

	m := GatewayMutation{Gateway: *gw}

	// 余额 500M，质押 200M → 可用余额 300M
	rt.System = true
	require.NoError(t, m.Recharge(rt.Caller, 500_000_000, testChainID, 1))
	rt.System = false
	require.NoError(t, m.CreateProvider("AI Corp", "", "", RegionAsiaEast, 200_000_000))

	cred, _ := q.GetCredit(rt.Caller)
	assert.Equal(t, int64(300_000_000), cred)

	// 关闭店铺：质押金返还，owner 映射清除
	require.NoError(t, m.CloseProvider(0))

	cred, _ = q.GetCredit(rt.Caller)
	assert.Equal(t, int64(500_000_000), cred)

	prov, err := q.GetProvider(0)
	require.NoError(t, err)
	assert.False(t, prov.IsActive)

	provOpt, err := q.GetProviderByOwner()
	require.NoError(t, err)
	assert.False(t, provOpt.IsSome())

	// 重复关闭 → 拒绝
	assert.ErrorContains(t, m.CloseProvider(0), "already closed")

	// 重新开店需重新质押（300M）
	require.NoError(t, m.CreateProvider("AI Corp 2", "", "", RegionAsiaEast, 300_000_000))
	cred, _ = q.GetCredit(rt.Caller)
	assert.Equal(t, int64(200_000_000), cred)
}

func TestGateway_CloseProvider_NotOwner(t *testing.T) {
	gw, rt := newTestGateway()
	seedProvider(t, gw, rt, "AI Corp", 200_000_000)

	rt.Caller = store.UniAddr{T: 1, V: []byte{0x99}}
	assert.ErrorIs(t, GatewayMutation{Gateway: *gw}.CloseProvider(0), ErrNotOwner)
}

func TestGateway_CloseProvider_RemovesModelsFromRoutes(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{Gateway: *gw}
	q := GatewayQuery{Gateway: *gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	// 建路由并加入模型 0
	rt.System = true
	routeRes := m.CreateRoute("miningpool/close-test", MiningPoolRoute, 0, 1_000_000, 0, 500_000, 0, 2_000_000, true)
	require.True(t, routeRes.IsOk())
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	require.NoError(t, m.AdminAddModelToRoute(0, routeID))
	rt.System = false

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.Contains(t, route.ModelIds, uint64(0))

	// 关闭店铺后, 模型应从路由中移除
	require.NoError(t, m.CloseProvider(0))

	route, err = q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, uint64(0))
}

func TestGateway_AddDeposit(t *testing.T) {
	gw, rt := newTestGateway()
	q := GatewayQuery{*gw}
	m := GatewayMutation{Gateway: *gw}

	// 余额 500M，质押 200M 后追加 100M → 可用余额 200M，deposit 300M
	rt.System = true
	require.NoError(t, m.Recharge(rt.Caller, 500_000_000, testChainID, 1))
	rt.System = false
	require.NoError(t, m.CreateProvider("AI Corp", "", "", RegionAsiaEast, 200_000_000))
	require.NoError(t, m.AddDeposit(0, 100_000_000))

	cred, err := q.GetCredit(rt.Caller)
	require.NoError(t, err)
	assert.Equal(t, int64(200_000_000), cred)

	prov, err := q.GetProvider(0)
	require.NoError(t, err)
	assert.Equal(t, uint64(300_000_000), prov.Deposit)

	// 余额不足（剩余 200M < 300M）→ ErrLowCredit
	assert.ErrorIs(t, m.AddDeposit(0, 300_000_000), ErrLowCredit)

	// 零金额 → ErrZeroAmount；非 owner → ErrNotOwner
	assert.ErrorIs(t, m.AddDeposit(0, 0), ErrZeroAmount)
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x99}}
	assert.ErrorIs(t, m.AddDeposit(0, 1), ErrNotOwner)
}

func TestGateway_UpdateProvider_ReservedName(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	id, _ := provOpt.UnWrap()

	err := m.UpdateProvider(id, "Edge", "", "", 0)
	assert.ErrorContains(t, err, "route prefix")
}

// ── Model Tests ──────────────────────────────────────────

func TestGateway_RegisterModel_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	err := m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, "")
	require.NoError(t, err)

	count, err := q.GetModelCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), count)

	models, err := q.ListModels(0, 10)
	require.NoError(t, err)
	require.Len(t, models, 1)
	assert.Equal(t, "gpt-4", models[0].Name)
}

// TestGateway_PutProviderKey 门限加密 provider key 的密文读写（链上只存密文）。
func TestGateway_PutProviderKey(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	s := GatewaySecret{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, ""))

	key := EncryptedProviderKey{
		ModelID:    0,
		ProviderID: 0,
		KeyID:      42,
		EncCmt:     []byte{0x01, 0x02},
		EncScrt:    [][]byte{{0x03}, {0x04}},
	}
	require.NoError(t, m.PutProviderKey(key))

	got, err := s.GetProviderKey(42)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, key, *got)

	// 同 keyID 覆盖（轮换）
	key.EncCmt = []byte{0x09}
	require.NoError(t, m.PutProviderKey(key))
	got, err = s.GetProviderKey(42)
	require.NoError(t, err)
	assert.Equal(t, []byte{0x09}, got.EncCmt)

	// 空密文拒绝
	err = m.PutProviderKey(EncryptedProviderKey{ModelID: 0, KeyID: 43})
	assert.ErrorContains(t, err, "ciphertext cannot be empty")

	// 非 owner 拒绝
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x99}}
	err = m.PutProviderKey(EncryptedProviderKey{ModelID: 0, ProviderID: 0, KeyID: 44, EncCmt: []byte{1}, EncScrt: [][]byte{{2}}})
	assert.ErrorIs(t, err, ErrNotOwner)
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x01}}

	// DeleteModel 连带清理密文
	require.NoError(t, m.DeleteModel(0))
	got, err = s.GetProviderKey(42)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestGateway_RegisterModel_WithoutProvider(t *testing.T) {
	gw, _ := newTestGateway()
	m := GatewayMutation{*gw}

	// Without provider, RegisterModel returns nil (not an error) in current implementation
	err := m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, "")
	assert.NoError(t, err)
}

func TestGateway_RegisterModel_DuplicateName(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, ""))

	err := m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, "")
	assert.ErrorContains(t, err, "already exists")
}

func TestGateway_DeactivateAndActiveModel(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, ""))

	active, err := q.ListActiveModels(0, 10)
	require.NoError(t, err)
	require.Len(t, active, 1)

	require.NoError(t, m.DeactivateModel(0))

	active, err = q.ListActiveModels(0, 10)
	require.NoError(t, err)
	assert.Len(t, active, 0)

	require.NoError(t, m.ActiveModel(0))

	active, err = q.ListActiveModels(0, 10)
	require.NoError(t, err)
	assert.Len(t, active, 1)
}

func TestGateway_GetModelByName(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 5000, 2500, 15000, OpenAI, "", 0, 0, false, ""))

	provOpt, _ := q.GetProviderByOwner()
	pid, _ := provOpt.UnWrap()

	mi, err := q.GetModelByName(pid, "gpt-4")
	require.NoError(t, err)
	require.NotNil(t, mi)
	assert.Equal(t, "gpt-4", mi.Data.Name)
}

// TestGateway_DeleteModel_CleansAllReferences 完全删除模型应清理所有关联数据。
func TestGateway_DeleteModel_CleansAllReferences(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}
	s := GatewaySecret{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))

	// 把模型加入路由（产生 routeApplications 记录并写入路由 ModelIds）
	rt.System = true
	routeRes := m.CreateRoute("MiningPool", MiningPoolRoute, 0, 10, 0, 10, 0, 10, false)
	require.True(t, routeRes.IsOk())
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	require.NoError(t, m.AdminAddModelToRoute(0, routeID))
	rt.System = false

	// 模拟价格越界挂起记录 + 已配置的加密 provider key
	require.NoError(t, gw.routeSuspended.Set(rt.Txn, uint64(0), routeID))
	require.NoError(t, m.PutProviderKey(EncryptedProviderKey{
		ModelID: 0, ProviderID: 0, KeyID: 99, EncCmt: []byte{1}, EncScrt: [][]byte{{2}},
	}))

	// Owner 删除模型
	require.NoError(t, m.DeleteModel(0))

	model, err := q.GetModel(0)
	require.NoError(t, err)
	assert.Nil(t, model)

	prov, err := q.GetProvider(0)
	require.NoError(t, err)
	assert.NotContains(t, prov.ModelIds, uint64(0))

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, uint64(0))

	meta, err := gw.modelPriceMeta.Get(rt.Txn, 0)
	require.NoError(t, err)
	assert.Nil(t, meta)

	suspended, err := gw.routeSuspended.Get(rt.Txn, 0)
	require.NoError(t, err)
	assert.Nil(t, suspended)

	apps, err := q.ListRouteApplicationsByModel(0)
	require.NoError(t, err)
	assert.Empty(t, apps)

	key, err := s.GetProviderKey(99)
	require.NoError(t, err)
	assert.Nil(t, key)
}

func TestGateway_DeleteModel_NotOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))

	rt.Caller = store.UniAddr{T: 1, V: []byte{0x99}}
	err := m.DeleteModel(0)
	assert.ErrorIs(t, err, ErrNotOwner)

	model, err := q.GetModel(0)
	require.NoError(t, err)
	assert.NotNil(t, model)
}

// ── API Key Tests ────────────────────────────────────────

func TestGateway_RegisterAndLookupAPIKey(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	keyHash := make([]byte, 32)
	copy(keyHash, []byte("hash-of-api-key-123456789012345"))

	err := m.RegisterAPIKey(keyHash, "test", 100)
	require.NoError(t, err)

	info, err := q.LookupAPIKey(keyHash)
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, rt.Caller, info.Owner)
	assert.Equal(t, uint32(100), info.RateLimit)
	assert.True(t, info.IsActive)
}

func TestGateway_RegisterAPIKey_Duplicate(t *testing.T) {
	gw, _ := newTestGateway()
	m := GatewayMutation{*gw}

	keyHash := make([]byte, 32)
	require.NoError(t, m.RegisterAPIKey(keyHash, "test", 100))

	err := m.RegisterAPIKey(keyHash, "test", 200)
	assert.ErrorContains(t, err, "already registered")
}

func TestGateway_RevokeAPIKey(t *testing.T) {
	gw, _ := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	keyHash := make([]byte, 32)
	require.NoError(t, m.RegisterAPIKey(keyHash, "test", 100))
	require.NoError(t, m.RevokeAPIKey(keyHash))

	info, err := q.LookupAPIKey(keyHash)
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.False(t, info.IsActive)
}

func TestGateway_RevokeAPIKey_NotOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	keyHash := make([]byte, 32)
	require.NoError(t, m.RegisterAPIKey(keyHash, "test", 100))

	// Change caller on same store
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x02}}
	err := m.RevokeAPIKey(keyHash)
	assert.ErrorIs(t, err, ErrNotOwner)
}

func TestGateway_GetAPIKeysByOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	keyHash1 := make([]byte, 32)
	keyHash2 := make([]byte, 32)
	keyHash2[0] = 0x01

	require.NoError(t, m.RegisterAPIKey(keyHash1, "test", 100))
	require.NoError(t, m.RegisterAPIKey(keyHash2, "test", 200))

	keys, err := q.GetAPIKeysByOwner(rt.Caller)
	require.NoError(t, err)
	assert.Len(t, keys, 2)
}

// ── Credit Tests ─────────────────────────────────────────

func TestGateway_Recharge_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true

	err := m.Recharge(user, 1000, testChainID, 1)
	require.NoError(t, err)

	credit, err := q.GetCredit(user)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), credit)
}

func TestGateway_Recharge_RequiresSystem(t *testing.T) {
	gw, _ := newTestGateway()
	m := GatewayMutation{*gw}

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	err := m.Recharge(user, 1000, testChainID, 1)
	assert.ErrorContains(t, err, "not sudo")
}

func TestGateway_Recharge_DuplicateNonce(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true

	require.NoError(t, m.Recharge(user, 1000, testChainID, 1))
	credit1, _ := q.GetCredit(user)

	// 同一 (chainID, nonce) 再次充值应被静默跳过（return nil），余额不变
	require.NoError(t, m.Recharge(user, 2000, testChainID, 1))
	credit2, _ := q.GetCredit(user)
	assert.Equal(t, credit1, credit2)

	// 不同 nonce 可以正常充值
	require.NoError(t, m.Recharge(user, 3000, testChainID, 2))
	credit3, _ := q.GetCredit(user)
	assert.Equal(t, credit1+3000, credit3)

	// 不同链上的相同 nonce 是不同事件，可以正常充值
	require.NoError(t, m.Recharge(user, 500, testChainID+1, 1))
	credit4, _ := q.GetCredit(user)
	assert.Equal(t, credit3+500, credit4)

	// nonce=0 不是合法的 relay 事件序号，静默跳过
	require.NoError(t, m.Recharge(user, 700, testChainID, 0))
	credit5, _ := q.GetCredit(user)
	assert.Equal(t, credit4, credit5)

	// 充值历史里记录了跨链凭据（chainID + nonce）与侧链区块高度
	records, err := q.GetRechargeHistory(user, 0, 10)
	require.NoError(t, err)
	require.Len(t, records, 3)
	assert.Equal(t, uint64(500), records[0].Amount)
	assert.Equal(t, uint32(testChainID+1), records[0].ChainID)
	assert.Equal(t, uint64(1), records[0].Nonce)
	assert.Equal(t, uint32(testChainID), records[1].ChainID)
	assert.Equal(t, uint64(2), records[1].Nonce)
	assert.Equal(t, uint64(1), records[2].Nonce)
	// V34 起新充值记录必须携带侧链区块高度
	for _, r := range records {
		assert.Greater(t, r.BlockHeight, uint64(0))
	}
}

// TestGateway_Recharge_BlockHeight 新充值记录的 BlockHeight 等于写入时的侧链区块高度。
func TestGateway_Recharge_BlockHeight(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	rt.Height = 12345
	require.NoError(t, m.Recharge(user, 1000, testChainID, 1))

	records, err := q.GetRechargeHistory(user, 0, 10)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, uint64(12345), records[0].BlockHeight)
}

// TestGateway_C2C_AddCredit_BlockHeight c2c 放款（GatewaySecret.AddCredit）写入的充值记录
// 也必须携带侧链区块高度，否则会被前端/查询误判为 V34 之前的旧记录。
func TestGateway_C2C_AddCredit_BlockHeight(t *testing.T) {
	gw, rt := newTestGateway()
	s := GatewaySecret{Gateway: *gw}
	q := GatewayQuery{*gw}

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.Height = 54321
	require.NoError(t, s.AddCredit(user, 100))

	records, err := q.GetRechargeHistory(user, 0, 10)
	require.NoError(t, err)
	require.Len(t, records, 1)
	// c2c 放款非跨链来源，ChainID/Nonce 为 0，但 BlockHeight 必须 > 0
	assert.Equal(t, uint32(0), records[0].ChainID)
	assert.Equal(t, uint64(0), records[0].Nonce)
	assert.Equal(t, uint64(54321), records[0].BlockHeight)
}

func TestGateway_TransferCredit_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	from := store.UniAddr{T: 1, V: []byte{0xAB}}
	to := store.UniAddr{T: 1, V: []byte{0xCD}}

	rt.System = true
	require.NoError(t, m.Recharge(from, 1000, testChainID, 1))
	rt.System = false

	// Transfer from caller
	rt.Caller = from
	require.NoError(t, m.TransferCredit(to, 600))

	fromCredit, err := q.GetCredit(from)
	require.NoError(t, err)
	assert.Equal(t, int64(400), fromCredit)

	toCredit, err := q.GetCredit(to)
	require.NoError(t, err)
	assert.Equal(t, int64(600), toCredit)

	history, err := q.GetTransferHistory(from, 0, 10)
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, from, history[0].From)
	assert.Equal(t, to, history[0].To)
	assert.Equal(t, uint64(600), history[0].Amount)
}

func TestGateway_TransferCredit_Insufficient(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	from := store.UniAddr{T: 1, V: []byte{0xAB}}
	to := store.UniAddr{T: 1, V: []byte{0xCD}}

	rt.System = true
	require.NoError(t, m.Recharge(from, 1000, testChainID, 1))
	rt.System = false

	rt.Caller = from
	err := m.TransferCredit(to, 2000)
	assert.ErrorIs(t, err, ErrLowCredit)
}

func TestGateway_TransferCredit_ZeroAmount(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	from := store.UniAddr{T: 1, V: []byte{0xAB}}
	to := store.UniAddr{T: 1, V: []byte{0xCD}}

	rt.System = true
	require.NoError(t, m.Recharge(from, 1000, testChainID, 1))
	rt.System = false

	rt.Caller = from
	require.NoError(t, m.TransferCredit(to, 0))

	fromCredit, _ := q.GetCredit(from)
	assert.Equal(t, int64(1000), fromCredit)
}

func TestGateway_SettleUsage_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	// Setup: create provider + model + recharge user
	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 1))
	rt.System = false

	// Settle must be called by node (T == 0)
	rt.Caller.T = 0

	// Settle: in=1000 tokens, out=500 tokens → cost = (1000*1000000 + 500*2000000) / 1000000 = 2002
	err := m.SettleUsageWithRoute([]SettlementWithRoute{
		{
			User:       user,
			RouteID:    store.NewNone[uint64](),
			ModelID:    0,
			ProviderID: 0,
			TokenIn:    1000,
			TokenOut:   500,
			Count:      1,
			Nonce:      []byte{0x01, 0x02, 0x03, 0x04},
		},
	})
	require.NoError(t, err)

	// Check user credit decreased
	credit, err := q.GetCredit(user)
	require.NoError(t, err)
	assert.Less(t, credit, int64(1_000_000))

	// Check provider credit increased
	provCredit, err := q.GetProviderCredit(0)
	require.NoError(t, err)
	assert.Greater(t, provCredit, uint64(0))

	// V34 起新结算记录必须携带侧链区块高度
	userRecords, err := q.GetUserSettlementHistory(user, 0, 10)
	require.NoError(t, err)
	require.Len(t, userRecords, 1)
	assert.Greater(t, userRecords[0].BlockHeight, uint64(0))
}

// TestGateway_SettleUsage_BlockHeight 新结算记录的 BlockHeight 等于写入时的侧链区块高度。
func TestGateway_SettleUsage_BlockHeight(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 1))
	rt.System = false

	rt.Caller.T = 0
	rt.Height = 67890
	require.NoError(t, m.SettleUsageWithRoute([]SettlementWithRoute{
		{
			User:       user,
			RouteID:    store.NewNone[uint64](),
			ModelID:    0,
			ProviderID: 0,
			TokenIn:    1000,
			TokenOut:   500,
			Count:      1,
			Nonce:      []byte{0x0a, 0x0b, 0x0c, 0x0d},
		},
	}))

	userRecords, err := q.GetUserSettlementHistory(user, 0, 10)
	require.NoError(t, err)
	require.Len(t, userRecords, 1)
	assert.Equal(t, uint64(67890), userRecords[0].BlockHeight)
}

func TestGateway_SettleUsage_DuplicateNonce(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 1))
	rt.System = false

	nonce := []byte{0x01, 0x02, 0x03, 0x04}
	record := SettlementWithRoute{
		User:       user,
		RouteID:    store.NewNone[uint64](),
		ModelID:    0,
		ProviderID: 0,
		TokenIn:    1000,
		TokenOut:   500,
		Count:      1,
		Nonce:      nonce,
	}

	// Settle must be called by node (T == 0)
	rt.Caller.T = 0

	require.NoError(t, m.SettleUsageWithRoute([]SettlementWithRoute{record}))
	// Duplicate record nonce should be silently skipped (return nil), no double charge
	require.NoError(t, m.SettleUsageWithRoute([]SettlementWithRoute{record}))
}

func TestGateway_SettleUsage_ConsecutiveFailDelist(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 1))
	rt.System = false

	// Settle must be called by node (T == 0)
	rt.Caller.T = 0

	// 每周期一条全失败记录（Count=0, FailCount=3），nonce 逐次递增
	settle := func(nonce byte) {
		err := m.SettleUsageWithRoute([]SettlementWithRoute{{
			User:       user,
			RouteID:    store.NewNone[uint64](),
			ProviderID: 0,
			ModelID:    0,
			TokenIn:    1000,
			TokenOut:   500,
			FailCount:  3,
			Nonce:      []byte{nonce},
		}})
		require.NoError(t, err)
	}

	// 前 2 个周期全失败：模型仍在线，连续失败计数递增
	settle(0x01)
	settle(0x02)

	model, err := q.GetModel(0)
	require.NoError(t, err)
	assert.True(t, model.IsActive)
	cnt, err := gw.modelFailPeriods.Get(rt.Txn, 0)
	require.NoError(t, err)
	require.NotNil(t, cnt)
	assert.Equal(t, uint8(2), *cnt)

	// 第 3 个周期全失败：达到阈值，自动下架
	settle(0x03)

	model, err = q.GetModel(0)
	require.NoError(t, err)
	assert.False(t, model.IsActive)
	cnt, err = gw.modelFailPeriods.Get(rt.Txn, 0)
	require.NoError(t, err)
	require.NotNil(t, cnt)
	assert.Equal(t, uint8(3), *cnt)

	// 重新激活后（计数清零），有成功调用不再累计失败，不下架
	require.NoError(t, m.ActiveModel(0))
	require.NoError(t, m.SettleUsageWithRoute([]SettlementWithRoute{{
		User:       user,
		RouteID:    store.NewNone[uint64](),
		ProviderID: 0,
		ModelID:    0,
		TokenIn:    1000,
		TokenOut:   500,
		Count:      2,
		Nonce:      []byte{0x04},
	}}))

	model, err = q.GetModel(0)
	require.NoError(t, err)
	assert.True(t, model.IsActive)
	cnt, err = gw.modelFailPeriods.Get(rt.Txn, 0)
	require.NoError(t, err)
	require.NotNil(t, cnt)
	assert.Equal(t, uint8(0), *cnt)
}

func TestGateway_SettleUsageWithRoute_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	// Setup: create provider + model
	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	// Create route with different prices and join model 0
	rt.System = true
	routeRes := m.CreateRoute("miningpool/test", MiningPoolRoute, 0, 2_000_000, 0, 1_000_000, 0, 4_000_000, true)
	require.True(t, routeRes.IsOk())
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	require.NoError(t, m.AdminAddModelToRoute(0, routeID))
	rt.System = false

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 2)) // nonce 全局递增：seedProvider 已用 1
	rt.System = false

	// Settle by node (T == 0)
	rt.Caller.T = 0

	// 供应商定价（模型价格 in=1M, out=2M）：cost = (1000*1000000 + 500*2000000) / 1000000 = 2000
	err = m.SettleUsageWithRoute([]SettlementWithRoute{
		{
			User:       user,
			RouteID:    store.NewSome(routeID),
			ProviderID: 0,
			ModelID:    0,
			TokenIn:    1000,
			TokenOut:   500,
			Count:      1,
			Nonce:      []byte{0x05, 0x06, 0x07, 0x08},
		},
	})
	require.NoError(t, err)

	// 结算按供应商（模型）价格精确扣费：1_000_000 - 2000
	creditNow, err := q.GetCredit(user)
	require.NoError(t, err)
	assert.Equal(t, int64(998_000), creditNow)

	// User credit decreased
	credit, err := q.GetCredit(user)
	require.NoError(t, err)
	assert.Less(t, credit, int64(1_000_000))

	// Provider credit increased
	provCredit, err := q.GetProviderCredit(0)
	require.NoError(t, err)
	assert.Greater(t, provCredit, uint64(0))

	// Provider reputation must NOT be updated for route settlement
	prov, err := q.GetProvider(0)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), prov.TotalRequests)
	assert.Equal(t, uint32(0), prov.SuccessRate)
}

func TestGateway_Withdraw_Success(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	// ApplyWithdraw requires caller.T == 2 and matching provider owner
	rt.Caller.T = 2
	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 1))
	rt.System = false

	// Settle must be called by node (T == 0)
	rt.Caller.T = 0
	require.NoError(t, m.SettleUsageWithRoute([]SettlementWithRoute{
		{User: user, RouteID: store.NewNone[uint64](), ModelID: 0, ProviderID: 0, TokenIn: 1000000, TokenOut: 500000, Count: 1, Nonce: []byte{0x01}},
	}))

	provCredit, _ := q.GetProviderCredit(0)
	require.Greater(t, provCredit, uint64(0))

	// ApplyWithdraw as provider owner with allowed chainID
	rt.Caller.T = 2
	require.NoError(t, m.ApplyWithdraw(420420417, []byte{}, 0, provCredit, []byte("nonce1")))

	provCreditAfter, _ := q.GetProviderCredit(0)
	assert.Equal(t, uint64(0), provCreditAfter)
}

func TestGateway_Withdraw_RequiresSystem(t *testing.T) {
	gw, _ := newTestGateway()
	m := GatewayMutation{*gw}

	// Default caller type (T:1) is not allowed for any chainID
	err := m.ApplyWithdraw(0, []byte{}, 0, 100, []byte("nonce1"))
	assert.ErrorContains(t, err, "chainID not allowed for user type")
}

func TestGateway_Withdraw_InsufficientCredit(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	// ApplyWithdraw requires caller.T == 2 and matching provider owner
	rt.Caller.T = 2
	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1_000_000, 500_000, 2_000_000, OpenAI, "", 0, 0, false, ""))

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	rt.System = true
	require.NoError(t, m.Recharge(user, 1_000_000, testChainID, 1))
	rt.System = false

	// Settle must be called by node (T == 0)
	rt.Caller.T = 0
	// Settle a small amount first
	require.NoError(t, m.SettleUsageWithRoute([]SettlementWithRoute{
		{User: user, RouteID: store.NewNone[uint64](), ModelID: 0, ProviderID: 0, TokenIn: 1000, TokenOut: 500, Count: 1, Nonce: []byte{0x01}},
	}))

	// Try to withdraw more than earned as provider owner with allowed chainID
	rt.Caller.T = 2
	err := m.ApplyWithdraw(420420417, []byte{}, 0, 1_000_000, []byte("nonce1"))
	assert.ErrorIs(t, err, ErrLowCredit)
}

// ── Route Tests ──────────────────────────────────────────

func TestGateway_ApplyJoinRoute_OnlyOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	provID, _ := provOpt.UnWrap()

	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))
	models, err := q.ListProviderModels(provID)
	require.NoError(t, err)
	require.Len(t, models, 1)
	modelID := models[0].ID

	// CreateRoute requires system caller.
	rt.System = true
	_, _ = m.CreateRoute("dummy", MiningPoolRoute, 0, 0, 0, 0, 0, 0, false).UnWrap()
	routeRes := m.CreateRoute("MiningPool", MiningPoolRoute, 0, 10, 0, 10, 0, 10, false)
	rt.System = false
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	require.NotZero(t, routeID)

	// 模型 Owner 提交申请（取代旧的自助加入）
	require.NoError(t, m.ApplyJoinRoute(modelID, routeID, "want in route"))

	// 其他调用者不能替 Owner 申请
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x02}}
	err = m.ApplyJoinRoute(modelID, routeID, "x")
	assert.ErrorContains(t, err, "only model owner")
}

func TestGateway_LeaveRoute_OnlyOwner(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	provID, _ := provOpt.UnWrap()

	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))
	models, err := q.ListProviderModels(provID)
	require.NoError(t, err)
	require.Len(t, models, 1)
	modelID := models[0].ID

	// CreateRoute requires system caller.
	rt.System = true
	_, _ = m.CreateRoute("dummy", MiningPoolRoute, 0, 0, 0, 0, 0, 0, false).UnWrap()
	routeRes := m.CreateRoute("MiningPool", MiningPoolRoute, 0, 10, 0, 10, 0, 10, false)
	rt.System = false
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	require.NotZero(t, routeID)

	// 管理员直接拉入（审批制下 Owner 无法自助加入）
	rt.System = true
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	rt.System = false

	// other caller cannot leave
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x02}}
	err = m.LeaveRoute(modelID, routeID)
	assert.ErrorContains(t, err, "only model owner")

	// owner can leave
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x01}}
	require.NoError(t, m.LeaveRoute(modelID, routeID))
}
func TestGateway_AdminAddModelToRoute_ModelIds(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	provID, _ := provOpt.UnWrap()

	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))
	require.NoError(t, m.RegisterModel("gpt-4o", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))
	require.NoError(t, m.RegisterModel("claude-3", "", ModalityText, 128000, 1, 1, 1, Anthropic, "", 0, 0, false, ""))

	models, err := q.ListProviderModels(provID)
	require.NoError(t, err)
	require.Len(t, models, 3)

	// CreateRoute requires system caller.
	rt.System = true
	routeRes := m.CreateRoute("MultiModelRoute", MiningPoolRoute, 0, 10, 0, 10, 0, 10, false)
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)

	for _, model := range models {
		require.NoError(t, m.AdminAddModelToRoute(model.ID, routeID))
	}
	rt.System = false

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	require.NotNil(t, route)
	require.Len(t, route.ModelIds, 3)
	assert.ElementsMatch(t, []uint64{0, 1, 2}, route.ModelIds)

	routeByName, err := q.GetRouteByName("MultiModelRoute")
	require.NoError(t, err)
	require.NotNil(t, routeByName)
	require.Len(t, routeByName.Data.ModelIds, 3)
	assert.ElementsMatch(t, []uint64{0, 1, 2}, routeByName.Data.ModelIds)

	routes, err := q.ListRoutes(0, 10)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	require.Len(t, routes[0].Data.ModelIds, 3)
	assert.ElementsMatch(t, []uint64{0, 1, 2}, routes[0].Data.ModelIds)
}
func TestGateway_AdminAddModelToRoute_PersonalToEdge(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "Personal AI", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	provID, _ := provOpt.UnWrap()

	require.NoError(t, m.RegisterModel("local-llm", "", ModalityText, 128000, 1, 1, 1, 9999, "", 0, 0, false, ""))
	models, err := q.ListProviderModels(provID)
	require.NoError(t, err)
	require.Len(t, models, 1)
	modelID := models[0].ID

	rt.System = true
	routeRes := m.CreateRoute("EdgePool", EdgeRoute, 0, 10, 0, 10, 0, 10, false)
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	rt.System = false

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	require.NotNil(t, route)
	require.Len(t, route.ModelIds, 1)
	assert.Equal(t, uint64(0), route.ModelIds[0])
}

func TestGateway_ApplyJoinRoute_MismatchedTypeFails(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	provOpt, _ := q.GetProviderByOwner()
	provID, _ := provOpt.UnWrap()

	require.NoError(t, m.RegisterModel("gpt-4", "", ModalityText, 128000, 1, 1, 1, OpenAI, "", 0, 0, false, ""))
	models, err := q.ListProviderModels(provID)
	require.NoError(t, err)
	require.Len(t, models, 1)
	modelID := models[0].ID

	rt.System = true
	routeRes := m.CreateRoute("EdgePool", EdgeRoute, 0, 10, 0, 10, 0, 10, false)
	routeID, err := routeRes.UnWrap()
	require.NoError(t, err)
	rt.System = false

	err = m.ApplyJoinRoute(modelID, routeID, "x")
	assert.ErrorContains(t, err, "does not match route type")
}

// ── History 分页（offset/limit 语义）─────────────────────────

// TestGateway_SettlementHistoryPaging 结算历史分页: 倒序、从最新起跳过 offset 条、
// 每页最多 limit 条（修复前起始游标多跳一条, 每页只返回 limit-1 条）。
func TestGateway_SettlementHistoryPaging(t *testing.T) {
	gw, _ := newTestGateway()
	q := GatewayQuery{*gw}
	txn := gw.api.GetTxn()

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	const providerID uint64 = 7
	const total = 1200

	for i := 0; i < total; i++ {
		_, err := gw.settlementHistory.Insert(txn, providerID, ProviderSettlementRecord{
			User: user, ModelID: 1, Cost: uint64(i), Count: 1, Time: int64(i),
		})
		require.NoError(t, err)
		_, err = gw.userSettlementHistory.Insert(txn, user, UserSettlementRecord{
			ProviderID: providerID, ModelID: 1, Cost: uint64(i), Count: 1, Time: int64(i),
		})
		require.NoError(t, err)
	}

	// provider 维度: 500 + 500 + 200 拉完
	page1, err := q.GetSettlementHistory(providerID, 0, 500)
	require.NoError(t, err)
	require.Len(t, page1, 500)
	assert.Equal(t, int64(1199), page1[0].Time, "最新一条在前")
	assert.Equal(t, int64(700), page1[499].Time)

	page2, err := q.GetSettlementHistory(providerID, 500, 500)
	require.NoError(t, err)
	require.Len(t, page2, 500)
	assert.Equal(t, int64(699), page2[0].Time)
	assert.Equal(t, int64(200), page2[499].Time)

	page3, err := q.GetSettlementHistory(providerID, 1000, 500)
	require.NoError(t, err)
	require.Len(t, page3, 200)
	assert.Equal(t, int64(199), page3[0].Time)
	assert.Equal(t, int64(0), page3[199].Time)

	// 越界 / 未知 provider / limit=0 → 空
	for _, tc := range []struct {
		name   string
		pid    uint64
		offset uint64
		limit  uint32
	}{
		{"offset=总数", providerID, total, 500},
		{"offset 远超", providerID, 9999, 500},
		{"未知 provider", 999, 0, 500},
		{"limit=0", providerID, 0, 0},
	} {
		got, err := q.GetSettlementHistory(tc.pid, tc.offset, tc.limit)
		require.NoError(t, err, tc.name)
		assert.Empty(t, got, tc.name)
	}

	// user 维度同语义
	u1, err := q.GetUserSettlementHistory(user, 0, 500)
	require.NoError(t, err)
	require.Len(t, u1, 500)
	assert.Equal(t, int64(1199), u1[0].Time)
	u3, err := q.GetUserSettlementHistory(user, 1000, 500)
	require.NoError(t, err)
	require.Len(t, u3, 200)
	assert.Equal(t, int64(0), u3[199].Time)
	uEmpty, err := q.GetUserSettlementHistory(user, total, 500)
	require.NoError(t, err)
	assert.Empty(t, uEmpty)
}

// TestGateway_RechargeTransferHistoryPaging 充值/转账历史分页（修复前 offset>0 恒返回空）。
func TestGateway_RechargeTransferHistoryPaging(t *testing.T) {
	gw, _ := newTestGateway()
	q := GatewayQuery{*gw}
	txn := gw.api.GetTxn()

	user := store.UniAddr{T: 1, V: []byte{0xAB}}
	to := store.UniAddr{T: 1, V: []byte{0xCD}}
	for i := 0; i < 5; i++ {
		_, err := gw.rechargeHistory.Insert(txn, user, RechargeRecord{
			User: user, Amount: uint64(100 * (i + 1)), Time: int64(i),
			ChainID: testChainID, Nonce: uint64(i + 1),
		})
		require.NoError(t, err)
		_, err = gw.transferHistory.Insert(txn, user, TransferRecord{
			From: user, To: to, Amount: uint64(10 * (i + 1)), Time: int64(i),
		})
		require.NoError(t, err)
	}

	// 全量: 最新在前
	all, err := q.GetRechargeHistory(user, 0, 10)
	require.NoError(t, err)
	require.Len(t, all, 5)
	assert.Equal(t, uint64(500), all[0].Amount)
	assert.Equal(t, uint64(100), all[4].Amount)

	// 第二页: 跳过最新 2 条后取 2 条（修复前这里返回空）
	page2, err := q.GetRechargeHistory(user, 2, 2)
	require.NoError(t, err)
	require.Len(t, page2, 2)
	assert.Equal(t, uint64(300), page2[0].Amount)
	assert.Equal(t, uint64(200), page2[1].Amount)

	// 末页 + 越界
	tail, err := q.GetRechargeHistory(user, 4, 10)
	require.NoError(t, err)
	require.Len(t, tail, 1)
	assert.Equal(t, uint64(100), tail[0].Amount)
	empty, err := q.GetRechargeHistory(user, 5, 10)
	require.NoError(t, err)
	assert.Empty(t, empty)

	// 转账历史同语义
	tr, err := q.GetTransferHistory(user, 1, 2)
	require.NoError(t, err)
	require.Len(t, tr, 2)
	assert.Equal(t, uint64(40), tr[0].Amount)
	assert.Equal(t, uint64(30), tr[1].Amount)
}
