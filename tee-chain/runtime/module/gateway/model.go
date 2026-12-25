package gateway

import (
	"bytes"
	"errors"
	"slices"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

// ── Model ────────────────────────────────────────────────

// RegisterModel 注册模型。API Key 不随模型注册上链：明文 key 必须先经链下门限
// 加密（见 pkg/services/providerkey），再由 PutProviderKey 以密文形式写入独立 store。
func (g GatewayMutation) RegisterModel(
	name string,
	upstreamName string,
	inputModalities uint8,
	contextLength uint64,
	inPrice, cachedPrice, outPrice uint64,
	providerType uint16,
	uri string,
	maxConcurrency uint32,
	balance uint64,
	thinking bool,
	meta string,
) error {
	owner := g.api.GetCaller()

	// 必须已注册 Provider
	provID, err := g.providerByOwner.Get(g.api.GetTxn(), owner)
	if err != nil || provID == nil {
		return err
	}

	// ProviderID + Name 唯一性检查
	txn := g.api.GetTxn()
	existing, err := g.modelsV2.Query(txn, store.QueryAND{
		store.QueryCond{Field: "ProviderID", Val: *provID},
		store.QueryCond{Field: "Name", Val: name},
	})
	if err != nil {
		return err
	}

	if len(existing) > 0 {
		return errors.New("model name already exists for this provider")
	}

	id, err := g.modelsV2.Insert(txn, ModelInfoV2{
		Name:            name,
		UpstreamName:    upstreamName,
		Owner:           owner,
		ProviderID:      *provID,
		IsActive:        true,
		CreatedAt:       uint64(g.api.GetBlockTime()),
		InputModalities: inputModalities,
		ContextLength:   contextLength,
		InPrice:         inPrice,
		CachedPrice:     cachedPrice,
		OutPrice:        outPrice,
		ModelType:       RouterTypeOfModel(providerType),
		URIS:            uri,
		Thinking:        thinking,
		Meta:            meta,
		MaxConcurrency:  maxConcurrency,
		Balance:         balance,
	})
	if err != nil {
		return err
	}

	// 价格来源标注：注册价即供应商定价（source=supplier），记录更新时间
	if err := g.modelPriceMeta.Set(txn, id, ModelPriceMeta{
		Source:    PriceSourceSupplier,
		UpdatedAt: uint64(g.api.GetBlockTime()),
	}); err != nil {
		return err
	}

	// 将模型 ID 加入 Provider 的 ModelIds
	return g.providers.UpdateFn(txn, *provID, func(p *ProviderInfo) {
		p.ModelIds = append(p.ModelIds, id)
	})
}

func (g GatewayMutation) UpdateModel(
	ID uint64,
	inputModalities uint8,
	contextLength uint64,
	inPrice, cachedPrice, outPrice uint64,
	providerType uint16,
	uri string,
	maxConcurrency uint32,
	balance uint64,
	thinking bool,
	meta string,
	upstreamName string,
) error {
	cur, err := g.modelsV2.Get(g.api.GetTxn(), ID)
	if err != nil || cur == nil {
		return err
	}

	if err := g.modelsV2.UpdateFn(g.api.GetTxn(), ID, func(m *ModelInfoV2) {
		m.InputModalities = inputModalities
		m.ContextLength = contextLength
		m.InPrice = inPrice
		m.CachedPrice = cachedPrice
		m.OutPrice = outPrice
		m.URIS = uri
		m.MaxConcurrency = maxConcurrency
		m.Balance = balance
		m.Thinking = thinking
		m.Meta = meta
		m.UpstreamName = upstreamName
	}); err != nil {
		return err
	}
	txn := g.api.GetTxn()

	// 价格来源标注：每次调价刷新 supplier 来源与更新时间
	if err := g.modelPriceMeta.Set(txn, ID, ModelPriceMeta{
		Source:    PriceSourceSupplier,
		UpdatedAt: uint64(g.api.GetBlockTime()),
	}); err != nil {
		return err
	}

	// 路由价格区间监控：
	// - 在路由中且新价格越界 → 自动摘除（停止路由到该模型），挂起等待价格回归；
	// - 此前因越界被摘除且新价格回到区间 → 自动恢复路由。
	updated, err := g.modelsV2.Get(txn, ID)
	if err != nil || updated == nil {
		return err
	}
	if updated.RouteID > 0 {
		route, rerr := g.routes.Get(txn, updated.RouteID)
		if rerr != nil || route == nil {
			// 路由已不存在：清除归属，避免悬挂引用
			return g.modelsV2.UpdateFn(txn, ID, func(m *ModelInfoV2) {
				m.RouteID = 0
			})
		}
		if !ModelPriceInRouteRange(*updated, *route) {
			return g.suspendModelFromRoute(txn, ID, updated.RouteID)
		}
		return nil
	}
	return g.restoreSuspendedModel(txn, ID)
}

// PutProviderKey 写入一条门限加密的 provider key（密文）。key 本体已由链下用
// DKG 群公钥 EncryptSecret 加密，合约只搬运确定性字节（共识路径不产生随机）。
// 仅模型 Owner 或系统账户可写；keyID 已存在则覆盖（轮换）。
func (g GatewayMutation) PutProviderKey(key EncryptedProviderKey) error {
	txn := g.api.GetTxn()
	caller := g.api.GetCaller()

	model, err := g.modelsV2.Get(txn, key.ModelID)
	if err != nil || model == nil {
		return ErrModelNotFound
	}
	if caller.T != 0 && !bytes.Equal(model.Owner.V, caller.V) {
		return ErrNotOwner
	}
	if len(key.EncCmt) == 0 || len(key.EncScrt) == 0 {
		return errors.New("provider key ciphertext cannot be empty")
	}

	return g.providerKeys.Set(txn, key.KeyID, key)
}

// DeleteProviderKey 删除一条门限加密的 provider key（仅模型 Owner 或系统账户）。
func (g GatewayMutation) DeleteProviderKey(keyID uint64) error {
	txn := g.api.GetTxn()
	caller := g.api.GetCaller()

	key, err := g.providerKeys.Get(txn, keyID)
	if err != nil || key == nil {
		return ErrProviderKeyNotFound
	}
	model, err := g.modelsV2.Get(txn, key.ModelID)
	if err != nil || model == nil {
		return ErrModelNotFound
	}
	if caller.T != 0 && !bytes.Equal(model.Owner.V, caller.V) {
		return ErrNotOwner
	}

	return g.providerKeys.Delete(txn, keyID)
}

// DeleteProviderKeysOfModel 删除某模型的全部加密 provider key（DeleteModel 内部调用，
// 与模型删除同事务，防止密文残留）。
func (g GatewayMutation) DeleteProviderKeysOfModel(modelID uint64) error {
	txn := g.api.GetTxn()
	keys, _, err := g.providerKeys.List(txn)
	if err != nil {
		return err
	}
	for _, id := range keys {
		if key, err := g.providerKeys.Get(txn, id); err == nil && key != nil && key.ModelID == modelID {
			_ = g.providerKeys.Delete(txn, id)
		}
	}
	return nil
}

func (g GatewayMutation) DeactivateModel(modelID uint64) error {
	return g.modelsV2.UpdateFn(g.api.GetTxn(), modelID, func(m *ModelInfoV2) {
		m.IsActive = false
	})
}

// DeleteModel 完全删除模型（仅模型 Owner 或系统账户可调用）。
// 会同步清理所有与该模型关联的数据，确保删除后不影响其他功能：
//   - 从 owning Provider 的 ModelIds 中移除
//   - 从所有包含该模型的路由 ModelIds 中移除
//   - 删除路由挂起记录 routeSuspended 与价格来源标注 modelPriceMeta
//   - 删除该模型的路由准入申请 routeApplications
//   - 删除连续失败计数 modelFailPeriods
//   - 删除该模型的举报(modelReports)与审计(modelAudits)记录
//   - 删除该模型的加密 provider key（providerKeys，防密文残留）
//   - 删除模型本体(modelsV2)
//
// 注意：历史结算记录(settlementHistory/userSettlementHistory)与已使用 Nonce 保留，
// 以便 SettleUsageWithRoute 对删除前的迟到结算跳过记账但不阻塞整批(见 usage.go)。
func (g GatewayMutation) DeleteModel(modelID uint64) error {
	txn := g.api.GetTxn()
	caller := g.api.GetCaller()

	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		return ErrModelNotFound
	}
	// 权限：系统账户(T==0) 或模型 Owner
	if caller.T != 0 && !bytes.Equal(model.Owner.V, caller.V) {
		return ErrNotOwner
	}

	// 1. 从 owning Provider 的 ModelIds 移除
	_ = g.providers.UpdateFn(txn, model.ProviderID, func(p *ProviderInfo) {
		p.ModelIds = removeUint64(p.ModelIds, modelID)
	})

	// 2. 从所有包含该模型的路由中移除
	rkeys, _, err := g.routes.ListAll(txn)
	if err == nil {
		for _, rid := range rkeys {
			r, rerr := g.routes.Get(txn, rid)
			if rerr != nil || r == nil || !slices.Contains(r.ModelIds, modelID) {
				continue
			}
			_ = g.routes.UpdateFn(txn, rid, func(rt *ModelRoute) {
				rt.ModelIds = removeUint64(rt.ModelIds, modelID)
			})
		}
	}

	// 3. 清除路由挂起记录与价格来源标注
	_ = g.routeSuspended.Delete(txn, modelID)
	_ = g.modelPriceMeta.Delete(txn, modelID)

	// 4. 删除该模型的路由准入申请(通过 ModelID exact 索引查询所有 id 后逐个删除)
	if appIDs, err := g.routeApplications.Query(txn, store.QueryCond{Field: "ModelID", Val: modelID}); err == nil {
		for _, id := range appIDs {
			_ = g.routeApplications.Delete(txn, id)
		}
	}

	// 5. 删除连续失败计数
	_ = g.modelFailPeriods.Delete(txn, modelID)

	// 6. 删除该模型的举报与审计记录(通过 ModelID 索引查询所有 id 后逐个删除)
	if repIDs, err := g.modelReports.Query(txn, store.QueryCond{Field: "ModelID", Val: modelID}); err == nil {
		for _, id := range repIDs {
			_ = g.modelReports.Delete(txn, id)
		}
	}
	if audIDs, err := g.modelAudits.Query(txn, store.QueryCond{Field: "ModelID", Val: modelID}); err == nil {
		for _, id := range audIDs {
			_ = g.modelAudits.Delete(txn, id)
		}
	}

	// 7. 删除该模型的加密 provider key（防密文残留）
	if err := g.DeleteProviderKeysOfModel(modelID); err != nil {
		return err
	}

	// 8. 删除模型本体(同时清理其索引)
	return g.modelsV2.Delete(txn, modelID)
}

