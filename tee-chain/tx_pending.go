package teechain

import (
	"crypto/sha256"
	"sync"
	"time"
)

// ── Pending tx registry ─────────────────────────────────
// 已通过 CheckTx 进入 mempool、尚未上链的交易哈希的内存注册表，
// 供 GraphQL tx_status 区分「mempool 等待中」与「已上链 / 未知」。
//
// 纯内存状态：节点重启即丢失，此时查询退化为 unknown（前端可回落
// tx_detail 轮询已上链交易），不影响共识与计费主链路。

// pendingTxTTL pending 注册的最长保留时间。长时间未上链的交易
// （被 mempool 淘汰、网络断开等）超时后不再报 pending。
const pendingTxTTL = 30 * time.Minute

// pendingTxSweepInterval 清理过期注册的最小间隔（避免每次登记都 O(n) 扫描）。
const pendingTxSweepInterval = time.Minute

var (
	pendingTxsMu sync.Mutex
	// key 为交易哈希原始 32 字节（string 形式，避免 hex 大小写歧义），value 为登记时间
	pendingTxs     = make(map[string]time.Time)
	pendingSweepAt time.Time
)

// RecordPendingTx 登记一笔通过 CheckTx 进入 mempool 的交易哈希。
// checkTx 成功路径调用，覆盖本节点提交与其他节点 gossip 而来的交易。
func RecordPendingTx(txbt []byte) {
	h := sha256.Sum256(txbt)
	now := time.Now()

	pendingTxsMu.Lock()
	defer pendingTxsMu.Unlock()
	pendingTxs[string(h[:])] = now

	if now.Sub(pendingSweepAt) >= pendingTxSweepInterval {
		pendingSweepAt = now
		for k, t := range pendingTxs {
			if now.Sub(t) > pendingTxTTL {
				delete(pendingTxs, k)
			}
		}
	}
}

// RemovePendingTxs 移除已上链区块包含的交易哈希（FinalizeBlock 成功路径调用），
// 使 tx_status 不再把它们报为 pending（上链后由 TxIndexer 接管报 committed）。
func RemovePendingTxs(txs [][]byte) {
	if len(txs) == 0 {
		return
	}
	pendingTxsMu.Lock()
	defer pendingTxsMu.Unlock()
	for _, tx := range txs {
		h := sha256.Sum256(tx)
		delete(pendingTxs, string(h[:]))
	}
}

// IsPendingTxHash 判断交易哈希（原始 32 字节）是否在 pending 注册表且未超时。
func IsPendingTxHash(hash []byte) bool {
	pendingTxsMu.Lock()
	defer pendingTxsMu.Unlock()
	t, ok := pendingTxs[string(hash)]
	if !ok {
		return false
	}
	if time.Since(t) > pendingTxTTL {
		delete(pendingTxs, string(hash))
		return false
	}
	return true
}
