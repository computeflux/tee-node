package gateway

import (
	"testing"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
	"github.com/computeflux/tee-provider/tee-chain/runtime/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 路由价格区间 + 审批制准入（wi-1796867975-9932）验收测试：
//  1. 路由以价格区间定价，无固定价格、无改价路径；
//  2. 用户只能提交申请，管理员审批通过后入路由；
//  3. 管理员直接拉入同样通过价格区间校验，且落追溯记录；
//  4. 调价越界自动摘除，价格回到区间自动恢复；
//  5. 申请/审批记录可追溯；价格来源与更新时间标注 + 降级策略。

// seedModelWithPrice 给当前 caller 的 provider 注册一个指定价格的模型，返回 modelID。
func seedModelWithPrice(t *testing.T, gw *Gateway, rt *testutil.MockRuntime, name string, in, cached, out uint64) uint64 {
	t.Helper()
	m := GatewayMutation{Gateway: *gw}
	q := GatewayQuery{Gateway: *gw}
	require.NoError(t, m.RegisterModel(name, "", ModalityText, 128000, in, cached, out, OpenAI, "", 0, 0, false, ""))
	provOpt, err := q.GetProviderByOwner()
	require.NoError(t, err)
	provID, err := provOpt.UnWrap()
	require.NoError(t, err)
	models, err := q.ListProviderModels(provID)
	require.NoError(t, err)
	require.Len(t, models, 1)
	return models[0].ID
}

// createTestRoute 以系统身份创建覆盖价格 (10,5,20) 的 MiningPool 路由，返回 routeID。
func createTestRoute(t *testing.T, gw *Gateway, rt *testutil.MockRuntime, name string) uint64 {
	t.Helper()
	m := GatewayMutation{Gateway: *gw}
	rt.System = true
	defer func() { rt.System = false }()
	res := m.CreateRoute(name, MiningPoolRoute, 0, 100, 0, 50, 0, 1000, false)
	require.True(t, res.IsOk())
	routeID, err := res.UnWrap()
	require.NoError(t, err)
	return routeID
}

// ── 纯函数 ────────────────────────────────────────────────

func TestModelPriceInRouteRange(t *testing.T) {
	r := ModelRoute{MinInPrice: 1, MaxInPrice: 10, MinCachedPrice: 0, MaxCachedPrice: 5, MinOutPrice: 2, MaxOutPrice: 20}
	cases := []struct {
		name string
		m    ModelInfoV2
		want bool
	}{
		{"全在区间内", ModelInfoV2{InPrice: 5, CachedPrice: 3, OutPrice: 10}, true},
		{"边界值命中", ModelInfoV2{InPrice: 1, CachedPrice: 0, OutPrice: 20}, true},
		{"输入价高于上限", ModelInfoV2{InPrice: 11, CachedPrice: 3, OutPrice: 10}, false},
		{"输入价低于下限", ModelInfoV2{InPrice: 0, CachedPrice: 3, OutPrice: 10}, false},
		{"缓存价越界", ModelInfoV2{InPrice: 5, CachedPrice: 6, OutPrice: 10}, false},
		{"输出价越界", ModelInfoV2{InPrice: 5, CachedPrice: 3, OutPrice: 21}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ModelPriceInRouteRange(tc.m, r))
		})
	}
}

func TestValidateRouteRange(t *testing.T) {
	require.NoError(t, ValidateRouteRange(0, 100, 0, 50, 0, 1000))
	require.NoError(t, ValidateRouteRange(5, 5, 5, 5, 5, 5))
	assert.ErrorContains(t, ValidateRouteRange(101, 100, 0, 50, 0, 1000), "minInPrice")
	assert.ErrorContains(t, ValidateRouteRange(0, 100, 51, 50, 0, 1000), "minCachedPrice")
	assert.ErrorContains(t, ValidateRouteRange(0, 100, 0, 50, 1001, 1000), "minOutPrice")
}

func TestResolvePriceMeta_Fallback(t *testing.T) {
	model := ModelInfoV2{CreatedAt: 42}

	// 价格源不可用（无标注记录）→ 降级为链上注册价 + 模型创建时间
	fallback := ResolvePriceMeta(nil, model)
	assert.Equal(t, PriceSourceChain, fallback.Source)
	assert.Equal(t, uint64(42), fallback.UpdatedAt)

	// 有标注 → 原样返回
	meta := &ModelPriceMeta{Source: PriceSourceSupplier, UpdatedAt: 7}
	got := ResolvePriceMeta(meta, model)
	assert.Equal(t, PriceSourceSupplier, got.Source)
	assert.Equal(t, uint64(7), got.UpdatedAt)
}