// removeUint64 从切片中移除第一个匹配元素(keep-order)。
func removeUint64(s []uint64, v uint64) []uint64 {
	for i, x := range s {
		if x == v {
			return append(s[:i], s[i+1:]...)
		}
	}
	return s
}

func (g GatewayMutation) ActiveModel(modelID uint64) error {
	if err := g.modelsV2.UpdateFn(g.api.GetTxn(), modelID, func(m *ModelInfoV2) {
		m.IsActive = true
	}); err != nil {
		return err
	}
	// 手动恢复后重置连续失败计数，避免旧计数导致再次下架
	return g.modelFailPeriods.Set(g.api.GetTxn(), modelID, 0)
}

// UpdateModelLimits 更新模型的并发限制和余额（仅模型 Owner 或系统可调用）。
func (g GatewayMutation) UpdateModelLimits(modelID uint64, maxConcurrency uint32, balance uint64) error {
	txn := g.api.GetTxn()
	caller := g.api.GetCaller()

	model, err := g.modelsV2.Get(txn, modelID)
	if err != nil || model == nil {
		return ErrModelNotFound
	}
	// 系统调用 (T==0) 或模型 Owner 可修改
	if caller.T != 0 && !bytes.Equal(model.Owner.V, caller.V) {
		return ErrNotOwner
	}
	return g.modelsV2.UpdateFn(txn, modelID, func(m *ModelInfoV2) {
		m.MaxConcurrency = maxConcurrency
		m.Balance = balance
	})
}

