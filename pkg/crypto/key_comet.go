package crypto

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"

	cmeted "github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"

	"github.com/computeflux/tee-provider/pkg/util"
)

// ToCometNodeKey converts a *PrivKey to a fully initialized *p2p.NodeKey.
func ToCometNodeKey(priv *PrivKey) *p2p.NodeKey {
	return &p2p.NodeKey{PrivKey: cmeted.PrivKey(priv.PrivateKey)}
}

// ToCometFilePV creates a *privval.FilePV from a *PrivKey — zero file I/O.
func ToCometFilePV(priv *PrivKey, keyPath, statePath string) *privval.FilePV {
	cometPriv := cmeted.PrivKey(priv.PrivateKey)
	return privval.NewFilePV(cometPriv, keyPath, statePath)
}

// validatorAddressAndPubKey 从验证者私钥派生 CometBFT 地址（HEX40）与公钥（base64），
// 与 genesis.json validators[] 条目字段一致。
func validatorAddressAndPubKey(priv *PrivKey) (address, pubB64 string) {
	cometPriv := cmeted.PrivKey(priv.PrivateKey)
	pubKey := cometPriv.PubKey().Bytes() // 32 bytes
	h := sha256.Sum256(pubKey)
	return strings.ToUpper(hex.EncodeToString(h[:20])), base64.StdEncoding.EncodeToString(pubKey)
}

// PrintValidatorForGenesis prints the CometBFT validator address and pub_key
// so the operator can add them to genesis.json > validators.
// Output format matches the genesis.json validator entry:
//
//	{"address": "<HEX40>", "pub_key": {"type": "tendermint/PubKeyEd25519", "value": "<BASE64>"}, "power": "10", "name": ""}
func PrintValidatorForGenesis(priv *PrivKey) {
	address, pubB64 := validatorAddressAndPubKey(priv)

	util.LogWithGreen("======================== Validator ========================", "")
	util.LogWithGreen("Address", address)
	util.LogWithGreen("PubKey ", pubB64)
	util.LogWithGreen("===========================================================", "")
}

// AccountIdentity 账户初始化模式（main.go 的 TEE_NODE_ACCOUNT_INIT=1）输出的节点身份信息。
// 各字段与启动日志横幅一致，供外部工具（如 tee-node-loader 向导「初始化节点账户」）
// 获取中继链账户引导充值——纯内存派生，不连主链、不起子网服务。
type AccountIdentity struct {
	ValidatorAddress string `json:"validator_address"` // CometBFT 验证者地址（HEX40，同 genesis validators[].address）
	ValidatorPubKey  string `json:"validator_pub_key"` // 验证者公钥（base64，同 genesis validators[].pub_key.value）
	Ed25519          string `json:"ed25519"`           // Ed25519 账户 SS58（中继链账户 · 充值到此）
	EthAddress       string `json:"eth_address"`       // ETH 格式地址
	BLS12381         string `json:"bls12381"`          // BLS12381 公钥（hex）
	P2PKey           string `json:"p2p_key"`           // P2P 身份密钥 SS58
}

// BuildAccountIdentity 由验证者/P2P 私钥组装节点身份信息。
func BuildAccountIdentity(priv, p2pKey *PrivKey) AccountIdentity {
	address, pubB64 := validatorAddressAndPubKey(priv)
	return AccountIdentity{
		ValidatorAddress: address,
		ValidatorPubKey:  pubB64,
		Ed25519:          priv.GetPublicForSuite(SuiteEd25519).SS58(),
		EthAddress:       priv.ToSecp256k1Signer().EthAddress(),
		BLS12381:         hex.EncodeToString(priv.GetPublicForSuite(SuiteBLS12381).Byte()),
		P2PKey:           p2pKey.GetPublicForSuite(SuiteEd25519).SS58(),
	}
}
