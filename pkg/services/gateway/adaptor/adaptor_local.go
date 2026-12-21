package adaptor

import (
	"bytes"
	"context"
	"net/http"

	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	localtunnel "github.com/computeflux/tee-provider/pkg/services/local_tunnel"
)

// ── LocalAdaptor ─────────────────────────────────────────
// LocalAdaptor 把请求经 local tunnel 转发到 provider 自建节点。
type LocalAdaptor struct{}

func (a *LocalAdaptor) GetProviderName() string { return "local" }

func (a *LocalAdaptor) forward(ctx context.Context, ep *scheduler.Endpoint, body []byte, stream bool) (*http.Response, error) {
	if ep.ModelName == "" {
		return nil, &scheduler.UpstreamError{Status: http.StatusBadRequest, Message: "local adaptor: missing ModelName"}
	}
	// 合约 provider ID 从 0 开始，0 是合法值（例如 DeepCat），不能当缺失拦截。
	sendBody, upstreamPath, err := scheduler.ResolveRequest(ctx, ep, body)
	if err != nil {
		// 本地模型的「客户端协议不被本地 provider 支持」属于服务端配置问题，用 502 让上层正确分类。
		return nil, &scheduler.UpstreamError{Status: http.StatusBadGateway, Message: err.Error()}
	}
	// 仅在 transform 未注入且 ctx 无入口路径时触发:本地 provider 默认按 OpenAI 兼容格式访问。
	if upstreamPath == "" {
		upstreamPath = "/v1/chat/completions"
	}

	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}
	if stream {
		headers["Accept"] = "text/event-stream"
	}

	// token-client 按合约模型名(Name) 注册本地隧道（routeKey），而发送给本地后端的
	// body 里 model 字段仍用 UpstreamName（ep.ModelName）。两者可能不同（如绑定同名
	// 网关模型时 Name=deepseek-flash6、UpstreamName=deepseek-flash）。
	tunnelModel := localTunnelModelName(ep)
	resp, err := localtunnel.ForwardRequest(ctx, ep.ContractProviderID, tunnelModel, bytes.NewReader(sendBody), upstreamPath, stream, headers)
	if err != nil {
		// local tunnel 故障 = provider 离线/路由不存在，应作为可重试的 5xx 上游错误。
		return nil, &scheduler.UpstreamError{Status: http.StatusBadGateway, Message: err.Error()}
	}
	return resp, nil
}

// localTunnelModelName 返回本地隧道 routeKey 使用的模型名：优先合约模型名，
// 其次 Models 白名单里的模型名（builder 总是把合约 Name 放在首项），最后回落 ep.ModelName。
func localTunnelModelName(ep *scheduler.Endpoint) string {
	if ep == nil {
		return ""
	}
	if ep.ContractModelName != "" {
		return ep.ContractModelName
	}
	if len(ep.Models) > 0 {
		return string(ep.Models[0])
	}
	return ep.ModelName
}

func (a *LocalAdaptor) Do(ctx context.Context, ep *scheduler.Endpoint, body []byte) ([]byte, error) {
	resp, err := a.forward(ctx, ep, body, false)
	if err != nil {
		return nil, err
	}
	return readResponse(resp, ep)
}

func (a *LocalAdaptor) Stream(ctx context.Context, ep *scheduler.Endpoint, body []byte) (scheduler.Stream, error) {
	resp, err := a.forward(ctx, ep, body, true)
	if err != nil {
		return nil, err
	}
	return openStream(ctx, resp, ep)
}
