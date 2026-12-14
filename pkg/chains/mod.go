package chains

import (
	"fmt"
	"math/big"

	"github.com/computeflux/tee-provider/config"
	"github.com/computeflux/tee-provider/pkg/chains/evm"
	"github.com/computeflux/tee-provider/pkg/chains/revive"
	"github.com/computeflux/tee-provider/pkg/chaintypes"
	"github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/util"
	"github.com/computeflux/tee-provider/tee-chain/runtime/module/batch"
	"github.com/wetee-dao/ink.go"
)

var MainChain MainChainApi
var Chains []ChainApi

// ── ChainApi ──────────────────────────────────────────────

// ChainApi is the minimal interface for any tee-chain (Substrate, EVM, …).
type ChainApi interface {
	ChainType() string
	ChainId() uint32
	GetCipher() crypto.SuiteType
	TEECallToCall(tcall *batch.HubCallIndex, dkgKey []byte) (*chaintypes.ChainCall, error)

	// Relay 同步 (替代旧的 SyncRecharge/SyncWithdraw/Events)
	// 主链合约 emit 事件 → relayer 拉取 → 侧链 relay engine 验证执行
	GetLatestNonce() (uint64, error)
	GetRelayEvents(from, to uint64) ([]chaintypes.RelayEvent, error)

	// GetErc20List 返回链上已注册的 ERC20 代币列表（含 name/symbol/decimals 等合约元数据）。
	GetErc20List() ([]*chaintypes.Erc20Token, error)

	// BatchCall 把多个调用打包成一条 ChainCall。
	// nonce 为 BLS 网关 nonce（仅 EVM 网关链需要：EVM.Data = abi.encode(nonce, datas)，
	// 即 BLS 签名消息本身）；substrate 链无网关 nonce，传 nil 即可（实现方忽略）。
	BatchCall(method string, calls []chaintypes.ChainCall, nonce *big.Int) (*chaintypes.ChainCall, error)
	PartialSign(signer ink.PartialSignerType, call chaintypes.ChainCall) ([]byte, error)
	SignAndSubmit(signer ink.SignerType, call chaintypes.ChainCall, untilFinalized bool, nonce uint64) error
}

// GatewayNonceApi —— 可选接口：带 BLS 网关的主链（目前仅 EVM）实现。
// hub 同步流程（tee-chain sendPartialSignByIds）用它读取 nonce()+1，
// 折入批次消息并随批次持久化，保证 partial-sign / 聚合验证 / SyncToHub 用同一 nonce。
type GatewayNonceApi interface {
	// GatewayNextNonce 返回下一次网关提交必须携带的 nonce（链上 nonce() + 1）。
	GatewayNextNonce() (*big.Int, error)
}

// ── MainChainApi ──────────────────────────────────────────

// MainChainApi extends ChainApi with methods needed for the main / governance chain.
type MainChainApi interface {
	ChainApi

	GetChainUrls() []string
	GetSignerAddress() string

	// CodeVersions 返回主链上登记的可信代码版本列表，用于 TEE 入网策略。
	GetCodeVersions() ([]*chaintypes.CodeVersion, error)

	// Node / validator discovery.
	GetBootPeers() ([]chaintypes.P2PAddr, error)
	GetNodes() ([]*chaintypes.Validator, []*crypto.PubKey, error)
	GetValidatorList() ([]*chaintypes.Validator, error)

	// Epoch management.
	GetEpoch() (epoch uint32, epochSlot uint32, lastEpochBlock uint32, now uint32, teeChainPub crypto.PubKey, err error)
	GetNextEpochValidatorList() ([]*chaintypes.Validator, error)
	SetNewEpoch(nodeId uint64) error

	// Extrinsic construction helpers.
	TxCallOfSetNextEpoch(nodeId uint64, signer crypto.PubKey) (*chaintypes.ChainCall, error)
	CheckMapAccount(addr crypto.PubKey) (bool, error)
	CallOfMapAccount(signer crypto.PubKey) (*chaintypes.ChainCall, error)
}

// ── Factory ───────────────────────────────────────────────

// ConnectMainChain creates or reuses the singleton main-chain connection.
func ConnectMainChain(env string, pk *crypto.PrivKey) (MainChainApi, error) {
	config := config.GetMainChainConfig(env)
	if config == nil {
		return nil, fmt.Errorf("invalid environment: %s", env)
	}

	var err error
	MainChain, err = connectMainChain(config, pk)
	return MainChain, err
}

// ConnectChain creates a tee-chain connection.
func ConnectChain(env string, pk *crypto.PrivKey) {
	var chains []ChainApi = []ChainApi{MainChain}
	chainConfigs := config.GetChainConfigs(env)
	for _, chainConfig := range chainConfigs {
		chain, err := connectChain(&chainConfig, pk)
		if err != nil {
			util.LogError("CHAIN", "failed to connect chain", chainConfig.NetworkLabel, err)
			continue
		}
		chains = append(chains, chain)
	}
	Chains = chains
}

// connectMainChain creates a MainChainApi for the given config.
func connectMainChain(config *chaintypes.ChainConfigType, pk *crypto.PrivKey) (MainChainApi, error) {
	switch config.ChainType {
	case "evm":
		return evm.NewContract(config, pk)
	case "substrate":
		return revive.NewContract(config, pk)
	default:
		// 不支持的链类型返回错误而不是 os.Exit(1)：
		// 库函数直接退出进程会让调用方（如连接 "main" 环境的 EVM 配置）无法处理错误。
		return nil, fmt.Errorf("unsupported chain type: %s", config.ChainType)
	}
}

func GetChainByID(chainId uint32) (ChainApi, error) {
	for _, chain := range Chains {
		if chain.ChainId() == chainId {
			return chain, nil
		}
	}
	return nil, fmt.Errorf("chain not found: %d", chainId)
}

// connectChain creates a ChainApi for the given config.
func connectChain(config *chaintypes.ChainConfigType, pk *crypto.PrivKey) (ChainApi, error) {
	switch config.ChainType {
	case "evm":
		return evm.NewContract(config, pk)
	case "substrate":
		return revive.NewContract(config, pk)
	default:
		// 不支持的链类型返回错误而不是 os.Exit(1)：库函数直接退出进程会让调用方无法处理错误。
		return nil, fmt.Errorf("unsupported chain type: %s", config.ChainType)
	}
}
