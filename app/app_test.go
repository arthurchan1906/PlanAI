package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"aipmc/ai"
	pmdb "aipmc/db"
)

func setupAppAITest(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_LOG", "off")
	return home
}

func useTestCredentialStore(t *testing.T, store *pmdb.CredentialStore) {
	t.Helper()
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(store)
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
}

func writeProjectAI(t *testing.T, projectRoot string, cfg string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(projectRoot, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectRoot, ".pmai", "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func saveTestModelRegistry(t *testing.T, reg *pmdb.ModelRegistry) {
	t.Helper()
	if err := reg.Validate(); err != nil {
		t.Fatalf("invalid test model registry: %v", err)
	}
	if err := pmdb.SaveModelRegistry(reg); err != nil {
		t.Fatal(err)
	}
}

func newChatTestServer(t *testing.T, content string, inspect func(*http.Request, map[string]any)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode AI request: %v", err)
		}
		if inspect != nil {
			inspect(r, body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"choices":[{"message":{"content":%q}}]}`, content))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSummarizerFor_PerProject verifies the pipeline builds each project's AI
// summarizer from that project's own config, not the serve instance's home.
func TestSummarizerFor_PerProject(t *testing.T) {
	setupAppAITest(t)
	root := t.TempDir()
	projA := filepath.Join(root, "projA")
	if err := os.MkdirAll(filepath.Join(projA, ".pmai"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projA, ".pmai", "config.json"),
		[]byte(`{"ai_endpoint":"http://projA:9999/v1","ai_chat_model":"model-a"}`), 0644); err != nil {
		t.Fatal(err)
	}

	a := New()
	s := a.SummarizerFor(projA)
	if s == nil {
		t.Fatal("expected a summarizer for a project with ai_endpoint configured")
	}
	cli, ok := s.(*ai.Client)
	if !ok {
		t.Fatalf("SummarizerFor returned %T, want *ai.Client", s)
	}
	if !cli.Enabled() {
		t.Error("client should be enabled (endpoint non-empty)")
	}

	// Project without an endpoint → nil summarizer (L2 skipped gracefully).
	projNone := filepath.Join(root, "projNone")
	if err := os.MkdirAll(filepath.Join(projNone, ".pmai"), 0755); err != nil {
		t.Fatal(err)
	}
	if s2 := a.SummarizerFor(projNone); s2 != nil {
		t.Errorf("expected nil summarizer for unconfigured project, got %T", s2)
	}
}

func TestSummarizerForResolvedDirectRoute(t *testing.T) {
	home := setupAppAITest(t)
	var gotAuth, gotModel, gotPath string
	provider := newChatTestServer(t, "summary-ok", func(r *http.Request, body map[string]any) {
		gotAuth = r.Header.Get("Authorization")
		gotModel, _ = body["model"].(string)
		gotPath = r.URL.Path
	})
	var legacyHits atomic.Int32
	legacy := newChatTestServer(t, "legacy-ok", func(*http.Request, map[string]any) {
		legacyHits.Add(1)
	})

	project := filepath.Join(home, "direct")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_api_key":"legacy-key","ai_chat_model":"chat-v"}`, legacy.URL))
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "chat-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real-chat", Route: "direct", Auth: "device_secret",
			}},
		}},
	})
	useTestCredentialStore(t, &pmdb.CredentialStore{Keys: map[string]string{"cloud": "provider-key"}, Profile: "default"})

	s := New().SummarizerFor(project)
	if s == nil {
		t.Fatal("expected resolved direct-route summarizer")
	}
	got, err := s.Summarize("hello", "summarize")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if got != "summary-ok" {
		t.Fatalf("summary = %q, want summary-ok", got)
	}
	if gotAuth != "Bearer provider-key" || gotModel != "real-chat" || gotPath != "/chat/completions" {
		t.Fatalf("provider request auth=%q model=%q path=%q", gotAuth, gotModel, gotPath)
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("legacy endpoint received %d requests, want 0", legacyHits.Load())
	}
}

