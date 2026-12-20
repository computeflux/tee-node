package adaptor

import (
	"encoding/json"
	"testing"

	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func endpointWithURL(url, modelName string) *scheduler.Endpoint {
	return &scheduler.Endpoint{
		ModelUrls: map[uint16]string{1: url},
		ModelName: modelName,
	}
}

func TestNormalizeReasoningEffortForEndpoint_CommandCode(t *testing.T) {
	ep := endpointWithURL("https://api.commandcode.ai/provider/v1", "deepseek/deepseek-v4.1-flash-fast")

	cases := map[string]string{
		"none":    "off",
		"minimal": "low",
		"ultra":   "max",
		"off":     "off",
		"low":     "low",
		"medium":  "medium",
		"high":    "high",
		"xhigh":   "xhigh",
		"max":     "max",
	}
	for in, want := range cases {
		body := []byte(`{"model":"deepseek-v4.1-flash","reasoning_effort":"` + in + `"}`)
		out := normalizeReasoningEffortForEndpoint(body, ep)
		var got map[string]any
		require.NoError(t, json.Unmarshal(out, &got))
		assert.Equal(t, want, got["reasoning_effort"], in)
	}
}

func TestNormalizeReasoningEffortForEndpoint_DeepSeekAPI(t *testing.T) {
	ep := endpointWithURL("https://api.deepseek.com", "deepseek-flash")

	cases := map[string]string{
		"off":     "none",
		"none":    "none",
		"minimal": "minimal",
		"low":     "low",
		"ultra":   "ultra",
		"max":     "max",
	}
	for in, want := range cases {
		body := []byte(`{"model":"deepseek-flash","reasoning_effort":"` + in + `"}`)
		out := normalizeReasoningEffortForEndpoint(body, ep)
		var got map[string]any
		require.NoError(t, json.Unmarshal(out, &got))
		assert.Equal(t, want, got["reasoning_effort"], in)
	}
}

func TestNormalizeReasoningEffortForEndpoint_ResponsesNested(t *testing.T) {
	ep := endpointWithURL("https://api.commandcode.ai/provider/v1", "deepseek/deepseek-v4.1-flash-fast")
	body := []byte(`{"model":"x","reasoning":{"effort":"none","summary":"auto"}}`)
	out := normalizeReasoningEffortForEndpoint(body, ep)
	var got map[string]any
	require.NoError(t, json.Unmarshal(out, &got))
	reasoning, ok := got["reasoning"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "off", reasoning["effort"])
	assert.Equal(t, "auto", reasoning["summary"])
}

func TestNormalizeReasoningEffortForEndpoint_UnknownEndpointUnchanged(t *testing.T) {
	ep := endpointWithURL("https://api.example.com/v1", "some-model")
	body := []byte(`{"model":"some-model","reasoning_effort":"none"}`)
	assert.Equal(t, string(body), string(normalizeReasoningEffortForEndpoint(body, ep)))
	assert.Equal(t, string(body), string(normalizeReasoningEffortForEndpoint(body, nil)))
}
