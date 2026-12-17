package protocol

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

const DefaultSSEBufferSize = 64 * 1024

// StreamOpenAIResponseToAnthropic 读取 OpenAI SSE 流并实时转换为 Anthropic SSE 事件写入 w。
func StreamOpenAIResponseToAnthropic(r io.Reader, w io.Writer) (*schemas.BifrostLLMUsage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, DefaultSSEBufferSize), DefaultSSEBufferSize)

	s := &streamState{currentBlockIndex: -1}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil, fmt.Errorf("parse openai stream chunk: %w", err)
		}
		if err := s.handleChunk(w, chunk); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read openai stream: %w", err)
	}
	if err := s.finish(w); err != nil {
		return nil, err
	}
	return s.usage, nil
}

// ============== 状态机 ==============

type blockType int

const (
	blockNone blockType = iota
	blockText
	blockThinking
)

type streamState struct {
	started           bool
	id, model         string
	usage             *schemas.BifrostLLMUsage
	finishReason      *string
	currentBlockIndex int
	currentBlockType  blockType
	toolCallStates    map[int]*toolCallState
	// toolOrder 记录 tool call index 首次出现的顺序，保证输出 content block 顺序与上游一致。
	toolOrder []int
}

type toolCallState struct {
	id, name, arguments string
	// emitted 表示该 tool_use content block 已经完整写出（start + delta + stop）。
	emitted  bool
	blockIdx int
}

func (s *streamState) handleChunk(w io.Writer, chunk openAIStreamChunk) error {
	if !s.started {
		s.started = true
		s.id = chunk.ID
		s.model = chunk.Model
		if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
			Type: anthropic.AnthropicStreamEventTypeMessageStart,
			Message: &anthropic.AnthropicMessageResponse{
				ID:      chunk.ID,
				Type:    "message",
				Role:    "assistant",
				Model:   chunk.Model,
				Content: []anthropic.AnthropicContentBlock{},
				Usage:   &anthropic.AnthropicUsage{},
			},
		}); err != nil {
			return err
		}
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage
	}

	// 仅支持单 choice；tool_calls 增量不计入"非空"判定，避免与其它 choice 的
	// finish_reason 同时到达时误报为多个非空 choice。
	nonEmpty := 0
	for _, c := range chunk.Choices {
		if c.Delta == nil {
			continue
		}
		hasContent := c.Delta.Content != "" || c.Delta.Reasoning != "" || c.Delta.ReasoningContent != ""
		if hasContent {
			nonEmpty++
		}
	}
	if nonEmpty > 1 {
		return fmt.Errorf("multiple non-empty choices not supported")
	}

	for _, choice := range chunk.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			s.finishReason = choice.FinishReason
		}
		if choice.Delta == nil {
			continue
		}
		delta := choice.Delta

		reasoning := delta.Reasoning
		if reasoning == "" {
			reasoning = delta.ReasoningContent
		}
		if reasoning != "" {
			if err := s.flushTools(w); err != nil {
				return err
			}
			if err := s.startBlock(w, blockThinking); err != nil {
				return err
			}
			if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
				Type:  anthropic.AnthropicStreamEventTypeContentBlockDelta,
				Index: &s.currentBlockIndex,
				Delta: &anthropic.AnthropicStreamDelta{
					Type:     anthropic.AnthropicStreamDeltaTypeThinking,
					Thinking: &reasoning,
				},
			}); err != nil {
				return err
			}
		}

		if delta.Content != "" {
			if err := s.flushTools(w); err != nil {
				return err
			}
			if err := s.startBlock(w, blockText); err != nil {
				return err
			}
			if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
				Type:  anthropic.AnthropicStreamEventTypeContentBlockDelta,
				Index: &s.currentBlockIndex,
				Delta: &anthropic.AnthropicStreamDelta{
					Type: anthropic.AnthropicStreamDeltaTypeText,
					Text: &delta.Content,
				},
			}); err != nil {
				return err
			}
		}

		for _, tc := range delta.ToolCalls {
			if s.toolCallStates == nil {
				s.toolCallStates = make(map[int]*toolCallState)
			}
			st, ok := s.toolCallStates[tc.Index]
			if !ok {
				st = &toolCallState{blockIdx: -1}
				s.toolCallStates[tc.Index] = st
				s.toolOrder = append(s.toolOrder, tc.Index)
			}
			if tc.ID != "" {
				st.id = tc.ID
			}
			if tc.Function.Name != "" {
				// 工具名大小写敏感（Claude Code 的 Bash/Read/Edit 等），必须原样透传。
				st.name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				st.arguments += tc.Function.Arguments
			}
		}
	}
	return nil
}