func TestSummarizerForResolvedLocalNoneRouteUsesNoAuth(t *testing.T) {
	home := setupAppAITest(t)
	var gotAuth string
	provider := newChatTestServer(t, "local-ok", func(r *http.Request, _ map[string]any) {
		gotAuth = r.Header.Get("Authorization")
	})
	var legacyHits atomic.Int32
	legacy := newChatTestServer(t, "legacy-ok", func(*http.Request, map[string]any) {
		legacyHits.Add(1)
	})

	project := filepath.Join(home, "local")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_api_key":"legacy-key","ai_chat_model":"local-v"}`, legacy.URL))
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "local", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "local-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "local", ModelOpenAI: "local-real", Route: "local", Auth: "none",
			}},
		}},
	})
	useTestCredentialStore(t, &pmdb.CredentialStore{Keys: map[string]string{"local": "unexpected-key"}, Profile: "default"})

	s := New().SummarizerFor(project)
	if s == nil {
		t.Fatal("expected resolved local-route summarizer")
	}
	if _, err := s.Summarize("hello", "summarize"); err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if gotAuth != "" {
		t.Fatalf("local/none route sent Authorization %q", gotAuth)
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("legacy endpoint received %d requests, want 0", legacyHits.Load())
	}
}

func TestSummarizerForLocalRouteBlocksRedirect(t *testing.T) {
	home := setupAppAITest(t)
	var targetHits atomic.Int32
	target := newChatTestServer(t, "redirected", func(*http.Request, map[string]any) {
		targetHits.Add(1)
	})
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/chat/completions", http.StatusFound)
	}))
	defer redirector.Close()

	project := filepath.Join(home, "local-redirect")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_chat_model":"local-redirect"}`, redirector.URL))
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "local", OpenAIURL: redirector.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "local-redirect",
			Routes: []pmdb.ModelRoute{{
				Provider: "local", ModelOpenAI: "local-real", Route: "local", Auth: "none",
			}},
		}},
	})

	s := New().SummarizerFor(project)
	if s == nil {
		t.Fatal("expected resolved local-route summarizer")
	}
	if _, err := s.Summarize("hello", "summarize"); err == nil {
		t.Fatal("local route followed a redirect")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d requests, want 0", targetHits.Load())
	}
}

