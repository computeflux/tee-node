package gateway

import (
	"context"

	"github.com/computeflux/tee-provider/pkg/chains"
	teecrypto "github.com/computeflux/tee-provider/pkg/crypto"
	"github.com/computeflux/tee-provider/pkg/services/crypto/providerkey"
	"github.com/computeflux/tee-provider/pkg/services/crypto/secrets"
	adaptor "github.com/computeflux/tee-provider/pkg/services/gateway/adaptor"
	"github.com/computeflux/tee-provider/pkg/services/gateway/api/protocol"
	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/computeflux/tee-provider/pkg/util"
	teechain "github.com/computeflux/tee-provider/tee-chain"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
)

// InitScheduler 创建并启动 LLM 路由调度器，把它接到 gateway 的请求链路上。
// 应在合约桥(SetContractBridge)注入之后调用。
//
// 职责：
//   - 注册固定的协议 adaptor（openai/anthropic/gemini/personal）
//   - 注入请求协议转换 hook（选完端点后按端点协议转换请求体 + 解析上游路径）
//   - 设为全局单例供 HandleRelay 使用
//   - 启动熔断评估
func InitScheduler(ctx context.Context, chain *teechain.TeeChain, resolver scheduler.ModelResolver) (*scheduler.GatewayScheduler, error) {
	gw, err := scheduler.NewGatewayScheduler(resolver)
	if err != nil {
		return nil, err
	}

	// 协议 adaptor 命名必须与 scheduler.ClientTypeName 输出一致。
	gw.RegisterProviders(map[string]scheduler.ProviderClient{
		"openai":               adaptor.GetProviderClient(cgateway.OpenAI),
		"anthropic":            adaptor.GetProviderClient(cgateway.Anthropic),
		"gemini":               adaptor.GetProviderClient(cgateway.Gemini),
		"openai-responses-api": adaptor.GetProviderClient(cgateway.OpenAIResponsesApi),
		"personal":             adaptor.GetProviderClient(scheduler.EdgeProviderType),
	})

	scheduler.SetRequestTransform(schedulerRequestTransform)
	injectEndpointKeyResolver(ctx, chain)
	scheduler.SetGlobal(gw)

	gw.Start(ctx)
	return gw, nil
}

// injectEndpointKeyResolver 注入端点密钥解析钩子：验证者节点用 providerkey.Service
// 解密链上门限加密的 provider key 并填入 ep.KeyValue；非验证节点（无 DEK / seal 还原
// 失败）不注入，其模型请求走 relay 代理到验证者（fail-closed，绝不用空 key 调上游）。
//
// DEK 节点本地随机生成 + product-key seal 落盘（docs/encryption-design.md §5.4）。
func injectEndpointKeyResolver(ctx context.Context, chain *teechain.TeeChain) {
	dek, err := secrets.LoadOrCreateDEK(secrets.DefaultDEKFile(), teecrypto.EcryptoSealer{})
	if err != nil {
		util.LogWithRed("ProviderKeyResolver", "load DEK failed, provider key decryption disabled (non-validator?):", err)
		return
	}

	chainID := uint32(0)
	if chains.MainChain != nil {
		chainID = chains.MainChain.ChainId()
	}

	tracker, err := providerkey.NewActiveKeyTracker(providerkey.DefaultActiveFile(), teecrypto.EcryptoSealer{}, providerkey.DefaultActiveKeyLimit, nil)
	if err != nil {
		util.LogWithRed("ProviderKeyResolver", "create active key tracker failed, prewarm disabled:", err)
		tracker = nil
	}

	svc := providerkey.NewService(chain, chainID, dek, tracker)
	scheduler.SetEndpointKeyResolver(func(ctx context.Context, ep *scheduler.Endpoint) error {
		if ep.ProviderKeyID == 0 {
			return nil // 本地模型，无加密 key
		}
		plaintext, err := svc.Resolve(ctx, ep.ProviderKeyID)
		if err != nil {
			return err
		}
		// 填明文供 adaptor 发上游请求；调用方（scheduler）用完负责清理。
		ep.KeyValue = string(plaintext)
		secrets.Zeroize(plaintext)
		return nil
	})

	// 冷启动预热：后台限速批量还原最近活跃 key 的 DEK 入 LRU，
	// 避免重启后每请求都走门限解密（docs/encryption-design.md §5.4）。
	if tracker != nil {
		go svc.PreWarm(context.Background(), providerkey.DefaultPreWarmWorkers)
	}

	util.LogWithGreen("ProviderKeyResolver", "endpoint key resolver injected (validator)", "chain_id", chainID)
}

// schedulerRequestTransform 把入口协议请求体转换为目标 provider 协议请求体，并解析上游路径。
// providerProtoName 形参未用——用 providerType 推导原生协议更稳妥
// （ProviderPersonal 的协议名是 "personal"，但其原生协议是 OpenAI 兼容）。
func schedulerRequestTransform(inbound, _ string, reqPath string, providerType uint16, body []byte) ([]byte, string, error) {
	in := protocol.Protocol(inbound)
	prov := protocol.ProviderNativeProtocol(providerType)

	upstreamPath, err := protocol.ResolveUpstreamPath(in, prov, reqPath)
	if err != nil {
		return nil, "", err
	}
	if in == prov {
		return body, upstreamPath, nil
	}
	converted, err := convertRequest(body, in, prov, "", providerType)
	if err != nil {
		return nil, "", err
	}
	return converted, upstreamPath, nil
}