// ── 路由创建：区间校验 ────────────────────────────────────

func TestCreateRoute_InvalidRangeRejected(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	rt.System = true
	res := m.CreateRoute("bad", MiningPoolRoute, 100, 10, 0, 50, 0, 1000, false)
	rt.System = false
	assert.False(t, res.IsOk())
	_, err := res.UnWrap()
	assert.ErrorContains(t, err, "invalid price range")
}

func TestCreateRoute_RangeStored(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	rt.System = true
	res := m.CreateRoute("pool", MiningPoolRoute, 1, 100, 2, 50, 3, 1000, false)
	rt.System = false
	routeID, err := res.UnWrap()
	require.NoError(t, err)

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	// 路由只持有区间，不持有固定价格
	assert.Equal(t, uint64(1), route.MinInPrice)
	assert.Equal(t, uint64(100), route.MaxInPrice)
	assert.Equal(t, uint64(2), route.MinCachedPrice)
	assert.Equal(t, uint64(50), route.MaxCachedPrice)
	assert.Equal(t, uint64(3), route.MinOutPrice)
	assert.Equal(t, uint64(1000), route.MaxOutPrice)
}

// ── 申请 → 审批流程 ───────────────────────────────────────

func TestRouteAdmission_ApplyApproveFlow(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	// 用户提交申请（无法自助加入，只能申请）
	require.NoError(t, m.ApplyJoinRoute(modelID, routeID, "please admit"))

	// 申请记录可追溯：按模型 / 按路由 / 待审批列表均可见
	byModel, err := q.ListRouteApplicationsByModel(modelID)
	require.NoError(t, err)
	require.Len(t, byModel, 1)
	assert.Equal(t, RouteJoinPending, byModel[0].Data.Status)
	assert.Equal(t, "please admit", byModel[0].Data.Reason)
	assert.Equal(t, rt.Caller, byModel[0].Data.Applicant)

	byRoute, err := q.ListRouteApplicationsByRoute(routeID)
	require.NoError(t, err)
	require.Len(t, byRoute, 1)

	pending, err := q.ListPendingRouteApplications()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	appID := pending[0].ID

	// 重复提交被拒绝
	err = m.ApplyJoinRoute(modelID, routeID, "again")
	assert.ErrorContains(t, err, "already pending")

	// 非系统账户不能审批
	err = m.ApproveRouteApplication(appID)
	assert.ErrorContains(t, err, "only system")

	// 管理员审批通过
	rt.System = true
	require.NoError(t, m.ApproveRouteApplication(appID))
	rt.System = false
	// 审批通过 → 模型进入路由
	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.Contains(t, route.ModelIds, modelID)

	model, err := q.GetModel(modelID)
	require.NoError(t, err)
	assert.Equal(t, routeID, model.RouteID)

	// 申请记录变为 Approved 且带审批人/时间
	// 申请记录变为 Approved 且带审批人/时间
	byModel, err = q.ListRouteApplicationsByModel(modelID)
	require.NoError(t, err)
	require.Len(t, byModel, 1)
	assert.Equal(t, RouteJoinApproved, byModel[0].Data.Status)
	assert.Equal(t, rt.Caller, byModel[0].Data.Handler)
	assert.NotZero(t, byModel[0].Data.HandledAt)

	// 已处理的申请不能重复审批
	rt.System = true
	err = m.ApproveRouteApplication(appID)
	rt.System = false
	assert.ErrorContains(t, err, "already handled")
}

func TestRouteAdmission_ApplyOutOfRangeRejected(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	// 输入价 500 超出路由区间上限 100
	modelID := seedModelWithPrice(t, gw, rt, "expensive", 500, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	err := m.ApplyJoinRoute(modelID, routeID, "x")
	assert.ErrorContains(t, err, "price out of route")
}

func TestRouteAdmission_ApproveRechecksPrice(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	require.NoError(t, m.ApplyJoinRoute(modelID, routeID, "x"))

	// 申请后、审批前供应商调价越界
	rt.Caller = store.UniAddr{T: 1, V: []byte{0x01}}
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 500, 5, 20, OpenAI, "", 0, 0, false, "", ""))

	// 审批时复检价格区间 → 拒绝通过
	pending, err := q.ListPendingRouteApplications()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	rt.System = true
	err = m.ApproveRouteApplication(pending[0].ID)
	rt.System = false
	assert.ErrorContains(t, err, "price out of route")

	// 模型未进入路由
	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID)
}

