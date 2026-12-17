package gateway

// QA-R3：严格上游模型（如 DeepCat/deepseek-flash）会拒绝「非本模型签发」的
// tool_call_id（400），而网关此前把这类上游 4xx 统一泛化成 "client error"，
// 客户端无从定位原因。本文件提供：
//
//  1. 上游错误体解析（OpenAI / Anthropic / Gemini 三种错误 JSON 风格）；
//  2. 请求体 tool workflow 检测（用于给 4xx 拒绝打专用错误码）；
//  3. 专用错误码常量与语义说明。
//
// 契约（与 docs/gateway/tool-call-id-contract.md 一致）：
//   - 任何与前置 assistant tool_calls / tool_use 条目匹配的格式良好 tool_call_id，
//     网关原样透传、不改写、不额外拒绝；
//   - 上游仍拒绝含 tool workflow 的请求时，返回专用错误码
//     tool_call_id_rejected（上游自带更具体 code 时以上游为准），
//     message 携带上游真实原因，不再是泛化 "client error"。

import (
	"encoding/json"
	"strings"
)

// ErrorCodeToolCallIDRejected 专用错误码：上游拒绝了包含 tool workflow 的请求。
// 最常见原因是严格模型只接受其自身签发的 tool_call_id（OpenAI 兼容契约之外的
// 上游限制）；上游错误体自带更具体 code 时以该 code 为准。
const ErrorCodeToolCallIDRejected = "tool_call_id_rejected"

// parseUpstreamErrorBody 解析上游错误体，返回其中的具体 message 与 code。
// 兼容三种常见错误 JSON 风格：
//
//	OpenAI:   {"error": {"message": "...", "type": "...", "code": "..."}}
//	Anthropic: {"type": "error", "error": {"type": "...", "message": "..."}}
//	Gemini:   {"error": {"message": "...", "status": "..."}}
//
// 解析失败或字段缺失时返回空字符串（调用方回退到原始错误体文本）。
func parseUpstreamErrorBody(body string) (msg, code string) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", ""
	}
	var wrapper struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wrapper); err != nil || len(wrapper.Error) == 0 {
		return "", ""
	}
	var errObj struct {
		Message string          `json:"message"`
		Code    json.RawMessage `json:"code"`
		Type    string          `json:"type"`
		Status  string          `json:"status"`
	}
	if err := json.Unmarshal(wrapper.Error, &errObj); err != nil {
		return "", ""
	}
	msg = strings.TrimSpace(errObj.Message)
	// 只信任字符串型 code：数字 code 不是供应商专用码（典型 Gemini：
	// {"error":{"code":400,...}} 的 code 就是 HTTP 状态码本身），null 也不是码
	// （OpenAI 标准错误体常带 "code": null）。把它们当码下发会给客户端无意义的
	// error.code（"400"/"null"），并让 mapScheduleError 的 code=="" 判定失效，
	// 导致这类上游的 tool workflow 拒绝永远拿不到 tool_call_id_rejected 专用码。
	// 非字符串 code（数字/布尔/对象/null）一律视为「无上游专用码」。
	if len(errObj.Code) > 0 {
		var s string
		if err := json.Unmarshal(errObj.Code, &s); err == nil {
			code = strings.TrimSpace(s)
		}
	}
	if msg == "" {
		// message 缺失时退回 type/status，至少给出可辨别的类别。
		msg = strings.TrimSpace(errObj.Type)
		if msg == "" {
			msg = strings.TrimSpace(errObj.Status)
		}
	}
	return msg, code
}

// bodyHasToolWorkflow 判断请求体是否包含 tool workflow 内容：
//   - OpenAI Chat Completions：role=tool 消息，或 assistant 消息带 tool_calls；
//   - Anthropic Messages：tool_result / tool_use 内容块。
//
// 仅做结构检测，不校验 id 匹配关系（匹配关系由上游按 OpenAI 契约裁决；
// 网关坚持「格式良好且匹配的 tool_call_id 一律透传」，不自行加拒）。
// Gemini 的 functionResponse 无 tool_call_id 概念，不参与检测。
// 检测与入口协议无关（OpenAI / Anthropic 消息结构统一扫描）。
func bodyHasToolWorkflow(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var req struct {
		Messages []struct {
			Role      string            `json:"role"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
			Content   json.RawMessage   `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	for _, m := range req.Messages {
		switch {
		case m.Role == "tool":
			return true
		case len(m.ToolCalls) > 0:
			return true
		}
		// Anthropic 风格：content 是内容块数组，检查 tool_result / tool_use。
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_result" || b.Type == "tool_use" {
				return true
			}
		}
	}
	// Anthropic 单条 content 数组的快捷形态（如 system 预填）不在 messages 内，忽略。
	return false
}
