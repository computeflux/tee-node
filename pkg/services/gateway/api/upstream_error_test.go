package gateway

// QA-R3 回归：上游 tool_call_id 拒绝的具体化错误面。
//
// 验收点：
//   - 上游以参数拒绝类状态码（400/422）拒绝含 tool workflow 的请求时，
//     返回专用错误码 tool_call_id_rejected（其余 4xx 如 401/403/404/413 不打码）
//     （上游自带更具体 code 时以上游为准），message 携带上游真实原因；
//   - 不再出现泛化 "client error"；
//   - OpenAI 入口写 error.code 字段，Anthropic 入口以 [code] 前缀保留信号。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/gateway/api/protocol"
	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolWorkflowBody 是含 tool workflow 的 OpenAI 风格请求体（role=tool 消息）。
var toolWorkflowBody = []byte(`{
	"model": "DeepCat/deepseek-flash",
	"messages": [
		{"role": "user", "content": "run ls"},
		{"role": "assistant", "content": null, "tool_calls": [
			{"id": "call_1", "type": "function", "function": {"name": "Bash", "arguments": "{}"}}
		]},
		{"role": "tool", "tool_call_id": "call_1", "content": "file1.txt"}
	]
}`)

var plainChatBody = []byte(`{
	"model": "DeepCat/deepseek-flash",
	"messages": [{"role": "user", "content": "hello"}]
}`)

// ── parseUpstreamErrorBody ─────────────────────────────────

func TestParseUpstreamErrorBody(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantMsg  string
		wantCode string
	}{
		{
			name:     "openai style",
			body:     `{"error":{"message":"tool_call_id must be issued by this model","type":"invalid_request_error","code":"invalid_tool_call"}}`,
			wantMsg:  "tool_call_id must be issued by this model",
			wantCode: "invalid_tool_call",
		},
		{
			name:     "anthropic style",
			body:     `{"type":"error","error":{"type":"invalid_request_error","message":"bad tool_call_id"}}`,
			wantMsg:  "bad tool_call_id",
			wantCode: "",
		},
		{
			name:     "gemini style",
			body:     `{"error":{"message":"INVALID_ARGUMENT: functionResponse name mismatch","status":"INVALID_ARGUMENT"}}`,
			wantMsg:  "INVALID_ARGUMENT: functionResponse name mismatch",
			wantCode: "",
		},
		{
			name:     "gemini numeric code is HTTP status, not vendor code",
			body:     `{"error":{"code":400,"message":"INVALID_ARGUMENT: bad tool_call_id","status":"INVALID_ARGUMENT"}}`,
			wantMsg:  "INVALID_ARGUMENT: bad tool_call_id",
			wantCode: "",
		},
		{
			name:     "numeric code ignored (not a vendor code)",
			body:     `{"error":{"message":"boom","code":42}}`,
			wantMsg:  "boom",
			wantCode: "",
		},
		{
			name:     "openai standard body with code null",
			body:     `{"error":{"message":"invalid request","type":"invalid_request_error","param":null,"code":null}}`,
			wantMsg:  "invalid request",
			wantCode: "",
		},
		{
			name:     "message missing falls back to type",
			body:     `{"error":{"type":"overloaded_error"}}`,
			wantMsg:  "overloaded_error",
			wantCode: "",
		},
		{name: "plain text not parseable", body: "client error", wantMsg: "", wantCode: ""},
		{name: "empty", body: "", wantMsg: "", wantCode: ""},
		{name: "invalid json", body: `{"error":`, wantMsg: "", wantCode: ""},
		{name: "error not object", body: `{"error":"plain string"}`, wantMsg: "", wantCode: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, code := parseUpstreamErrorBody(tc.body)
			assert.Equal(t, tc.wantMsg, msg)
			assert.Equal(t, tc.wantCode, code)
		})
	}
}

// ── bodyHasToolWorkflow ────────────────────────────────────

