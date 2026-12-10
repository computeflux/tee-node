package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

// ── Route 价格区间 ─────────────────────────────────────────
//
// 路由定价模式：路由只持有价格区间（准入约束），不持有固定价格；
// 路由内模型的展示与结算价格一律取模型自身（供应商）价格。

// ModelPriceInRouteRange 纯函数：模型三项价格是否全部落在路由价格区间内。
// 准入（申请/审批/管理员拉入）与调价监控（UpdateModel 越界摘除/回归恢复）
// 共用同一判定，保证口径一致。
func ModelPriceInRouteRange(m ModelInfoV2, r ModelRoute) bool {
	return m.InPrice >= r.MinInPrice && m.InPrice <= r.MaxInPrice &&
		m.CachedPrice >= r.MinCachedPrice && m.CachedPrice <= r.MaxCachedPrice &&
		m.OutPrice >= r.MinOutPrice && m.OutPrice <= r.MaxOutPrice
}

// ValidateRouteRange 纯函数：路由价格区间自身合法性（每项 min <= max）。
func ValidateRouteRange(minIn, maxIn, minCached, maxCached, minOut, maxOut uint64) error {
	if minIn > maxIn {
		return fmt.Errorf("invalid price range: minInPrice %d > maxInPrice %d", minIn, maxIn)
	}
	if minCached > maxCached {
		return fmt.Errorf("invalid price range: minCachedPrice %d > maxCachedPrice %d", minCached, maxCached)
	}
	if minOut > maxOut {
		return fmt.Errorf("invalid price range: minOutPrice %d > maxOutPrice %d", minOut, maxOut)
	}
	return nil
}

// ── Route 管理（仅系统账户）────────────────────────────────

// CreateRoute 创建模型路由（仅 gov/sudo 可调用，创世时用于官方路由）。
// 路由以价格区间定价：inPrice/cachedPrice/outPrice 三组参数为 [min, max] 区间。
// 返回 Result[uint64, error]：Ok(routeID) 为新创建的路由 ID。
// contractgen 在 dispatch 边界会 UnWrap 成 error，外部调用方拿不到 routeID；
// 需要 routeID 的内部调用方（如 CreateOfficialRoutes）可以直接拿 Ok 值。
func (g GatewayMutation) CreateRoute(
	name string,
	routeType uint16,
	minInPrice, maxInPrice uint64,
	minCachedPrice, maxCachedPrice uint64,
	minOutPrice, maxOutPrice uint64,
	isOfficial bool,
) store.Result[uint64, error] {
	if !g.api.CallbySystem() {
		return store.NewErr[uint64, error](errors.New("only system can call this method"))
	}

	if err := ValidateRouteRange(minInPrice, maxInPrice, minCachedPrice, maxCachedPrice, minOutPrice, maxOutPrice); err != nil {
		return store.NewErr[uint64, error](err)
	}

	txn := g.api.GetTxn()

	// 路由名唯一性
	if name != "" {
		dup, _ := g.routes.Query(txn, store.QueryCond{Field: "Name", Val: name})
		if len(dup) > 0 {
			return store.NewErr[uint64, error](fmt.Errorf("route name %q already exists", name))
		}
	}
	// 保留路由 ID 0（见 reserveRouteZeroID）
	g.reserveRouteZeroID(txn)

	id, err := g.routes.Insert(txn, ModelRoute{
		Name:           name,
		RouteType:      routeType,
		MinInPrice:     minInPrice,
		MaxInPrice:     maxInPrice,
		MinCachedPrice: minCachedPrice,
		MaxCachedPrice: maxCachedPrice,
		MinOutPrice:    minOutPrice,
		MaxOutPrice:    maxOutPrice,
		ModelIds:       []uint64{},
		IsActive:       true,
		IsOfficial:     isOfficial,
		CreatedAt:      uint64(g.api.GetBlockTime()),
	})
	if err != nil {
		return store.NewErr[uint64, error](err)
	}
	return store.NewOk[uint64, error](id)
}

