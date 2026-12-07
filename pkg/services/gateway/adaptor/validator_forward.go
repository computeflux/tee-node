package adaptor

import (
	"errors"
	"io"
	"net/http"

	"github.com/computeflux/tee-provider/pkg/services/gateway/validatorproxy"
)

// ForwardEndpointToValidator 把已选端点的请求代理到验证者节点（透明转发）。
//
// 语义：验证者收到后按原样鉴权（Authorization 透传）→ 自己的调度器选端点 →
// 门限解密 → 调上游 → 回响应/计费。本节点不接触明文 key，只透传响应。
//
// 参数：
//   - r：入口原始请求（透传 method/header）；
//   - body：已读取的请求体（会重建，r.Body 不被消费）；
//   - stream：流式响应（true 时返回的 body 由调用方消费并关闭）。
//
// 返回验证者的响应 body（非流式）或流 body（流式）+ 状态码 + header。
func ForwardEndpointToValidator(r *http.Request, body []byte, stream bool) ([]byte, io.ReadCloser, int, http.Header, error) {
	c := validatorproxy.GetGlobal()
	if c == nil {
		return nil, nil, 0, nil, errors.New("validator proxy not configured")
	}

	fwd, err := c.BuildForward(r, body)
	if err != nil {
		return nil, nil, 0, nil, err
	}

	client := c.Client()
	if stream {
		client = c.StreamClient()
	}
	resp, err := client.Do(fwd)
	if err != nil {
		return nil, nil, 0, nil, err
	}

	if stream {
		return nil, resp.Body, resp.StatusCode, resp.Header, nil
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, resp.StatusCode, resp.Header, err
	}
	return out, nil, resp.StatusCode, resp.Header, nil
}
