# tool_call_id 契约与严格模型限制（QA-R3）

> 适用范围：AI Gateway 全部 tool workflow 请求（OpenAI / Anthropic / Gemini / Responses API 入口 × 各上游协议）。
> 背景工作项：QA-R3「deepseek-flash 拒绝非本模型签发的 tool_call_id（400，7/7 失败）」。
> 相关代码：`pkg/services/gateway/api/upstream_error.go`（错误面）、`pkg/services/gateway/api/protocol/`（协议转换保真）、`pkg/services/gateway/scheduler/scheduler.go`（上游错误透传）。

---

## 1. 问题背景

QA Round 3 实测发现（DeepCat 目录，2026-12）：

| 变体 | 结果 |
|------|------|
| 回放模型自己的 assistant message（带/不带 reasoning_content 均可）+ 匹配 tool result | ✅ 通过 |
| 仅把 tool_call_id 改成客户端风格 ID（如 `call_1`） | ❌ 400 "client error" |
| 使用另一 catalog 模型签发的 ID | ❌ 400 "client error" |
| `DeepCat/deepseek-v4.1-flash` 使用客户端 ID | ✅ 2/2 通过 |

即：**`DeepCat/deepseek-flash` 只接受其自身签发的 tool_call_id**；
`deepseek-v4.1-flash` 无此限制。该限制是上游模型服务端行为，网关无法替上游放行。

受影响的合法用法（OpenAI 兼容契约下本应全部通过）：

- few-shot tool 示例（历史中预置的 assistant tool_calls + tool result 对）；
- 从存储恢复并重写 ID 的历史会话；
- 框架合成 ID（LangChain 等客户端自行生成 `call_xxx`）；
- 会话中途切换模型（新模型不认识旧模型签发的 ID）。

## 2. 网关契约（本实现保证的行为）

### 2.1 tool_call_id 全链路保真

任何与前置 assistant `tool_calls`（OpenAI）/ `tool_use`（Anthropic）条目匹配的
**格式良好** tool_call_id，网关一律**原样透传**：不改写、不重新编号、不合成、
不自行加拒。覆盖全部转换方向：

| 方向 | 实现 | 保真测试 |
|------|------|----------|
| Anthropic 请求 → OpenAI 请求 | Bifrost `ConvertAnthropicRequestToOpenAI` | `TestConvertAnthropicRequestToOpenAI_PreservesToolCallIDs` |
| OpenAI 请求 → Anthropic 请求 | Bifrost `ConvertOpenAIRequestToAnthropic` | `TestConvertOpenAIRequestToAnthropic_PreservesToolCallIDs` |
| OpenAI 响应 → Anthropic 响应 | Bifrost `ConvertOpenAIResponseToAnthropic` | `TestConvertOpenAIResponseToAnthropic_PreservesToolCallIDs` |
| Anthropic 响应 → OpenAI 响应 | `ConvertAnthropicResponseToOpenAI` | `TestConvertAnthropicResponseToOpenAI_PreservesToolCallIDs` |
| OpenAI SSE → Anthropic SSE | `StreamOpenAIResponseToAnthropic` | `TestStreamOpenAIResponseToAnthropic_*` |
| Anthropic SSE → OpenAI SSE | `StreamAnthropicResponseToOpenAI` | （tool_use id 原样映射为 tool_calls id） |
| 同协议 | 透传 | — |

**合成 id 仅限一种兜底场景**：上游流式响应始终未提供 tool_call id 时，
`StreamOpenAIResponseToAnthropic` 在**流结束处**合成 `toolu_<index>`（此前版本会在
流式中途提前合成，导致迟到的上游真实 id 被丢弃——QA-R3 修复点之一，
回归测试 `TestStreamOpenAIResponseToAnthropic_LateToolCallIDKeptReal`）。

两轮回环（模型签发 id → 客户端回传 → 网关转换后到达上游的 id 与签发值逐字节一致）
由 `TestToolCallID_RoundTrip_AnthropicEntryOpenAIUpstream` 锁定。