func TestBodyHasToolWorkflow(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"openai tool message", `{"messages":[{"role":"tool","tool_call_id":"call_1","content":"x"}]}`, true},
		{"openai assistant tool_calls", `{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1"}]}]}`, true},
		{"anthropic tool_result block", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"x"}]}]}`, true},
		{"anthropic tool_use block", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}]}`, true},
		{"plain chat", `{"messages":[{"role":"user","content":"hello"}]}`, false},
		{"anthropic text blocks", `{"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`, false},
		{"empty body", ``, false},
		{"invalid json", `{not json`, false},
		{"no messages", `{"model":"m"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, bodyHasToolWorkflow([]byte(tc.body)))
		})
	}
}

// ── mapScheduleError：专用错误码 + 真实原因透传 ─────────────

// clientSchedError 复刻 scheduler 对 ClassClient 上游错误的包装（含 Cause 链）。
func clientSchedError(status int, seMessage, upstreamBody string) error {
	return &scheduler.SchedError{
		Class:   scheduler.ClassClient,
		Status:  status,
		Message: seMessage,
		Cause:   &scheduler.UpstreamError{Status: status, Message: upstreamBody},
	}
}

func TestMapScheduleError_ToolCallIDRejectionDedicatedCode(t *testing.T) {
	// QA-R3 主场景：上游 400 拒绝（错误体无专用 code）+ 请求含 tool workflow
	// → 专用错误码 tool_call_id_rejected，message 为上游真实原因。
	err := clientSchedError(
		http.StatusBadRequest,
		"upstream error (status 400): client error",
		`{"error":{"message":"tool_call_id not issued by this model","type":"invalid_request_error"}}`,
	)
	status, msg, typ, code := mapScheduleError(err, toolWorkflowBody)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "tool_call_id not issued by this model", msg, "message 必须是上游真实原因")
	assert.Equal(t, "invalid_request", typ)
	assert.Equal(t, ErrorCodeToolCallIDRejected, code)
	assert.Equal(t, "tool_call_id_rejected", code)
	assert.NotEqual(t, "client error", msg, "不得再返回泛化 client error")
}

func TestMapScheduleError_UpstreamCodeTakesPrecedence(t *testing.T) {
	// 上游自带更具体 code 时以上游为准，不打专用码。
	err := clientSchedError(
		http.StatusBadRequest,
		"upstream error (status 400): context length exceeded",
		`{"error":{"message":"context length exceeded","code":"context_length_exceeded"}}`,
	)
	status, msg, _, code := mapScheduleError(err, toolWorkflowBody)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "context length exceeded", msg)
	assert.Equal(t, "context_length_exceeded", code)
}

func TestMapScheduleError_NonStringUpstreamCodeStillGetsDedicatedCode(t *testing.T) {
	// Gemini 风格数字 code（就是 HTTP 状态码本身）与 OpenAI 标准错误体的
	// "code": null 都不是上游专用码：解析后 code 应为空，tool workflow 的
	// 400 拒绝仍须拿到 tool_call_id_rejected 专用码（QA-R3 reviewer 修复点）。
	cases := []struct {
		name        string
		upstreamErr string
		wantMsg     string
	}{
		{
			name:        "gemini numeric code",
			upstreamErr: `{"error":{"code":400,"message":"INVALID_ARGUMENT: bad tool_call_id","status":"INVALID_ARGUMENT"}}`,
			wantMsg:     "INVALID_ARGUMENT: bad tool_call_id",
		},
		{
			name:        "openai code null",
			upstreamErr: `{"error":{"message":"bad tool_call_id","type":"invalid_request_error","param":null,"code":null}}`,
			wantMsg:     "bad tool_call_id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := clientSchedError(http.StatusBadRequest,
				"upstream error (status 400): "+tc.upstreamErr, tc.upstreamErr)
			status, msg, _, code := mapScheduleError(err, toolWorkflowBody)
			assert.Equal(t, http.StatusBadRequest, status)
			assert.Equal(t, tc.wantMsg, msg, "message 仍须提取上游真实原因")
			assert.Equal(t, ErrorCodeToolCallIDRejected, code,
				"非字符串 code 不得阻塞专用码判定")
		})
	}
}

func TestMapScheduleError_NonToolRequestNoDedicatedCode(t *testing.T) {
	// 非 tool workflow 请求不打专用码（避免误标无关 4xx）。
	err := clientSchedError(
		http.StatusBadRequest,
		"upstream error (status 400): max_tokens out of range",
		"max_tokens out of range",
	)
	status, msg, typ, code := mapScheduleError(err, plainChatBody)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, msg, "max_tokens out of range", "非结构化错误体透传 scheduler 已解掩的消息")
	assert.NotEqual(t, "client error", msg, "不得再返回泛化 client error")
	assert.Equal(t, "invalid_request", typ)
	assert.Equal(t, "", code)
}

func TestMapScheduleError_UnstructuredBodyStillUnmasked(t *testing.T) {
	// 上游错误体不可解析时，message 保留 scheduler 透传的原始错误体（含真实原因），
	// tool workflow 请求仍打专用码。
	err := clientSchedError(
		http.StatusBadRequest,
		"upstream error (status 400): tool_call_id call_1 was not issued by this model",
		"tool_call_id call_1 was not issued by this model",
	)
	status, msg, _, code := mapScheduleError(err, toolWorkflowBody)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, msg, "not issued by this model")
	assert.Equal(t, ErrorCodeToolCallIDRejected, code)
}

func TestMapScheduleError_DedicatedCodeLimitedToParamRejectionStatuses(t *testing.T) {
	// 422 同属参数拒绝类状态码，打专用码。
	err422 := clientSchedError(
		http.StatusUnprocessableEntity,
		"upstream error (status 422): tool_call_id not issued by this model",
		"tool_call_id not issued by this model",
	)
	status, _, _, code := mapScheduleError(err422, toolWorkflowBody)
	assert.Equal(t, http.StatusUnprocessableEntity, status)
	assert.Equal(t, ErrorCodeToolCallIDRejected, code)

	// 其余 4xx（401/403/404/413）与 tool_call_id 无关，不得打专用码
	// （条件过宽会误导客户端：message 是 "invalid api key" 但 code 是
	// tool_call_id_rejected）。status/message 仍透传上游原值。
	for _, st := range []int{
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
	} {
		err := clientSchedError(
			st,
			fmt.Sprintf("upstream error (status %d): invalid api key", st),
			"invalid api key",
		)
		status, msg, _, code := mapScheduleError(err, toolWorkflowBody)
		assert.Equal(t, st, status, "status 透传上游原值")
		assert.Contains(t, msg, "invalid api key", "message 仍透传上游真实原因")
		assert.Equal(t, "", code, "status %d 与 tool_call_id 无关，不得打专用码", st)
	}
}

func TestMapScheduleError_SentinelsUnchanged(t *testing.T) {
	status, msg, typ, code := mapScheduleError(scheduler.ErrModelNotFound, toolWorkflowBody)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, "model not found", msg)
	assert.Equal(t, "not_found", typ)
	assert.Equal(t, "", code)

	status, _, typ, code = mapScheduleError(scheduler.ErrNoHealthyEndpoint, plainChatBody)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, "server_error", typ)
	assert.Equal(t, "", code)

	status, msg, typ, code = mapScheduleError(scheduler.ErrCanceled, plainChatBody)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "request cancelled", msg)
	assert.Equal(t, "invalid_request", typ)
	assert.Equal(t, "", code)

	status, _, typ, _ = mapScheduleError(errors.New("boom"), plainChatBody)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Equal(t, "server_error", typ)
}

// ── writeProtocolErrorWithCode：两种入口协议的错误形态 ──────

func TestWriteProtocolErrorWithCode_OpenAIEntry(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()

	writeProtocolErrorWithCode(w, req, http.StatusBadRequest, "tool_call_id not issued by this model", "invalid_request", ErrorCodeToolCallIDRejected)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var body struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "tool_call_id not issued by this model", body.Error.Message)
	assert.Equal(t, "invalid_request", body.Error.Type)
	assert.Equal(t, "tool_call_id_rejected", body.Error.Code, "OpenAI 入口必须携带专用错误码字段")
}

func TestWriteProtocolErrorWithCode_AnthropicEntry(t *testing.T) {
	req := protocol.WithProtocol(
		httptest.NewRequest(http.MethodPost, "/v1/messages", nil),
		protocol.ProtocolAnthropic,
	)
	w := httptest.NewRecorder()

	writeProtocolErrorWithCode(w, req, http.StatusBadRequest, "tool_call_id not issued", "invalid_request", ErrorCodeToolCallIDRejected)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "error", body.Type)
	assert.Equal(t, "invalid_request", body.Error.Type)
	assert.Contains(t, body.Error.Message, "[tool_call_id_rejected]",
		"Anthropic 入口以 [code] 前缀保留机器可读信号")
	assert.Contains(t, body.Error.Message, "tool_call_id not issued")
}

func TestWriteProtocolErrorWithCode_EmptyCodeKeepsLegacyShape(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	writeProtocolErrorWithCode(w, req, http.StatusBadRequest, "boom", "invalid_request", "")

	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	errObj, ok := body["error"].(map[string]any)
	require.True(t, ok)
	_, hasCode := errObj["code"]
	assert.False(t, hasCode, "code 为空时保持原有两字段形态")
	assert.Equal(t, "boom", errObj["message"])
}

// 确保 scheduler 包错误经 errors.As 能取到 UpstreamError（mapScheduleError 依赖）。
func TestSchedErrorUnwrapChain(t *testing.T) {
	err := clientSchedError(http.StatusBadRequest, "masked", `{"error":{"message":"real reason"}}`)
	var se *scheduler.SchedError
	require.True(t, errors.As(err, &se))
	var ue *scheduler.UpstreamError
	require.True(t, errors.As(err, &ue), "SchedError.Cause 必须可被 errors.As 穿透")
	assert.Equal(t, `{"error":{"message":"real reason"}}`, ue.Message)
}
