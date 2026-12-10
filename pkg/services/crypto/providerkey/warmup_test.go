package providerkey

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memSealer 是单测用 Sealer（不依赖 ego）：直接透传。
type memSealer struct{ failUnseal bool }

func (m memSealer) Seal(plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 {
		return nil, errors.New("empty")
	}
	return append([]byte(nil), plaintext...), nil
}
func (m memSealer) Unseal(sealed []byte) ([]byte, error) {
	if m.failUnseal {
		return nil, errors.New("unseal failed")
	}
	return append([]byte(nil), sealed...), nil
}

func TestActiveKeyTracker_RecordAndLoad(t *testing.T) {
	file := t.TempDir() + "/active.sealed"
	tr, err := NewActiveKeyTracker(file, memSealer{}, 10, nil)
	require.NoError(t, err)

	tr.Record(1)
	tr.Record(2)
	tr.Record(3)
	// 重复记录移到尾部
	tr.Record(1)

	require.NoError(t, tr.Flush())

	// 重新 Load 验证顺序与内容
	tr2, err := NewActiveKeyTracker(file, memSealer{}, 10, nil)
	require.NoError(t, err)
	ids, err := tr2.Load()
	require.NoError(t, err)
	assert.Equal(t, []uint64{2, 3, 1}, ids, "most recent should be at tail")
}

func TestActiveKeyTracker_LimitEviction(t *testing.T) {
	file := t.TempDir() + "/active.sealed"
	tr, err := NewActiveKeyTracker(file, memSealer{}, 3, nil)
	require.NoError(t, err)

	for i := uint64(1); i <= 5; i++ {
		tr.Record(i)
	}
	require.NoError(t, tr.Flush())

	tr2, _ := NewActiveKeyTracker(file, memSealer{}, 3, nil)
	ids, err := tr2.Load()
	require.NoError(t, err)
	assert.Equal(t, []uint64{3, 4, 5}, ids, "oldest should be evicted")
}

func TestActiveKeyTracker_LoadMissingFile(t *testing.T) {
	tr, err := NewActiveKeyTracker(t.TempDir()+"/nonexistent.sealed", memSealer{}, 10, nil)
	require.NoError(t, err)

	ids, err := tr.Load()
	require.NoError(t, err)
	assert.Nil(t, ids, "missing file → empty list, not error")
}

func TestActiveKeyTracker_LoadUnsealFailure(t *testing.T) {
	file := t.TempDir() + "/active.sealed"

	// 用正常 sealer 写，用坏 sealer 读
	tr, _ := NewActiveKeyTracker(file, memSealer{}, 10, nil)
	tr.Record(42)
	require.NoError(t, tr.Flush())

	tr2, _ := NewActiveKeyTracker(file, memSealer{failUnseal: true}, 10, nil)
	ids, err := tr2.Load()
	require.NoError(t, err, "unseal failure should not be fatal")
	assert.Nil(t, ids)
}

func TestActiveKeyTracker_RequiresSealer(t *testing.T) {
	_, err := NewActiveKeyTracker("/dev/null", nil, 10, nil)
	assert.Error(t, err)
}

func TestActiveKeyTracker_ThrottledFlush(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	file := t.TempDir() + "/active.sealed"
	tr, err := NewActiveKeyTracker(file, memSealer{}, 10, func() time.Time { return now })
	require.NoError(t, err)

	// 首次 Record：lastFlush 为零值，now-零值 >> 30s → 同步刷盘
	tr.Record(1)

	// 同步落盘：文件立即可读
	tr2, _ := NewActiveKeyTracker(file, memSealer{}, 10, nil)
	ids, err := tr2.Load()
	require.NoError(t, err)
	assert.Equal(t, []uint64{1}, ids)

	// 节流验证：时间未推进，再 Record 不刷盘（删文件后仍能从内存 Flush 恢复）
	tr.Record(2)
	require.NoError(t, os.Remove(file))
	tr.Record(3) // lastFlush 刚更新，间隔 < 30s → 不落盘
	_, err = os.Stat(file)
	assert.True(t, os.IsNotExist(err), "throttled Record should not flush")
}

func TestActiveKeyTracker_ConcurrentRecord(t *testing.T) {
	file := t.TempDir() + "/active.sealed"
	tr, err := NewActiveKeyTracker(file, memSealer{}, 100, nil)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(id uint64) {
			defer wg.Done()
			tr.Record(id)
		}(uint64(i))
	}
	wg.Wait()

	require.NoError(t, tr.Flush())
	tr2, _ := NewActiveKeyTracker(file, memSealer{}, 100, nil)
	ids, err := tr2.Load()
	require.NoError(t, err)
	assert.Len(t, ids, 50)

	// 验证 JSON 结构（seal 透传，内容就是 JSON）
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	unsealed, err := memSealer{}.Unseal(raw)
	require.NoError(t, err)
	var decoded []uint64
	require.NoError(t, json.Unmarshal(unsealed, &decoded))
	assert.Len(t, decoded, 50)
}
