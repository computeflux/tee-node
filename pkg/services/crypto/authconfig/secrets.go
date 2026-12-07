// Package authconfig 提供 auth 业务敏感配置（SMTP 密码、OAuth client secret）
// 的门限加密存储与解密：明文合并为一份 JSON blob → 当前 epoch DKG 群公钥
// EncryptSecret 门限加密 → 密文上链（EncryptedAuthSecrets，Version 自增）；
// 验证节点经 P2P 汇聚 ≥ t 份重加密份额还原明文，解析出各字段。
//
// 量小（每节点一份配置），不做 DEK/LRU：解密结果随 LoadConfig 缓存，
// Version 变更即失效重取。设计见 docs/encryption-design.md §6。
package authconfig

import (
	"context"
	"encoding/json"
	"fmt"

	contract "github.com/computeflux/tee-provider/pkg/contract"
	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	proxy_reenc "github.com/computeflux/tee-provider/pkg/proxy-reenc"
	"github.com/computeflux/tee-provider/pkg/services/crypto/providerkey"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	"go.dedis.ch/kyber/v4/suites"
)

var ed25519Suite = suites.MustFind("Ed25519")

// Plaintext 是敏感配置明文 blob（链下合并 → JSON → 门限加密；解密端反向解析）。
// 字段即全部敏感项；新增敏感字段只需改这里 + resolver 传参，链上结构不变。
type Plaintext struct {
	SMTPPassword        string `json:"smtpPassword"`
	GoogleClientSecret  string `json:"googleClientSecret"`
	GitHubClientSecret  string `json:"githubClientSecret"`
	TwitterClientSecret string `json:"twitterClientSecret"`
}

// Marshal 序列化明文 blob 为待加密字节。
func (p *Plaintext) Marshal() ([]byte, error) {
	return json.Marshal(p)
}

// UnmarshalPlaintext 反序列化门限解密出的明文 blob。
func UnmarshalPlaintext(raw []byte) (*Plaintext, error) {
	var p Plaintext
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("authconfig: unmarshal plaintext blob: %w", err)
	}
	return &p, nil
}

// SealSecrets 把明文 blob 用当前 epoch DKG 群公钥门限加密，返回可直接喂给
// auth.set_secrets 的密文（encCmt, encScrt）。Version 由合约自增，无需传入。
//
// ⚠️ 必须在服务层（GraphQL resolver / 链下工具）调用：密文是确定性字节，
// 合约只搬运，共识路径不产生随机（红线 R1）。
func SealSecrets(chain *teechain.TeeChain, plaintext *Plaintext) (encCmt []byte, encScrt [][]byte, err error) {
	raw, err := plaintext.Marshal()
	if err != nil {
		return nil, nil, fmt.Errorf("authconfig: marshal plaintext: %w", err)
	}

	dkgPub, err := chain.GetDkgPubkey()
	if err != nil {
		return nil, nil, fmt.Errorf("authconfig: get dkg pubkey: %w", err)
	}
	dkgPk := teecrypto.PubKeyFromByte(dkgPub.ToBytes())
	if dkgPk == nil || dkgPk.Point() == nil {
		return nil, nil, fmt.Errorf("authconfig: invalid dkg pubkey")
	}

	cmt, scrt := proxy_reenc.EncryptSecret(ed25519Suite, dkgPk.Point(), raw)

	cmtBytes, err := cmt.MarshalBinary()
	if err != nil {
		return nil, nil, fmt.Errorf("authconfig: marshal encCmt: %w", err)
	}
	scrtBytes := make([][]byte, len(scrt))
	for i, p := range scrt {
		b, err := p.MarshalBinary()
		if err != nil {
			return nil, nil, fmt.Errorf("authconfig: marshal encScrt[%d]: %w", i, err)
		}
		scrtBytes[i] = b
	}
	return cmtBytes, scrtBytes, nil
}

// OpenSecrets 读取链上门限密文 blob，经 P2P 汇聚 ≥ t 份重加密份额还原明文并解析。
// 验证节点调用（enclave 内）；DKG 未就绪 / 份额不足 = 临时态（调用方重试）。
// 链上未设置密文时返回 (nil, nil)。
func OpenSecrets(ctx context.Context, chain *teechain.TeeChain) (*Plaintext, error) {
	sealed, err := contract.AuthGetSecrets(chain)
	if err != nil {
		return nil, fmt.Errorf("authconfig: read sealed secrets: %w", err)
	}
	if sealed == nil {
		return nil, nil
	}

	// 复用 provider key 的 P2P 门限解密通道（keyID 参数对 auth secrets 无意义，
	// 传 0；密文随参数携带，应答节点按参数重加密）。
	raw, err := providerkey.ReencryptProviderKeyViaP2P(chain, 0, sealed.EncCmt, sealed.EncScrt)
	if err != nil {
		return nil, fmt.Errorf("authconfig: threshold decrypt: %w", err)
	}
	return UnmarshalPlaintext(raw)
}
