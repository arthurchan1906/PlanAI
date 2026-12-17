package proxy

// DeepSeekCodexModel returns metadata for the known 1M models only.
// The two legacy Flash identifiers still route to the multimodal Flash model.
func DeepSeekCodexModel(id string) map[string]any {
	input := []string{"text"}
	switch id {
	case "deepseek-flash", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp":
		input = append(input, "image")
	case "deepseek-v4-pro":
	default:
		return nil
	}
	return map[string]any{
		"slug": id, "display_name": id, "description": "DeepSeek via AIPM",
		"visibility": "list", "supported_in_api": true, "priority": 0,
		"context_window": 1048576, "max_context_window": 1048576,
		"effective_context_window_percent": 95,
		"input_modalities":                 input, "prefer_websockets": false,
		"shell_type": "shell_command", "apply_patch_tool_type": "freeform",
		"supports_parallel_tool_calls": true,
		"supports_search_tool":         id != "deepseek-v4-pro",
		"truncation_policy":            map[string]any{"mode": "tokens", "limit": 10000},
		"default_reasoning_level":      "high",
		"supported_reasoning_levels": []map[string]string{
			{"effort": "low", "description": "Light reasoning"},
			{"effort": "high", "description": "High reasoning"},
			{"effort": "max", "description": "Maximum reasoning"},
		},
		"supports_reasoning_summaries": true, "default_reasoning_summary": "none",
		"support_verbosity": false, "experimental_supported_tools": []string{},
		"base_instructions": "You are Codex, a coding agent working with the user in a shared workspace.",
	}
}
