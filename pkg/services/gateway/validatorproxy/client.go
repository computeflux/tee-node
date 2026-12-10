// Package validatorproxy 实现非验证节点的模型请求代理：provider key 只有验证者
// 能解密（t-of-n 门限），非验证 TEE 节点处理模型请求时把带 ProviderKeyID 的
// 端点请求原样转发到验证者节点的 gateway 入口（透明代理，验证者走完整
// HandleRelay 链路：调度 → 解密 → 调上游 → 回响应）。
//
// 设计见 docs/encryption-design.md §5.5。
//
// 安全边界（诚实声明）：
//   - 代理转发沿用原请求的鉴权头（用户 tee_ API key），验证者按原样鉴权/计费，
//     语义与用户直连验证者一致；
//   - 节点间传输依赖底层通道加密（TEE attestation / TLS 部署形态）；本包不
//     额外加密应用层，验证者入口必须只接受可信网络来源（部署约束）。
package validatorproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/computeflux/tee-provider/pkg/chains"
	"github.com/computeflux/tee-provider/pkg/util"
)

// DefaultProxyPath 是验证者节点上的代理入口路径（挂在 TokenAuth 之后，
// 与 /v1/* 同一鉴权/计费语义；见 gateway.RegisterGatewayRoutes）。
const DefaultProxyPath = "/internal/validator-proxy"

// DefaultTimeout 是单次代理请求的整体超时（流式响应不设整体超时，由 ctx 控制）。
const DefaultTimeout = 300 * time.Second

// Client 把请求转发到验证者节点的 gateway 代理入口。
type Client struct {
	// scheme/port 解析自主链验证者列表（P2P 身份 → 节点地址约定见 resolveValidatorBaseURL）。
	httpClient   *http.Client
	streamClient *http.Client
}

var (
	global     *Client
	globalOnce sync.Once
)

// NewClient 创建代理客户端。timeout<=0 用 DefaultTimeout。
func NewClient(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: newProxyTransport(0),
		},
		streamClient: &http.Client{
			// 流式不设整体超时：流可能跑数分钟，生命周期由 ctx 控制。
			Transport: newProxyTransport(90 * time.Second),
		},
	}
}

// SetGlobal 注入全局代理客户端（gateway 初始化时调用；传 nil 禁用代理）。
func SetGlobal(c *Client) { global = c }

// GetGlobal 返回全局代理客户端（可能为 nil：未注入 / 非代理场景）。
func GetGlobal() *Client { return global }

// Forward 把请求原样转发到验证者节点（透传 method/path/header/body，
// 回传状态码/header/body）。stream=true 时不做整体超时（流式响应）。
//
// 返回验证者的响应；调用方负责关闭/消费 body。
func (c *Client) Forward(ctx context.Context, r *http.Request, stream bool) (*http.Response, error) {
	fwd, err := c.BuildForward(r, nil)
	if err != nil {
		return nil, err
	}
	client := c.Client()
	if stream {
		client = c.StreamClient()
	}
	resp, err := client.Do(fwd)
	if err != nil {
		return nil, fmt.Errorf("proxy to validator: %w", err)
	}
	return resp, nil
}

// BuildForward 重建转发请求：透传原请求的 method/header，body 用入参
// （bodyBytes != nil 时）或原 r.Body（读尽缓存）。URL = 验证者地址 + DefaultProxyPath。
func (c *Client) BuildForward(r *http.Request, bodyBytes []byte) (*http.Request, error) {
	baseURL, err := resolveValidatorBaseURL()
	if err != nil {
		return nil, err
	}

	var body []byte
	if bodyBytes != nil {
		body = bodyBytes
	} else if r.Body != nil {
		body, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, fmt.Errorf("read proxy request body: %w", err)
		}
	}

	fwd, err := http.NewRequestWithContext(r.Context(), r.Method, baseURL+DefaultProxyPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build proxy request: %w", err)
	}
	// 透传全部请求头（鉴权 Authorization / Content-Type / Accept 等）。
	for k, vals := range r.Header {
		for _, v := range vals {
			fwd.Header.Add(k, v)
		}
	}
	return fwd, nil
}

// Client 返回非流式 HTTP 客户端（整体超时）。
func (c *Client) Client() *http.Client { return c.httpClient }

// StreamClient 返回流式 HTTP 客户端（无整体超时，由 ctx 控制）。
func (c *Client) StreamClient() *http.Client { return c.streamClient }

// resolveValidatorBaseURL 从主链验证者列表解析一个可路由的验证者 gateway 地址。
//
// 约定：验证者 gateway 地址 = https://<SS58 公钥 的 sha256 hex 前 40 字符>.tee-node.internal:443
// —— 这是**占位约定**（当前部署无内部 DNS；上线前需按实际网络拓扑落实：
// 静态配置验证者地址列表，或接入服务发现）。环境变量 VALIDATOR_PROXY_URLS
// （逗号分隔）可显式覆盖，优先级最高。
func resolveValidatorBaseURL() (string, error) {
	if urls := util.GetEnv("VALIDATOR_PROXY_URLS", ""); urls != "" {
		parts := strings.Split(urls, ",")
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				return strings.TrimRight(p, "/"), nil
			}
		}
	}

	if chains.MainChain == nil {
		return "", fmt.Errorf("validator proxy: main chain not connected")
	}
	validators, err := chains.MainChain.GetValidatorList()
	if err != nil {
		return "", fmt.Errorf("validator proxy: get validator list: %w", err)
	}
	if len(validators) == 0 {
		return "", fmt.Errorf("validator proxy: empty validator list")
	}
	// 选第一个验证者（简化；负载均衡/故障转移后续按需扩展）。
	v := validators[0]
	if len(v.ValidatorId.PublicKey) == 0 {
		return "", fmt.Errorf("validator proxy: validator has no id")
	}
	return "https://" + v.ValidatorId.String() + ":443", nil
}
