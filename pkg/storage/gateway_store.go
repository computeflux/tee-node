package storage

import (
	"fmt"
	"sync"
	"time"

	"github.com/computeflux/tee-provider/tee-chain/runtime/store"
)

// ── Gateway 持久化类型 ───────────────────────────────────

type GatewayProviderInfo struct {
	ID uint64 `json:"id"`
	// Type string `json:"name"`
}

type GatewayTokenInfo struct {
	ID        uint64        `json:"id"`
	Owner     string        `json:"owner"`
	Addr      store.UniAddr `json:"addr"` // 完整的链上地址（含 T+V），用于结算
	Key       string        `json:"key"`  // bearer token value
	RateLimit uint32        `json:"rateLimit"`
	IsActive  bool          `json:"isActive"`
	CreatedAt uint64        `json:"createdAt"`
	ExpiresAt uint64        `json:"expiresAt"` // 过期时间（Unix 秒），0=永不过期
}

// IsExpired 检查 token 是否已过期。
func (t *GatewayTokenInfo) IsExpired() bool {
	if t.ExpiresAt == 0 {
		return false
	}
	return time.Now().Unix() > int64(t.ExpiresAt)
}

type GatewayDailyUsage struct {
	User        store.UniAddr `json:"user"`
	ProviderID  uint64        `json:"providerId"`
	ModelID     uint64        `json:"modelId"`
	RouteID     uint64        `json:"routeId"`
	Count       uint16        `json:"count"`
	FailCount   uint16        `json:"failCount"`
	TokenIn     uint64        `json:"TokenIn"`
	TokenOut    uint64        `json:"tokensOut"`
	CachedToken uint64        `json:"cachedToken"`
}

// SetGatewayTokenByKey 以 API Key 为索引写入 token 信息，供 O(1) 直接查询。
func SetGatewayTokenByKey(t *GatewayTokenInfo) error {
	if err := DBSetJson(SECRET_DB, "GATEWAY", fmt.Sprintf("token_by_key:%s", t.Key), t); err != nil {
		return err
	}
	return cacheScheduleExpiration("GATEWAY", "token_by_key:"+t.Key, int64(t.ExpiresAt))
}

// GetGatewayTokenByKey 通过 API Key 直接查询 token（O(1)，不遍历）。
func GetGatewayTokenByKey(key string) (*GatewayTokenInfo, error) {
	return DBGetJson[GatewayTokenInfo](SECRET_DB, "GATEWAY", fmt.Sprintf("token_by_key:%s", key))
}

// FindGatewayTokenByKey 通过 key 索引直接查询（O(1)），同时检查是否过期。
// 若已过期则自动删除数据及对应过期索引，避免长期占用存储。
func FindGatewayTokenByKey(key string) *GatewayTokenInfo {
	tk, err := GetGatewayTokenByKey(key)
	if err != nil || tk == nil {
		return nil
	}
	if !tk.IsActive || tk.IsExpired() {
		_ = DeleteGatewayTokenByKey(key)
		return nil
	}
	return tk
}

// DeleteGatewayTokenByKey 通过 API Key 删除 token 记录，并同步清理过期索引。
// 先删除数据，成功后再清理索引；若数据删除失败则保留索引，确保后续清理仍能定位该记录。
func DeleteGatewayTokenByKey(key string) error {
	tk, _ := GetGatewayTokenByKey(key)
	if err := SECRET_DB.DeleteKey("GATEWAY", fmt.Sprintf("token_by_key:%s", key)); err != nil {
		return err
	}
	if tk != nil {
		_ = cacheCancelExpiration("GATEWAY", "token_by_key:"+key, int64(tk.ExpiresAt))
	}
	return nil
}

// ── NextID ───────────────────────────────────────────────

func GetNextID(key string) uint64 {
	val, err := DBGetJson[uint64](SECRET_DB, "GATEWAY", "next:"+key)
	if err != nil || val == nil {
		return 0
	}
	return *val
}

func SetNextID(key string, id uint64) error {
	return DBSetJson(SECRET_DB, "GATEWAY", "next:"+key, &id)
}

// nextIDMu 保护 GetNextID/SetNextID 的“读-增-写”序列，防止并发分配重复 ID。
var nextIDMu sync.Mutex

// AllocNextID 原子地分配并推进下一个 ID：等价于 GetNextID + SetNextID(+1)，
// 但整体持有互斥锁，避免并发登录拿到相同 ID 导致 token 记录互相覆盖。
// 若推进失败（DB 写失败）返回 error，避免下次分配出相同 ID 覆盖已有记录。
func AllocNextID(key string) (uint64, error) {
	nextIDMu.Lock()
	defer nextIDMu.Unlock()
	id := GetNextID(key)
	if err := SetNextID(key, id+1); err != nil {
		return 0, fmt.Errorf("alloc next id %q: %w", key, err)
	}
	return id, nil
}