// UpdateRoute 更新路由配置（仅 gov/sudo）。路由不再支持改价——只允许调整
// 名称、价格区间与启用状态。区间调整后立即复检路由内全部模型：越界者自动
// 摘除（记录到 routeSuspended，价格回到新区间后由 UpdateModel 自动恢复）。
func (g GatewayMutation) UpdateRoute(
	routeID uint64,
	name string,
	minInPrice, maxInPrice uint64,
	minCachedPrice, maxCachedPrice uint64,
	minOutPrice, maxOutPrice uint64,
	isActive *bool,
) error {
	if !g.api.CallbySystem() {
		return errors.New("only system can call this method")
	}

	txn := g.api.GetTxn()
	_, err := g.routes.Get(txn, routeID)
	if err != nil {
		return err
	}

	// 新区间合法性（未传 0 视为不修改该组：与旧版 inPrice!=0 才更新的语义一致）
	rangeChanged := minInPrice != 0 || maxInPrice != 0 ||
		minCachedPrice != 0 || maxCachedPrice != 0 ||
		minOutPrice != 0 || maxOutPrice != 0
	if rangeChanged {
		cur, err := g.routes.Get(txn, routeID)
		if err != nil {
			return err
		}
		if cur == nil {
			return ErrRouteNotFound
		}
		nInMin, nInMax := cur.MinInPrice, cur.MaxInPrice
		nCaMin, nCaMax := cur.MinCachedPrice, cur.MaxCachedPrice
		nOutMin, nOutMax := cur.MinOutPrice, cur.MaxOutPrice
		if minInPrice != 0 {
			nInMin = minInPrice
		}
		if maxInPrice != 0 {
			nInMax = maxInPrice
		}
		if minCachedPrice != 0 {
			nCaMin = minCachedPrice
		}
		if maxCachedPrice != 0 {
			nCaMax = maxCachedPrice
		}
		if minOutPrice != 0 {
			nOutMin = minOutPrice
		}
		if maxOutPrice != 0 {
			nOutMax = maxOutPrice
		}
		if err := ValidateRouteRange(nInMin, nInMax, nCaMin, nCaMax, nOutMin, nOutMax); err != nil {
			return err
		}
	}

	err = g.routes.UpdateFn(txn, routeID, func(r *ModelRoute) {
		if name != "" {
			r.Name = name
		}
		if minInPrice != 0 {
			r.MinInPrice = minInPrice
		}
		if maxInPrice != 0 {
			r.MaxInPrice = maxInPrice
		}
		if minCachedPrice != 0 {
			r.MinCachedPrice = minCachedPrice
		}
		if maxCachedPrice != 0 {
			r.MaxCachedPrice = maxCachedPrice
		}
		if minOutPrice != 0 {
			r.MinOutPrice = minOutPrice
		}
		if maxOutPrice != 0 {
			r.MaxOutPrice = maxOutPrice
		}
		if isActive != nil {
			r.IsActive = *isActive
		}
	})
	if err != nil {
		return err
	}

	// 区间变化后复检路由内模型：越界自动摘除
	if rangeChanged {
		if err := g.enforceRouteRange(routeID); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRoute 删除路由（官方路由不可删除）。
func (g GatewayMutation) DeleteRoute(routeID uint64) error {
	if !g.api.CallbySystem() {
		return errors.New("only system can call this method")
	}

	route, err := g.routes.Get(g.api.GetTxn(), routeID)
	if err != nil || route == nil {
		return err
	}
	if route.IsOfficial {
		return errors.New("cannot delete official route")
	}
	if len(route.ModelIds) > 0 {
		return errors.New("route still has models, remove them first")
	}
	return g.routes.Delete(g.api.GetTxn(), routeID)
}

// ── 准入：申请 → 审批（受控流程）──────────────────────────

// ApplyJoinRoute 用户申请加入路由（取代旧的自助 joinRoute）。
// 仅模型 Owner 可提交；提交时即做区间预校验（越界直接拒绝，避免无效申请）。
// 同一 (model, route) 存在待审批申请时不可重复提交。申请记录落
// routeApplications，全程可追溯。
func (g GatewayMutation) ApplyJoinRoute(modelID, routeID uint64, reason string) error {
	txn := g.api.GetTxn()

	route, err := g.routes.Get(txn, routeID)
	if err != nil || route == nil {
		return fmt.Errorf("route %d not found", routeID)
	}
	if !route.IsActive {
		return fmt.Errorf("route %d is inactive", routeID)
	}

	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		return fmt.Errorf("model %d not found", modelID)
	}
	caller := g.api.GetCaller()
	if caller.T != model.Owner.T || !bytes.Equal(caller.V, model.Owner.V) {
		return errors.New("only model owner can apply to join route")
	}

	// 已在路由中，无需申请
	if slices.Contains(route.ModelIds, modelID) {
		return errors.New("model already in route")
	}

	// 路由类型与模型 ModelType 一致（ModelType 本身就是路由类型）
	if model.ModelType != route.RouteType {
		return fmt.Errorf("model modelType %d does not match route type %d", model.ModelType, route.RouteType)
	}

	// 价格区间预校验：供应商价格必须落在区间内
	if !ModelPriceInRouteRange(*model, *route) {
		return fmt.Errorf("model price out of route %d price range", routeID)
	}

	// 防重复：同一 (model, route) 不允许并存多条待审批申请
	apps, err := g.routeApplications.Query(txn, store.QueryAND{
		store.QueryCond{Field: "ModelID", Val: modelID},
		store.QueryCond{Field: "RouteID", Val: routeID},
		store.QueryCond{Field: "Status", Val: uint64(RouteJoinPending)},
	})
	if err != nil {
		return err
	}
	if len(apps) > 0 {
		return errors.New("application already pending")
	}

	_, err = g.routeApplications.Insert(txn, RouteJoinApplication{
		ModelID:   modelID,
		RouteID:   routeID,
		Applicant: caller,
		Status:    RouteJoinPending,
		Reason:    reason,
		CreatedAt: uint64(g.api.GetBlockTime()),
	})
	return err
}

// ApproveRouteApplication 管理员审批通过加入申请（仅系统账户）。
// 审批时复检：路由活跃、模型活跃、价格仍在区间内（申请后可能已调价）；
// 复检通过才把模型拉入路由。审批结果落申请记录（可追溯）。
func (g GatewayMutation) ApproveRouteApplication(applicationID uint64) error {
	if !g.api.CallbySystem() {
		return errors.New("only system can call this method")
	}

	txn := g.api.GetTxn()
	app, err := g.routeApplications.Get(txn, applicationID)
	if err != nil || app == nil {
		return fmt.Errorf("route application %d not found", applicationID)
	}
	if app.Status != RouteJoinPending {
		return fmt.Errorf("application %d already handled", applicationID)
	}

	route, err := g.routes.Get(txn, app.RouteID)
	if err != nil || route == nil {
		return fmt.Errorf("route %d not found", app.RouteID)
	}
	if !route.IsActive {
		return fmt.Errorf("route %d is inactive", app.RouteID)
	}

	model, err := g.modelsV2.Get(txn, app.ModelID)
	if err != nil || model == nil {
		return fmt.Errorf("model %d not found", app.ModelID)
	}
	if !model.IsActive {
		return errors.New("model is inactive")
	}
	if model.ModelType != route.RouteType {
		return fmt.Errorf("model modelType %d does not match route type %d", model.ModelType, route.RouteType)
	}
	// 审批时复检价格区间（申请后供应商可能已调价）
	if !ModelPriceInRouteRange(*model, *route) {
		return fmt.Errorf("model price out of route %d price range", app.RouteID)
	}

	// 拉入路由
	if err := g.addModelToRoute(txn, app.ModelID, app.RouteID); err != nil {
		return err
	}

	handler := g.api.GetCaller()
	return g.routeApplications.UpdateFn(txn, applicationID, func(a *RouteJoinApplication) {
		a.Status = RouteJoinApproved
		a.Handler = handler
		a.HandledAt = uint64(g.api.GetBlockTime())
	})
}

// RejectRouteApplication 管理员拒绝加入申请（仅系统账户）。
func (g GatewayMutation) RejectRouteApplication(applicationID uint64, reason string) error {
	if !g.api.CallbySystem() {
		return errors.New("only system can call this method")
	}

	txn := g.api.GetTxn()
	app, err := g.routeApplications.Get(txn, applicationID)
	if err != nil || app == nil {
		return fmt.Errorf("route application %d not found", applicationID)
	}
	if app.Status != RouteJoinPending {
		return fmt.Errorf("application %d already handled", applicationID)
	}

	handler := g.api.GetCaller()
	return g.routeApplications.UpdateFn(txn, applicationID, func(a *RouteJoinApplication) {
		a.Status = RouteJoinRejected
		a.Reason = reason
		a.Handler = handler
		a.HandledAt = uint64(g.api.GetBlockTime())
	})
}

// AdminAddModelToRoute 管理员直接将模型拉入路由（仅系统账户）。
// 与审批通过同样执行完整校验（路由活跃/模型活跃/类型匹配/价格区间），
// 并落一条 Approved 申请记录（reason 标注 admin-direct-add），保证可追溯。
func (g GatewayMutation) AdminAddModelToRoute(modelID, routeID uint64) error {
	if !g.api.CallbySystem() {
		return errors.New("only system can call this method")
	}

	txn := g.api.GetTxn()
	route, err := g.routes.Get(txn, routeID)
	if err != nil || route == nil {
		return fmt.Errorf("route %d not found", routeID)
	}
	if !route.IsActive {
		return fmt.Errorf("route %d is inactive", routeID)
	}

	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		return fmt.Errorf("model %d not found", modelID)
	}
	if !model.IsActive {
		return errors.New("model is inactive")
	}
	if model.ModelType != route.RouteType {
		return fmt.Errorf("model modelType %d does not match route type %d", model.ModelType, route.RouteType)
	}
	if slices.Contains(route.ModelIds, modelID) {
		return errors.New("model already in route")
	}
	// 价格区间校验：管理员直接拉入同样必须通过
	if !ModelPriceInRouteRange(*model, *route) {
		return fmt.Errorf("model price out of route %d price range", routeID)
	}

	if err := g.addModelToRoute(txn, modelID, routeID); err != nil {
		return err
	}

	handler := g.api.GetCaller()
	_, err = g.routeApplications.Insert(txn, RouteJoinApplication{
		ModelID:   modelID,
		RouteID:   routeID,
		Applicant: model.Owner,
		Status:    RouteJoinApproved,
		Reason:    "admin-direct-add",
		Handler:   handler,
		CreatedAt: uint64(g.api.GetBlockTime()),
		HandledAt: uint64(g.api.GetBlockTime()),
	})
	return err
}

