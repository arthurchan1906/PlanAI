package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func gatewayTestRegistry() *pmdb.ModelRegistry {
	return &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "unused", OpenAIURL: "http://127.0.0.1:1/v1"}},
		Models: []pmdb.VirtualModel{{
			ID:     "e2e-mock",
			Routes: []pmdb.ModelRoute{{Route: "gateway", Auth: "device_session", ModelOpenAI: "e2e-mock"}},
		}},
	}
}

func TestResolveGatewayRoute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	reg := gatewayTestRegistry()
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate gateway route: %v", err)
	}
	r := &ModelRouter{registry: reg}
	// No binding: fail closed with a gateway route error (never fall back).
	if _, err := r.Resolve("e2e-mock", "openai"); err == nil {
		t.Fatal("gateway route without binding must fail closed")
	} else {
		var ue *RouteUnavailableError
		if !errors.As(err, &ue) || ue.Route != "gateway" {
			t.Fatalf("err = %v, want RouteUnavailableError gateway", err)
		}
	}
	// With binding + credential: resolves to the server gateway target.
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: "http://127.0.0.1:8787", ProjectID: "prj_a", ServerID: "srv_1", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{pmdb.GatewayCredentialKey: "aipm_dev_tok"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	route, err := r.Resolve("e2e-mock", "openai")
	if err != nil || route == nil {
		t.Fatalf("Resolve: route=%v err=%v", route, err)
	}
	if !route.Gateway || route.GatewayModel != "e2e-mock" || route.GatewayServer != "http://127.0.0.1:8787" ||
		route.GatewayProject != "prj_a" || route.GatewayToken != "aipm_dev_tok" || route.GatewayServerID != "srv_1" || route.GatewayGen != 2 {
		t.Fatalf("gateway route = %+v", route)
	}
	if r.ShouldPassthrough("e2e-mock") || r.ShouldPassthroughResponses("e2e-mock") {
		t.Fatal("gateway model must not use native passthrough")
	}
}

func TestForwardToUpstreamGatewayRoute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	prevStore := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{pmdb.GatewayCredentialKey: "aipm_dev_tok"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })

	var gotPath, gotAuth, gotProject, gotServer, gotAgent string
	var gotBody map[string]any
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotProject = r.Header.Get("X-Aipmc-Project-Id")
		gotServer = r.Header.Get("X-Aipmc-Expected-Server-Id")
		gotAgent = r.Header.Get("X-Aipmc-Agent")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"pong"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	defer fake.Close()
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: fake.URL, ProjectID: "prj_a", ServerID: "srv_9", InstanceGeneration: 3,
	}); err != nil {
		t.Fatal(err)
	}
	reg := gatewayTestRegistry()
	if err := reg.Validate(); err != nil {
		t.Fatal(err)
	}
	prevCfg := loadCfg()
	storeCfg(&proxyCfg{router: &ModelRouter{registry: reg}, upstreamURL: "http://127.0.0.1:1/v1"})
	t.Cleanup(func() { storeCfg(prevCfg) })

	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer placeholder-local")
	respBody, err := forwardToUpstream("chat/completions",
		map[string]any{"model": "e2e-mock", "messages": []any{map[string]any{"role": "user", "content": "ping"}}},
		"", "e2e-mock", "claude", req)
	if err != nil {
		t.Fatalf("forwardToUpstream: %v", err)
	}
	if !strings.Contains(string(respBody), "pong") {
		t.Fatalf("resp = %s", respBody)
	}
	if gotPath != "/device/v1/models/e2e-mock/invoke" || gotAuth != "Bearer aipm_dev_tok" ||
		gotProject != "prj_a" || gotServer != "srv_9" || gotAgent != "claude" {
		t.Fatalf("gateway request path=%q auth=%q project=%q server=%q agent=%q", gotPath, gotAuth, gotProject, gotServer, gotAgent)
	}
	if gotBody["model"] != "e2e-mock" {
		t.Fatalf("body model = %v", gotBody["model"])
	}

	// Gateway 429 surfaces with its status (no fallback).
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"gateway rate limit exceeded"}`)
	}))
	defer reject.Close()
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{ServerURL: reject.URL, ProjectID: "prj_a"}); err != nil {
		t.Fatal(err)
	}
	_, err = forwardToUpstream("chat/completions", map[string]any{"model": "e2e-mock", "messages": []any{}}, "", "e2e-mock", "claude", req)
	var ge *GatewayHTTPError
	if !errors.As(err, &ge) || ge.Status != 429 || upstreamErrorStatus(err) != 429 {
		t.Fatalf("gateway 429 err = %v status=%d", err, upstreamErrorStatus(err))
	}

	// Streaming path forwards through the gateway with the same credentials.
	var streamAuth string
	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streamAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer streamSrv.Close()
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{ServerURL: streamSrv.URL, ProjectID: "prj_a"}); err != nil {
		t.Fatal(err)
	}
	rc, err := forwardToUpstreamStream("chat/completions",
		map[string]any{"model": "e2e-mock", "stream": true, "messages": []any{}}, "", "e2e-mock", "claude", req)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if streamAuth != "Bearer aipm_dev_tok" || !strings.Contains(string(data), "[DONE]") {
		t.Fatalf("stream auth=%q body=%s", streamAuth, data)
	}
}

