package scheduler

import (
	"context"
	"sync"
)

// 端点密钥解析钩子：scheduler 作为底层服务不能反向 import gateway/providerkey
// （会形成循环），因此用「函数注入」解耦（与 transform.go 的 SetRequestTransform 同模式）。
//
// gateway 层启动时调用 SetEndpointKeyResolver 注入实现：给定端点，若其携带
// 门限加密 provider key 的 ProviderKeyID，则解密并把明文填入 ep.KeyValue
// （用完由调用方/下游负责 zeroize）。本地模型（ProviderKeyID == 0）不需要解析。
//
// 注入时机：必须在 client.Do/Stream 调用前完成，adaptor 才能读到 KeyValue。

// EndpointKeyResolverFunc 解析端点的 provider key 明文并填入 ep.KeyValue。
// 返回 error 表示解析失败（临时态：DKG 未就绪 / 份额不足；或有害态：密文损坏），
// scheduler 应放弃该端点并回退/报错，绝不能用空 key 继续。
type EndpointKeyResolverFunc func(ctx context.Context, ep *Endpoint) error

var (
	endpointKeyResolver   EndpointKeyResolverFunc
	endpointKeyResolverMu sync.RWMutex
)

// SetEndpointKeyResolver 注入端点密钥解析实现（gateway 层启动时调用一次）。
// 传 nil 清除注入。
func SetEndpointKeyResolver(f EndpointKeyResolverFunc) {
	endpointKeyResolverMu.Lock()
	endpointKeyResolver = f
	endpointKeyResolverMu.Unlock()
}

// LoadEndpointKeyResolver 返回当前注入的解析实现（可能为 nil）。
// 导出供 gateway_relay 判断「本节点是否为验证者」（无解析钩子 = 非验证者）。
func LoadEndpointKeyResolver() EndpointKeyResolverFunc {
	endpointKeyResolverMu.RLock()
	defer endpointKeyResolverMu.RUnlock()
	return endpointKeyResolver
}

// loadEndpointKeyResolver 内部别名（scheduler 包内使用）。
func loadEndpointKeyResolver() EndpointKeyResolverFunc {
	return LoadEndpointKeyResolver()
}