// LeaveRoute 模型退出路由：恢复独立定价（Owner 可主动退出；被价格越界摘除的
// 模型不在路由内，无需调用）。退出时作废该 (model, route) 的待审批申请。
func (g GatewayMutation) LeaveRoute(modelID uint64, routeID uint64) error {
	txn := g.api.GetTxn()

	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		return fmt.Errorf("model %d not found", modelID)
	}

	caller := g.api.GetCaller()
	if caller.T != model.Owner.T || !bytes.Equal(caller.V, model.Owner.V) {
		return errors.New("only model owner can leave route")
	}

	// 离开路由 = 不再挂起：清除残留的越界挂起记录，避免价格回到区间后
	// restoreSuspendedModel 把已主动离开的模型自动拉回路由
	_ = g.routeSuspended.Delete(txn, modelID)
	// 清除模型的 RouteID
	if err := g.modelsV2.UpdateFn(txn, modelID, func(m *ModelInfoV2) {
		m.RouteID = 0
	}); err != nil {
		return err
	}

	// 从路由的 ModelIds 中移除
	if err := g.routes.UpdateFn(txn, routeID, func(r *ModelRoute) {
		for i, id := range r.ModelIds {
			if id == modelID {
				r.ModelIds = append(r.ModelIds[:i], r.ModelIds[i+1:]...)
				return
			}
		}
	}); err != nil {
		return err
	}

	// 作废待审批申请（已离开的申请不再有意义）
	apps, err := g.routeApplications.Query(txn, store.QueryAND{
		store.QueryCond{Field: "ModelID", Val: modelID},
		store.QueryCond{Field: "RouteID", Val: routeID},
		store.QueryCond{Field: "Status", Val: uint64(RouteJoinPending)},
	})
	if err != nil {
		return err
	}
	for _, aid := range apps {
		_ = g.routeApplications.UpdateFn(txn, aid, func(a *RouteJoinApplication) {
			a.Status = RouteJoinRejected
			a.Reason = "withdrawn: model left route"
			a.HandledAt = uint64(g.api.GetBlockTime())
		})
	}
	return nil
}