func TestSummarizerForResolvedGatewayRoute(t *testing.T) {
	home := setupAppAITest(t)
	var gotPath, gotAuth, gotProject, gotServer, gotGen, gotModel string
	gateway := newChatTestServer(t, "gateway-ok", func(r *http.Request, body map[string]any) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotProject = r.Header.Get("X-Aipmc-Project-Id")
		gotServer = r.Header.Get("X-Aipmc-Expected-Server-Id")
		gotGen = r.Header.Get("X-Aipmc-Expected-Instance-Generation")
		gotModel, _ = body["model"].(string)
	})
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: gateway.URL, ProjectID: "prj_a", ServerID: "srv_1", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	useTestCredentialStore(t, &pmdb.CredentialStore{
		Keys: map[string]string{pmdb.GatewayCredentialKey: "gw-token"}, Profile: "default",
	})
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version: 1,
		Models: []pmdb.VirtualModel{{
			ID: "gw-v",
			Routes: []pmdb.ModelRoute{{
				ModelOpenAI: "gw-real", Route: "gateway", Auth: "device_session",
			}},
		}},
	})

	project := filepath.Join(home, "gateway")
	writeProjectAI(t, project, `{"ai_chat_model":"gw-v"}`)
	if err := os.WriteFile(filepath.Join(project, ".pmai", "sync.json"),
		[]byte(`{"project_id":"prj_a"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	s := New().SummarizerFor(project)
	if s == nil {
		t.Fatal("expected resolved gateway summarizer")
	}
	got, err := s.Summarize("hello", "summarize")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if got != "gateway-ok" {
		t.Fatalf("summary = %q, want gateway-ok", got)
	}
	if gotPath != "/device/v1/models/gw-real/invoke" || gotAuth != "Bearer gw-token" {
		t.Fatalf("gateway request path=%q auth=%q", gotPath, gotAuth)
	}
	if gotProject != "prj_a" || gotServer != "srv_1" || gotGen != "2" || gotModel != "gw-real" {
		t.Fatalf("gateway request project=%q server=%q gen=%q model=%q", gotProject, gotServer, gotGen, gotModel)
	}
}

func TestSummarizerForGatewayRouteRejectsMismatchedProject(t *testing.T) {
	home := setupAppAITest(t)
	var gatewayHits, legacyHits atomic.Int32
	gateway := newChatTestServer(t, "gateway-ok", func(*http.Request, map[string]any) {
		gatewayHits.Add(1)
	})
	legacy := newChatTestServer(t, "legacy-ok", func(*http.Request, map[string]any) {
		legacyHits.Add(1)
	})
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: gateway.URL, ProjectID: "prj_a", ServerID: "srv_1", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	useTestCredentialStore(t, &pmdb.CredentialStore{
		Keys: map[string]string{pmdb.GatewayCredentialKey: "gw-token"}, Profile: "default",
	})
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version: 1,
		Models: []pmdb.VirtualModel{{
			ID: "gw-v",
			Routes: []pmdb.ModelRoute{{
				ModelOpenAI: "gw-real", Route: "gateway", Auth: "device_session",
			}},
		}},
	})

	project := filepath.Join(home, "gateway-mismatch")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_api_key":"legacy-key","ai_chat_model":"gw-v"}`, legacy.URL))
	if err := os.WriteFile(filepath.Join(project, ".pmai", "sync.json"),
		[]byte(`{"project_id":"prj_b"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if s := New().SummarizerFor(project); s != nil {
		t.Fatal("gateway binding for another project must fail closed")
	}
	if gatewayHits.Load() != 0 || legacyHits.Load() != 0 {
		t.Fatalf("unexpected calls: gateway=%d legacy=%d", gatewayHits.Load(), legacyHits.Load())
	}
}

func TestSummarizerForUnknownResolvedModelFailsClosed(t *testing.T) {
	home := setupAppAITest(t)
	var legacyHits atomic.Int32
	legacy := newChatTestServer(t, "legacy-ok", func(*http.Request, map[string]any) {
		legacyHits.Add(1)
	})
	project := filepath.Join(home, "unknown")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_api_key":"legacy-key","ai_chat_model":"typo"}`, legacy.URL))
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: legacy.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "known",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real", Route: "direct", Auth: "device_secret",
			}},
		}},
	})
	if s := New().SummarizerFor(project); s != nil {
		t.Fatal("unknown model must fail closed instead of using legacy ai_endpoint")
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("legacy endpoint received %d requests, want 0", legacyHits.Load())
	}
}

func TestReloadAIUsesResolvedRoute(t *testing.T) {
	home := setupAppAITest(t)
	var gotAuth, gotModel string
	provider := newChatTestServer(t, "reload-ok", func(r *http.Request, body map[string]any) {
		gotAuth = r.Header.Get("Authorization")
		gotModel, _ = body["model"].(string)
	})
	var legacyHits atomic.Int32
	legacy := newChatTestServer(t, "legacy-ok", func(*http.Request, map[string]any) {
		legacyHits.Add(1)
	})

	project := filepath.Join(home, "reload")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_api_key":"legacy-key","ai_chat_model":"chat-v"}`, legacy.URL))
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "chat-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real-chat", Route: "direct", Auth: "device_secret",
			}},
		}},
	})
	useTestCredentialStore(t, &pmdb.CredentialStore{Keys: map[string]string{"cloud": "provider-key"}, Profile: "default"})
	t.Chdir(project)

	a := New()
	a.ReloadAI()
	if a.AI() == nil {
		t.Fatal("ReloadAI did not build a client")
	}
	if _, err := a.AI().Summarize("hello", "summarize"); err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if gotAuth != "Bearer provider-key" || gotModel != "real-chat" {
		t.Fatalf("provider request auth=%q model=%q", gotAuth, gotModel)
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("legacy endpoint received %d requests, want 0", legacyHits.Load())
	}
}

