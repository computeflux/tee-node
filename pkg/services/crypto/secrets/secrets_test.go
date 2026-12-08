package secrets

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0600)
}

// memSealer 是单测用的 Sealer 实现（不依赖 ego/CGO）：直接透传，仅模拟 seal/unseal 往返。
type memSealer struct{ fail bool }

func (m memSealer) Seal(plaintext []byte) ([]byte, error) {
	if m.fail {
		return nil, errors.New("seal failed")
	}
	return append([]byte(nil), plaintext...), nil
}
func (m memSealer) Unseal(sealed []byte) ([]byte, error) {
	if m.fail {
		return nil, errors.New("unseal failed")
	}
	return append([]byte(nil), sealed...), nil
}

func TestBuildAAD_Deterministic(t *testing.T) {
	a := BuildAAD(84532, 1, 2, 42)
	b := BuildAAD(84532, 1, 2, 42)
	assert.Equal(t, a, b)
	assert.Len(t, a, 28)

	// 任一字段不同 → AAD 不同（防搬用）
	assert.NotEqual(t, a, BuildAAD(84533, 1, 2, 42)) // chain_id
	assert.NotEqual(t, a, BuildAAD(84532, 2, 2, 42)) // model_id
	assert.NotEqual(t, a, BuildAAD(84532, 1, 3, 42)) // provider_id
	assert.NotEqual(t, a, BuildAAD(84532, 1, 2, 43)) // key_id
}

func TestAeadEncryptDecrypt_RoundTrip(t *testing.T) {
	dek := make(DEK, DEKSize)
	for i := range dek {
		dek[i] = byte(i)
	}
	aad := BuildAAD(84532, 1, 2, 42)
	plaintext := []byte("sk-live-very-secret-api-key-1234567890")

	sealed, err := AeadEncrypt(dek, aad, plaintext)
	require.NoError(t, err)
	assert.NotEqual(t, plaintext, sealed[:len(plaintext)]) // 密文不等于明文

	got, err := AeadDecrypt(dek, aad, sealed)
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)
}

func TestAeadDecrypt_WrongAADRejected(t *testing.T) {
	dek := make(DEK, DEKSize)
	aad := BuildAAD(84532, 1, 2, 42)
	wrong := BuildAAD(84532, 1, 2, 43) // 不同 key_id

	sealed, err := AeadEncrypt(dek, aad, []byte("secret"))
	require.NoError(t, err)

	_, err = AeadDecrypt(dek, wrong, sealed)
	assert.ErrorIs(t, err, ErrAADMismatch)
}

func TestAeadDecrypt_WrongDEKRejected(t *testing.T) {
	dek1 := make(DEK, DEKSize)
	dek2 := make(DEK, DEKSize)
	dek2[0] = 0xff
	aad := BuildAAD(1, 2, 3, 4)

	sealed, err := AeadEncrypt(dek1, aad, []byte("secret"))
	require.NoError(t, err)

	_, err = AeadDecrypt(dek2, aad, sealed)
	assert.ErrorIs(t, err, ErrAADMismatch)
}

func TestAeadEncrypt_InvalidDEKLength(t *testing.T) {
	_, err := AeadEncrypt(DEK{1, 2, 3}, []byte("aad"), []byte("pt"))
	assert.Error(t, err)
}

func TestCipherCache_PutGetDelete(t *testing.T) {
	c := NewCipherCache(10, time.Hour, nil)
	entry := CacheEntry{Sealed: []byte("cipher"), AAD: []byte("aad")}

	c.Put(1, entry)
	got, ok := c.Get(1)
	require.True(t, ok)
	assert.Equal(t, []byte("cipher"), got.Sealed)

	c.Delete(1)
	_, ok = c.Get(1)
	assert.False(t, ok)
}

func TestCipherCache_TTLExpiry(t *testing.T) {
	now := time.Now()
	c := NewCipherCache(10, time.Hour, func() time.Time { return now })

	c.Put(1, CacheEntry{Sealed: []byte("c"), AAD: []byte("a")})
	_, ok := c.Get(1)
	require.True(t, ok)

	// 推进时间超过 TTL → 过期
	now = now.Add(2 * time.Hour)
	_, ok = c.Get(1)
	assert.False(t, ok)
	assert.Equal(t, 0, c.Len())
}

func TestCipherCache_CapacityEvictionZeroizes(t *testing.T) {
	c := NewCipherCache(2, time.Hour, nil)
	c.Put(1, CacheEntry{Sealed: []byte("one"), AAD: []byte("a1")})
	c.Put(2, CacheEntry{Sealed: []byte("two"), AAD: []byte("a2")})
	// 触发淘汰：put 第 3 个，最久未用的 1 被逐出
	c.Put(3, CacheEntry{Sealed: []byte("three"), AAD: []byte("a3")})

	assert.Equal(t, 2, c.Len())
	_, ok := c.Get(1)
	assert.False(t, ok, "key 1 should have been evicted")
	_, ok = c.Get(2)
	assert.True(t, ok)
	_, ok = c.Get(3)
	assert.True(t, ok)
}