// ── 内部：区间复检 / 摘除 / 恢复 ──────────────────────────

// addModelToRoute 把模型加入路由（设置 RouteID + 追加 ModelIds），准入与恢复共用。
// reserveRouteZeroID 保留路由 ID 0：ModelInfoV2.RouteID 以 0 作「未加入路由」
// 哨兵值，而 IndexedList 自增 ID 从 0 开始。若首条真实路由拿到 0，加入该路由的
// 模型 RouteID==0 会被误判为未加入（区间监控/免费判定等失效）。这里在首条路由
// 创建前插入并立即删除一条占位记录，使真实路由 ID 从 1 开始。
func (g GatewayMutation) reserveRouteZeroID(txn store.StoreTx) {
	n, err := g.routes.Len(txn)
	if err != nil || n != 0 {
		return
	}
	ph, err := g.routes.Insert(txn, ModelRoute{ModelIds: []uint64{}})
	if err != nil {
		return
	}
	_ = g.routes.Delete(txn, ph)
}
func (g GatewayMutation) addModelToRoute(txn store.StoreTx, modelID, routeID uint64) error {
	if err := g.modelsV2.UpdateFn(txn, modelID, func(m *ModelInfoV2) {
		m.RouteID = routeID
	}); err != nil {
		return err
	}
	if err := g.routes.UpdateFn(txn, routeID, func(r *ModelRoute) {
		if slices.Contains(r.ModelIds, modelID) {
			return
		}
		r.ModelIds = append(r.ModelIds, modelID)
	}); err != nil {
		return err
	}
	// 在路由 = 不再挂起：清除残留的越界挂起记录（审批/直接拉入/恢复入路由的模型
	// 都不应再带挂起标记，避免后续 UpdateModel 误触发恢复逻辑）
	return g.routeSuspended.Delete(txn, modelID)
}