func TestReloadAIResolvesEmbeddingRoute(t *testing.T) {
	home := setupAppAITest(t)
	var gotPath, gotAuth, gotModel string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode embedding request: %v", err)
		}
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.25,0.75]}]}`)
	}))
	defer provider.Close()

	var legacyHits atomic.Int32
	legacy := newChatTestServer(t, "legacy-ok", func(*http.Request, map[string]any) {
		legacyHits.Add(1)
	})
	project := filepath.Join(home, "reload-embed")
	writeProjectAI(t, project, fmt.Sprintf(
		`{"ai_endpoint":%q,"ai_api_key":"legacy-key","ai_model":"embed-v"}`, legacy.URL))
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "embed-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real-embed", Route: "direct", Auth: "device_secret",
			}},
		}},
	})
	useTestCredentialStore(t, &pmdb.CredentialStore{Keys: map[string]string{"cloud": "provider-key"}, Profile: "default"})
	t.Chdir(project)

	a := New()
	a.ReloadAI()
	if a.AI() == nil {
		t.Fatal("ReloadAI did not build an embedding client")
	}
	embs, err := a.AI().Embed([]string{"hello"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(embs) != 1 || len(embs[0]) != 2 || embs[0][0] != 0.25 || embs[0][1] != 0.75 {
		t.Fatalf("embeddings = %#v", embs)
	}
	if gotPath != "/embeddings" || gotAuth != "Bearer provider-key" || gotModel != "real-embed" {
		t.Fatalf("embedding request path=%q auth=%q model=%q", gotPath, gotAuth, gotModel)
	}
	if legacyHits.Load() != 0 {
		t.Fatalf("legacy endpoint received %d requests, want 0", legacyHits.Load())
	}
}

func TestReloadAIRejectsCorruptModelRegistry(t *testing.T) {
	home := setupAppAITest(t)
	project := filepath.Join(home, "corrupt-registry")
	writeProjectAI(t, project, `{"ai_endpoint":"http://127.0.0.1:1/v1","ai_chat_model":"chat-v"}`)
	if err := os.MkdirAll(filepath.Join(home, ".aipmc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".aipmc", "models.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	a := New()
	a.ReloadAI()
	if a.AI() != nil {
		t.Fatal("corrupt models.json fell back to legacy ai_endpoint")
	}
}

// App.AI is long-lived in serve/MCP processes. It must notice credential
// changes (unlock, update from another process, lock) instead of returning a
// stale client forever after the startup ReloadAI.
func TestAppAIReloadsWhenCredentialStoreChanges(t *testing.T) {
	home := setupAppAITest(t)
	var auth string
	provider := newChatTestServer(t, "fresh-ai", func(r *http.Request, _ map[string]any) {
		auth = r.Header.Get("Authorization")
	})
	project := filepath.Join(home, "dynamic-ai")
	writeProjectAI(t, project, `{"ai_chat_model":"chat-v"}`)
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "chat-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real-chat", Route: "direct", Auth: "device_secret",
			}},
		}},
	})
	t.Chdir(project)

	pass := []byte("master-pw")
	if err := pmdb.SaveCredentialsToProfile(&pmdb.CredentialStore{
		Keys: map[string]string{}, Profile: "default",
	}, pass, "default"); err != nil {
		t.Fatal(err)
	}
	loaded, err := pmdb.LoadCredentialsProfile(pass, "default")
	if err != nil || loaded == nil {
		t.Fatalf("load profile: %v", err)
	}
	loaded.UnlockSession(pass)
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(loaded)
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	a := New()
	a.ReloadAI()
	if a.AI() != nil {
		t.Fatal("AI client unexpectedly enabled without the provider credential")
	}

	// Simulate another process (e.g. gateway setup/token set) updating the
	// encrypted profile. The in-memory store pointer stays the same.
	fresh := &pmdb.CredentialStore{Keys: map[string]string{"cloud": "provider-key"}, Profile: "default"}
	if err := pmdb.SaveCredentialsToProfile(fresh, pass, "default"); err != nil {
		t.Fatal(err)
	}
	client := a.AI()
	if client == nil || !client.Enabled() {
		t.Fatal("AI() stayed stale after the credential profile changed on disk")
	}
	if _, err := client.Summarize("hello", "summarize"); err != nil {
		t.Fatalf("Summarize after credential refresh: %v", err)
	}
	if auth != "Bearer provider-key" {
		t.Fatalf("auth = %q, want refreshed provider key", auth)
	}

	// Locking the credential session must also disable a previously cached
	// client rather than leaving it callable.
	pmdb.Lock()
	if a.AI() != nil {
		t.Fatal("AI() returned a cached client after credentials were locked")
	}
}

// If the encrypted profile cannot be reloaded with the current session
// password (for example after a password change or transient read failure),
// AI() must fail closed rather than keeping the old provider key cached under
// the new file digest.
func TestAppAIFailsClosedWhenCredentialReloadFails(t *testing.T) {
	home := setupAppAITest(t)
	provider := newChatTestServer(t, "ok", nil)
	project := filepath.Join(home, "reload-failure")
	writeProjectAI(t, project, `{"ai_chat_model":"chat-v"}`)
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "chat-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real-chat", Route: "direct", Auth: "device_secret",
			}},
		}},
	})
	t.Chdir(project)

	pass := []byte("master-pw")
	if err := pmdb.SaveCredentialsToProfile(&pmdb.CredentialStore{
		Keys: map[string]string{"cloud": "provider-key"}, Profile: "default",
	}, pass, "default"); err != nil {
		t.Fatal(err)
	}
	loaded, err := pmdb.LoadCredentialsProfile(pass, "default")
	if err != nil || loaded == nil {
		t.Fatalf("load profile: %v", err)
	}
	loaded.UnlockSession(pass)
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(loaded)
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	a := New()
	if client := a.AI(); client == nil || !client.Enabled() {
		t.Fatal("initial AI client not resolved")
	}

	// Simulate an out-of-band password change the in-memory session cannot
	// decrypt. Keeping the old client would silently continue using the old
	// provider key under a new file digest.
	if err := pmdb.SaveCredentialsToProfile(&pmdb.CredentialStore{
		Keys: map[string]string{"cloud": "new-key"}, Profile: "default",
	}, []byte("different-pw"), "default"); err != nil {
		t.Fatal(err)
	}
	if client := a.AI(); client != nil {
		t.Fatal("AI() returned stale client after credential reload failure")
	}
	if client := a.AI(); client != nil {
		t.Fatal("AI() cached a failure result instead of remaining fail-closed")
	}

	// Rewriting the profile with the session password recovers without restart.
	if err := pmdb.SaveCredentialsToProfile(&pmdb.CredentialStore{
		Keys: map[string]string{"cloud": "provider-key"}, Profile: "default",
	}, pass, "default"); err != nil {
		t.Fatal(err)
	}
	if client := a.AI(); client == nil || !client.Enabled() {
		t.Fatal("AI() did not recover after credential reload became possible again")
	}
}

// Background summarization is a separate long-lived entry point. Removing a
// provider credential from disk must disable it just like App.AI(), instead
// of continuing with the old in-memory credential store.
func TestSummarizerForRefreshesCredentialStore(t *testing.T) {
	home := setupAppAITest(t)
	var calls atomic.Int32
	provider := newChatTestServer(t, "summary", func(*http.Request, map[string]any) {
		calls.Add(1)
	})
	project := filepath.Join(home, "summarizer-refresh")
	writeProjectAI(t, project, `{"ai_chat_model":"chat-v"}`)
	saveTestModelRegistry(t, &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: provider.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "chat-v",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "real-chat", Route: "direct", Auth: "device_secret",
			}},
		}},
	})

	pass := []byte("master-pw")
	if err := pmdb.SaveCredentialsToProfile(&pmdb.CredentialStore{
		Keys: map[string]string{"cloud": "provider-key"}, Profile: "default",
	}, pass, "default"); err != nil {
		t.Fatal(err)
	}
	loaded, err := pmdb.LoadCredentialsProfile(pass, "default")
	if err != nil || loaded == nil {
		t.Fatalf("load profile: %v", err)
	}
	loaded.UnlockSession(pass)
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(loaded)
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	a := New()
	if s := a.SummarizerFor(project); s == nil {
		t.Fatal("summarizer unavailable with configured credential")
	}

	// Remove the provider key from disk while the in-memory store still has
	// the old key. SummarizerFor must refresh and fail closed.
	if err := pmdb.SaveCredentialsToProfile(&pmdb.CredentialStore{
		Keys: map[string]string{}, Profile: "default",
	}, pass, "default"); err != nil {
		t.Fatal(err)
	}
	if s := a.SummarizerFor(project); s != nil {
		t.Fatal("SummarizerFor used a stale credential after the profile changed on disk")
	}
}

// Silence unused-import error if db ends up unused in a future edit.
var _ = pmdb.Config{}
