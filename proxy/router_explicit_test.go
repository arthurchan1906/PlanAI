package proxy

import (
	"errors"
	"testing"

	pmdb "aipmc/db"
)

func TestResolveExplicitLocalNoneWithoutCredential(t *testing.T) {
	reg := pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:      "local-llm",
			OpenAIURL: "http://127.0.0.1:8080/v1",
		}},
		Models: []pmdb.VirtualModel{{
			ID: "local-small",
			Routes: []pmdb.ModelRoute{{
				Provider:    "local-llm",
				ModelOpenAI: "qwen",
				Route:       "local",
				Auth:        "none",
			}},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	router := &ModelRouter{registry: &reg}
	rt, err := router.Resolve("local-small", "openai")
	if err != nil || rt == nil {
		t.Fatalf("local/none route must resolve without any credential: %v %v", rt, err)
	}
	if rt.APIKey != "" || rt.Auth != "none" || rt.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("route = %+v", rt)
	}
}

func TestResolveSkipsGatewayRoutesLocally(t *testing.T) {
	reg := pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:      "cloud",
			OpenAIURL: "http://127.0.0.1:8787",
		}},
		Models: []pmdb.VirtualModel{{
			ID: "managed",
			Routes: []pmdb.ModelRoute{{
				Provider:    "cloud",
				ModelOpenAI: "m",
				Route:       "gateway",
				Auth:        "device_session",
			}},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	router := &ModelRouter{registry: &reg}
	rt, err := router.Resolve("managed", "openai")
	if rt != nil {
		t.Fatalf("gateway route resolved locally: %+v", rt)
	}
	var unavailable *RouteUnavailableError
	if !errors.As(err, &unavailable) || unavailable.Route != "gateway" {
		t.Fatalf("gateway route err = %T %v, want *RouteUnavailableError", err, err)
	}
}

func TestResolveExplicitDeviceSecretLockedFailsClosed(t *testing.T) {
	reg := pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:      "local-llm",
			OpenAIURL: "http://127.0.0.1:8080/v1",
		}},
		Models: []pmdb.VirtualModel{{
			ID: "local-secret",
			Routes: []pmdb.ModelRoute{{
				Provider:    "local-llm",
				ModelOpenAI: "qwen",
				Route:       "local",
				Auth:        "device_secret",
			}},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// Locked credential store: store is nil -> explicit route unavailable.
	prev := pmdb.GetCredentialStore()
	defer pmdb.SetCredentialStore(prev)
	pmdb.SetCredentialStore(nil)
	router := &ModelRouter{registry: &reg}
	rt, err := router.Resolve("local-secret", "openai")
	if rt != nil {
		t.Fatalf("locked device_secret route resolved: %+v", rt)
	}
	var unavailable *RouteUnavailableError
	if !errors.As(err, &unavailable) || unavailable.Auth != "device_secret" {
		t.Fatalf("locked device_secret err = %T %v, want *RouteUnavailableError", err, err)
	}
}

func TestResolveUnknownModelFallsBack(t *testing.T) {
	reg := pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "p", OpenAIURL: "http://127.0.0.1:1/v1"}},
		Models:    []pmdb.VirtualModel{{ID: "known", Routes: []pmdb.ModelRoute{{Provider: "p", ModelOpenAI: "m"}}}},
	}
	router := &ModelRouter{registry: &reg}
	rt, err := router.Resolve("unknown-model", "openai")
	if rt != nil || err != nil {
		t.Fatalf("unknown model should fall back (nil, nil), got %v %v", rt, err)
	}
}

func TestModelRouteAuthValidation(t *testing.T) {
	base := func(route, auth string) pmdb.ModelRegistry {
		return pmdb.ModelRegistry{
			Version: 1,
			Providers: []pmdb.Provider{{
				Name:      "p",
				OpenAIURL: "http://127.0.0.1:1/v1",
			}},
			Models: []pmdb.VirtualModel{{
				ID: "m",
				Routes: []pmdb.ModelRoute{{
					Provider: "p", ModelOpenAI: "x", Route: route, Auth: auth,
				}},
			}},
		}
	}
	for _, ok := range [][2]string{{"", ""}, {"local", "none"}, {"local", "device_secret"}, {"gateway", "device_session"}, {"direct", "device_secret"}} {
		reg := base(ok[0], ok[1])
		if err := reg.Validate(); err != nil {
			t.Errorf("(%q,%q) rejected: %v", ok[0], ok[1], err)
		}
	}
	for _, bad := range [][2]string{{"local", "device_session"}, {"gateway", "none"}, {"direct", "none"}, {"unknown", "none"}, {"local", ""}, {"", "none"}} {
		reg := base(bad[0], bad[1])
		if err := reg.Validate(); err == nil {
			t.Errorf("(%q,%q) should be rejected", bad[0], bad[1])
		}
	}
}