// DeductBalance 扣除模型余额（仅系统可调用）。
// 余额不足返回 false；扣到 0 自动停用模型防止超额调用。
func (g GatewaySecret) DeductBalance(modelID uint64, amount uint64) (remaining uint64, ok bool, err error) {
	txn := g.api.GetTxn()

	// 权限校验：仅系统账户可调用
	caller := g.api.GetCaller()
	if caller.T != 0 {
		return 0, false, errors.New("DeductBalance: must be called by system")
	}

	// 在 UpdateFn 内完成余额检查+扣减，避免读-改-写竞态
	var (
		newBalance uint64
		success    bool
	)
	err = g.modelsV2.UpdateFn(txn, modelID, func(m *ModelInfoV2) {
		if m.Balance == 0 {
			success = false
			newBalance = 0
			return
		}
		if m.Balance < amount {
			success = false
			newBalance = m.Balance
			return
		}
		newBalance = m.Balance - amount
		m.Balance = newBalance
		if newBalance == 0 {
			m.IsActive = false // 余额耗尽，自动停用
		}
		success = true
	})
	if err != nil {
		return 0, false, err
	}
	return newBalance, success, nil
}

func (g GatewayQuery) GetModel(modelID uint64) (*ModelInfoV2, error) {
	m, err := g.modelsV2.Get(g.api.GetTxn(), modelID)
	if err != nil || m == nil {
		return nil, err
	}
	return m, nil
}

