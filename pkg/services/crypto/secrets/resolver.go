package secrets

import (
	"context"
	"errors"
	"fmt"
)

// ThresholdDecryptFunc 是门限解密回调：给定 keyID 与链上门限密文，返回还原出的明文。
// 由业务方注入（provider key 走 gateway 合约密文 + DKG P2P 份额收集；
// auth 配置走另一条路径）。实现方负责「凑 ≥ t 份份额 → Recover → DecryptSecret」。
//
// keyID 供回调定位链上密文（provider key 按 keyID 读 gateway 合约）；
// ciphertext 是调用方传入的链上门限密文（可为 nil，回调可自行从链上读）。
//
// 错误语义（红线 R4）：
//   - 临时态（DKG 未就绪 / 份额不足 / 超时）→ 返回可重试错误，调用方稍后重试；
//   - 有害态（校验失败 / 密文损坏）→ 返回不可重试错误，调用方应告警/退出。
type ThresholdDecryptFunc func(ctx context.Context, keyID uint64, ciphertext []byte) ([]byte, error)

// Resolver 把「链上门限密文」解析为「明文」，中间经 DEK/AEAD 密文 LRU 缓存：
//
//	命中：AEAD(DEK, aad, 密文) → 明文（瞬时，调用方 zeroize）
//	未命中：门限解密回调 → 明文（瞬时）→ AEAD 再加密 → 密文入 LRU → 返回明文
//
// **明文永不入缓存**；缓存只存 AEAD 密文。LRU 被整体 dump 只能拿到密文。
type Resolver struct {
	dek     DEK
	cache   *CipherCache
	decrypt ThresholdDecryptFunc
}

// NewResolver 创建 Resolver。dek 为 nil 时所有操作返回错误（fail-closed，
// 绝不用空密钥继续——空 DEK 会让 AEAD 可被任何人复算）。
func NewResolver(dek DEK, cache *CipherCache, decrypt ThresholdDecryptFunc) *Resolver {
	if cache == nil {
		cache = NewCipherCache(DefaultCacheCapacity, DefaultCacheTTL, nil)
	}
	return &Resolver{dek: dek, cache: cache, decrypt: decrypt}
}

// ErrDEKNotReady 表示 DEK 未就绪（未初始化 / seal 还原失败）。fail-closed，调用方重试。
var ErrDEKNotReady = errors.New("secrets: DEK not ready")

// Resolve 返回 keyID 对应的明文。
//
// 参数：
//   - keyID：缓存键（全局唯一）；
//   - aad：AEAD 绑定上下文（BuildAAD 构造）；
//   - sealedCipher：链上门限密文（LRU 未命中时喂给 decrypt 回调）。
//
// 返回的明文由**调用方负责 zeroize**（用完即毁，绝不缓存、绝不落日志）。
func (r *Resolver) Resolve(ctx context.Context, keyID uint64, aad, sealedCipher []byte) ([]byte, error) {
	if len(r.dek) != DEKSize {
		return nil, ErrDEKNotReady
	}

	// 1. LRU 命中：AEAD 解密（µs 级）
	if entry, ok := r.cache.Get(keyID); ok && len(entry.AAD) == len(aad) && bytesEqual(entry.AAD, aad) {
		plaintext, err := AeadDecrypt(r.dek, aad, entry.Sealed)
		if err == nil {
			return plaintext, nil
		}
		// AEAD 失败（AAD 不匹配 / 密文损坏）：清除条目，回退到门限解密
		r.cache.Delete(keyID)
	}

	// 2. LRU 未命中：门限解密回调还原明文
	if r.decrypt == nil {
		return nil, errors.New("secrets: no threshold decrypt func configured")
	}
	plaintext, err := r.decrypt(ctx, keyID, sealedCipher)
	if err != nil {
		return nil, fmt.Errorf("threshold decrypt: %w", err)
	}

	// 3. AEAD 再加密 → 密文入 LRU（明文即用即毁由调用方负责，这里不持有明文副本外的引用）
	sealed, err := AeadEncrypt(r.dek, aad, plaintext)
	if err != nil {
		// 再加密失败：调用方拿不到 plaintext（无法负责清零），这里必须自己清零，
		// 避免明文遗留在堆上等 GC。
		Zeroize(plaintext)
		return nil, fmt.Errorf("re-encrypt plaintext: %w", err)
	}
	r.cache.Put(keyID, CacheEntry{
		Sealed: sealed,
		AAD:    append([]byte(nil), aad...),
	})

	return plaintext, nil
}

// bytesEqual 定长字节比较（避免引入 bytes 包仅为一处）。
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := range a {
		v |= a[i] ^ b[i]
	}
	return v == 0
}
