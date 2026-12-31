package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	pmdb "aipmc/db"
)

func localRouteTestRegistry(baseURL string) *pmdb.ModelRegistry {
	return &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "local-llm", OpenAIURL: baseURL, AnthropicURL: baseURL, ResponsesURL: baseURL}},
		Models: []pmdb.VirtualModel{{
			ID: "local-small",
			Routes: []pmdb.ModelRoute{{
				Provider:       "local-llm",
				ModelOpenAI:    "qwen",
				ModelAnthropic: "qwen",
				ModelResponses: "qwen",
				Route:          "local",
				Auth:           "none",
			}},
		}},
	}
}

// useLocalRouteTestCfg installs a router without calling Validate so tests can
// exercise the runtime fail-closed guard even when models.json is invalid.
func useLocalRouteTestCfg(t *testing.T, reg *pmdb.ModelRegistry) {
	t.Helper()
	prev := loadCfg()
	prevStore := pmdb.GetCredentialStore()
	storeCfg(&proxyCfg{
		upstreamURL:          "http://127.0.0.1:1/v1",
		upstreamAnthropicURL: "http://127.0.0.1:1",
		router:               &ModelRouter{registry: reg},
	})
	t.Cleanup(func() {
		storeCfg(prev)
		pmdb.SetCredentialStore(prevStore)
	})
}

// A local route whose provider URL is not loopback must fail closed at
// resolve time (defense in depth for unvalidated/hand-edited models.json).
func TestResolveLocalNonLoopbackFailsClosed(t *testing.T) {
	reg := localRouteTestRegistry("http://192.0.2.10:9/v1")
	if err := reg.Validate(); err == nil {
		t.Fatal("test setup: Validate should reject a non-loopback local route")
	}
	rt, err := (&ModelRouter{registry: reg}).Resolve("local-small", "openai")
	if err == nil || rt != nil {
		t.Fatalf("Resolve = %+v, %v; want RouteUnavailableError", rt, err)
	}
	if _, ok := err.(*RouteUnavailableError); !ok {
		t.Fatalf("want RouteUnavailableError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("error should mention loopback: %v", err)
	}
}

func TestLocalUpstreamClientDisablesProxyAndRedirects(t *testing.T) {
	tr, ok := localUpstreamHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("local client transport is %T, want *http.Transport", localUpstreamHTTPClient.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("local route client must not use a system HTTP proxy")
	}
	if localUpstreamHTTPClient.CheckRedirect == nil {
		t.Fatal("local route client must not follow redirects")
	}
	if upstreamHTTPClient == localUpstreamHTTPClient {
		t.Fatal("local route client must be distinct from the shared upstream client")
	}
}

// A local model endpoint must not be able to bounce a request to another host
// (redirect): covered across the OpenAI, Anthropic and Responses paths.
func TestLocalRouteBlocksRedirects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"redirected","choices":[{"message":{"role":"assistant","content":"remote"}}]}`)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	reg := localRouteTestRegistry(redirector.URL)
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	useLocalRouteTestCfg(t, reg)

	// OpenAI chat passthrough.
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"local-small","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	handleOpenAIChatPassthrough(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "redirect") {
		t.Fatalf("openai redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// OpenAI chat passthrough (stream).
	req = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"local-small","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec = httptest.NewRecorder()
	handleOpenAIChatPassthrough(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "redirect") {
		t.Fatalf("openai stream redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Anthropic passthrough.
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"local-small","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	rec = httptest.NewRecorder()
	handleAnthropicPassthrough(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "redirect") {
		t.Fatalf("anthropic redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Responses passthrough (non-stream and stream).
	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"local-small","input":"hi"}`))
	rec = httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "redirect") {
		t.Fatalf("responses redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"local-small","input":"hi","stream":true}`))
	rec = httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "redirect") {
		t.Fatalf("responses stream redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}

	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("local route followed redirect: target hit %d times", hits)
	}
}

// Direct (non-local) routes keep following redirects as before: the redirect
// guard is scoped to explicit local routes.
func TestDirectRouteStillFollowsRedirects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"ok","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{}}`)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	reg := &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: redirector.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "cloud-big",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "m", Route: "direct", Auth: "device_secret",
			}},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	prevStore := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{"cloud": "sk-cloud"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })
	useLocalRouteTestCfg(t, reg)

	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"cloud-big","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	handleOpenAIChatPassthrough(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("direct route redirect: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if targetHits.Load() == 0 {
		t.Fatal("direct route should still follow upstream redirects")
	}
}
