package secrets

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"golang.org/x/sync/singleflight"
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
//	未命中：singleflight 合并同 keyID 并发 miss → 门限解密回调 → 明文（瞬时）
//	        → AEAD 再加密 → 密文入 LRU → 返回明文
//
// **明文永不入缓存**；缓存只存 AEAD 密文。LRU 被整体 dump 只能拿到密文。
//
// 并发语义（防冷缓存 stampede）：N 个并发请求对同一 keyID 未命中时，只做一次
// 门限解密（一轮 P2P 份额收集）。leader 把密文写入 LRU 后随即 zeroize 共享明文；
// 等待者**不共享明文缓冲**，改从 LRU AEAD 解出各自的新明文——每份明文仍由各自
// 调用方 zeroize，红线不变。
type Resolver struct {
	dek     DEK
	cache   *CipherCache
	decrypt ThresholdDecryptFunc
	flight  singleflight.Group // 同 keyID 并发门限解密合并（防冷缓存 stampede）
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
	if plaintext, ok := r.resolveFromCache(keyID, aad); ok {
		return plaintext, nil
	}

	// 2. LRU 未命中：门限解密回调还原明文。同 keyID 的并发 miss 经 singleflight
	// 合并为一次门限解密（防 cache stampede：N 个并发请求各自打一轮 P2P 份额收集）。
	if r.decrypt == nil {
		return nil, errors.New("secrets: no threshold decrypt func configured")
	}
	v, err, shared := r.flight.Do(strconv.FormatUint(keyID, 10), func() (any, error) {
		// 双重检查：本 goroutine 缓存 miss 到进入 flight 之间，可能已有其他
		// leader 完成解密并入缓存（TOCTOU），避免重复门限解密。
		if plaintext, ok := r.resolveFromCache(keyID, aad); ok {
			return plaintext, nil
		}
		plaintext, err := r.decryptAndCache(ctx, keyID, aad, sealedCipher)
		if err != nil {
			return nil, err
		}
		// 发起者自带一份明文副本返回；共享明文随即 zeroize——等待者不碰共享
		// 缓冲，改从 LRU AEAD 解出各自的新明文（各自调用方负责 zeroize）。
		out := make([]byte, len(plaintext))
		copy(out, plaintext)
		Zeroize(plaintext)
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	if !shared {
		plaintext, _ := v.([]byte)
		return plaintext, nil
	}

	// 3. 等待者：从 LRU 取 leader 刚写入的密文，AEAD 解出各自明文
	// （新缓冲，调用方 zeroize）。
	if plaintext, ok := r.resolveFromCache(keyID, aad); ok {
		return plaintext, nil
	}
	// 极端情况（条目被逐出 / AAD 不一致）：自行门限解密兜底。
	return r.decryptAndCache(ctx, keyID, aad, sealedCipher)
}

// resolveFromCache LRU 命中且 AAD 匹配时 AEAD 解出明文。未命中或 AAD 不匹配返回
// false（条目对原 AAD 持有者仍有效，不删除）；密文损坏清除条目并返回 false。
func (r *Resolver) resolveFromCache(keyID uint64, aad []byte) ([]byte, bool) {
	entry, ok := r.cache.Get(keyID)
	if !ok || len(entry.AAD) != len(aad) || !bytesEqual(entry.AAD, aad) {
		return nil, false
	}
	plaintext, err := AeadDecrypt(r.dek, aad, entry.Sealed)
	if err != nil {
		r.cache.Delete(keyID)
		return nil, false
	}
	return plaintext, true
}

// decryptAndCache 门限解密 → AEAD 再加密 → 密文入 LRU → 返回明文（调用方负责
// zeroize）。再加密失败时自行 zeroize 明文（调用方拿不到，无法负责清零），避免
// 明文遗留在堆上等 GC。
func (r *Resolver) decryptAndCache(ctx context.Context, keyID uint64, aad, sealedCipher []byte) ([]byte, error) {
	plaintext, err := r.decrypt(ctx, keyID, sealedCipher)
	if err != nil {
		return nil, fmt.Errorf("threshold decrypt: %w", err)
	}
	sealed, err := AeadEncrypt(r.dek, aad, plaintext)
	if err != nil {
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