func (g GatewayQuery) GetModels(IDs []uint64) ([]ModelInfoWithProvider, error) {
	models := make([]ModelInfoV2, 0, len(IDs))
	for _, id := range IDs {
		m, err := g.modelsV2.Get(g.api.GetTxn(), id)
		if err != nil || m == nil {
			continue
		}
		models = append(models, *m)
	}

	out := make([]ModelInfoWithProvider, 0, len(models))
	for i := range models {
		prov, _ := g.providers.Get(g.api.GetTxn(), models[i].ProviderID)
		if prov == nil {
			continue
		}
		out = append(out, ModelInfoWithProvider{
			ID:       IDs[i],
			Model:    models[i],
			Provider: *prov,
		})
	}
	return out, nil
}

func (g GatewayQuery) ListModels(offset uint64, limit uint32) ([]ModelInfoV2, error) {
	_, vals, err := g.modelsV2.List(g.api.GetTxn(), offset, limit)
	if err != nil {
		return nil, err
	}
	return vals, nil
}

func (g GatewayQuery) listModelsByIDs(ids []uint64, offset uint64, limit uint32) ([]ModelInfoWithID, error) {
	if uint64(len(ids)) <= offset {
		return nil, nil
	}
	end := offset + uint64(limit)
	if end > uint64(len(ids)) {
		end = uint64(len(ids))
	}
	txn := g.api.GetTxn()
	out := make([]ModelInfoWithID, 0, end-offset)
	for _, id := range ids[offset:end] {
		m, err := g.modelsV2.Get(txn, id)
		if err != nil || m == nil {
			continue
		}
		out = append(out, ModelInfoWithID{
			ID:   id,
			Data: *m,
		})
	}
	return out, nil
}

func (g GatewayQuery) ListActiveModels(offset uint64, limit uint32) ([]ModelInfoWithID, error) {
	ids, err := g.modelsV2.Query(g.api.GetTxn(), store.QueryCond{Field: "IsActive", Val: uint64(1)})
	if err != nil {
		return nil, err
	}
	models, err := g.listModelsByIDs(ids, offset, limit)
	if err != nil {
		return nil, err
	}
	return models, nil
}

func (g GatewayQuery) ListProviderModels(providerID uint64) ([]ModelInfoWithID, error) {
	ids, err := g.modelsV2.Query(g.api.GetTxn(), store.QueryCond{Field: "ProviderID", Val: providerID})
	if err != nil {
		return nil, err
	}
	models, err := g.listModelsByIDs(ids, 0, 10000)
	if err != nil {
		return nil, err
	}
	return models, nil
}

