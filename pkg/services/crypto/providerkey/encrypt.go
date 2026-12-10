// Package providerkey 是 provider key 门限加密存储的业务封装（薄层）。
//
// 通用机制（DEK 管理、AEAD、密文 LRU、Resolver）在 pkg/services/secrets；
// 本包只负责 provider key 特有的部分：
//   - 客户端/运营侧：明文 key → DKG 门限加密 → EncryptedProviderKey 密文（上链用）；
//   - 验证者侧：从 gateway 合约读密文 → 构造业务 AAD → 调 secrets.Resolver 解密。
//
// 设计见 docs/encryption-design.md §5。
package providerkey

import (
	"fmt"

	"github.com/computeflux/tee-provider/pkg/crypto"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	"go.dedis.ch/kyber/v4/suites"
)

// ed25519Suite 是门限加密所用的 Ed25519 套件（与 DKG / proxy-reenc / auth_seed 一致）。
var ed25519Suite = suites.MustFind("Ed25519")

// EncryptProviderKey 用 DKG 群公钥门限加密 provider key 明文，返回可直接写入
// gateway 合约 put_provider_key 的密文字段（EncCmt / EncScrt）。
//
// 明文 key 直接作为 secret 喂给 EncryptSecret（无 DEK/AEAD 中间层——链上只存
// 一份门限密文，docs/encryption-design.md §5.2）。
//
// dkgPub 是当前 epoch 的 DKG 群公钥（验证者集合固定时值恒定，旧密文永远可解）。
// modelID/providerID/keyID 原样填入密文结构（索引与上下文）。
//
// ⚠️ 必须在客户端/运营服务侧调用（共识路径外）；密文是确定性字节，合约只搬运（R1）。
func EncryptProviderKey(dkgPub *crypto.PubKey, modelID, providerID, keyID uint64, plaintext []byte) (*cgateway.EncryptedProviderKey, error) {
	if dkgPub == nil || dkgPub.Point() == nil {
		return nil, fmt.Errorf("providerkey: invalid dkg pubkey")
	}
	if len(plaintext) == 0 {
		return nil, fmt.Errorf("providerkey: plaintext cannot be empty")
	}

	cmt, scrt := proxy_reenc.EncryptSecret(ed25519Suite, dkgPub.Point(), plaintext)

	cmtBytes, err := cmt.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal encCmt: %w", err)
	}
	scrtBytes := make([][]byte, len(scrt))
	for i, p := range scrt {
		b, err := p.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("marshal encScrt[%d]: %w", i, err)
		}
		scrtBytes[i] = b
	}

	return &cgateway.EncryptedProviderKey{
		ModelID:    modelID,
		ProviderID: providerID,
		KeyID:      keyID,
		EncCmt:     cmtBytes,
		EncScrt:    scrtBytes,
	}, nil
}
