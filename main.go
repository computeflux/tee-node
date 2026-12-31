package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cometbft/cometbft/p2p"
	"github.com/computeflux/tee-provider/config"
	graph "github.com/computeflux/tee-provider/pkg/api/graphql"
	"github.com/computeflux/tee-provider/pkg/chains"
	chain "github.com/computeflux/tee-provider/pkg/chains"
	"github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/dkg"
	"github.com/computeflux/tee-provider/pkg/indexer"
	authsvc "github.com/computeflux/tee-provider/pkg/services/auth"
	"github.com/computeflux/tee-provider/pkg/services/crypto/authseed"
	secretsvc "github.com/computeflux/tee-provider/pkg/services/crypto/podsecret"
	"github.com/computeflux/tee-provider/pkg/services/crypto/providerkey"
	"github.com/computeflux/tee-provider/pkg/services/wallet"
	store "github.com/computeflux/tee-provider/pkg/storage"
	"github.com/computeflux/tee-provider/pkg/teetypes"
	"github.com/computeflux/tee-provider/pkg/util"
	_ "github.com/computeflux/tee-provider/pkg/util/cgostubs"
	teechain "github.com/computeflux/tee-provider/tee-chain"
)

var DefaultChainUrl string = "ws://wetee-node.worker-addon.svc.cluster.local:9944"

// 账户初始化模式（TEE_NODE_ACCOUNT_INIT=1）的 JSON 输出标记：
// stdout 可能混有日志噪声，调用方（如 tee-node-loader）按标记截取中间 JSON。
// ⚠️ 字符串与 apps/tee-node-loader/internal/nodeinit/account.go 的解析标记耦合，修改需同步。
const (
	AccountJSONBegin = "===TEE_NODE_ACCOUNT_JSON_BEGIN==="
	AccountJSONEnd   = "===TEE_NODE_ACCOUNT_JSON_END==="
)

