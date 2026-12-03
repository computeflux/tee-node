package auth

import (
	"encoding/hex"

	"golang.org/x/crypto/blake2b"
)

// 密钥派生域分离标签。明文 seed 由链下生成、经创世世代 DKG 群公钥门限加密后
// 存链；各节点凑齐门限份额重建 seed，再用下列标签派生各密钥域（域分离，互不
// 可推导）。seedCheck 是对 seed 的单向承诺，用于解密后校验（方案 D4）。
// JWT 能力未接线，对应的 JWTSecret 已删除（见 docs/auth/auth-seed-management-plan.md
// Part II）；将来启用 JWT 时再新增独立域标签。
const (
	seedCheckLabel = "tee-auth-seed-check-v1"
	seedSecLabel   = "tee-auth-seed-v1"
	keyWrapLabel   = "tee-auth-kw-v1"
)

func deriveLabel(label string, seed []byte) []byte {
	h := blake2b.Sum256(append([]byte(label), seed...))
	return h[:]
}

// SeedCheck 计算 seed 的单向承诺 blake2b-256(label || seed)。链上只存该承诺 +
// 密文；解密重建 seed 后用它校验，校验失败即判定节点有害（方案 D4）。
func SeedCheck(seed []byte) []byte {
	return deriveLabel(seedCheckLabel, seed)
}

// DeriveSeedSecret 从 seed 派生钱包 seed 派生密钥（hex 字符串）。
func DeriveSeedSecret(seed []byte) string {
	return hex.EncodeToString(deriveLabel(seedSecLabel, seed))
}

// DeriveKeyWrapSecret 从 seed 派生 keywrap 密钥（hex 字符串）。
func DeriveKeyWrapSecret(seed []byte) string {
	return hex.EncodeToString(deriveLabel(keyWrapLabel, seed))
}
