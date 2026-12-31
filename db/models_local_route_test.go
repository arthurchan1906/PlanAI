package db

import "testing"

// Design §13: a local route (local/none or local/device_secret) targets a
// local inference service and must stay on loopback endpoints. Any LAN or
// remote address is not "local" and must be rejected at validation time.
func TestValidateLocalRouteRequiresLoopback(t *testing.T) {
	base := func(u string) *ModelRegistry {
		return &ModelRegistry{
			Version:   1,
			Providers: []Provider{{Name: "local-llm", OpenAIURL: u}},
			Models: []VirtualModel{{
				ID:     "local-small",
				Routes: []ModelRoute{{Provider: "local-llm", ModelOpenAI: "qwen", Route: "local", Auth: "none"}},
			}},
		}
	}
	for _, u := range []string{
		"http://127.0.0.1:8080/v1",
		"http://localhost:8080/v1",
		"http://[::1]:8080/v1",
		"https://127.0.0.1/v1",
	} {
		if err := base(u).Validate(); err != nil {
			t.Fatalf("loopback local url %q rejected: %v", u, err)
		}
	}
	for _, u := range []string{
		"http://192.168.1.20:8080/v1",
		"https://example.com/v1",
		"http://127.0.0.1@evil.example/v1",
		"http://user:pass@127.0.0.1:8080/v1",
		"not-a-url",
	} {
		if err := base(u).Validate(); err == nil {
			t.Fatalf("non-loopback local url %q accepted", u)
		}
	}

	// Protocol-specific URLs on a local route are equally restricted.
	reg := base("http://127.0.0.1:8080/v1")
	reg.Providers[0].AnthropicURL = "http://192.168.1.20:8080"
	if err := reg.Validate(); err == nil {
		t.Fatal("non-loopback anthropic_url accepted for local route")
	}
	reg = base("http://127.0.0.1:8080/v1")
	reg.Providers[0].ResponsesURL = "https://example.com"
	if err := reg.Validate(); err == nil {
		t.Fatal("non-loopback responses_url accepted for local route")
	}

	// local/device_secret is still a local route: loopback required.
	secret := base("http://192.168.1.20:8080/v1")
	secret.Models[0].Routes[0].Auth = "device_secret"
	if err := secret.Validate(); err == nil {
		t.Fatal("non-loopback local/device_secret route accepted")
	}

	// direct/device_secret is an explicit third-party direct route: any host.
	direct := &ModelRegistry{
		Version:   1,
		Providers: []Provider{{Name: "cloud", OpenAIURL: "https://api.example.com/v1"}},
		Models: []VirtualModel{{
			ID:     "cloud-big",
			Routes: []ModelRoute{{Provider: "cloud", ModelOpenAI: "m", Route: "direct", Auth: "device_secret"}},
		}},
	}
	if err := direct.Validate(); err != nil {
		t.Fatalf("direct route should allow a remote host: %v", err)
	}

	// Legacy (no explicit route/auth) routes keep their credential-driven behavior.
	legacy := &ModelRegistry{
		Version:   1,
		Providers: []Provider{{Name: "cloud", OpenAIURL: "https://api.example.com/v1"}},
		Models: []VirtualModel{{
			ID:     "legacy-model",
			Routes: []ModelRoute{{Provider: "cloud", ModelOpenAI: "m"}},
		}},
	}
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy route rejected: %v", err)
	}
}