func TestRouteAdmission_RejectFlow(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	require.NoError(t, m.ApplyJoinRoute(modelID, routeID, "x"))

	// 非系统不能拒绝
	err := m.RejectRouteApplication(0, "no")
	assert.ErrorContains(t, err, "only system")

	pending, err := q.ListPendingRouteApplications()
	require.NoError(t, err)
	require.Len(t, pending, 1)

	rt.System = true
	require.NoError(t, m.RejectRouteApplication(pending[0].ID, "capacity full"))
	rt.System = false

	byModel, err := q.ListRouteApplicationsByModel(modelID)
	require.NoError(t, err)
	require.Len(t, byModel, 1)
	assert.Equal(t, RouteJoinRejected, byModel[0].Data.Status)
	assert.Equal(t, "capacity full", byModel[0].Data.Reason)

	// 模型未进入路由
	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID)

	// 被拒后可重新申请
	require.NoError(t, m.ApplyJoinRoute(modelID, routeID, "retry"))
	pending, err = q.ListPendingRouteApplications()
	require.NoError(t, err)
	require.Len(t, pending, 1)
}

// ── 管理员直接拉入 ────────────────────────────────────────

func TestAdminAddModelToRoute_OutOfRangeRejected(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "expensive", 500, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	// 非系统不能拉入
	err := m.AdminAddModelToRoute(modelID, routeID)
	assert.ErrorContains(t, err, "only system")

	// 价格越界：管理员直接拉入同样被拒
	rt.System = true
	err = m.AdminAddModelToRoute(modelID, routeID)
	rt.System = false
	assert.ErrorContains(t, err, "price out of route")

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.Empty(t, route.ModelIds)
}

func TestAdminAddModelToRoute_TraceRecord(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	rt.System = true
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	rt.System = false

	// 直接拉入也落追溯记录（Approved + admin-direct-add）
	byRoute, err := q.ListRouteApplicationsByRoute(routeID)
	require.NoError(t, err)
	require.Len(t, byRoute, 1)
	assert.Equal(t, RouteJoinApproved, byRoute[0].Data.Status)
	assert.Equal(t, "admin-direct-add", byRoute[0].Data.Reason)
	assert.Equal(t, rt.Caller, byRoute[0].Data.Handler)

	// 重复拉入被拒
	rt.System = true
	err = m.AdminAddModelToRoute(modelID, routeID)
	rt.System = false
	assert.ErrorContains(t, err, "already in route")
}

// ── 调价越界自动摘除 / 回归自动恢复 ───────────────────────

func TestUpdateModel_PriceOutOfRange_SuspendAndRestore(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	rt.System = true
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	rt.System = false

	// 调价越界（输入价 10 → 500 > 上限 100）→ 自动停止路由到该模型
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 500, 5, 20, OpenAI, "", 0, 0, false, "", ""))

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID, "越界后应自动摘除")

	model, err := q.GetModel(modelID)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), model.RouteID, "摘除后 RouteID 应清零")

	// 仍越界的其他调价不产生副作用
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 600, 5, 20, OpenAI, "", 0, 0, false, "", ""))
	route, err = q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID)

	// 价格回到区间内 → 自动恢复路由
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 50, 5, 20, OpenAI, "", 0, 0, false, "", ""))

	route, err = q.GetRoute(routeID)
	require.NoError(t, err)
	assert.Contains(t, route.ModelIds, modelID, "价格回归后应自动恢复路由")

	model, err = q.GetModel(modelID)
	require.NoError(t, err)
	assert.Equal(t, routeID, model.RouteID)
}

func TestUpdateRoute_RangeChangeSuspendsOutOfRange(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	rt.System = true
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))

	// 收窄区间使模型越界（输入价上限 100 → 5）→ 自动摘除
	require.NoError(t, m.UpdateRoute(routeID, "", 0, 5, 0, 0, 0, 0, nil))
	rt.System = false

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID)

	model, err := q.GetModel(modelID)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), model.RouteID)
}

// ── 价格来源标注 ──────────────────────────────────────────

