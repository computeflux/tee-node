package providerkey

import (
	"context"

	"github.com/computeflux/tee-provider/pkg/services/crypto/secrets"
)

// BuildAAD 构造 provider key 的 AEAD 绑定上下文（红线 R3）：
// chain_id ‖ model_id ‖ provider_id ‖ key_id。防止密文被搬用到别的模型/链上重放。
func BuildAAD(chainID uint32, modelID, providerID, keyID uint64) []byte {
	return secrets.BuildAAD(chainID, modelID, providerID, keyID)
}

// Resolver 封装 secrets.Resolver，提供 provider key 专属的解密入口。
// 验证者收到模型请求时调用 Resolve：LRU 命中→AEAD 解密；未命中→门限解密回调
// （DKG P2P 份额收集还原明文）→AEAD 再加密→密文入 LRU。
//
// 返回的明文由调用方负责 zeroize（用完即毁，绝不缓存、绝不落日志）。
type Resolver struct {
	inner *secrets.Resolver
}

// NewResolver 创建 provider key Resolver。
//   - dek：节点本地 DEK（secrets.LoadOrCreateDEK 加载，绝不上链）；
//   - cache：密文 LRU（nil 时用默认 10000 条 / 6h）；
//   - thresholdDecrypt：门限解密回调（给定链上门限密文，返回还原明文；
//     由 tee-chain 层注入，走 DKG P2P 份额收集）。
func NewResolver(dek secrets.DEK, cache *secrets.CipherCache, thresholdDecrypt secrets.ThresholdDecryptFunc) *Resolver {
	return &Resolver{
		inner: secrets.NewResolver(dek, cache, thresholdDecrypt),
	}
}

// Resolve 返回 keyID 对应的 provider key 明文。
//
// 参数：
//   - chainID：主链 chain id（AAD 绑定）；
//   - modelID/providerID/keyID：模型与 key 上下文（AAD 绑定 + 缓存键）；
//   - sealedCipher：链上门限密文（secrets 层 LRU 未命中时喂给门限解密回调）。
//
// 返回的明文由调用方 zeroize。
func (r *Resolver) Resolve(ctx context.Context, chainID uint32, modelID, providerID, keyID uint64, sealedCipher []byte) ([]byte, error) {
	aad := BuildAAD(chainID, modelID, providerID, keyID)
	return r.inner.Resolve(ctx, keyID, aad, sealedCipher)
}
