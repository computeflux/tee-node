package crypto

import (
	ecrypto "github.com/edgelesssys/ego/ecrypto"
)

// EcryptoSealer 是 Sealer 的生产实现，用 TEE product key 密封/还原节点本地密钥
// （MRSIGNER 策略：同产品同签名者的任意版本 enclave 可解，升级不需治理性重新解密）。
// 依赖 ego（CGO），只能在 TEE 环境（ego 工具链）下编译运行。
//
// 用于 pkg/services/secrets.LoadOrCreateDEK 等需要 TEE 密封的生产路径；
// 单测用内存实现注入 secrets.Sealer，避免依赖 ego。
//
// 备选：ecrypto.SealWithUniqueKey（MRENCLAVE 策略，measurement 绑定）可替代，
// 但升级即失效、需治理性重新解密（docs/encryption-design.md §7 B）；当前选
// product-key 保升级连续性，measurement 绑定由启动版本门禁（pkg/services/gate）
// 在准入层把关。切换只需改本文件的 Seal/Unseal 实现（seal 策略是密封时决定的）。
type EcryptoSealer struct{}

// sealPurpose 是密封用途绑定标签（additionalData）：密封产物绑定用途，
// 跨用途搬用（如把 DEK 的 sealed 文件当 active key 列表解）会 Unseal 失败。
const sealPurpose = "tee-provider-ecrypto-sealer-v1"

// Seal 用 product key 密封明文（绑定 sealPurpose 用途标签）。
func (EcryptoSealer) Seal(plaintext []byte) ([]byte, error) {
	return ecrypto.SealWithProductKey(plaintext, []byte(sealPurpose))
}

// Unseal 还原密封的密文（校验 sealPurpose 用途标签）。
func (EcryptoSealer) Unseal(sealed []byte) ([]byte, error) {
	return ecrypto.Unseal(sealed, []byte(sealPurpose))
}
