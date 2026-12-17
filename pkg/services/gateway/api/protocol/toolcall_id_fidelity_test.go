package protocol

// QA-R3 回归：tool_call_id 全链路保真。
//
// 背景：严格上游模型（如 DeepCat/deepseek-flash）只接受其自身签发的 tool_call_id，
// 因此网关在任何协议转换中都不得改写/合成 tool_call_id——客户端回传的 ID 必须
// 与模型签发的 ID 逐字节一致，多步 tool workflow 才能闭环。
//
// 覆盖验收点：
//   - 客户端合成 ID（call_1）/ 跨模型 ID / 模型签发 ID 均原样透传；
//   - 流式转换保留上游真实 ID（含 name 先到、id 后到的迟到 id 场景）；
//   - 仅当上游始终未提供 ID 时才兜底合成（toolu_<index>）。

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ── 请求侧：Anthropic → OpenAI ─────────────────────────────

// TestConvertAnthropicRequestToOpenAI_PreservesToolCallIDs 验证多步 tool workflow
// 历史中的各类 tool_call_id（模型签发 / 客户端合成 / 跨模型）在转换为 OpenAI
// 格式后逐字节保留，不被改写或合成。
func TestConvertAnthropicRequestToOpenAI_PreservesToolCallIDs(t *testing.T) {
	body := []byte(`{
		"model": "DeepCat/deepseek-flash",
		"max_tokens": 64,
		"messages": [
			{"role": "user", "content": "run ls"},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "call_model_issued_9", "name": "Bash", "input": {"command": "ls"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_model_issued_9", "content": "file1.txt"}
			]},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "call_1", "name": "Read", "input": {"file_path": "/a"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_1", "content": "content-a"}
			]},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "call_from_other_model", "name": "Read", "input": {"file_path": "/b"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_from_other_model", "content": "content-b"}
			]}
		],
		"tools": [
			{"name": "Bash", "description": "run a shell command", "input_schema": {"type": "object", "properties": {"command": {"type": "string"}}}},
			{"name": "Read", "description": "read a file", "input_schema": {"type": "object", "properties": {"file_path": {"type": "string"}}}}
		]
	}`)

	out, err := ConvertAnthropicRequestToOpenAI(body, 1)
	require.NoError(t, err)

	var req struct {
		Messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(out, &req))

	var assistantIDs, toolResultIDs []string
	for _, m := range req.Messages {
		switch m.Role {
		case "assistant":
			for _, tc := range m.ToolCalls {
				assistantIDs = append(assistantIDs, tc.ID)
			}
		case "tool":
			toolResultIDs = append(toolResultIDs, m.ToolCallID)
		}
	}
	assert.Equal(t, []string{"call_model_issued_9", "call_1", "call_from_other_model"}, assistantIDs,
		"assistant tool_calls id 必须原样保留（模型签发/客户端合成/跨模型 ID 均不改写）")
	assert.Equal(t, []string{"call_model_issued_9", "call_1", "call_from_other_model"}, toolResultIDs,
		"tool 消息 tool_call_id 必须原样保留")
	// 兜底合成 id 只允许出现在上游未提供 id 的场景，此处不应出现。
	assert.NotContains(t, string(out), "toolu_", "转换不得合成 toolu_ 形态的 id")
}

// ── 请求侧：OpenAI → Anthropic ─────────────────────────────

func TestConvertOpenAIRequestToAnthropic_PreservesToolCallIDs(t *testing.T) {
	body := []byte(`{
		"model": "anthropic/claude-x",
		"max_tokens": 64,
		"messages": [
			{"role": "user", "content": "run ls"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "call_model_issued_9", "type": "function", "function": {"name": "Bash", "arguments": "{\"command\":\"ls\"}"}}
			]},
			{"role": "tool", "tool_call_id": "call_model_issued_9", "content": "file1.txt"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "Read", "arguments": "{\"file_path\":\"/a\"}"}}
			]},
			{"role": "tool", "tool_call_id": "call_1", "content": "content-a"}
		],
		"tools": [{"type": "function", "function": {"name": "Bash", "description": "run a shell command", "parameters": {"type": "object", "properties": {"command": {"type": "string"}}}}}]
	}`)

	out, err := ConvertOpenAIRequestToAnthropic(body, 1)
	require.NoError(t, err)

	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(out, &req))

	var toolUseIDs, toolResultIDs []string
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case "tool_use":
				toolUseIDs = append(toolUseIDs, b.ID)
			case "tool_result":
				toolResultIDs = append(toolResultIDs, b.ToolUseID)
			}
		}
	}
	assert.Equal(t, []string{"call_model_issued_9", "call_1"}, toolUseIDs)
	assert.Equal(t, []string{"call_model_issued_9", "call_1"}, toolResultIDs)
	assert.NotContains(t, string(out), "toolu_", "转换不得合成 toolu_ 形态的 id")
}

// ── 响应侧：模型签发的 ID 必须原样下发给客户端 ─────────────

func TestConvertOpenAIResponseToAnthropic_PreservesToolCallIDs(t *testing.T) {
	oaiResp := []byte(`{
		"id": "chatcmpl-1", "object": "chat.completion", "created": 1, "model": "m",
		"choices": [{"index": 0, "finish_reason": "tool_calls", "message": {
			"role": "assistant", "content": null,
			"tool_calls": [
				{"id": "call_model_issued_9", "type": "function", "function": {"name": "Bash", "arguments": "{\"command\":\"ls\"}"}},
				{"id": "call_abc-123_XY", "type": "function", "function": {"name": "Read", "arguments": "{}"}}
			]
		}}],
		"usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
	}`)

	out, _, err := ConvertOpenAIResponseToAnthropic(oaiResp)
	require.NoError(t, err)

	var resp struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(out, &resp))

	var ids []string
	for _, b := range resp.Content {
		if b.Type == "tool_use" {
			ids = append(ids, b.ID)
		}
	}
	assert.Equal(t, []string{"call_model_issued_9", "call_abc-123_XY"}, ids,
		"模型签发的 tool_call id 必须原样转为 tool_use id（客户端将原样回传）")
}

