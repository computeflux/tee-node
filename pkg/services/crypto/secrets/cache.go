package secrets

import (
	"container/list"
	"sync"
	"time"
)

// 默认缓存参数（docs/encryption-design.md §5.4）。
const (
	DefaultCacheCapacity = 10000
	DefaultCacheTTL      = 6 * time.Hour
)

// CacheEntry 是缓存的单条密文记录。**只存 AEAD 密文，绝不存明文**。
// 过期时间由 CipherCache 按 TTL 自动管理，调用方无需关心。
type CacheEntry struct {
	// Sealed 是 AeadEncrypt 的输出（nonce ‖ ciphertext）。
	Sealed []byte
	// AAD 是加密时绑定的上下文（解密时必须原样传入）。
	AAD []byte
}

// cacheItem 是 LRU 链表节点持有的内部条目。expireAt 由 cache 管理（不暴露给调用方）。
type cacheItem struct {
	key      uint64
	entry    CacheEntry
	expireAt time.Time
	element  *list.Element
}

// CipherCache 是 DEK/AEAD 密文 LRU 缓存：容量上限 + TTL 过期 + 淘汰即 zeroize。
// 线程安全。只缓存密文，明文永不入缓存。
type CipherCache struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	items    map[uint64]*cacheItem
	order    *list.List // front = 最近使用，back = 最久未用
	now      func() time.Time
}

// NewCipherCache 创建缓存；capacity<=0 用 DefaultCacheCapacity，ttl<=0 用 DefaultCacheTTL。
// now 可注入（单测控制时间）；为 nil 时用 time.Now。
func NewCipherCache(capacity int, ttl time.Duration, now func() time.Time) *CipherCache {
	if capacity <= 0 {
		capacity = DefaultCacheCapacity
	}
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &CipherCache{
		capacity: capacity,
		ttl:      ttl,
		items:    make(map[uint64]*cacheItem),
		order:    list.New(),
		now:      now,
	}
}

// Get 返回 key 对应的密文条目副本；不存在或已过期返回 false（过期条目会被清除并 zeroize）。
// 命中时刷新 TTL 并移到 LRU 最近使用端。
//
// ⚠️ 返回的是 Sealed/AAD 的**副本**：缓存内部条目会在并发 Put 覆盖 / LRU 淘汰时
// 被 removeLocked zeroize，直接返回内部切片会让调用方在锁外读到半清零的密文（数据竞争）。
func (c *CipherCache) Get(key uint64) (CacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	item, ok := c.items[key]
	if !ok {
		return CacheEntry{}, false
	}
	if !item.expireAt.After(c.now()) {
		c.removeLocked(item)
		return CacheEntry{}, false
	}
	// 命中刷新 TTL + 移到最近使用端
	item.expireAt = c.now().Add(c.ttl)
	c.order.MoveToFront(item.element)
	return CacheEntry{Sealed: append([]byte(nil), item.entry.Sealed...), AAD: append([]byte(nil), item.entry.AAD...)}, true
}

// Put 写入一条密文条目（过期时间 = now + TTL）；超出容量时淘汰最久未用条目（zeroize）。
// 已存在的 key 会被覆盖（旧条目 zeroize）。
func (c *CipherCache) Put(key uint64, entry CacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.items[key]; ok {
		c.removeLocked(existing)
	}

	item := &cacheItem{key: key, entry: entry, expireAt: c.now().Add(c.ttl)}
	item.element = c.order.PushFront(item)
	c.items[key] = item

	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		old, ok := oldest.Value.(*cacheItem)
		if !ok {
			c.order.Remove(oldest)
			continue
		}
		c.removeLocked(old)
	}
}

// Delete 删除并 zeroize 指定 key 的条目。
func (c *CipherCache) Delete(key uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if item, ok := c.items[key]; ok {
		c.removeLocked(item)
	}
}

// Len 返回当前条目数（含已过期但尚未被 Get 触碰/淘汰清理的条目；
// 容量上限兜底，内存无虞）。仅用于观测/测试。
func (c *CipherCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// removeLocked 从 map + 链表移除条目并 zeroize 其密文/AAD。调用方必须持有 c.mu。
func (c *CipherCache) removeLocked(item *cacheItem) {
	delete(c.items, item.key)
	if item.element != nil {
		c.order.Remove(item.element)
	}
	Zeroize(item.entry.Sealed)
	Zeroize(item.entry.AAD)
	item.entry.Sealed = nil
	item.entry.AAD = nil
}
