package config

import (
	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/crypto"
)

// Base 主网（8453）。⚠️ 合约尚未部署：Token/BLS 地址为空则不启用（见 GetChainConfigs）；
// 主网部署后（evms `node hack/base/deploy.js --chain base ...`）把地址填进这里（同样写死，
// 不接受环境变量覆盖，防止注入非法地址）。
var BaseMainChainConfig = baseMainChainDefaults()

func baseMainChainDefaults() chaintypes.ChainConfigType {
	return chaintypes.ChainConfigType{
		ChainID:   8453,
		ChainType: "evm",
		Cipher:    crypto.SuiteBLS12381,
		Urls: []string{
			"https://mainnet.base.org",
			"https://base-rpc.publicnode.com",
		},
		TokenAddress: "",
		BLSAddress:   "",
		NetworkLabel: "Base",
	}
}

// 主网中继链 = Polkadot Asset Hub（revive/PVM 合约，H160 地址，SS58 extrinsic 签名）——
// 与 test 的 Paseo Asset Hub 同模式：ChainType=substrate → revive.NewContract。
// ChainID 沿用 chainid.network 登记号 420420419（"Polkadot" 主网；test 的 420420417
// = Hub Testnet 同此惯例——relay/gateway 拿它当规范标识，与接入方式无关）。
// ⚠️ substrate URL 无 eth API（eth_chainId → -32601，实测），若日后改 ChainType=evm
// 须同时换 EVM 门面端点 eth-rpc.polkadot.io（实测可用，Subnet/Token 合约 PVM 字节码可见）。
// 公共 RPC 限速，生产化前换私有节点。
var MainChainConfig = chaintypes.ChainConfigType{
	ChainID:       420420419,
	ChainType:     "substrate",
	Cipher:        crypto.SuiteEd25519,
	Urls:          []string{"wss://polkadot-asset-hub-rpc.polkadot.io"},
	SubnetAddress: "0x6384fd8c9874d6dc9d04e0e9716ae2cfabe6d122",
	TokenAddress:  "0x62988063241129fb7268ff4f76efafddd77c4b29",
	NetworkLabel:  "Polkadot (Asset Hub)",
}