func main() {
	// 获取环境变量
	gqlPort := util.GetEnvInt("GQL_PORT", 61000)
	chainEnv := util.GetEnv("CHAIN_ENV", "local")
	chainPort := util.GetEnvInt("SIDE_CHAIN_PORT", 61001)

	// 初始化全局日志系统:
	//   LOG_LEVEL   日志等级 debug/info/warn/error/off, 默认 info
	//   LOG_STDOUT  是否输出到终端(1/0), 默认 1(方便调试)
	//   LOG_FILE    日志文件路径, 默认 ./token_chain_data/app.log
	logLevel := util.ParseLogLevel(util.GetEnv("LOG_LEVEL", "info"))
	logStdout := util.GetEnvInt("LOG_STDOUT", 1) == 1
	logFile := util.GetEnv("LOG_FILE", "./token_chain_data/app.log")
	if err := util.SetupLog(util.LogOptions{
		Level: logLevel, ToStdout: logStdout, ToFile: true, FilePath: logFile,
	}); err != nil {
		fmt.Println("Setup log error:", err)
		os.Exit(1)
	}

	// Init app db
	db, err := store.NewDB()
	if err != nil {
		fmt.Println("Init db error:", err)
		os.Exit(1)
	}
	defer db.Close()

	// TEE 节点启动

	// init teechain node key — loaded from TEE-sealed file (auto-generated on first run)
	p2pKey, err := crypto.GetP2PKey()
	if err != nil {
		fmt.Println("failed to load p2p key:", err)
		os.Exit(1)
	}

	// Init key for DKG — loaded from TEE-sealed file (auto-generated on first run)
	nodePriv, err := crypto.GetValidatorKey()
	if err != nil {
		fmt.Println("failed to get validator key:", err)
		os.Exit(1)
	}

	// Print CometBFT validator address & pub_key
	crypto.PrintValidatorForGenesis(nodePriv)

	util.LogWithYellow("Ed25519 Key", nodePriv.GetPublicForSuite(crypto.SuiteEd25519).SS58())
	util.LogWithYellow("ETH Address", nodePriv.ToSecp256k1Signer().EthAddress())
	util.LogWithYellow("BLS12381 Key", hex.EncodeToString(nodePriv.GetPublicForSuite(crypto.SuiteBLS12381).Byte()))
	util.LogWithYellow("P2P Key", p2pKey.GetPublicForSuite(crypto.SuiteEd25519).SS58())

	// 账户初始化模式：只生成/加载 TEE 密封身份密钥，输出带标记的 JSON 后退出——
	// 不连主链、不起子网服务（避免无余额时 map_account 失败导致的崩溃循环）。
	// 供外部工具（tee-node-loader 向导「初始化节点账户」）获取节点中继链账户引导充值；
	// 密封密钥落在同一 token_chain_data/config，后续正式运行直接加载同一身份。
	if util.GetEnv("TEE_NODE_ACCOUNT_INIT", "") == "1" {
		_ = db.Close() // os.Exit 跳过 defer，这里显式关闭 DB
		b, jerr := json.MarshalIndent(crypto.BuildAccountIdentity(nodePriv, p2pKey), "", "  ")
		if jerr != nil {
			fmt.Println("Account init error:", jerr)
			os.Exit(1)
		}
		fmt.Println(AccountJSONBegin)
		fmt.Println(string(b))
		fmt.Println(AccountJSONEnd)
		os.Exit(0)
	}

	chainConfig := config.GetMainChainConfig(chainEnv)
	if chainConfig == nil {
		fmt.Println("Invalid chain environment:", chainEnv)
		os.Exit(1)
	}

	// Link to polkadot
	_, err = chain.ConnectMainChain(chainEnv, nodePriv)
	if err != nil {
		fmt.Println("Connect to chain error:", err)
		os.Exit(1)
	}

	// 启动版本门禁（docs/encryption-design.md §7 A5）：校验自身 measurement
	// 是否在治理登记的允许列表（主链 GetCodeVersions）内；不在/无法确认 → 拒绝启动。
	// if err := gate.EnforceStartupGate(); err != nil {
	// 	util.LogError("StartupGate", "refusing to start:", err)
	// 	os.Exit(1)
	// }

	chains.ConnectChain(chainEnv, nodePriv)

	// TEE attestation verifier for p2p handshake.
	p2p.DefaultTEEAttestationVerifier = teetypes.NewP2PTEEVerifier(
		p2pKey.ToSigner(crypto.SuiteEd25519),
	)

	// Init node
	nodeFunc, teeChain, dkgReactor, err := teechain.InitTeeChain(
		nodePriv, chainPort, false,
		func() {
			util.LogWithYellow("Main Chain", chainConfig.Urls)
		},
	)
	if err != nil {
		log.Fatalf("failed to init node: %v", err)
		os.Exit(1)
	}

	// Init dkg
	dkgIns, err := dkg.NewDKG(nodePriv, dkgReactor, dkg.Logger{
		NodeTag: "DKG",
	})
	if err != nil {
		fmt.Println("Create DKG error:", err)
		os.Exit(1)
	}
	go dkgIns.Start()
	defer dkgIns.Stop()

	// Set DKG to teeChain
	teeChain.SetDKG(dkgIns)

	// 注册 P2P "secret" 主题的处理器（分发行为不变；逻辑已迁到 pkg 层服务）：
	// 旧版 Pod 秘密重加密 / auth seed 份额收集 / provider key 份额收集。
	teechain.RegisterSecretBoxHandler(secretsvc.HandleSecretBox)
	teechain.RegisterSecretBoxHandler(authseed.HandleSecretBox)
	teechain.RegisterSecretBoxHandler(providerkey.HandleSecretBox)

	// auth seed 有害态退出钩子（方案 R4）：门限重建出的 seed 与链上 seedCheck
	// 承诺不匹配时 fail-fast 终止进程，避免节点带病运行（空/错密钥派生）。
	authsvc.OnAuthSeedCorrupt = func(err error) {
		util.LogError("AuthSeedCorrupt", "recovered auth seed failed seedCheck, terminating:", err)
		log.Fatalf("auth seed corrupt (%v): seedCheck mismatch, terminating node", err)
		os.Exit(1)
	}

	// auth seed 初始化已改为 GQL mutation initAuthSeed 手动触发（enclave 内
	// 随机生成 + 门限密封 + 系统交易上链；合约限制只能初始化一次）。
	// 原 AUTH_INJECTOR/AUTH_SEED_HEX 环境变量轮询注入机制已废弃。

	// load chains
	// Get code versions
	// codeVersions, err := chains.MainChain.GetCodeVersions()
	// if err != nil {
	// 	fmt.Println("Get code versions error:", err)
	// 	os.Exit(1)
	// }

	// load chains
	err = teeChain.LoadChains()
	if err != nil {
		log.Fatalf("loadChains error: %v", err)
		os.Exit(1)
	}

	// Get BTF node
	node, err := nodeFunc()
	if err != nil {
		log.Fatalf("failed to create BFT node: %v", err)
		os.Exit(1)
	}

	// Start BFT node
	if err := node.Start(); err != nil {
		log.Fatalf("failed to start BFT node: %v", err)
		os.Exit(1)
	}
	defer func() {
		_ = node.Stop()
		node.Wait()
	}()

	// ── 初始化 Web3Auth 服务 ──────────────────────────────
	walletSvc := wallet.NewWalletService(teeChain)
	emailSvc := authsvc.NewEmailService(teeChain)
	oauthSvc := authsvc.NewOAuthService(teeChain)

	// Start GraphQL server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	otpSvc := authsvc.NewOTPService(ctx, 5)
	pwdResetSvc := authsvc.NewPasswordResetService(authsvc.PasswordResetTokenTTLSeconds)

	// 启动后台清理任务，每小时扫描并删除过期 token 和临时会话
	store.StartCleanupTask(ctx, time.Hour)

	// 启动合约内存索引器，每分钟刷新一次
	idx := indexer.NewIndexer(teeChain)
	if err := idx.Register(indexer.NewGatewayModelIndex()); err != nil {
		log.Fatalf("failed to register gateway model index: %v", err)
	}
	if err := idx.Register(indexer.NewGatewayRouterIndex()); err != nil {
		log.Fatalf("failed to register gateway router index: %v", err)
	}
	if err := idx.Register(indexer.NewGatewayEndpointIndex()); err != nil {
		log.Fatalf("failed to register gateway endpoint index: %v", err)
	}
	if err := idx.Start(1 * time.Minute); err != nil {
		log.Fatalf("failed to start indexer: %v", err)
	}
	defer idx.Stop()

	// ── 创建 Resolver 注入所有依赖 ──────────────────────────
	resolver := &graph.Resolver{
		TeeChain:         teeChain,
		Indexer:          idx,
		WalletSvc:        walletSvc,
		EmailSvc:         emailSvc,
		OAuthSvc:         oauthSvc,
		OTPSvc:           otpSvc,
		PasswordResetSvc: pwdResetSvc,
	}

	go func() {
		if err := graph.StartServerWithResolver(ctx, teeChain, gqlPort, resolver); err != nil {
			fmt.Println("server error:", err)
		}
	}()

	// wait for stop signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	cancel()
}