func TestCipherCache_HitRefreshesTTL(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var now time.Time
	c := NewCipherCache(10, time.Hour, func() time.Time { return now })

	// t0 put → expireAt = t0+1h
	now = base
	c.Put(1, CacheEntry{Sealed: []byte("one"), AAD: []byte("a1")})

	// t0+30m 访问 → 命中并刷新 expireAt 到 t0+1.5h
	now = base.Add(30 * time.Minute)
	_, ok := c.Get(1)
	require.True(t, ok, "fresh entry should be valid at t0+30m")

	// t0+1h：原始 TTL（t0+1h）已过，但因 t0+30m 刷新到 t0+1.5h → 仍有效
	now = base.Add(time.Hour)
	_, ok = c.Get(1)
	assert.True(t, ok, "entry refreshed at t0+30m should still be valid at t0+1h")

	// t0+1.5h 再访问 → 刷新到 t0+2.5h
	now = base.Add(90 * time.Minute)
	_, ok = c.Get(1)
	require.True(t, ok, "entry refreshed at t0+1h should still be valid at t0+1.5h")

	// t0+2h：超过 t0+1.5h 刷新后的 TTL（t0+2.5h）？不，t0+2h < t0+2.5h → 仍有效
	now = base.Add(2 * time.Hour)
	_, ok = c.Get(1)
	assert.True(t, ok, "entry refreshed at t0+1.5h should still be valid at t0+2h")

	// t0+3h：超过 t0+2.5h → 过期
	now = base.Add(3 * time.Hour)
	_, ok = c.Get(1)
	assert.False(t, ok, "entry should expire after refreshed TTL (t0+2.5h)")
}

func TestCipherCache_NoHitExpires(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var now time.Time
	c := NewCipherCache(10, time.Hour, func() time.Time { return now })

	// t0 put → expireAt = t0+1h，不访问
	now = base
	c.Put(1, CacheEntry{Sealed: []byte("one"), AAD: []byte("a1")})

	// t0+2h：超过原始 TTL（t0+1h）且从未刷新 → 过期
	now = base.Add(2 * time.Hour)
	_, ok := c.Get(1)
	assert.False(t, ok, "unrefreshed entry should expire at original TTL")
}

func TestResolver_CacheHitPath(t *testing.T) {
	dek := make(DEK, DEKSize)
	dek[31] = 1
	aad := BuildAAD(84532, 1, 2, 42)
	plaintext := []byte("sk-live-secret")

	// 预填充缓存：直接 AEAD 加密后 put
	cache := NewCipherCache(10, time.Hour, nil)
	sealed, err := AeadEncrypt(dek, aad, plaintext)
	require.NoError(t, err)
	cache.Put(42, CacheEntry{Sealed: sealed, AAD: append([]byte(nil), aad...)})

	// decrypt 回调不应被调用（命中缓存）
	called := false
	r := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		called = true
		return nil, errors.New("should not be called")
	})

	got, err := r.Resolve(context.Background(), 42, aad, nil)
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)
	assert.False(t, called, "threshold decrypt should not be called on cache hit")
}

func TestResolver_ThresholdDecryptPath(t *testing.T) {
	dek := make(DEK, DEKSize)
	aad := BuildAAD(84532, 1, 2, 42)
	plaintext := []byte("sk-live-secret-from-threshold")

	cache := NewCipherCache(10, time.Hour, nil)
	r := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		assert.Equal(t, []byte("onchain-cipher"), ct)
		return append([]byte(nil), plaintext...), nil
	})

	got, err := r.Resolve(context.Background(), 42, aad, []byte("onchain-cipher"))
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)

	// 第二次走缓存命中，不再调门限解密
	called := 0
	r2 := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		called++
		return plaintext, nil
	})
	got2, err := r2.Resolve(context.Background(), 42, aad, []byte("onchain-cipher"))
	require.NoError(t, err)
	assert.Equal(t, plaintext, got2)
	assert.Equal(t, 0, called, "second resolve should hit cache")
}

func TestResolver_NoDEKFailClosed(t *testing.T) {
	r := NewResolver(nil, nil, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		return nil, nil
	})
	_, err := r.Resolve(context.Background(), 1, []byte("aad"), []byte("ct"))
	assert.ErrorIs(t, err, ErrDEKNotReady)
}

func TestResolver_ThresholdDecryptError(t *testing.T) {
	dek := make(DEK, DEKSize)
	r := NewResolver(dek, nil, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		return nil, errors.New("insufficient shares")
	})
	_, err := r.Resolve(context.Background(), 1, []byte("aad"), []byte("ct"))
	assert.ErrorContains(t, err, "insufficient shares")
}

