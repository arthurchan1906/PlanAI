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

func testProxyRouter(t *testing.T, reg *pmdb.ModelRegistry) (*ModelRouter, func()) {
	t.Helper()
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	prev := loadCfg()
	prevStore := pmdb.GetCredentialStore()
	stopped := &atomic.Bool{}
	storeCfg(&proxyCfg{router: &ModelRouter{registry: reg}})
	return &ModelRouter{registry: reg}, func() {
		stopped.Store(true)
		storeCfg(prev)
		pmdb.SetCredentialStore(prevStore)
	}
}

// A gateway route must fail closed with 503 instead of being sent to the
// global upstream (and must not leak inbound credentials there).
func TestExplicitGatewayRouteFailsClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"id":"x","choices":[]}`)
	}))
	defer upstream.Close()

	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:         "cloud",
			OpenAIURL:    upstream.URL,
			ResponsesURL: upstream.URL,
			AnthropicURL: upstream.URL,
		}},
		Models: []pmdb.VirtualModel{{
			ID: "managed",
			Routes: []pmdb.ModelRoute{{
				Provider:       "cloud",
				ModelOpenAI:    "m",
				ModelResponses: "deepseek-v4-flash",
				ModelAnthropic: "m",
				Route:          "gateway",
				Auth:           "device_session",
			}},
		}},
	}
	_, cleanup := testProxyRouter(t, reg)
	defer cleanup()
	storeCfg(&proxyCfg{
		upstreamURL:          upstream.URL,
		upstreamAnthropicURL: upstream.URL,
		router:               &ModelRouter{registry: reg},
	})

	// OpenAI-compatible passthrough.
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"managed","messages":[]}`))
	req.Header.Set("Authorization", "Bearer placeholder")
	rec := httptest.NewRecorder()
	handleOpenAIChatPassthrough(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "gateway") {
		t.Fatalf("openai gateway fallback: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Anthropic passthrough.
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"managed","messages":[]}`))
	rec = httptest.NewRecorder()
	handleAnthropicPassthrough(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "gateway") {
		t.Fatalf("anthropic gateway fallback: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Responses passthrough.
	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"managed","input":"hi"}`))
	rec = httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "gateway") {
		t.Fatalf("responses gateway fallback: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Alpha search.
	req = httptest.NewRequest("POST", "/alpha/search", strings.NewReader(`{"model":"managed","input":"hi"}`))
	rec = httptest.NewRecorder()
	handleAlphaSearch(rec, req, []byte(`{"model":"managed","input":"hi"}`))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "gateway") {
		t.Fatalf("alpha gateway fallback: code=%d body=%s", rec.Code, rec.Body.String())
	}

	if hits.Load() != 0 {
		t.Fatalf("gateway route fell back to global upstream %d times", hits.Load())
	}
}

// A local/direct device_secret route whose credential is locked must fail
// closed instead of silently using the global upstream.
func TestLockedDeviceSecretRouteFailsClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"id":"x","choices":[]}`)
	}))
	defer upstream.Close()

	reg := &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "local-llm", OpenAIURL: upstream.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "local-secret",
			Routes: []pmdb.ModelRoute{{
				Provider: "local-llm", ModelOpenAI: "qwen", Route: "local", Auth: "device_secret",
			}},
		}},
	}
	_, cleanup := testProxyRouter(t, reg)
	defer cleanup()
	pmdb.SetCredentialStore(nil)
	storeCfg(&proxyCfg{upstreamURL: upstream.URL, router: &ModelRouter{registry: reg}})

	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"local-secret","messages":[]}`))
	req.Header.Set("Authorization", "Bearer local")
	rec := httptest.NewRecorder()
	handleOpenAIChatPassthrough(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "locked or missing") {
		t.Fatalf("locked device_secret: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("locked device_secret fell back to global upstream %d times", hits.Load())
	}
}

func TestAuthNonePassthroughStripsInboundCredentials(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	var seenHeaders []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := http.Header{}
		for _, k := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Cookie"} {
			if v := r.Header.Get(k); v != "" {
				h.Set(k, v)
			}
		}
		seenHeaders = append(seenHeaders, h)
		switch r.URL.Path {
		case "/responses":
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"},\"usage\":{}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"r","object":"response","status":"completed","output":[],"usage":{}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","content":[],"usage":{}}`)
		}
	}))
	defer upstream.Close()

	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:         "local-llm",
			OpenAIURL:    upstream.URL,
			ResponsesURL: upstream.URL,
			AnthropicURL: upstream.URL,
		}},
		Models: []pmdb.VirtualModel{{
			ID: "local-none",
			Routes: []pmdb.ModelRoute{{
				Provider:       "local-llm",
				ModelOpenAI:    "qwen",
				ModelResponses: "deepseek-v4-flash",
				ModelAnthropic: "qwen",
				Route:          "local",
				Auth:           "none",
			}},
		}},
	}
	_, cleanup := testProxyRouter(t, reg)
	defer cleanup()
	storeCfg(&proxyCfg{
		upstreamURL:          "http://127.0.0.1:1/v1",
		upstreamAnthropicURL: "http://127.0.0.1:1",
		router:               &ModelRouter{registry: reg},
	})

	setLeakHeaders := func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer local")
		req.Header.Set("X-Api-Key", "local")
		req.Header.Set("X-Goog-Api-Key", "agent-key")
		req.Header.Set("Cookie", "session=secret")
	}

	// Responses passthrough (non-stream).
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"local-none","input":"hi"}`))
	setLeakHeaders(req)
	rec := httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("responses non-stream status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Responses passthrough (stream).
	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"local-none","input":"hi","stream":true}`))
	setLeakHeaders(req)
	rec = httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("responses stream status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Anthropic passthrough.
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"local-none","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	setLeakHeaders(req)
	rec = httptest.NewRecorder()
	handleAnthropicPassthrough(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("anthropic passthrough status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Alpha search.
	req = httptest.NewRequest("POST", "/alpha/search", strings.NewReader(`{"model":"local-none","input":"hi"}`))
	setLeakHeaders(req)
	rec = httptest.NewRecorder()
	handleAlphaSearch(rec, req, []byte(`{"model":"local-none","input":"hi"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("alpha search status=%d body=%s", rec.Code, rec.Body.String())
	}

	if len(seenHeaders) != 4 {
		t.Fatalf("upstream saw %d requests, want 4", len(seenHeaders))
	}
	for i, h := range seenHeaders {
		for _, k := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Cookie"} {
			if v := h.Get(k); v != "" {
				t.Fatalf("request %d leaked inbound %s=%q", i, k, v)
			}
		}
	}
}
