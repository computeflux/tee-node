package gateway

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/computeflux/tee-provider/pkg/services/notify"
	types "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/util"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	cstore "github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

// ── Async usage writer ───────────────────────────────────
// 批量写入 Pebble，避免每个请求都同步写磁盘

type usageRecord struct {
	user        chaintypes.UniAddr
	tokenID     uint64
	model       *cgateway.ModelInfoWithID
	routeID     uint64
	tokenIn     uint64
	tokenOut    uint64
	cachedToken uint64
	failCount   uint16 // 0 = 成功调用，1 = 失败调用
}

var (
	usageCh   = make(chan usageRecord, 65536)
	usageWg   sync.WaitGroup
	usageOnce sync.Once
	usageMu   sync.Mutex // 保护 usage:* 读写，避免 flush 与 settle 竞态
)

func initUsageWriter() {
	usageOnce.Do(func() {
		usageWg.Go(func() {
			batch := make(map[string]*types.GatewayDailyUsage, 64)
			ticker := time.NewTicker(1000 * time.Millisecond)
			defer ticker.Stop()

			flush := func() {
				if len(batch) == 0 {
					return
				}
				if types.SECRET_DB == nil {
					// DB 尚未初始化（启动早期或测试环境）：保留批次，等下次 flush 再写。
					return
				}
				usageMu.Lock()
				for k, u := range batch {
					existing, _ := types.DBGetJson[types.GatewayDailyUsage](types.SECRET_DB, "GATEWAY", "usage:"+k)
					if existing != nil {
						existing.Count += u.Count
						existing.FailCount += u.FailCount
						existing.TokenIn += u.TokenIn
						existing.TokenOut += u.TokenOut
						existing.CachedToken += u.CachedToken
						types.DBSetJson(types.SECRET_DB, "GATEWAY", "usage:"+k, existing)
					} else {
						types.DBSetJson(types.SECRET_DB, "GATEWAY", "usage:"+k, u)
					}
				}
				usageMu.Unlock()
				batch = make(map[string]*types.GatewayDailyUsage, 64)
			}

			for {
				select {
				case r := <-usageCh:
					key := uintToStr(r.tokenID) + "_" + uintToStr(r.routeID) + "_" + uintToStr(r.model.ID)
					if u, ok := batch[key]; ok {
						u.Count += 1 - uint16(r.failCount)
						u.FailCount += r.failCount
						u.TokenIn += r.tokenIn
						u.TokenOut += r.tokenOut
						u.CachedToken += r.cachedToken
					} else {
						batch[key] = &types.GatewayDailyUsage{
							User:        r.user,
							ModelID:     r.model.ID,
							ProviderID:  r.model.Data.ProviderID,
							RouteID:     r.routeID,
							Count:       1 - uint16(r.failCount),
							FailCount:   r.failCount,
							TokenIn:     r.tokenIn,
							TokenOut:    r.tokenOut,
							CachedToken: r.cachedToken,
						}
					}
				case <-ticker.C:
					flush()
				}
			}
		})
	})
}

// recordUsageAsyncFn 可被测试替换为 mock。
var recordUsageAsyncFn = recordUsageAsync

func recordUsageAsync(user chaintypes.UniAddr, tokenID uint64, model *cgateway.ModelInfoWithID, routeID uint64, in uint64, out uint64, cachedTokens uint64) {
	initUsageWriter()
	usageCh <- usageRecord{user: user, tokenID: tokenID, model: model, routeID: routeID, tokenIn: in, tokenOut: out, cachedToken: cachedTokens}
}

// recordRelayFailure 记录一次失败调用，供结算时上链 FailCount。
func recordRelayFailure(token *types.GatewayTokenInfo, ep *scheduler.Endpoint) {
	if token == nil || ep == nil {
		return
	}
	initUsageWriter()
	model := &cgateway.ModelInfoWithID{
		ID:   ep.ModelID,
		Data: cgateway.ModelInfoV2{ProviderID: ep.ContractProviderID, Name: ep.ModelName},
	}
	util.LogError("[RelayFailure]", ep.ContractProviderID, ep.ModelName)
	usageCh <- usageRecord{user: token.Addr, tokenID: token.ID, model: model, routeID: ep.RouteID, failCount: 1}
}

// recordScheduleFailure 记录一次调度失败（无 endpoint），从缓存查找 model 信息。
func recordScheduleFailure(token *types.GatewayTokenInfo, modelKey string, err error) {
	if token == nil || modelKey == "" {
		return
	}

	// 确保缓存已填充（TTL 内命中则直接返回）
	getCachedGatewayModels()

	gatewayModelCache.mu.RLock()
	m, ok := gatewayModelCache.nameMap[modelKey]
	id := gatewayModelCache.nameToID[modelKey]
	if !ok {
		// 尝试去掉 provider 前缀再查 (如 "openai/gpt-4" → "gpt-4")
		if _, bare := parseProviderModel(modelKey); bare != modelKey {
			m, ok = gatewayModelCache.nameMap[bare]
			id = gatewayModelCache.nameToID[bare]
		}
	}
	gatewayModelCache.mu.RUnlock()

	if !ok {
		return
	}

	initUsageWriter()
	model := &cgateway.ModelInfoWithID{
		ID:   id,
		Data: m,
	}
	util.LogError("[ScheduleFailure]", m.ProviderID, m.Name, err)
	usageCh <- usageRecord{user: token.Addr, tokenID: token.ID, model: model, routeID: 0, failCount: 1}

	// 模型不可用（无可用端点/凭证全失效）时，给该用户推 model_offline（带冷却）
	notifyModelUnavailable(token, modelKey, err)
}