// removeModelFromRoute 把模型移出路由（清除 RouteID + 移除 ModelIds）。
func (g GatewayMutation) removeModelFromRoute(txn store.StoreTx, modelID, routeID uint64) error {
	if err := g.modelsV2.UpdateFn(txn, modelID, func(m *ModelInfoV2) {
		m.RouteID = 0
	}); err != nil {
		return err
	}
	return g.routes.UpdateFn(txn, routeID, func(r *ModelRoute) {
		r.ModelIds = removeUint64(r.ModelIds, modelID)
	})
}

// suspendModelFromRoute 价格越界自动摘除：移出路由并记录 modelID → routeID，
// 等待用户调价回到区间后自动恢复（restoreSuspendedModel）。
func (g GatewayMutation) suspendModelFromRoute(txn store.StoreTx, modelID, routeID uint64) error {
	if err := g.removeModelFromRoute(txn, modelID, routeID); err != nil {
		return err
	}
	return g.routeSuspended.Set(txn, modelID, routeID)
}

// restoreSuspendedModel 价格回到区间后自动恢复：重新拉入原路由。
// 路由已删除/停用或模型类型不再匹配时跳过（清除挂起记录）。
func (g GatewayMutation) restoreSuspendedModel(txn store.StoreTx, modelID uint64) error {
	rid, err := g.routeSuspended.Get(txn, modelID)
	if err != nil || rid == nil {
		return err
	}
	routeID := *rid

	route, err := g.routes.Get(txn, routeID)
	if err != nil || route == nil {
		// 路由已不存在：清除挂起记录
		_ = g.routeSuspended.Delete(txn, modelID)
		return nil
	}
	if !route.IsActive {
		return nil // 路由停用：保持挂起，待路由恢复
	}

	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		_ = g.routeSuspended.Delete(txn, modelID)
		return nil
	}
	if model.ModelType != route.RouteType || !ModelPriceInRouteRange(*model, *route) {
		return nil // 仍不满足准入条件：保持挂起
	}

	if err := g.addModelToRoute(txn, modelID, routeID); err != nil {
		return err
	}
	return g.routeSuspended.Delete(txn, modelID)
}

// enforceRouteRange 路由区间变化后复检全部在路由模型：越界自动摘除。
func (g GatewayMutation) enforceRouteRange(routeID uint64) error {
	txn := g.api.GetTxn()
	route, err := g.routes.Get(txn, routeID)
	if err != nil || route == nil {
		return err
	}
	for _, modelID := range slices.Clone(route.ModelIds) {
		model, err := g.modelsV2.Get(txn, modelID)
		if err != nil || model == nil {
			continue
		}
		if !ModelPriceInRouteRange(*model, *route) {
			if err := g.suspendModelFromRoute(txn, modelID, routeID); err != nil {
				return err
			}
		}
	}
	return nil
}

// ── Query ──────────────────────────────────────────────────

func (g GatewayQuery) GetRoute(routeID uint64) (*ModelRoute, error) {
	return g.routes.Get(g.api.GetTxn(), routeID)
}

func (g GatewayQuery) GetRouteByName(name string) (*ModelRouteWithID, error) {
	keys, err := g.routes.Query(g.api.GetTxn(), store.QueryCond{Field: "Name", Val: name})
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("route not found: " + name)
	}
	r, err := g.routes.Get(g.api.GetTxn(), keys[0])
	if err != nil || r == nil {
		return nil, errors.New("route not found: " + name)
	}
	return &ModelRouteWithID{ID: keys[0], Data: *r}, nil
}

