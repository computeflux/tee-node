package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/gateway/api/protocol"
	cgateway "github.com/computeflux/tee-provider/tee-chain/runtime/module/gateway"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// upstreamSessionID 是发往 OpenCode 的 x-opencode-session 取值来源。

func TestUpstreamSessionID(t *testing.T) {
	// 请求体解析出了真实会话 ID → 原样使用
	assert.Equal(t, "conv-1", upstreamSessionID("owner@x.com", "conv-1"))

	// 解析不到 → owner 的不可逆哈希：稳定、且不包含身份信息
	a1 := upstreamSessionID("owner@x.com", "")
	a2 := upstreamSessionID("owner@x.com", "")
	assert.Equal(t, a1, a2, "同一 owner 必须稳定")
	assert.True(t, strings.HasPrefix(a1, "acct-"))
	assert.NotContains(t, a1, "owner")
	assert.NotEqual(t, a1, upstreamSessionID("another@x.com", ""), "不同 owner 必须不同")
}

// 请求体带 session_id：HandleRelay 应把它透传给 adaptor 的上游会话标识。
func TestHandleRelay_PropagatesExplicitSessionID(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	fake := &fakeAdaptor{
		respBody: `{"id":"chatcmpl-1","object":"chat.completion","model":"zen","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
	}
	installScheduler(t, "openai", "zen", "zen-model", cgateway.OpenAI, fake)

	body := `{"model":"openai/zen","session_id":"conv-42","messages":[{"role":"user","content":"hi"}]}`
	req := relayRequest(body, "openai/zen", "/v1/chat/completions", "")

	w := httptest.NewRecorder()
	HandleRelay(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "conv-42", fake.gotUpstreamSession)
}

// 请求体无法解析出会话信息：退化为 owner 的稳定哈希，保证上游会话标识始终非空。
func TestHandleRelay_PropagatesFallbackSessionID(t *testing.T) {
	cleanup := setupMockFns(t)
	defer cleanup()

	fake := &fakeAdaptor{
		respBody: `{"id":"chatcmpl-1","object":"chat.completion","model":"zen","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
	}
	installScheduler(t, "openai", "zen", "zen-model", cgateway.OpenAI, fake)

	body := `{"model":"openai/zen"}`
	req := relayRequest(body, "openai/zen", "/v1/chat/completions", "")

	w := httptest.NewRecorder()
	HandleRelay(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, upstreamSessionID("test-owner", ""), fake.gotUpstreamSession)
	assert.True(t, strings.HasPrefix(fake.gotUpstreamSession, "acct-"))
	assert.NotContains(t, fake.gotUpstreamSession, "test-owner")
}

// 兜底会话 ID 跳过 system/developer 系统提示词,按首条 user 消息哈希。
// 同一编辑器(如 Zed)的不同对话 system prompt 通常逐字节相同,
// 直接哈希首条消息会让所有对话塌缩成同一个 session,会话亲和失效。
func TestExtractSessionID_SkipsSystemPrompt(t *testing.T) {
	const sys = "You are a helpful coding assistant."

	// 两个不同对话:system prompt 相同、首条 user 消息不同 → 会话 ID 必须不同
	bodyA := `{"messages":[{"role":"system","content":"` + sys + `"},{"role":"user","content":"fix the bug in foo.go"}]}`
	bodyB := `{"messages":[{"role":"system","content":"` + sys + `"},{"role":"user","content":"add a login page"}]}`
	sidA := extractSessionID([]byte(bodyA), protocol.ProtocolOpenAI)
	sidB := extractSessionID([]byte(bodyB), protocol.ProtocolOpenAI)
	require.NotEmpty(t, sidA)
	assert.NotEqual(t, sidA, sidB, "不同对话不能塌缩成同一个 session")

	// 同一对话的后续轮次(历史增长、首条 user 消息不变)→ 会话 ID 稳定
	bodyA2 := `{"messages":[{"role":"system","content":"` + sys + `"},{"role":"user","content":"fix the bug in foo.go"},{"role":"assistant","content":"ok"},{"role":"user","content":"still broken"}]}`
	assert.Equal(t, sidA, extractSessionID([]byte(bodyA2), protocol.ProtocolOpenAI), "同一对话多轮必须稳定")

	// OpenAI 新的 developer 角色系统提示词同样跳过
	bodyDev := `{"messages":[{"role":"developer","content":"` + sys + `"},{"role":"user","content":"fix the bug in foo.go"}]}`
	assert.Equal(t, sidA, extractSessionID([]byte(bodyDev), protocol.ProtocolOpenAI))

	// Anthropic 入口:system 在独立字段,messages[0] 已是首条 user 消息
	bodyAnt := `{"system":"` + sys + `","messages":[{"role":"user","content":"fix the bug in foo.go"}]}`
	assert.Equal(t, sidA, extractSessionID([]byte(bodyAnt), protocol.ProtocolAnthropic))

	// Gemini 入口:system prompt 在独立的 systemInstruction 字段,行为不变
	bodyGem := `{"systemInstruction":{"parts":[{"text":"` + sys + `"}]},"contents":[{"role":"user","parts":[{"text":"fix the bug in foo.go"}]}]}`
	assert.Equal(t, sidA, extractSessionID([]byte(bodyGem), protocol.ProtocolGemini))

	// 只有 system 消息、没有任何 user 消息 → 返回空,HandleRelay 退回 owner 级亲和
	bodySysOnly := `{"messages":[{"role":"system","content":"` + sys + `"}]}`
	assert.Empty(t, extractSessionID([]byte(bodySysOnly), protocol.ProtocolOpenAI))
}