func TestGetModelPriceMeta_SupplierAndFallback(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)

	// 注册后：来源 = supplier，更新时间 = 区块时间
	meta, err := q.GetModelPriceMeta(modelID)
	require.NoError(t, err)
	assert.Equal(t, PriceSourceSupplier, meta.Source)
	assert.Equal(t, uint64(rt.Time), meta.UpdatedAt)

	// 调价后：更新时间刷新
	rt.Time = 2000
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 11, 5, 20, OpenAI, "", 0, 0, false, "", ""))
	meta, err = q.GetModelPriceMeta(modelID)
	require.NoError(t, err)
	assert.Equal(t, PriceSourceSupplier, meta.Source)
	assert.Equal(t, uint64(2000), meta.UpdatedAt)

	// 降级策略：无标注记录（价格源不可用）→ chain + 模型创建时间
	ghostID, err := gw.modelsV2.Insert(gw.api.GetTxn(), ModelInfoV2{
		Name: "ghost", IsActive: true, CreatedAt: 7,
	})
	require.NoError(t, err)
	meta, err = q.GetModelPriceMeta(ghostID)
	require.NoError(t, err)
	assert.Equal(t, PriceSourceChain, meta.Source)
	assert.Equal(t, uint64(7), meta.UpdatedAt)
}

// TestUpdateModel_SuspendedModelLeftRoute_NotRestored 回归：被越界摘除（挂起）的模型
// 若 Owner 主动离开路由，挂起记录必须清除——价格回到区间后不得被自动拉回路由。
func TestUpdateModel_SuspendedModelLeftRoute_NotRestored(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	rt.System = true
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	rt.System = false

	// 调价越界 → 自动摘除（挂起，等待价格回归）
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 500, 5, 20, OpenAI, "", 0, 0, false, "", ""))

	// Owner 主动离开路由（即使已被摘除）→ 挂起记录应清除
	require.NoError(t, m.LeaveRoute(modelID, routeID))

	// 价格回到区间内 → 不得自动拉回（已主动离开，恢复逻辑只服务被摘除且未离开的模型）
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 50, 5, 20, OpenAI, "", 0, 0, false, "", ""))

	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID, "主动离开的模型不应被自动拉回路由")

	model, err := q.GetModel(modelID)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), model.RouteID)
}

// TestAdminAddModelToRoute_RangeWidenedRejoin 回归：路由区间收窄导致挂起的模型，
// 区间放宽后仍处挂起（区间变化不自动恢复）；管理员重新拉入成功且挂起记录清除，
// 后续「越界摘除 → 回归恢复」循环仍正常。
func TestAdminAddModelToRoute_RangeWidenedRejoin(t *testing.T) {
	gw, rt := newTestGateway()
	m := GatewayMutation{*gw}
	q := GatewayQuery{*gw}

	seedProvider(t, gw, rt, "AI Corp", 200_000_000)
	modelID := seedModelWithPrice(t, gw, rt, "gpt-4", 10, 5, 20)
	routeID := createTestRoute(t, gw, rt, "pool")

	rt.System = true
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	// 收窄输入价上限 100 → 5：模型（in=10）越界 → 自动摘除（挂起）
	require.NoError(t, m.UpdateRoute(routeID, "", 0, 5, 0, 0, 0, 0, nil))
	route, err := q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID)
	// 放宽上限回 100：区间变化不自动恢复挂起模型（恢复只发生在调价时）
	require.NoError(t, m.UpdateRoute(routeID, "", 0, 100, 0, 0, 0, 0, nil))
	// 管理员重新拉入：价格（10）在区间内 → 成功，挂起记录清除
	require.NoError(t, m.AdminAddModelToRoute(modelID, routeID))
	rt.System = false

	route, err = q.GetRoute(routeID)
	require.NoError(t, err)
	assert.Contains(t, route.ModelIds, modelID)

	// 挂起记录已清除：后续越界摘除 → 回归恢复循环仍正常
	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 500, 5, 20, OpenAI, "", 0, 0, false, "", ""))
	route, err = q.GetRoute(routeID)
	require.NoError(t, err)
	assert.NotContains(t, route.ModelIds, modelID, "越界后应再次自动摘除")

	require.NoError(t, m.UpdateModel(modelID, ModalityText, 128000, 60, 5, 20, OpenAI, "", 0, 0, false, "", ""))
	route, err = q.GetRoute(routeID)
	require.NoError(t, err)
	assert.Contains(t, route.ModelIds, modelID, "价格回归后应自动恢复路由")
}