func (g GatewayQuery) ListActiveModelsWithinProvider(
	minContext, maxContext, minPrice, maxPrice uint64,
	offset uint64, limit uint32,
) ([]ModelInfoWithProvider, error) {
	exprs := store.QueryAND{store.QueryCond{Field: "IsActive", Val: uint64(1)}}
	if minContext != 0 || maxContext != 0 {
		exprs = append(exprs, store.QueryCond{Field: "ContextLength", Val: store.Range{Min: minContext, Max: maxContext}})
	}
	if minPrice != 0 || maxPrice != 0 {
		exprs = append(exprs, store.QueryCond{Field: "InPrice", Val: store.Range{Min: minPrice, Max: maxPrice}})
	}

	ids, err := g.modelsV2.Query(g.api.GetTxn(), exprs)
	if err != nil {
		return nil, err
	}

	models, err := g.listModelsByIDs(ids, offset, limit)
	if err != nil {
		return nil, err
	}

	out := make([]ModelInfoWithProvider, 0, len(models))
	for i := range models {
		prov, _ := g.providers.Get(g.api.GetTxn(), models[i].Data.ProviderID)
		if prov == nil {
			continue
		}
		out = append(out, ModelInfoWithProvider{
			ID:       ids[i],
			Model:    models[i].Data,
			Provider: *prov,
		})
	}
	return out, nil
}

func (g GatewayQuery) GetModelCount() (uint64, error) {
	return g.modelsV2.Len(g.api.GetTxn())
}

func (g GatewayQuery) QueryModels(
	modalities uint8,
	minContext, maxContext,
	maxPrice uint64,
	offset uint64,
	limit uint32,
) ([]ModelInfoWithID, error) {
	txn := g.api.GetTxn()

	exprs := store.QueryAND{store.QueryCond{Field: "IsActive", Val: uint64(1)}}
	if minContext != 0 || maxContext != 0 {
		exprs = append(exprs, store.QueryCond{Field: "ContextLength", Val: store.Range{Min: minContext, Max: maxContext}})
	}
	if maxPrice != 0 {
		exprs = append(exprs, store.QueryCond{Field: "InPrice", Val: store.Range{Min: 0, Max: maxPrice}})
	}

	ids, err := g.modelsV2.Query(txn, exprs)
	if err != nil {
		return nil, err
	}

	models, err := g.listModelsByIDs(ids, 0, uint32(len(ids)))
	if err != nil {
		return nil, err
	}

	if modalities != 0 {
		filtered := make([]ModelInfoWithID, 0, len(models))
		for _, m := range models {
			if m.Data.InputModalities&modalities != 0 {
				filtered = append(filtered, m)
			}
		}
		models = filtered
	}

	if uint64(len(models)) <= offset {
		return nil, nil
	}
	end := offset + uint64(limit)
	if end > uint64(len(models)) {
		end = uint64(len(models))
	}
	models = models[offset:end]
	return models, nil
}

func (g GatewayQuery) GetModelsByProvider(providerID uint64) ([]ModelInfoV2, error) {
	keys, err := g.modelsV2.Query(g.api.GetTxn(), store.QueryCond{Field: "ProviderID", Val: providerID})
	if err != nil {
		return nil, err
	}
	out := make([]ModelInfoV2, 0, len(keys))
	for _, k := range keys {
		m, err := g.modelsV2.Get(g.api.GetTxn(), k)
		if err != nil || m == nil {
			continue
		}
		out = append(out, *m)
	}
	return out, nil
}

func (g GatewayQuery) GetModelByName(pid uint64, name string) (*ModelInfoWithID, error) {
	keys, err := g.modelsV2.Query(g.api.GetTxn(), store.QueryAND{
		store.QueryCond{Field: "ProviderID", Val: pid},
		store.QueryCond{Field: "Name", Val: name},
	})
	if err != nil {
		return nil, err
	}

	if len(keys) == 0 {
		return nil, errors.New("model not found")
	}

	m, err := g.modelsV2.Get(g.api.GetTxn(), keys[0])
	if err != nil || m == nil {
		return nil, errors.New("model not found")
	}

	return &ModelInfoWithID{
		ID:   keys[0],
		Data: *m,
	}, nil
}