func (s *streamState) startBlock(w io.Writer, t blockType) error {
	if s.currentBlockType == t {
		return nil
	}
	if err := s.closeCurrentBlock(w); err != nil {
		return err
	}
	s.currentBlockType = t
	s.currentBlockIndex++
	switch t {
	case blockText:
		return writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
			Type:  anthropic.AnthropicStreamEventTypeContentBlockStart,
			Index: &s.currentBlockIndex,
			ContentBlock: &anthropic.AnthropicContentBlock{
				Type: anthropic.AnthropicContentBlockTypeText,
				Text: schemas.Ptr(""),
			},
		})
	case blockThinking:
		return writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
			Type:  anthropic.AnthropicStreamEventTypeContentBlockStart,
			Index: &s.currentBlockIndex,
			ContentBlock: &anthropic.AnthropicContentBlock{
				Type:     anthropic.AnthropicContentBlockTypeThinking,
				Thinking: schemas.Ptr(""),
			},
		})
	}
	return nil
}

func (s *streamState) closeCurrentBlock(w io.Writer) error {
	if s.currentBlockType == blockNone {
		return nil
	}
	if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
		Type:  anthropic.AnthropicStreamEventTypeContentBlockStop,
		Index: &s.currentBlockIndex,
	}); err != nil {
		return err
	}
	s.currentBlockType = blockNone
	return nil
}

// flushTools 把已累积的 tool call 按首次出现顺序逐个写成完整的 tool_use block。
//
// Anthropic SSE 要求每个 content block 严格 start -> delta -> stop，且不同 block 不能交叉；
// 上游 OpenAI 兼容流可能把多个 tool call 的增量交错下发，因此这里先完整累积、
// 再顺序写出，避免出现“两个 start 之间没有 stop”或 stop 乱序，导致客户端无法执行工具。
func (s *streamState) flushTools(w io.Writer) error {
	if len(s.toolOrder) == 0 {
		return nil
	}
	// QA-R3：name 与 id 齐备才算 pending。部分上游先下发 function.name、后下发
	// tool_call id，若提前输出就只能合成 id，客户端会把合成 id 在下一轮回传，
	// 被严格模型（如 deepseek-flash）拒绝。
	// 只有存在尚未输出的 tool call 时才关闭当前 block；否则会把正在流式的
	// text/thinking block 提前关掉，导致后续每个 delta 都新开一个 block。
	hasPending := false
	for _, idx := range s.toolOrder {
		if st := s.toolCallStates[idx]; st != nil && !st.emitted && st.name != "" && st.id != "" {
			hasPending = true
			break
		}
	}
	if !hasPending {
		return nil
	}
	if err := s.closeCurrentBlock(w); err != nil {
		return err
	}
	for _, idx := range s.toolOrder {
		st := s.toolCallStates[idx]
		if st == nil || st.emitted || st.name == "" || st.id == "" {
			continue
		}
		s.currentBlockIndex++
		st.blockIdx = s.currentBlockIndex
		st.emitted = true
		// 规范写法：start 时 input 为 {}，随后用 input_json_delta 承载完整参数。
		if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
			Type:  anthropic.AnthropicStreamEventTypeContentBlockStart,
			Index: &st.blockIdx,
			ContentBlock: &anthropic.AnthropicContentBlock{
				Type:  anthropic.AnthropicContentBlockTypeToolUse,
				ID:    &st.id,
				Name:  &st.name,
				Input: json.RawMessage("{}"),
			},
		}); err != nil {
			return err
		}
		if st.arguments != "" {
			args := st.arguments
			if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
				Type:  anthropic.AnthropicStreamEventTypeContentBlockDelta,
				Index: &st.blockIdx,
				Delta: &anthropic.AnthropicStreamDelta{
					Type:        anthropic.AnthropicStreamDeltaTypeInputJSON,
					PartialJSON: &args,
				},
			}); err != nil {
				return err
			}
		}
		if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
			Type:  anthropic.AnthropicStreamEventTypeContentBlockStop,
			Index: &st.blockIdx,
		}); err != nil {
			return err
		}
	}
	s.currentBlockType = blockNone
	return nil
}