func TestConvertAnthropicResponseToOpenAI_PreservesToolCallIDs(t *testing.T) {
	antResp := []byte(`{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "m",
		"content": [
			{"type": "tool_use", "id": "call_model_issued_9", "name": "Bash", "input": {"command": "ls"}}
		],
		"stop_reason": "tool_use",
		"usage": {"input_tokens": 1, "output_tokens": 1}
	}`)

	out, _, err := ConvertAnthropicResponseToOpenAI(antResp)
	require.NoError(t, err)

	var resp struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					ID string `json:"id"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal(out, &resp))
	require.Len(t, resp.Choices, 1)
	require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
	assert.Equal(t, "call_model_issued_9", resp.Choices[0].Message.ToolCalls[0].ID)
}

// ── 流式：上游真实 ID 保留 / 迟到 ID 不改写 / 缺 ID 才兜底 ──

// collectToolUseIDs 从 Anthropic SSE 输出中提取 tool_use block 的 id 列表。
func collectToolUseIDs(t *testing.T, sse string) []string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(sse, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev struct {
			Type         string `json:"type"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content_block"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			continue
		}
		if ev.Type == "content_block_start" && ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
			ids = append(ids, ev.ContentBlock.ID)
		}
	}
	return ids
}

func TestStreamOpenAIResponseToAnthropic_PreservesUpstreamToolCallIDs(t *testing.T) {
	// 客户端合成风格 id（call_1）与模型签发 id 都必须原样透传为 tool_use id。
	stream := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"Bash\",\"arguments\":\"{}\"}},{\"index\":1,\"id\":\"call_model_issued_9\",\"type\":\"function\",\"function\":{\"name\":\"Read\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	assert.Equal(t, []string{"call_1", "call_model_issued_9"}, collectToolUseIDs(t, buf.String()),
		"上游签发的 tool_call id 必须原样透传")
}

func TestStreamOpenAIResponseToAnthropic_LateToolCallIDKeptReal(t *testing.T) {
	// 部分上游先下发 function.name、后下发 tool_call id（迟到 id）。
	// 流式过程中不得提前合成 toolu_ id，最终必须输出上游真实 id，
	// 否则客户端回传合成 id 会被严格模型（deepseek-flash）400 拒绝。
	stream := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"Bash\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"thinking...\"}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_late_real_id\",\"type\":\"function\",\"function\":{\"arguments\":\"{}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, []string{"call_late_real_id"}, collectToolUseIDs(t, out),
		"迟到 id 必须保留上游真实值，不得被合成为 toolu_*")
	assert.NotContains(t, out, "toolu_", "流式过程中不得合成 toolu_ id")
}

func TestStreamOpenAIResponseToAnthropic_SynthesizesIDOnlyWhenUpstreamOmits(t *testing.T) {
	// 上游始终未提供 id 时才兜底合成（保证客户端仍能回传 tool_result）。
	stream := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"Bash\",\"arguments\":\"{}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	ids := collectToolUseIDs(t, buf.String())
	require.Len(t, ids, 1, "缺 id 时仍须输出 tool_use block（兜底合成）")
	assert.True(t, strings.HasPrefix(ids[0], "toolu_"), "兜底 id 应为 toolu_ 前缀，got %q", ids[0])
}

// ── 端到端：两轮回环（Anthropic 入口 + OpenAI 上游）──────────

func TestToolCallID_RoundTrip_AnthropicEntryOpenAIUpstream(t *testing.T) {
	// 第 1 轮：上游流式响应签发 id → 转换为 Anthropic SSE 给客户端。
	respStream := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_round1_real\",\"type\":\"function\",\"function\":{\"name\":\"Bash\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	var sseBuf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(respStream), &sseBuf)
	require.NoError(t, err)

	issuedIDs := collectToolUseIDs(t, sseBuf.String())
	require.Len(t, issuedIDs, 1)
	issuedID := issuedIDs[0]

	// 第 2 轮：客户端回放 assistant tool_use + tool_result（回传同一 id），
	// 网关转换为 OpenAI 请求发往上游——id 必须与模型签发值逐字节一致。
	nextReq := []byte(`{
		"model": "DeepCat/deepseek-flash",
		"max_tokens": 64,
		"messages": [
			{"role": "user", "content": "run ls"},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "` + issuedID + `", "name": "Bash", "input": {"command": "ls"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "` + issuedID + `", "content": "file1.txt"}
			]}
		],
		"tools": [{"name": "Bash", "description": "run a shell command", "input_schema": {"type": "object", "properties": {"command": {"type": "string"}}}}]
	}`)
	out, err := ConvertAnthropicRequestToOpenAI(nextReq, 1)
	require.NoError(t, err)

	var req struct {
		Messages []struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(out, &req))

	var assistantID, toolResultID string
	for _, m := range req.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			assistantID = m.ToolCalls[0].ID
		}
		if m.Role == "tool" {
			toolResultID = m.ToolCallID
		}
	}
	assert.Equal(t, issuedID, assistantID, "上游请求中 assistant tool_calls id 必须等于模型签发值")
	assert.Equal(t, issuedID, toolResultID, "上游请求中 tool_call_id 必须等于模型签发值")
	assert.Equal(t, assistantID, toolResultID, "两轮回环后 id 匹配关系不得被破坏")
}
