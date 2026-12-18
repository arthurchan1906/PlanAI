package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

const desktopNamespace = "mcp__computer_use"

// Only translate functions advertised by the local client on this request.
// The client still owns tool execution, permissions and app approvals.
type codexToolName struct{ namespace, name string }
type codexToolAliases map[string]codexToolName

func prepareCodexTools(body []byte) ([]byte, codexToolAliases) {
	if !bytes.Contains(body, []byte(`"namespace"`)) {
		return body, nil
	}
	var req map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if dec.Decode(&req) != nil {
		return body, nil
	}
	names := codexToolAliases{}
	// Upstream rejects requests whose tool names repeat. Codex's repeated
	// tool_search_output items re-declare previously loaded tools, so keep
	// the first declaration of each name and drop the later copies.
	seen := map[string]bool{}
	if tools, ok := req["tools"].([]any); ok {
		for _, raw := range tools {
			t, _ := raw.(map[string]any)
			if t["type"] == "namespace" {
				continue
			}
			if n, _ := t["name"].(string); n != "" {
				seen[n] = true
			}
		}
	}
	// Non-flattened namespaces (e.g. goals) are merged into their first
	// declaration so repeated tool_search_output entries do not duplicate
	// the namespace block either.
	mergedNamespaces := map[string]map[string]any{}
	flatten := func(container map[string]any, nested bool) bool {
		tools, ok := container["tools"].([]any)
		if !ok {
			return true
		}
		flat := make([]any, 0, len(tools))
		for _, raw := range tools {
			t, _ := raw.(map[string]any)
			ns, _ := t["name"].(string)
			if t["type"] != "namespace" || (ns != "web" && !strings.HasPrefix(ns, "mcp__")) {
				if t["type"] == "namespace" && ns != "" {
					children, _ := t["tools"].([]any)
					first, exists := mergedNamespaces[ns]
					if exists {
						if !nested {
							return false
						}
						firstChildren, _ := first["tools"].([]any)
						for _, v := range children {
							child, _ := v.(map[string]any)
							name, _ := child["name"].(string)
							key := ns + "__" + name
							if name == "" || seen[key] {
								continue
							}
							seen[key] = true
							firstChildren = append(firstChildren, v)
						}
						first["tools"] = firstChildren
						continue
					}
					kept := make([]any, 0, len(children))
					for _, v := range children {
						child, _ := v.(map[string]any)
						name, _ := child["name"].(string)
						key := ns + "__" + name
						if name != "" && seen[key] {
							if !nested {
								return false
							}
							continue
						}
						if name != "" {
							seen[key] = true
						}
						kept = append(kept, v)
					}
					if len(children) > 0 && len(kept) == 0 {
						continue
					}
					if len(children) > 0 {
						t["tools"] = kept
					}
					mergedNamespaces[ns] = t
					flat = append(flat, raw)
					continue
				}
				if ns != "" {
					if seen[ns] && nested {
						continue
					}
					seen[ns] = true
				}
				flat = append(flat, raw)
				continue
			}
			children, _ := t["tools"].([]any)
			for _, v := range children {
				fn, _ := v.(map[string]any)
				name, _ := fn["name"].(string)
				if fn["type"] != "function" || name == "" {
					return false
				}
				alias := ns + "__" + name
				pair := codexToolName{ns, name}
				if old, exists := names[alias]; exists && old != pair {
					return false
				}
				if seen[alias] {
					if !nested {
						return false
					}
					continue
				}
				names[alias] = pair
				seen[alias] = true
				fn["name"] = alias
				flat = append(flat, fn)
			}
		}
		container["tools"] = flat
		return true
	}
	if !flatten(req, false) {
		return body, nil
	}
	input, _ := req["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "tool_search_output" && !flatten(item, true) {
			return body, nil
		}
	}
	if len(names) == 0 {
		return body, nil
	}
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "function_call" {
			continue
		}
		ns, _ := item["namespace"].(string)
		name, _ := item["name"].(string)
		alias := ns + "__" + name
		if pair, ok := names[alias]; ok && pair.namespace == ns && pair.name == name {
			item["name"] = alias
			delete(item, "namespace")
		}
	}
	b, err := json.Marshal(req)
	if err != nil {
		return body, nil
	}
	return b, names
}

// Restore both streaming output_item events and completed Responses objects.
// Never rewrite free text, arguments, or an undeclared tool.
func (tools codexToolAliases) restore(data []byte) []byte {
	if len(tools) == 0 || !bytes.Contains(data, []byte("function_call")) {
		return data
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&obj) != nil {
		return data
	}
	changed := false
	fix := func(raw any) {
		item, _ := raw.(map[string]any)
		name, _ := item["name"].(string)
		if pair, ok := tools[name]; ok && item["type"] == "function_call" && item["namespace"] == nil {
			item["name"] = pair.name
			item["namespace"] = pair.namespace
			changed = true
		}
	}
	fix(obj["item"])
	resp, ok := obj["response"].(map[string]any)
	if !ok {
		resp = obj
	}
	output, _ := resp["output"].([]any)
	for _, raw := range output {
		fix(raw)
	}
	if !changed {
		return data
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return data
	}
	return b
}

// Tool results may contain window text and screenshots. Leave the request
// intact for inference, but omit it from the inspector and optional disk log.
func desktopCaptureBody(body []byte) []byte {
	if bytes.Contains(body, []byte(desktopNamespace)) && bytes.Contains(body, []byte(`"function_call_output"`)) {
		return []byte(`{"omitted":"Computer Use tool results"}`)
	}
	return body
}
