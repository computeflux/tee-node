package gateway

import (
	"io"
	"net/http"

	adaptor "github.com/computeflux/tee-provider/pkg/services/gateway/adaptor"
	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/computeflux/tee-provider/pkg/services/gateway/validatorproxy"
	"github.com/computeflux/tee-provider/pkg/util"
)

// proxyRelayToValidator 非验证节点的模型请求代理：本节点无密钥解析钩子
// （DEK 未加载 = 非验证者）且代理客户端已配置时，把请求透明代理到验证者
// 节点（验证者走完整 HandleRelay 链路）。
//
// 返回 true 表示已接管请求（代理完成或代理失败已写错误响应），调用方应 return；
// 返回 false 表示走本地调度（验证者节点 / 代理未配置 / 纯本地模型场景由
// scheduler 端点解析钩子处理）。
//
// 判定依据（fail-closed 方向）：无解析钩子 + 有代理客户端 → 代理。验证者
// 节点注入了钩子，永远走本地路径；非验证节点若代理未配置，scheduler 会在
// 端点解析处 fail-closed 拒绝（绝不用空 key 调上游）。
func proxyRelayToValidator(w http.ResponseWriter, r *http.Request, body []byte, stream bool) bool {
	// 验证者（有解析钩子）不代理。
	if scheduler.LoadEndpointKeyResolver() != nil {
		return false
	}
	// 代理客户端未配置：不接管（后续 scheduler 会 fail-closed）。
	if validatorproxy.GetGlobal() == nil {
		return false
	}
	// 纯本地模型请求（无加密 key 端点）由本地 Edge 隧道处理，不代理。
	// 注：此处不预解析模型——直接整请求代理，验证者按自己的调度器决定
	// （本地模型在验证者侧同样走 Edge 隧道路径，语义一致）。

	outBody, streamBody, status, header, err := adaptor.ForwardEndpointToValidator(r, body, stream)
	if err != nil {
		util.LogError("[ValidatorProxy]", "forward to validator failed:", err)
		writeProtocolError(w, r, http.StatusBadGateway, "validator proxy failed", "server_error")
		return true
	}

	// 透传验证者响应：状态码 + 关键 header + body。
	if status >= 400 {
		bodyPreview := ""
		if !stream && len(outBody) > 0 {
			bodyPreview = truncateLogString(string(outBody), 1024)
		}
		GATEWAYLOG().Printf("[ERROR] [gateway] validator proxy error response | status=%d | method=%s | path=%s | remote=%s | req_id=%s | model=%s | body=%q",
			status, r.Method, r.URL.Path, r.RemoteAddr, requestIDFrom(r), GetModelNameFromContext(r), bodyPreview)
	}
	for k, vals := range header {
		if k == "Content-Type" || k == "Cache-Control" || k == "Connection" {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
	}
	w.WriteHeader(status)

	if stream {
		if streamBody == nil {
			return true
		}
		defer streamBody.Close()
		if _, err := io.Copy(w, streamBody); err != nil {
			util.LogError("[ValidatorProxy]", "copy stream from validator failed:", err)
		}
		return true
	}

	if _, err := w.Write(outBody); err != nil {
		util.LogError("[ValidatorProxy]", "write proxied response failed:", err)
	}
	return true
}
