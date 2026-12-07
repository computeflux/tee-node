package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parseAnthropicSSE 解析转换后的事件，返回 content_block 生命周期序列（start/stop）与工具名。
func parseAnthropicSSE(t *testing.T, out string) (lifecycle []string, toolNames []string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		var ev struct {
			Type         string `json:"type"`
			Index        *int   `json:"index"`
			ContentBlock *struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"content_block"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "content_block_start":
			require.NotNil(t, ev.Index)
			lifecycle = append(lifecycle, "start:"+itoa(*ev.Index))
			if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
				toolNames = append(toolNames, ev.ContentBlock.Name)
			}
		case "content_block_stop":
			require.NotNil(t, ev.Index)
			lifecycle = append(lifecycle, "stop:"+itoa(*ev.Index))
		}
	}
	return lifecycle, toolNames
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// assertBlockLifecycle 校验 content block 严格 start -> stop，且不同 block 不交叉。
func assertBlockLifecycle(t *testing.T, lifecycle []string) {
	t.Helper()
	open := -1
	for _, ev := range lifecycle {
		switch {
		case strings.HasPrefix(ev, "start:"):
			require.Equal(t, -1, open, "content_block_start %q while block %d still open: %v", ev, open, lifecycle)
			open = mustAtoi(t, strings.TrimPrefix(ev, "start:"))
		case strings.HasPrefix(ev, "stop:"):
			idx := mustAtoi(t, strings.TrimPrefix(ev, "stop:"))
			require.Equal(t, open, idx, "content_block_stop %q does not match open block %d: %v", ev, open, lifecycle)
			open = -1
		}
	}
	require.Equal(t, -1, open, "unclosed content block at end: %v", lifecycle)
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n := 0
	for _, c := range s {
		require.True(t, c >= '0' && c <= '9', "bad index %q", s)
		n = n*10 + int(c-'0')
	}
	return n
}

func TestConvertAnthropicRequestToOpenAI_PreservesToolNameCase(t *testing.T) {
	// 请求侧也不应改写工具名大小写，否则上游模型看到的定义与客户端不一致。
	body := []byte(`{
		"model": "openai/gpt-4o-mini",
		"max_tokens": 64,
		"messages": [{"role": "user", "content": "run ls"}],
		"tools": [{"name": "Bash", "description": "run a shell command", "input_schema": {"type": "object", "properties": {"command": {"type": "string"}}}}]
	}`)

	out, err := ConvertAnthropicRequestToOpenAI(body, 1)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"name":"Bash"`)
	assert.NotContains(t, string(out), `"name":"bash"`)
}

func TestStreamOpenAIResponseToAnthropic_PreservesToolNameCase(t *testing.T) {
	// Claude Code 的工具名大小写敏感（Bash/Read/Edit...），转换必须原样透传。
	stream := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]
`
	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, `"name":"Bash"`)
	assert.NotContains(t, out, `"name":"bash"`)
}

func TestStreamOpenAIResponseToAnthropic_SequentialToolBlockLifecycle(t *testing.T) {
	stream := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"Read","arguments":""}}]}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"file_path\":\"/a\"}"}}]}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_1","type":"function","function":{"name":"Read","arguments":""}}]}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"file_path\":\"/b\"}"}}]}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}
data: [DONE]
`
	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	lifecycle, names := parseAnthropicSSE(t, buf.String())
	assertBlockLifecycle(t, lifecycle)
	assert.Equal(t, []string{"Read", "Read"}, names)
}

func TestStreamOpenAIResponseToAnthropic_TextAfterToolNotFragmented(t *testing.T) {
	// tool call 之后继续输出文本时，后续每个 text delta 不能各自新开一个 content block。
	stream := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"ls\"}"}}]}}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"Hello"}}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":" world"}}]}

data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]
`
	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	out := buf.String()
	lifecycle, names := parseAnthropicSSE(t, out)
	assertBlockLifecycle(t, lifecycle)
	assert.Equal(t, []string{"Bash"}, names)

	textBlockStarts := 0
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev struct {
			Type         string `json:"type"`
			ContentBlock *struct {
				Type string `json:"type"`
			} `json:"content_block"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev.Type == "content_block_start" && ev.ContentBlock != nil && ev.ContentBlock.Type == "text" {
			textBlockStarts++
		}
	}
	assert.Equal(t, 1, textBlockStarts)
	assert.Contains(t, out, `"text":"Hello"`)
	assert.Contains(t, out, `"text":" world"`)
}

func TestStreamOpenAIResponseToAnthropic_InterleavedToolBlockLifecycle(t *testing.T) {
	// 上游把两个 tool call 的增量交错下发时，也必须输出合法的顺序 block。
	stream := `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"Bash","arguments":""}},{"index":1,"id":"call_1","type":"function","function":{"name":"Read","arguments":""}}]}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"ls\"}"}},{"index":1,"function":{"arguments":"{\"file_path\":\"/a\"}"}}]}}]}
data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}
data: [DONE]
`
	var buf bytes.Buffer
	_, err := StreamOpenAIResponseToAnthropic(strings.NewReader(stream), &buf)
	require.NoError(t, err)

	lifecycle, names := parseAnthropicSSE(t, buf.String())
	assertBlockLifecycle(t, lifecycle)
	assert.Equal(t, []string{"Bash", "Read"}, names)
}