### 2.2 上游拒绝的具体化错误（不再泛化 "client error"）

QA-R3 之前，上游 4xx 被 scheduler 统一泛化为 `client error`，真实拒绝原因只在
服务端日志里。现在：

1. **scheduler 解掩**（`scheduler.go` `clientErrorMessage`）：带具体 status 的上游
   错误，`SchedError.Message` 透传上游真实错误体（超长截断至 4 KiB）；
   context 取消等非上游错误保持原泛化文案。
2. **gateway 解析 + 专用错误码**（`api/upstream_error.go` + `mapScheduleError`）：
   - 上游错误体是结构化 JSON（OpenAI / Anthropic / Gemini 风格）时，提取其
     `message` 与 `code` 原样下发（仅采纳字符串型 `code`；数字 / `null` 的 `code`
     ——如 Gemini 的 `code: 400` 是 HTTP 状态码本身、OpenAI 标准错误体常带 `code: null`——
     一律视为无上游专用码，不阻塞 `tool_call_id_rejected` 判定）；
   - 上游以参数拒绝类状态码（400/422）拒绝且请求含 tool workflow（`role=tool` 消息 / assistant `tool_calls` /
     `tool_result` / `tool_use` 块）且上游未给出自己的 code 时，附加专用错误码
     **`tool_call_id_rejected`**；
   - 非 tool workflow 请求、以及其余 4xx（401/403/404/413 等与 tool_call_id 无关）不打专用码，避免误导客户端。

### 2.3 专用错误码 `tool_call_id_rejected`

语义：**上游拒绝了包含 tool workflow 的请求**。最常见原因是模型只接受其自身
签发的 tool_call_id（见 §1 的上游限制）；具体原因以 message 中的上游原文为准。

OpenAI 入口（错误对象带标准 `code` 字段）：

```json
{
  "error": {
    "message": "<上游真实错误原文>",
    "type": "invalid_request",
    "code": "tool_call_id_rejected"
  }
}
```

Anthropic 入口（错误对象无 code 字段，以 `[code]` 前缀保留机器可读信号）：

```json
{
  "type": "error",
  "error": {
    "type": "invalid_request",
    "message": "[tool_call_id_rejected] <上游真实错误原文>"
  }
}
```

上游自带更具体 code（如 `context_length_exceeded`）时以上游 code 为准，
不打专用码。HTTP 状态码保持上游原值（通常 400）。

## 3. 客户端指引

1. **多步 tool workflow 优先复用模型签发的 id**：把上一轮响应中的
   `tool_calls[].id`（OpenAI）/ `tool_use.id`（Anthropic）原样回传，
   即可在 deepseek-flash 等严格模型上正常工作（网关全链路透传，不会改写）。
2. **few-shot / 恢复历史 / 合成 ID 场景**：对 `DeepCat/deepseek-flash` 这类严格模型
   可能收到 `tool_call_id_rejected`；可改用无此限制的模型
   （如 `DeepCat/deepseek-v4.1-flash`，实测接受客户端 ID），或在入口前自行
   将历史 ID 归一为当前模型最近一次签发的 ID。
3. **中途切换模型**：切换后第一轮不要携带旧模型签发的 tool result；
   让新模型重新发起 tool_calls。
4. 收到 `tool_call_id_rejected` 时，message 中带有上游原文，可据此区分
   「id 签发方限制」与其他 4xx（参数越界、上下文超长等）。

## 4. 已知边界

- 网关**不做** tool_call_id 与前置 assistant 条目的匹配校验（不自行加拒）：
  匹配关系由上游按 OpenAI 契约裁决；个别上游对不匹配 ID 的行为不同，
  网关保持透传以免破坏宽松上游的既有用法。
- Gemini 入口的 `functionResponse` 无 tool_call_id 概念，不参与本契约的
  检测与专用码。
- 流式响应一旦开始写出（SSE 头已发出），中途的上游错误无法再改写为
  专用错误码形态，按 `scheduler-relay-error-handling.md` 的流式断连归因处理。