func uintToStr(n uint64) string {
	if n == 0 {
		return "0"
	}
	buf := make([]byte, 20)
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// ── Rate limiter cleanup ─────────────────────────────────

var cleanupOnce sync.Once

func initRateLimiterCleanup() {
	cleanupOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for range ticker.C {
				limiter.mu.Lock()
				now := time.Now()
				for k, bucket := range limiter.buckets {
					valid := bucket[:0]
					for _, t := range bucket {
						if now.Sub(t) < 5*time.Minute {
							valid = append(valid, t)
						}
					}
					if len(valid) == 0 {
						delete(limiter.buckets, k)
					} else {
						limiter.buckets[k] = valid
					}
				}
				limiter.mu.Unlock()
			}
		}()
	})
}

var (
	settleOnce   sync.Once
	settleTicker *time.Ticker
	settleMu     sync.Mutex
)

// SettleInterval 结算周期（5分钟），可通过测试修改
var SettleInterval = 5 * time.Minute

func initUsageSettler() {
	settleOnce.Do(func() {
		if err := settlePendingUsage(); err != nil {
			GATEWAYLOG().Printf("[SETTLE] init failed: %v", err)
		}
		go func() {
			settleTicker = time.NewTicker(SettleInterval)
			defer settleTicker.Stop()
			for range settleTicker.C {
				if err := settlePendingUsage(); err != nil {
					GATEWAYLOG().Printf("[SETTLE] failed: %v", err)
				}
			}
		}()
	})
}

// settlePendingUsage 扫描本地 PebbleDB 用量记录，统一打包为一个大数组一次性上链。
func settlePendingUsage() error {
	settleMu.Lock()
	defer settleMu.Unlock()

	GATEWAYLOG().Printf("[SETTLE] tick enter at %s", time.Now().Format("15:04:05"))

	bridge := getBridge()
	// 如果池中还有未消费的 settle_usage_with_route，说明上一批还在排队等待上链。
	// 跳过本次 tick，让 usage 继续累积，等待上一批被 ApplyToChain 消费。
	if bridge != nil && bridge.HasPendingContract("settle_usage_with_route") {
		GATEWAYLOG().Printf("[SETTLE] SKIP: pool has pending settle_usage_with_route")
		return nil
	}

	GATEWAYLOG().Printf("[SETTLE] SUBMIT: collecting usage records")

	if types.SECRET_DB == nil {
		GATEWAYLOG().Printf("[SETTLE] SKIP: SECRET_DB not initialized")
		return nil
	}

	// 1. 扫描本地 usage: 前缀的所有记录
	//    加锁防止 flush 在读和删之间写入，导致新写入的数据被误删。
	usageMu.Lock()
	records, keys, err := types.DBGetJsonList[types.GatewayDailyUsage](types.SECRET_DB, "GATEWAY", "usage:")
	if err != nil {
		usageMu.Unlock()
		return fmt.Errorf("list usage: %w", err)
	}
	if len(records) == 0 {
		usageMu.Unlock()
		return nil
	}

	// 2. 统一构造 SettlementWithRoute 大数组；RouteID 为 0 表示 None，否则 Some(routeID)。
	//    过滤掉 token 使用量为 0 的记录（TokenIn+TokenOut+CachedToken==0），
	//    让它们在本地累积到更多用量后再上链，节省链上存储成本。
	routeSettlements := make([]cgateway.SettlementWithRoute, 0, len(records))
	submittedKeys := make([][]byte, 0, len(records)) // 只记录实际提交的 key，用于后续删除
	for i, r := range records {
		if r == nil {
			continue
		}

		// 跳过 token 使用量为 0 的记录，保留在本地等待累积
		if r.TokenIn+r.TokenOut+r.CachedToken == 0 {
			continue
		}

		nonce := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			usageMu.Unlock()
			return fmt.Errorf("generate nonce: %w", err)
		}

		var routeID cstore.Option[uint64]
		if r.RouteID == 0 {
			routeID = cstore.NewNone[uint64]()
		} else {
			routeID = cstore.NewSome(r.RouteID)
		}

		routeSettlements = append(routeSettlements, cgateway.SettlementWithRoute{
			User:        r.User,
			RouteID:     routeID,
			ProviderID:  r.ProviderID,
			ModelID:     r.ModelID,
			TokenIn:     r.TokenIn,
			TokenOut:    r.TokenOut,
			CachedToken: r.CachedToken,
			Count:       r.Count,
			FailCount:   r.FailCount,
			Nonce:       nonce,
		})
		submittedKeys = append(submittedKeys, keys[i])
	}
	if len(routeSettlements) == 0 {
		usageMu.Unlock()
		GATEWAYLOG().Printf("[SETTLE] SKIP: all %d records have zero token usage", len(records))
		return nil
	}

	// 3. 一次性提交所有结算记录。
	//    保持加锁：submit 只是把调用写入本地交易池（非阻塞上链），耗时很短；
	//    若在此处释放锁，flush 可能在读和删之间写入同 key 的新数据，导致数据丢失。
	if err := submitSettleUsageWithRoute(routeSettlements); err != nil {
		usageMu.Unlock()
		GATEWAYLOG().Printf("[SETTLE] batch submit %d records failed: %v", len(routeSettlements), err)
		return fmt.Errorf("submit route settlements: %w", err)
	}
	GATEWAYLOG().Printf("[SETTLE] batch submitted %d records across %d providers", len(routeSettlements), len(records))

	// 2.5 结算通知（降级方案）：按用户聚合本期结算，推送模板化通知到 actives 消息中心。
	//     模型不可用时走模板（零 LLM 依赖）；未配置 actives 时静默 no-op，不影响结算主链路。
	notifySettlements(routeSettlements)

	// 4. 删除已提交的 usage 记录（只删除实际提交的，保留被过滤的 0 token 记录以便累积）。
	deleted := 0
	for _, k := range submittedKeys {
		if err := types.SECRET_DB.DeleteByteKey(k); err != nil {
			usageMu.Unlock()
			GATEWAYLOG().Printf("[SETTLE] delete usage key=%x failed: %v", k, err)
			return fmt.Errorf("[SETTLE] delete usage key failed: %w", err)
		}
		deleted++
	}
	usageMu.Unlock()
	GATEWAYLOG().Printf("[SETTLE] deleted %d local usage records (skipped %d zero-token records)", deleted, len(records)-len(submittedKeys))

	return nil
}

