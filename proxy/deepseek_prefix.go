package proxy

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
)

func useDeepSeekPrefix(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "deepseek-") && os.Getenv("AIPMC_DEEPSEEK_PREFIX") != "0"
}

// Only native Responses receives a block. Keep it out of instructions and
// before the last user turn, never between a tool call and its results.
func deepSeekPrefix(body []byte, block string) []byte {
	if block == "" && !bytes.Contains(body, []byte(`"tools"`)) {
		return body
	}
	var req map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if dec.Decode(&req) != nil || req == nil {
		return body
	}
	tools, _ := req["tools"].([]any)
	changed := stableToolOrder(tools)
	if block != "" {
		input, _ := req["input"].([]any)
		pos := -1
		for i := len(input) - 1; i >= 0; i-- {
			item, _ := input[i].(map[string]any)
			if item["role"] == "user" && (item["type"] == nil || item["type"] == "message") {
				pos = i
				break
			}
		}
		var note any = map[string]any{"role": "system", "content": block}
		if pos >= 0 {
			req["input"] = slices.Insert(input, pos, note)
		} else if instructions, ok := req["instructions"].(string); ok || req["instructions"] == nil {
			req["instructions"] = instructions + block
		} else {
			// Preserve structured instructions even for incremental inputs.
			switch input := req["input"].(type) {
			case []any:
				req["input"] = slices.Insert(input, 0, note)
			case string:
				req["input"] = []any{note, map[string]any{"role": "user", "content": input}}
			default:
				return body
			}
		}
		changed = true
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(req)
	if err != nil {
		return body
	}
	return out
}

// Reorder only plain named functions. Built-ins, duplicates and explicit
// cache boundaries may depend on their position.
func stableToolOrder(tools []any) bool {
	if len(tools) < 2 {
		return false
	}
	name := func(raw any) string {
		t, _ := raw.(map[string]any)
		if t["cache_control"] != nil || (t["type"] != nil && t["type"] != "function") {
			return ""
		}
		if fn, ok := t["function"].(map[string]any); ok {
			t = fn
		}
		n, _ := t["name"].(string)
		return n
	}
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		t, _ := tool.(map[string]any)
		if t["cache_control"] != nil {
			return false
		}
		n := name(tool)
		if n != "" {
			if seen[n] {
				return false
			}
			seen[n] = true
		}
	}
	// Keep built-ins and namespaces in place as boundaries.
	changed := false
	start := 0
	for i := 0; i <= len(tools); i++ {
		if i < len(tools) && name(tools[i]) != "" {
			continue
		}
		if i-start > 1 {
			slices.SortFunc(tools[start:i], func(a, b any) int { return strings.Compare(name(a), name(b)) })
			changed = true
		}
		start = i + 1
	}
	return changed
}