func (g GatewayQuery) ListRoutes(offset uint64, limit uint32) ([]ModelRouteWithID, error) {
	keys, vals, err := g.routes.List(g.api.GetTxn(), offset, limit)
	if err != nil {
		return nil, err
	}
	out := make([]ModelRouteWithID, len(vals))
	for i := range vals {
		out[i] = ModelRouteWithID{ID: keys[i], Data: vals[i]}
	}
	return out, nil
}

func (g GatewayQuery) ListActiveRoutesByType(routeType uint16, offset uint64, limit uint32) ([]ModelRouteWithID, error) {
	ids, err := g.routes.Query(g.api.GetTxn(), store.QueryAND{
		store.QueryCond{Field: "RouteType", Val: routeType},
		store.QueryCond{Field: "IsActive", Val: uint64(1)},
	})
	if err != nil {
		return nil, err
	}
	if uint64(len(ids)) <= offset {
		return nil, nil
	}
	end := offset + uint64(limit)
	if end > uint64(len(ids)) {
		end = uint64(len(ids))
	}

	txn := g.api.GetTxn()
	out := make([]ModelRouteWithID, 0, end-offset)
	for _, id := range ids[offset:end] {
		r, err := g.routes.Get(txn, id)
		if err != nil || r == nil {
			continue
		}
		out = append(out, ModelRouteWithID{ID: id, Data: *r})
	}
	return out, nil
}

// GetRouteApplication 查询单条准入申请（审批追溯）。
func (g GatewayQuery) GetRouteApplication(applicationID uint64) (*RouteJoinApplication, error) {
	return g.routeApplications.Get(g.api.GetTxn(), applicationID)
}

// ListRouteApplicationsByModel 查询某模型的全部准入申请（用户侧「我的申请」）。
func (g GatewayQuery) ListRouteApplicationsByModel(modelID uint64) ([]RouteJoinApplicationWithID, error) {
	return g.listApplications(store.QueryCond{Field: "ModelID", Val: modelID})
}

// ListRouteApplicationsByRoute 查询某路由的全部准入申请（管理员审批列表）。
func (g GatewayQuery) ListRouteApplicationsByRoute(routeID uint64) ([]RouteJoinApplicationWithID, error) {
	return g.listApplications(store.QueryCond{Field: "RouteID", Val: routeID})
}

// ListPendingRouteApplications 查询全部待审批申请（管理员审批工作台）。
func (g GatewayQuery) ListPendingRouteApplications() ([]RouteJoinApplicationWithID, error) {
	return g.listApplications(store.QueryCond{Field: "Status", Val: uint64(RouteJoinPending)})
}

func (g GatewayQuery) listApplications(cond store.QueryCond) ([]RouteJoinApplicationWithID, error) {
	ids, err := g.routeApplications.Query(g.api.GetTxn(), cond)
	if err != nil {
		return nil, err
	}
	txn := g.api.GetTxn()
	out := make([]RouteJoinApplicationWithID, 0, len(ids))
	for _, id := range ids {
		a, err := g.routeApplications.Get(txn, id)
		if err != nil || a == nil {
			continue
		}
		out = append(out, RouteJoinApplicationWithID{ID: id, Data: *a})
	}
	return out, nil
}

// GetModelPriceMeta 查询模型价格来源/更新时间标注；无记录时按降级策略回落
// 「chain（链上注册价）+ 模型创建时间」。
func (g GatewayQuery) GetModelPriceMeta(modelID uint64) (*ModelPriceMeta, error) {
	txn := g.api.GetTxn()
	meta, err := g.modelPriceMeta.Get(txn, modelID)
	if err != nil {
		return nil, err
	}
	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		return nil, ErrModelNotFound
	}
	resolved := ResolvePriceMeta(meta, *model)
	return &resolved, nil
}

// RouterTypeOfModel 把 ProviderType(协议类型) 映射为路由类型(ModelType)。
// 协议 1-4(OpenAI/Anthropic/Gemini/ResponsesAPI)<9999 → MiningPoolRoute;
// 9999(本地/个人算力) → EdgeRoute; >9999 → TEERoute。
func RouterTypeOfModel(providerType uint16) uint16 {
	if providerType < 9999 {
		return MiningPoolRoute
	}
	if providerType == 9999 {
		return EdgeRoute
	}
	return TEERoute
}
