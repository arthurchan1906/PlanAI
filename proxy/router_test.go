package proxy

import (
	pmdb "aipmc/db"
	"testing"
)

func TestShouldPassthroughResponses(t *testing.T) {
	reg := pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:         "deepseek",
			OpenAIURL:    "https://api.deepseek.com/v1",
			ResponsesURL: "https://api.deepseek.com/",
		}},
		Models: []pmdb.VirtualModel{{
			ID: "deepseek-v4-flash",
			Routes: []pmdb.ModelRoute{{
				Provider:       "deepseek",
				ModelOpenAI:    "deepseek-chat",
				ModelResponses: "deepseek-v4-flash",
			}},
		}},
	}
	router := &ModelRouter{registry: &reg}
	if !router.ShouldPassthroughResponses("deepseek-v4-flash") {
		t.Fatal("expected true: provider has responses_url + route has model_responses")
	}
}

func TestShouldPassthroughResponsesFalseWhenNoResponsesURL(t *testing.T) {
	reg := pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:      "deepseek",
			OpenAIURL: "https://api.deepseek.com/v1",
		}},
		Models: []pmdb.VirtualModel{{
			ID: "deepseek-v4-flash",
			Routes: []pmdb.ModelRoute{{
				Provider:       "deepseek",
				ModelOpenAI:    "deepseek-chat",
				ModelResponses: "deepseek-v4-flash",
			}},
		}},
	}
	router := &ModelRouter{registry: &reg}
	if router.ShouldPassthroughResponses("deepseek-v4-flash") {
		t.Fatal("expected false: provider has no responses_url")
	}
}

func TestShouldPassthroughResponsesFalseForUnknownModel(t *testing.T) {
	router := &ModelRouter{registry: &pmdb.ModelRegistry{Models: []pmdb.VirtualModel{{ID: "x", Routes: []pmdb.ModelRoute{{Provider: "p", ModelOpenAI: "o"}}}}}}
	if router.ShouldPassthroughResponses("nope") {
		t.Fatal("expected false: unknown model")
	}
}

func TestShouldPassthroughResponsesFalseWhenModelResponsesEmpty(t *testing.T) {
	// Reverse gate: ResponsesURL is set but the route has no ModelResponses.
	// Native passthrough requires BOTH responses_url and model_responses.
	reg := pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:         "deepseek",
			OpenAIURL:    "https://api.deepseek.com/v1",
			ResponsesURL: "https://api.deepseek.com/",
		}},
		Models: []pmdb.VirtualModel{{
			ID: "deepseek-v4-flash",
			Routes: []pmdb.ModelRoute{{
				Provider:    "deepseek",
				ModelOpenAI: "deepseek-chat",
			}},
		}},
	}
	router := &ModelRouter{registry: &reg}
	if router.ShouldPassthroughResponses("deepseek-v4-flash") {
		t.Fatal("expected false: provider has responses_url but route has no model_responses")
	}
}

func TestCodexModelCapabilities(t *testing.T) {
	for _, id := range []string{"deepseek-flash", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp", "deepseek-v4-pro", "other"} {
		r := &ModelRouter{registry: &pmdb.ModelRegistry{Models: []pmdb.VirtualModel{{ID: id}}}}
		m := r.ListCodexModels()[0]
		if id == "other" {
			if m["context_window"] != nil {
				t.Fatal(m)
			}
			continue
		}
		if m["context_window"] != 1048576 || m["max_context_window"] != 1048576 || m["effective_context_window_percent"] != 95 || m["apply_patch_tool_type"] != "freeform" || m["supports_parallel_tool_calls"] != true {
			t.Fatal(m)
		}
		if (len(m["input_modalities"].([]string)) == 2) != (id != "deepseek-v4-pro") {
			t.Fatal(m)
		}
	}
}
