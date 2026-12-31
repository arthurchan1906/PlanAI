package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
	"aipmc/sessionmap"
	syncpkg "aipmc/sync"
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
	root := filepath.Join(home, "project-a")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o700); err != nil {
		t.Fatal(err)
	}
	// No binding: fail closed with a gateway route error (never fall back).
	if _, err := r.ResolveStrictForProject("e2e-mock", "openai", root); err == nil {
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
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ProjectID: "prj_a", ServerURL: "http://127.0.0.1:8787",
		ServerID: "srv_1", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{pmdb.GatewayCredentialKey: "aipm_dev_tok"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	route, err := r.ResolveStrictForProject("e2e-mock", "openai", root)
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

// A gateway binding is scoped to one managed project. When the current local
// project is known, a binding for another project must fail closed.
func TestGatewayBindingMustMatchCurrentProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "project-b")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		ServerURL: "http://127.0.0.1:8787", ProjectID: "prj_b", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{pmdb.GatewayCredentialKey: "aipm_dev_tok"}})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: "http://127.0.0.1:8787", ProjectID: "prj_a",
	}); err != nil {
		t.Fatal(err)
	}
	r := &ModelRouter{registry: gatewayTestRegistry()}
	if _, err := r.ResolveStrictForProject("e2e-mock", "openai", root); err == nil || !strings.Contains(err.Error(), "project") {
		t.Fatalf("cross-project gateway binding err = %v, want project mismatch", err)
	}
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: "http://127.0.0.1:8787", ProjectID: "prj_b",
	}); err != nil {
		t.Fatal(err)
	}
	route, err := r.ResolveStrictForProject("e2e-mock", "openai", root)
	if err != nil || route == nil || route.GatewayProject != "prj_b" {
		t.Fatalf("matching gateway binding: route=%+v err=%v", route, err)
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
	root := filepath.Join(home, "project-a")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ProjectID: "prj_a", ServerURL: fake.URL,
		ServerID: "srv_9", InstanceGeneration: 3,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sessionmap.Record("sess-gw", "claude-code", root, root); err != nil {
		t.Fatal(err)
	}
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
	req.Header.Set("X-Claude-Code-Session-Id", "sess-gw")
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

// A running proxy picks up a gateway credential written by `aipmc gateway
// setup` (same master password) without a restart.
func TestGatewayCredentialLiveReload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	initStore := &pmdb.CredentialStore{Keys: map[string]string{"deepseek": "sk-x"}, Profile: "default"}
	if err := pmdb.SaveCredentialsToProfile(initStore, []byte("pw"), "default"); err != nil {
		t.Fatal(err)
	}
	loaded, err := pmdb.LoadCredentialsProfile([]byte("pw"), "default")
	if err != nil || loaded == nil {
		t.Fatalf("load profile: %v", err)
	}
	loaded.UnlockSession([]byte("pw"))
	pmdb.SetCredentialStore(loaded)
	root := filepath.Join(home, "project-a")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ProjectID: "prj_a", ServerURL: "http://127.0.0.1:8787",
	}); err != nil {
		t.Fatal(err)
	}
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{ServerURL: "http://127.0.0.1:8787", ProjectID: "prj_a"}); err != nil {
		t.Fatal(err)
	}
	reg := gatewayTestRegistry()
	if err := reg.Validate(); err != nil {
		t.Fatal(err)
	}
	r := &ModelRouter{registry: reg, projectRoot: root}
	if _, err := r.Resolve("e2e-mock", "openai"); err == nil {
		t.Fatal("expected fail-closed without gateway credential")
	}
	// Simulate `aipmc gateway setup` writing the credential while the proxy runs.
	upd, err := pmdb.LoadCredentialsProfile([]byte("pw"), "default")
	if err != nil || upd == nil {
		t.Fatal(err)
	}
	upd.Set(pmdb.GatewayCredentialKey, "aipm_dev_live")
	upd.Profile = "default"
	if err := pmdb.SaveCredentialsToProfile(upd, []byte("pw"), "default"); err != nil {
		t.Fatal(err)
	}
	route, err := r.Resolve("e2e-mock", "openai")
	if err != nil || route == nil || route.GatewayToken != "aipm_dev_live" {
		t.Fatalf("live credential reload route=%+v err=%v", route, err)
	}
}
