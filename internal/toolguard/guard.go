package toolguard

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

const ToolLoopHeader = "X-Tarmac-Tool-Loop-Guard"

const nudgeNotice = "\n\n[Tarmac Tool-Loop Guard]: You have called the exact same tool with identical arguments " +
	"2 times in a row. Do NOT repeat this call again; inspect the error/output above, " +
	"try a different path/command, or answer the user directly."

func breakNotice(streak int) string {
	return fmt.Sprintf(
		"\n\n[Tarmac Tool-Loop Guard]: You have called the exact same tool with identical arguments "+
			"%d times in a row. Do NOT repeat this call again; tools are disabled for this turn. "+
			"Inspect the error/output above and answer the user directly in plain text.",
		streak,
	)
}

func canonicalArguments(raw any) string {
	if raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		var parsed any
		if err := json.Unmarshal([]byte(v), &parsed); err != nil {
			return strings.TrimSpace(v)
		}
		b, err := json.Marshal(parsed)
		if err != nil {
			return strings.TrimSpace(v)
		}
		return string(b)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return strings.TrimSpace(fmt.Sprintf("%v", v))
		}
		return string(b)
	}
}

type callSig struct {
	name string
	args string
}

func toolCallsSignature(raw any) ([]callSig, bool) {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil, false
	}
	out := make([]callSig, 0, len(items))
	for _, item := range items {
		call, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		var name any
		var rawArgs any
		if fn, ok := call["function"].(map[string]any); ok {
			name = fn["name"]
			rawArgs = fn["arguments"]
		} else {
			name = call["name"]
			rawArgs = call["arguments"]
		}
		nameStr, ok := name.(string)
		if !ok || strings.TrimSpace(nameStr) == "" {
			return nil, false
		}
		out = append(out, callSig{name: strings.TrimSpace(nameStr), args: canonicalArguments(rawArgs)})
	}
	return out, true
}

func sigEqual(a, b []callSig) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func detectTrailingLoopStreak(messages []any) (int, int) {
	idx := len(messages) - 1
	lastToolIdx := -1
	var targetSig []callSig
	streak := 0

	for idx >= 0 {
		toolEnd := idx
		for idx >= 0 {
			m, ok := messages[idx].(map[string]any)
			if !ok || m["role"] != "tool" {
				break
			}
			idx--
		}
		if idx == toolEnd {
			break
		}
		if lastToolIdx == -1 {
			lastToolIdx = toolEnd
		}
		if idx < 0 {
			break
		}
		assistant, ok := messages[idx].(map[string]any)
		if !ok || assistant["role"] != "assistant" {
			break
		}
		sig, ok := toolCallsSignature(assistant["tool_calls"])
		if !ok {
			break
		}
		if targetSig == nil {
			targetSig = sig
			streak = 1
		} else if sigEqual(sig, targetSig) {
			streak++
		} else {
			break
		}
		idx--
	}
	return streak, lastToolIdx
}

func appendNoticeToContent(content any, notice string) any {
	if content == nil {
		return strings.TrimLeft(notice, "\n")
	}
	switch v := content.(type) {
	case string:
		return v + notice
	case []any:
		parts := make([]any, len(v))
		copy(parts, v)
		if len(parts) > 0 {
			tail := parts[len(parts)-1]
			if m, ok := tail.(map[string]any); ok && m["type"] == "text" {
				if txt, ok := m["text"].(string); ok {
					cp := make(map[string]any, len(m))
					maps.Copy(cp, m)
					cp["text"] = txt + notice
					parts[len(parts)-1] = cp
					return parts
				}
			}
			if s, ok := tail.(string); ok {
				parts[len(parts)-1] = s + notice
				return parts
			}
		}
		parts = append(parts, map[string]any{"type": "text", "text": strings.TrimLeft(notice, "\n")})
		return parts
	default:
		return fmt.Sprintf("%v%s", v, notice)
	}
}

// Apply inspects a chat completion payload and applies two-tier loop protection without mutating input.
func Apply(payload map[string]any, enabled bool) (map[string]any, map[string]string) {
	if !enabled {
		return payload, nil
	}
	tools, ok := payload["tools"].([]any)
	if !ok || len(tools) == 0 {
		return payload, nil
	}
	if tc, ok := payload["tool_choice"].(string); ok && strings.EqualFold(strings.TrimSpace(tc), "none") {
		return payload, nil
	}
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) == 0 {
		return payload, nil
	}

	streak, lastToolIdx := detectTrailingLoopStreak(messages)
	if streak < 2 || lastToolIdx < 0 {
		return payload, nil
	}

	notice := nudgeNotice
	if streak >= 3 {
		notice = breakNotice(streak)
	}

	newMessages := make([]any, len(messages))
	copy(newMessages, messages)
	origMsg, _ := newMessages[lastToolIdx].(map[string]any)
	newMsg := make(map[string]any, len(origMsg)+1)
	maps.Copy(newMsg, origMsg)
	newMsg["content"] = appendNoticeToContent(newMsg["content"], notice)
	newMessages[lastToolIdx] = newMsg

	guarded := make(map[string]any, len(payload))
	maps.Copy(guarded, payload)
	guarded["messages"] = newMessages

	if streak >= 3 {
		delete(guarded, "tools")
		delete(guarded, "tool_choice")
		delete(guarded, "parallel_tool_calls")
		return guarded, map[string]string{ToolLoopHeader: "break"}
	}
	return guarded, map[string]string{ToolLoopHeader: "nudge"}
}
