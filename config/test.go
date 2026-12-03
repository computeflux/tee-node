package config

import (
	"github.com/computeflux/tee-provider/pkg/types/chaintypes"
	"github.com/computeflux/tee-provider/pkg/types/crypto"
)

var TestChainConfig = chaintypes.ChainConfigType{
	ChainID:       420420417,
	ChainType:     "substrate",
	Cipher:        crypto.SuiteEd25519,
	Urls:          []string{"wss://asset-hub-paseo-rpc.n.dwellir.com", "wss://sys.turboflakes.io/asset-hub-paseo"},
	SubnetAddress: "0x36b1c4d17d476f2bc0e8c07835d9a74c9263b34d",
	TokenAddress:  "0x4734dfdb6d3bbfa5ee34fa0424f084e819f0a742",
	NetworkLabel:  "Paseo (Asset Hub)",
}

// Base Testnet 测试链（积分充值/提现 relay + BaseBLS 网关）。
// 地址写死（2026-11-16 重新部署，见 evms hack/base/deployments.json），不接受环境变量覆盖：
//
//	Token（UUPS 代理）0xC7701fC65125C0a5cdBc760806F8fCf33D2aD2E0（impl 0x0eBFcbDA82979f22F1AfCDaF7cbe9A3E56A8C05e）
//	BaseBLS 0xA063B04Ff5895B36237A358a7369351cF551e156（target=Token 代理，aggPubkey 已设；链上校验 hmG1==map(keccak(data))）
//
// 旧 BaseBLS 0x2921... / 0x05d4... 已弃用（前者无 setTarget，后者无 data↔hmG1 校验）。
//
// RPC 写死；⚠️ 公共 sepolia.base.org 有速率限制，生产化前需换私有节点。
// BaseTestChainConfig.BaseRPCUrls: multiple endpoints so dialFirst/reconnect
// can fail over when a public RPC drops long-lived connections.
var BaseTestChainConfig = chaintypes.ChainConfigType{
	ChainID:   84532,
	ChainType: "evm",
	Cipher:    crypto.SuiteBLS12381,
	Urls: []string{
		"https://sepolia.base.org",
		"https://base-sepolia-rpc.publicnode.com",
		"https://rpc.sepolia-base.org",
	},
	// TokenAddress: "0xC7701fC65125C0a5cdBc760806F8fCf33D2aD2E0",
	// BLSAddress:   "0xA063B04Ff5895B36237A358a7369351cF551e156",
	NetworkLabel: "Base Testnet",
}
