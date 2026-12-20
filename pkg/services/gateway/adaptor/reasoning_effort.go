package adaptor

import (
	"encoding/json"
	"strings"

	"github.com/computeflux/tee-provider/pkg/services/gateway/scheduler"
)

// reasoningEffortRule 按上游端点返回 reasoning_effort 的枚举映射。
//
// 不同模型/上游接受的枚举不同，不能全局统一改写：
//   - CommandCode（api.commandcode.ai，DeepCat/deepseek-v4.1-flash）：
//     接受 off/low/medium/high/xhigh/max，不接受 none/minimal/ultra；
//   - DeepSeek 官方 API（api.deepseek.com，deepseek-flash）：
//     接受 none/minimal/low/medium/high/xhigh/ultra/max，不接受 off。
func reasoningEffortRule(ep *scheduler.Endpoint) map[string]string {
	if ep == nil {
		return nil
	}
	for _, raw := range ep.ModelUrls {
		lower := strings.ToLower(raw)
		switch {
		case strings.Contains(lower, "commandcode.ai"):
			return map[string]string{
				"none":    "off",
				"minimal": "low",
				"ultra":   "max",
			}
		case strings.Contains(lower, "deepseek.com"):
			return map[string]string{
				"off": "none",
			}
		}
	}
	// URL 未命中时按上游真实模型名兜底。
	name := strings.ToLower(ep.ModelName)
	switch {
	case strings.Contains(name, "deepseek-v4.1"):
		return map[string]string{
			"none":    "off",
			"minimal": "low",
			"ultra":   "max",
		}
	case strings.Contains(name, "deepseek"):
		return map[string]string{
			"off": "none",
		}
	}
	return nil
}

// normalizeReasoningEffortForEndpoint 按所选端点的上游规则归一化 reasoning_effort。
// 同时兼容顶层 reasoning_effort（Chat Completions）和嵌套 reasoning.effort（Responses API）。
// 只在命中映射时重新序列化，其余情况原样返回。
func normalizeReasoningEffortForEndpoint(body []byte, ep *scheduler.Endpoint) []byte {
	mapping := reasoningEffortRule(ep)
	if len(mapping) == 0 {
		return body
	}

	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}

	normalize := func(v any) (any, bool) {
		s, ok := v.(string)
		if !ok {
			return v, false
		}
		mapped, ok := mapping[strings.ToLower(strings.TrimSpace(s))]
		if !ok {
			return v, false
		}
		return mapped, true
	}

	changed := false
	if v, ok := m["reasoning_effort"]; ok {
		if nv, changedVal := normalize(v); changedVal {
			m["reasoning_effort"] = nv
			changed = true
		}
	}
	if reasoning, ok := m["reasoning"].(map[string]any); ok {
		if v, ok := reasoning["effort"]; ok {
			if nv, changedVal := normalize(v); changedVal {
				reasoning["effort"] = nv
				changed = true
			}
		}
	}
	if !changed {
		return body
	}

	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}
