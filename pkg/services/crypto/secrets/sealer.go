// Package secrets 提供通用的「门限加密数据链上存储 + 节点本地 DEK/AEAD 缓存」能力。
//
// 设计见 docs/encryption-design.md §2/§5。本包只封装**机制**（DEK 管理、AEAD、
// 密文 LRU 缓存、Resolver、门限解密接线），不绑定任何具体业务（provider key /
// auth 配置等）。业务方（如 pkg/services/providerkey）负责：从链上读密文、构造
// 业务 AAD、调用本包的 Resolver。
//
// 两层加密模型：
//   - 第一层（链上）：明文 → DKG 门限加密（EncryptSecret）→ 密文上链，t-of-n 协同解密；
//   - 第二层（缓存）：门限还原出的明文（瞬时）→ 用 DEK 做 AEAD 再加密 → 密文入 LRU，
//     明文即用即毁。LRU 被整体 dump 只能拿到密文，没有 DEK 解不开。
package secrets

// Sealer 抽象 TEE 密封（product-key seal）。生产实现用 ecrypto.SealWithProductKey，
// 单测用内存实现注入，避免核心逻辑依赖 CGO/ego（系统 go 无法编译 ego/eclient）。
//
// 注意：Sealer 只负责「节点本地密钥的密封/还原」，与链上门限加密无关。
type Sealer interface {
	// Seal 用 TEE product key 密封明文，返回可落盘的密文。
	Seal(plaintext []byte) ([]byte, error)
	// Unseal 还原密封的密文为明文。
	Unseal(sealed []byte) ([]byte, error)
}