func (s *streamState) finish(w io.Writer) error {
	if !s.started {
		return nil
	}
	// QA-R3：流结束而上游始终未提供 tool_call id 时，才在此兜底合成稳定 id
	// （客户端需要在 tool_result 中回传）。流式过程中绝不提前合成，避免改写
	// 迟到 id 的上游真实值。
	for _, idx := range s.toolOrder {
		if st := s.toolCallStates[idx]; st != nil && !st.emitted && st.name != "" && st.id == "" {
			st.id = fmt.Sprintf("toolu_%d", idx)
		}
	}
	if err := s.flushTools(w); err != nil {
		return err
	}
	if err := s.closeCurrentBlock(w); err != nil {
		return err
	}

	stopReason := anthropic.AnthropicStopReasonEndTurn
	if s.finishReason != nil {
		stopReason = anthropic.ConvertBifrostFinishReasonToAnthropic(*s.finishReason)
	}
	usageOut := 0
	if s.usage != nil {
		usageOut = s.usage.CompletionTokens
	}
	if err := writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
		Type: anthropic.AnthropicStreamEventTypeMessageDelta,
		Delta: &anthropic.AnthropicStreamDelta{
			StopReason: &stopReason,
		},
		Usage: &anthropic.AnthropicUsage{OutputTokens: usageOut},
	}); err != nil {
		return err
	}
	return writeAnthropicSSE(w, &anthropic.AnthropicStreamEvent{
		Type: anthropic.AnthropicStreamEventTypeMessageStop,
	})
}

// ============== 输出 ==============

func writeAnthropicSSE(w io.Writer, event *anthropic.AnthropicStreamEvent) error {
	b, err := providerUtils.MarshalSorted(event)
	if err != nil {
		return fmt.Errorf("marshal sse event: %w", err)
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, string(b)); err != nil {
		return fmt.Errorf("write sse event: %w", err)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// ============== OpenAI SSE 解析类型 ==============

type openAIStreamChunk struct {
	ID      string                   `json:"id"`
	Object  string                   `json:"object"`
	Model   string                   `json:"model"`
	Choices []openAIStreamChoice     `json:"choices"`
	Usage   *schemas.BifrostLLMUsage `json:"usage,omitempty"`
}

type openAIStreamChoice struct {
	Index        int                `json:"index"`
	Delta        *openAIStreamDelta `json:"delta"`
	FinishReason *string            `json:"finish_reason"`
}

type openAIStreamDelta struct {
	Role             string                 `json:"role,omitempty"`
	Content          string                 `json:"content,omitempty"`
	Reasoning        string                 `json:"reasoning,omitempty"`
	ReasoningContent string                 `json:"reasoning_content,omitempty"`
	ToolCalls        []openAIStreamToolCall `json:"tool_calls,omitempty"`
}

type openAIStreamToolCall struct {
	Index    int                      `json:"index"`
	ID       string                   `json:"id"`
	Type     string                   `json:"type"`
	Function openAIStreamToolFunction `json:"function"`
}

type openAIStreamToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