func TestResolver_StaleAADTriggersRedecrypt(t *testing.T) {
	dek := make(DEK, DEKSize)
	aadOld := BuildAAD(1, 1, 1, 42)
	aadNew := BuildAAD(2, 1, 1, 42) // chain_id 变了
	plaintext := []byte("secret")

	cache := NewCipherCache(10, time.Hour, nil)
	sealed, err := AeadEncrypt(dek, aadOld, plaintext)
	require.NoError(t, err)
	cache.Put(42, CacheEntry{Sealed: sealed, AAD: append([]byte(nil), aadOld...)})

	// 用新 AAD 解析 → AAD 不匹配 → 回退门限解密
	r := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		return append([]byte(nil), plaintext...), nil
	})
	got, err := r.Resolve(context.Background(), 42, aadNew, []byte("ct"))
	require.NoError(t, err)
	assert.Equal(t, plaintext, got)
}

// TestResolver_ConcurrentSameKeySingleflight 验证同 keyID 并发 miss 被 singleflight
// 合并为一次门限解密（防冷缓存 stampede），且每个调用方都拿到正确明文——
// 等待者从 LRU AEAD 解出各自新明文，不受 leader zeroize 共享明文影响。
func TestResolver_ConcurrentSameKeySingleflight(t *testing.T) {
	dek := make(DEK, DEKSize)
	dek[7] = 0xab
	aad := BuildAAD(84532, 1, 2, 42)
	plaintext := []byte("sk-live-concurrent-secret")

	cache := NewCipherCache(100, 0, nil)
	var decryptCalls atomic.Int32
	release := make(chan struct{})
	r := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		decryptCalls.Add(1)
		<-release // 阻塞制造并发 miss 窗口：后续 goroutine 都 pile 到同一 flight
		return append([]byte(nil), plaintext...), nil
	})

	const n = 16
	var wg sync.WaitGroup
	results := make([][]byte, n)
	err := make([]error, n)
	started := make(chan struct{}, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			started <- struct{}{} // 确保该 goroutine 已进入 Resolve 后才放行 release
			results[i], err[i] = r.Resolve(context.Background(), 42, aad, nil)
		}(i)
	}
	for range n {
		<-started
	}
	close(release)
	wg.Wait()

	// 即使有 goroutine 在 leader 完成后才到达（缓存已命中 / flight 内双重检查），
	// 门限解密也只发生一次。
	assert.Equal(t, int32(1), decryptCalls.Load(), "同 keyID 并发 miss 应合并为一次门限解密")
	for i := range n {
		require.NoError(t, err[i])
		assert.Equal(t, plaintext, results[i], "每个调用方都应拿到正确明文（等待者经缓存 AEAD 解密）")
	}
}

// TestResolver_ConcurrentSameKeyErrorShared 验证 leader 门限解密失败时，
// 合并的等待者共享同一错误（临时态由调用方各自重试），不各自再打一轮 P2P。
func TestResolver_ConcurrentSameKeyErrorShared(t *testing.T) {
	dek := make(DEK, DEKSize)
	aad := BuildAAD(84532, 1, 2, 42)

	cache := NewCipherCache(100, 0, nil)
	var decryptCalls atomic.Int32
	release := make(chan struct{})
	r := NewResolver(dek, cache, func(ctx context.Context, keyID uint64, ct []byte) ([]byte, error) {
		decryptCalls.Add(1)
		<-release
		return nil, errors.New("insufficient shares")
	})

	const n = 8
	var wg sync.WaitGroup
	err := make([]error, n)
	started := make(chan struct{}, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			started <- struct{}{}
			_, err[i] = r.Resolve(context.Background(), 42, aad, nil)
		}(i)
	}
	for range n {
		<-started
	}
	// 给已启动的 goroutine 一点时间进入 flight（它们只是几次函数调用，µs 级），
	// 再放行 leader 失败，确保所有等待者都合并到同一 flight。
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	assert.Equal(t, int32(1), decryptCalls.Load(), "失败也应只发生一次门限解密")
	for i := range n {
		require.Error(t, err[i])
		assert.ErrorContains(t, err[i], "insufficient shares")
	}
}

func TestLoadOrCreateDEK_GenerateThenLoad(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/dek.sealed"
	sealer := memSealer{}

	dek1, err := LoadOrCreateDEK(file, sealer)
	require.NoError(t, err)
	assert.Len(t, dek1, DEKSize)

	// 第二次加载应还原同一 DEK
	dek2, err := LoadOrCreateDEK(file, sealer)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(dek1, dek2), "should load same DEK")
}

func TestLoadOrCreateDEK_RegeneratesOnCorrupt(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/dek.sealed"

	// 先写一个坏文件
	require.NoError(t, writeFile(file, []byte("corrupt-not-sealed")))

	dek, err := LoadOrCreateDEK(file, memSealer{})
	require.NoError(t, err)
	assert.Len(t, dek, DEKSize)
}

func TestDEK_Zeroize(t *testing.T) {
	dek := DEK{1, 2, 3, 4}
	dek.Zeroize()
	for _, b := range dek {
		assert.Equal(t, byte(0), b)
	}
}