// notifySettlements 按用户聚合本期结算记录，推送模板化结算通知到 actives 消息中心。
// 降级方案：模型不可用时走模板（零 LLM 依赖）；未配置 actives 时静默 no-op。
// 任何推送失败仅记日志，绝不影响结算主链路。
func notifySettlements(settlements []cgateway.SettlementWithRoute) {
	if len(settlements) == 0 {
		return
	}
	n := notify.NewFromEnv()
	if !n.Enabled() {
		return
	}
	if !n.SettlementEnabled() {
		// 结算通知子开关关闭（TEE_USAGE_SETTLEMENT_ENABLED 默认 false）：
		// 跳过聚合与推送，仅暂停该类型消息，不影响结算主链路。
		GATEWAYLOG().Printf("[SETTLE] notify settlement skipped: TEE_USAGE_SETTLEMENT_ENABLED=false (%d records)", len(settlements))
		return
	}
	// 按用户聚合调用次数与 token 消耗
	type agg struct{ calls, tokens uint64 }
	byUser := make(map[string]*agg, len(settlements))
	for _, s := range settlements {
		wallet := notify.WalletFromAddr(s.User)
		if wallet == "" {
			continue
		}
		a := byUser[wallet]
		if a == nil {
			a = &agg{}
			byUser[wallet] = a
		}
		a.calls += uint64(s.Count)
		a.tokens += uint64(s.TokenIn) + uint64(s.TokenOut)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for wallet, a := range byUser {
		if err := n.Push(ctx, wallet, notify.EventTypeSettlement, map[string]string{
			"calls":  fmt.Sprintf("%d", a.calls),
			"tokens": fmt.Sprintf("%d", a.tokens),
		}); err != nil {
			GATEWAYLOG().Printf("[SETTLE] notify settlement wallet=%s failed: %v", wallet, err)
		}
	}
}

// submitSettleUsageWithRoute 提交 SettleUsageWithRoute 合约调用。
func submitSettleUsageWithRoute(records []cgateway.SettlementWithRoute) error {
	bridge := getBridge()
	if bridge == nil {
		return fmt.Errorf("contract bridge not ready")
	}
	if len(records) == 0 {
		return nil
	}

	if bridge.HasPendingContract("settle_usage_with_route") {
		GATEWAYLOG().Printf("[SETTLE] tx pool already has pending settle_usage_with_route, skip this round")
		return fmt.Errorf("settle_usage_with_route already pending in tx pool, skip")
	}

	argBytes, err := cstore.ScaleEncode(records)
	if err != nil {
		return fmt.Errorf("encode route settlements: %w", err)
	}

	method := cstore.MethodToSelector("SettleUsageWithRoute")
	err = bridge.SubmitContractWithDedup("gateway", method[:], [][]byte{argBytes}, "settle_usage_with_route")
	if err == nil {
		GATEWAYLOG().Printf("[SETTLE] submitSettleUsageWithRoute OK, %d records pushed to tx pool", len(records))
	}
	return err
}

// ── Startup init ─────────────────────────────────────────

func InitOptimizations() {
	initUsageWriter()
	initRateLimiterCleanup()
	initUsageSettler()
	StartModelCatalogWatcher()
	GATEWAYLOG().Printf("[OPT] async usage writer + rate limiter cleanup + usage settler + model catalog watcher started")
}
