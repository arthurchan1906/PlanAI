package api

import (
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestFlatModelPatchPreservesExplicitRoute(t *testing.T) {
	reg := &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "local", OpenAIURL: "http://127.0.0.1:11434/v1"}},
		Models: []pmdb.VirtualModel{{
			ID:     "q",
			Routes: []pmdb.ModelRoute{{Provider: "local", Route: "local", Auth: "none", ModelOpenAI: "q"}},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatal(err)
	}
	patched, changed, err := applyModelRegistryPatch(map[string]any{
		"models": []any{map[string]any{"id": "q", "provider": "local", "openai": "q"}},
	}, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("flat model patch did not report a change")
	}
	if err := patched.Validate(); err != nil {
		t.Fatal(err)
	}
	rt := patched.Models[0].Routes[0]
	if rt.Route != "local" || rt.Auth != "none" {
		t.Fatalf("flat patch discarded explicit route/auth: %+v", rt)
	}
}

func TestFlatModelPatchRejectsProviderSwitchThatDropsRoute(t *testing.T) {
	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{
			{Name: "local", OpenAIURL: "http://127.0.0.1:11434/v1"},
			{Name: "remote", OpenAIURL: "https://api.example.com/v1"},
		},
		Models: []pmdb.VirtualModel{{
			ID:     "q",
			Routes: []pmdb.ModelRoute{{Provider: "local", Route: "local", Auth: "none", ModelOpenAI: "q"}},
		}},
	}
	_, _, err := applyModelRegistryPatch(map[string]any{
		"models": []any{map[string]any{"id": "q", "provider": "remote", "openai": "q"}},
	}, reg)
	if err == nil || !strings.Contains(err.Error(), "explicit route/auth") {
		t.Fatalf("provider-switch flat patch err = %v, want explicit route error", err)
	}
}
