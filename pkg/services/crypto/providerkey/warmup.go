package providerkey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/computeflux/tee-provider/pkg/services/crypto/secrets"
	"github.com/computeflux/tee-provider/pkg/util"
)

// 冷启动预热默认参数（docs/encryption-design.md §5.4）。
const (
	// DefaultActiveKeyLimit 是滚动维护的最近活跃 key_id 列表上限。
	DefaultActiveKeyLimit = 1000
	// DefaultPreWarmWorkers 是预热并发上限（限速分批，避免打爆 P2P 连接）。
	DefaultPreWarmWorkers = 8
	// activeFlushInterval 是 Record 触发落盘的最小间隔（节流，避免每请求写盘）。
	activeFlushInterval = 30 * time.Second
)

// DefaultActiveFile 返回最近活跃 key_id 列表的默认密封文件路径。
func DefaultActiveFile() string {
	return filepath.Join("./token_chain_data/config", "provider_key_active.sealed")
}

// ActiveKeyTracker 滚动记录最近活跃（被成功解密使用）的 provider key id 列表，
// product-key seal 后落盘；节点重启时 Load 读回列表交给 PreWarm 批量还原 DEK
// 预填充 LRU，避免冷启动后每个请求都走门限解密。
//
// 只记录 key_id（uint64），不记录任何密钥材料。
type ActiveKeyTracker struct {
	mu        sync.Mutex
	order     []uint64 // 最近使用在尾部；超过 limit 从头部逐出
	set       map[uint64]bool
	limit     int
	file      string
	sealer    secrets.Sealer
	lastFlush time.Time
	now       func() time.Time
}

// NewActiveKeyTracker 创建 tracker；limit<=0 用 DefaultActiveKeyLimit；
// sealer 为 nil 时报错（fail-closed，不落盘明文列表）。now 可注入（单测）。
func NewActiveKeyTracker(file string, sealer secrets.Sealer, limit int, now func() time.Time) (*ActiveKeyTracker, error) {
	if sealer == nil {
		return nil, errors.New("providerkey: sealer is required for active key tracker")
	}
	if limit <= 0 {
		limit = DefaultActiveKeyLimit
	}
	if now == nil {
		now = time.Now
	}
	return &ActiveKeyTracker{
		set:    make(map[uint64]bool, limit),
		limit:  limit,
		file:   file,
		sealer: sealer,
		now:    now,
	}, nil
}

// Record 记录一次 key_id 使用（移到尾部）；距上次落盘超过节流间隔时同步刷盘
// （列表只有 ~limit 个 uint64，JSON 几 KB，30s 节流下同步写盘可接受，
// 避免异步 goroutine 与进程退出/测试清理的竞态）。
func (t *ActiveKeyTracker) Record(keyID uint64) {
	t.mu.Lock()

	if t.set[keyID] {
		// 已存在：从当前位置移除后重新 append 到尾部（最近使用）。
		for i, k := range t.order {
			if k == keyID {
				t.order = append(t.order[:i], t.order[i+1:]...)
				break
			}
		}
		t.order = append(t.order, keyID)
	} else {
		t.set[keyID] = true
		t.order = append(t.order, keyID)
		for len(t.order) > t.limit {
			oldest := t.order[0]
			t.order = t.order[1:]
			delete(t.set, oldest)
		}
	}

	// 节流落盘：间隔未到则跳过。
	shouldFlush := t.now().Sub(t.lastFlush) >= activeFlushInterval
	t.mu.Unlock()

	if shouldFlush {
		_ = t.Flush() // 落盘失败不致命（下次 Record 重试）
	}
}

// Flush 把当前列表 seal 后写盘（原子：临时文件 + rename）。
func (t *ActiveKeyTracker) Flush() error {
	t.mu.Lock()
	raw, err := json.Marshal(t.order)
	if err != nil {
		t.mu.Unlock()
		return fmt.Errorf("marshal active keys: %w", err)
	}
	sealed, err := t.sealer.Seal(raw)
	if err != nil {
		t.mu.Unlock()
		return fmt.Errorf("seal active keys: %w", err)
	}
	file := t.file
	t.lastFlush = t.now()
	t.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return fmt.Errorf("mkdir for active keys: %w", err)
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, sealed, 0600); err != nil {
		return fmt.Errorf("write active keys tmp: %w", err)
	}
	if err := os.Rename(tmp, file); err != nil {
		return fmt.Errorf("rename active keys: %w", err)
	}
	return nil
}

// Load 读回最近活跃 key_id 列表（重启预热用）；文件不存在返回空列表（非错误）。
func (t *ActiveKeyTracker) Load() ([]uint64, error) {
	data, err := os.ReadFile(t.file)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read active keys: %w", err)
	}
	plain, err := t.sealer.Unseal(data)
	if err != nil {
		// seal 还原失败（如 measurement 变化）：视为无预热列表，不致命。
		util.LogWithYellow("ProviderKeyWarmup", "unseal active keys failed, skipping prewarm:", err)
		return nil, nil
	}
	var ids []uint64
	if err := json.Unmarshal(plain, &ids); err != nil {
		util.LogWithYellow("ProviderKeyWarmup", "decode active keys failed, skipping prewarm:", err)
		return nil, nil
	}
	return ids, nil
}

// PreWarm 批量还原最近活跃 key 的明文并预填充 LRU（经 Resolve 路径，
// 明文即用即毁，只有 AEAD 密文入缓存）。限速：最多 workers 个并发门限解密。
//
// 单条失败只记日志不中断（依赖同伴验证者在线；n=3、t=2 时任一同伴即可凑齐）。
// 返回成功预热的条数。
func (s *Service) PreWarm(ctx context.Context, workers int) int {
	if workers <= 0 {
		workers = DefaultPreWarmWorkers
	}
	ids, err := s.tracker.Load()
	if err != nil {
		util.LogWithYellow("ProviderKeyWarmup", "load active keys failed:", err)
		return 0
	}
	if len(ids) == 0 {
		return 0
	}

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0

	for _, id := range ids {
		select {
		case <-ctx.Done():
			goto done
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(keyID uint64) {
			defer wg.Done()
			defer func() { <-sem }()

			plaintext, err := s.Resolve(ctx, keyID)
			if err != nil {
				// 临时态（同伴不在线 / DKG 未就绪）：跳过，下次请求按需解密。
				util.LogWithYellow("ProviderKeyWarmup", "prewarm key failed (will retry on demand):", keyID, err)
				return
			}
			secrets.Zeroize(plaintext) // 明文即用即毁；Resolve 已把 AEAD 密文写入 LRU
			mu.Lock()
			ok++
			mu.Unlock()
		}(id)
	}

done:
	wg.Wait()
	util.LogWithGreen("ProviderKeyWarmup", "prewarm done", "total", len(ids), "ok", ok)
	return ok
}