// ── GatewaySecret ──────────────────────────────────────────
// 节点内部使用，返回未脱敏的完整数据

func (g GatewaySecret) GetModel(modelID uint64) (*ModelInfoV2, error) {
	return g.modelsV2.Get(g.api.GetTxn(), modelID)
}

func (g GatewaySecret) GetModelByName(pid uint64, name string) (*ModelInfoWithID, error) {
	keys, err := g.modelsV2.Query(g.api.GetTxn(), store.QueryAND{
		store.QueryCond{Field: "ProviderID", Val: pid},
		store.QueryCond{Field: "Name", Val: name},
	})
	if err != nil {
		return nil, err
	}

	if len(keys) == 0 {
		return nil, errors.New("model not found")
	}

	m, err := g.modelsV2.Get(g.api.GetTxn(), keys[0])
	if err != nil || m == nil {
		return nil, errors.New("model not found")
	}

	return &ModelInfoWithID{
		ID:   keys[0],
		Data: *m,
	}, nil
}

func (g GatewaySecret) GetModels(IDs []uint64) ([]ModelInfoV2, error) {
	out := make([]ModelInfoV2, 0, len(IDs))
	for _, id := range IDs {
		m, err := g.modelsV2.Get(g.api.GetTxn(), id)
		if err != nil || m == nil {
			continue
		}
		out = append(out, *m)
	}
	return out, nil
}

func (g GatewaySecret) ListActiveModels(offset uint64, limit uint32) ([]ModelInfoV2, error) {
	ids, err := g.modelsV2.Query(g.api.GetTxn(), store.QueryCond{Field: "IsActive", Val: uint64(1)})
	if err != nil {
		return nil, err
	}
	end := offset + uint64(limit)
	if uint64(len(ids)) <= offset {
		return nil, nil
	}
	if end > uint64(len(ids)) {
		end = uint64(len(ids))
	}
	txn := g.api.GetTxn()
	out := make([]ModelInfoV2, 0, end-offset)
	for _, id := range ids[offset:end] {
		m, err := g.modelsV2.Get(txn, id)
		if err != nil || m == nil {
			continue
		}
		out = append(out, *m)
	}
	return out, nil
}

// GetProviderKey 读取一条门限加密的 provider key 密文（GatewaySecret，节点内部）。
// 返回密文字节，明文还原见 tee-chain/provider_key.go（经 DKG 门限重加密）。
func (g GatewaySecret) GetProviderKey(keyID uint64) (*EncryptedProviderKey, error) {
	return g.providerKeys.Get(g.api.GetTxn(), keyID)
}

// GetProviderKeysOfModel 读取某模型的全部加密 provider key 密文（GatewaySecret）。
func (g GatewaySecret) GetProviderKeysOfModel(modelID uint64) ([]EncryptedProviderKey, error) {
	txn := g.api.GetTxn()
	_, vals, err := g.providerKeys.List(txn)
	if err != nil {
		return nil, err
	}
	out := make([]EncryptedProviderKey, 0, len(vals))
	for _, v := range vals {
		if v.ModelID == modelID {
			out = append(out, v)
		}
	}
	return out, nil
}

// ListProviderKeyIDs 返回链上全部门限加密 provider key 的 modelID → keyID 列表
// （GatewaySecret，节点内部；端点索引只携带 keyID，明文按需解密）。
func (g GatewaySecret) ListProviderKeyIDs() (map[uint64][]uint64, error) {
	txn := g.api.GetTxn()
	_, vals, err := g.providerKeys.List(txn)
	if err != nil {
		return nil, err
	}
	out := make(map[uint64][]uint64, len(vals))
	for _, v := range vals {
		out[v.ModelID] = append(out[v.ModelID], v.KeyID)
	}
	return out, nil
}
