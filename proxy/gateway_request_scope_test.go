package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
	"aipmc/sessionmap"
	syncpkg "aipmc/sync"
)

// The gateway binding is global, so a shared proxy must only use it when the
// request is attributable to a project that is actually bound to that same
// project. An empty or unbound attribution must fail closed instead of
// falling back to the proxy process's cwd project.
func TestGatewayRouteRequiresBoundRequestProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var hits int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"pong"}}]}`)
	}))
	defer fake.Close()

	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: fake.URL, ProjectID: "prj_a", ServerID: "srv_1", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	prevStore := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{
		Keys: map[string]string{pmdb.GatewayCredentialKey: "aipm_dev_tok"}, Profile: "default",
	})
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })

	projectA := filepath.Join(home, "project-a")
	projectB := filepath.Join(home, "project-b")
	for _, root := range []string{projectA, projectB} {
		if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := syncpkg.SaveConfig(projectA, syncpkg.Config{
		Enabled: true, ProjectID: "prj_a", ServerURL: fake.URL,
		ServerID: "srv_1", InstanceGeneration: 2,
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

	call := func(body map[string]any, sessionHeader string) error {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		if sessionHeader != "" {
			req.Header.Set("X-Claude-Code-Session-Id", sessionHeader)
		}
		_, err := forwardToUpstream("chat/completions", body, "", "e2e-mock", "claude", req)
		return err
	}

	baseBody := func() map[string]any {
		return map[string]any{
			"model":    "e2e-mock",
			"messages": []any{map[string]any{"role": "user", "content": "ping"}},
		}
	}

	// No session/project attribution: fail closed even though the proxy
	// process has a cwd or PMAI_HOME project.
	if err := call(baseBody(), ""); err == nil {
		t.Fatal("gateway route succeeded without request project attribution")
	} else {
		var ue *RouteUnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("unattributed error = %v, want RouteUnavailableError", err)
		}
	}

	// Attribution to an unbound project must fail closed rather than borrowing
	// another project's global binding.
	if err := sessionmap.Record("sess-b", "claude-code", projectB, projectB); err != nil {
		t.Fatal(err)
	}
	if err := call(baseBody(), "sess-b"); err == nil {
		t.Fatal("gateway route succeeded for an unbound attributed project")
	} else {
		var ue *RouteUnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("unbound-project error = %v, want RouteUnavailableError", err)
		}
	}

	// Mentioning project A in the conversation must not override the
	// session's attributed project B.
	bodyMentioningA := baseBody()
	bodyMentioningA["messages"] = []any{map[string]any{
		"role": "user", "content": "open " + filepath.Join(projectA, "README.md"),
	}}
	if err := call(bodyMentioningA, "sess-b"); err == nil {
		t.Fatal("conversation path overrode session project attribution")
	}

	// A session attributed to the project that owns the binding succeeds.
	if err := sessionmap.Record("sess-a", "claude-code", projectA, projectA); err != nil {
		t.Fatal(err)
	}
	if err := call(baseBody(), "sess-a"); err != nil {
		t.Fatalf("bound attributed project failed gateway route: %v", err)
	}
	bodyWithSession := baseBody()
	bodyWithSession["client_metadata"] = map[string]any{"session_id": "sess-a"}
	if err := call(bodyWithSession, ""); err != nil {
		t.Fatalf("body-attributed project failed gateway route: %v", err)
	}
	if hits != 2 {
		t.Fatalf("gateway upstream hits = %d, want 2", hits)
	}
}
