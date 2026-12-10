package providerkey

import (
	"context"
	"fmt"

	contract "github.com/computeflux/tee-provider/pkg/contract"
	"github.com/computeflux/tee-provider/pkg/services/crypto/secrets"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

// Service 是 provider key 解密服务：封装「从链上读门限密文 → Resolver 解密 →
// 返回明文」的完整逻辑，供 gateway 层注入到 scheduler 的端点密钥解析钩子。
//
// 验证者节点持有；非验证节点不注入（其模型请求走 relay 代理到验证者）。
type Service struct {
	resolver *Resolver
	chain    *teechain.TeeChain
	chainID  uint32
	tracker  *ActiveKeyTracker
}

// NewService 创建 provider key 解密服务。
//   - chain：侧链连接（读链上门限密文 + 门限解密 P2P 汇聚）；
//   - chainID：主链 chain id（AAD 绑定，红线 R3）；
//   - dek：节点本地 DEK（secrets.LoadOrCreateDEK 加载，绝不上链）；
//   - tracker：最近活跃 key 跟踪器（冷启动预热用，nil 时用默认文件 + EcryptoSealer）。
func NewService(chain *teechain.TeeChain, chainID uint32, dek secrets.DEK, tracker *ActiveKeyTracker) *Service {
	cache := secrets.NewCipherCache(secrets.DefaultCacheCapacity, secrets.DefaultCacheTTL, nil)

	// 门限解密回调：secrets.Resolver 未命中时调用。按 keyID 从链上读门限密文，
	// 走 DKG P2P 份额收集还原明文（忽略传入的 ciphertext，密文按 keyID 读链）。
	thresholdDecrypt := func(ctx context.Context, keyID uint64, _ []byte) ([]byte, error) {
		enc, err := contract.GatewaySecretGetProviderKey(chain, keyID)
		if err != nil {
			return nil, fmt.Errorf("read provider key %d from chain: %w", keyID, err)
		}
		if enc == nil {
			return nil, fmt.Errorf("provider key %d not found on chain", keyID)
		}
		return ReencryptProviderKeyViaP2P(chain, keyID, enc.EncCmt, enc.EncScrt)
	}

	return &Service{
		resolver: NewResolver(dek, cache, thresholdDecrypt),
		chain:    chain,
		chainID:  chainID,
		tracker:  tracker,
	}
}

// Resolve 返回 keyID 对应的 provider key 明文。
//
// 返回的明文由**调用方负责 zeroize**（用完即毁，绝不缓存、绝不落日志）。
// 错误语义：临时态（DKG 未就绪 / 份额不足 / 超时）调用方应重试或回退端点；
// 有害态由更上层判定。
func (s *Service) Resolve(ctx context.Context, keyID uint64) ([]byte, error) {
	// 读链上门限密文，取其 ModelID/ProviderID 构造 AAD（红线 R3 上下文绑定）。
	enc, err := contract.GatewaySecretGetProviderKey(s.chain, keyID)
	if err != nil {
		return nil, fmt.Errorf("read provider key %d: %w", keyID, err)
	}
	if enc == nil {
		return nil, fmt.Errorf("provider key %d not found", keyID)
	}

	// 记录活跃 key（重启预热列表；失败不致命）。
	if s.tracker != nil {
		s.tracker.Record(keyID)
	}

	return s.resolver.Resolve(ctx, s.chainID, enc.ModelID, enc.ProviderID, keyID, nil)
}
