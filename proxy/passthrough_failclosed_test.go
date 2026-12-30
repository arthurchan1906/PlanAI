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

// Previously every unmatched /v1/* path was forwarded to the global upstream
// with all request headers, bypassing virtual-model routing and auth=none.
func TestUnknownV1PathsFailClosed(t *testing.T) {
	isolateUsage(t)
	var hits atomic.Int32
	var seenHeaders []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seenHeaders = append(seenHeaders, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m","object":"model","owned_by":"local"}]}`)
	}))
	defer upstream.Close()

	h := NewHandler(Options{UpstreamURL: upstream.URL + "/v1"})
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/embeddings", `{"model":"managed","input":"x"}`},
		{http.MethodPost, "/v1/messages/count_tokens", `{"model":"managed","messages":[]}`},
		{http.MethodPost, "/v1/audio/transcriptions", `{}`},
		{http.MethodPost, "/v1/batches", `{}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer placeholder")
		req.Header.Set("X-Api-Key", "placeholder")
		req.Header.Set("X-Goog-Api-Key", "placeholder")
		req.Header.Set("Cookie", "session=secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d %s, want fail-closed 404/403", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(strings.ToLower(rec.Body.String()), "unsupported") {
			t.Fatalf("%s %s body = %s, want clear unsupported-path error", tc.method, tc.path, rec.Body.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("unmatched paths reached upstream %d times", hits.Load())
	}

	// The explicitly supported /v1/models route still works and must not
	// forward arbitrary inbound headers (Cookie / custom) to the upstream.
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer local")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Custom", "not-forwarded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d %s", rec.Code, rec.Body.String())
	}
	if hits.Load() != 1 || len(seenHeaders) != 1 {
		t.Fatalf("upstream hits = %d headers=%d, want 1", hits.Load(), len(seenHeaders))
	}
	if got := seenHeaders[0].Get("Authorization"); got != "Bearer local" {
		t.Fatalf("upstream Authorization = %q, want Bearer local", got)
	}
	if seenHeaders[0].Get("Cookie") != "" || seenHeaders[0].Get("X-Custom") != "" {
		t.Fatalf("models list forwarded non-auth headers blindly: %v", seenHeaders[0])
	}
}

func TestExplicitSupportedRouteStillStripsAuthNone(t *testing.T) {
	isolateUsage(t)
	t.Setenv("PMAI_HOME", t.TempDir())
	var gotHeaders []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = append(gotHeaders, r.Header.Clone())
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:      "local-llm",
			OpenAIURL: upstream.URL,
		}},
		Models: []pmdb.VirtualModel{{
			ID: "local-none",
			Routes: []pmdb.ModelRoute{{
				Provider: "local-llm", ModelOpenAI: "qwen", Route: "local", Auth: "none",
			}},
		}},
	}
	_, cleanup := testProxyRouter(t, reg)
	defer cleanup()
	storeCfg(&proxyCfg{upstreamURL: "http://127.0.0.1:1/v1", router: &ModelRouter{registry: reg}})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"local-none","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer placeholder")
	req.Header.Set("X-Api-Key", "placeholder")
	req.Header.Set("X-Goog-Api-Key", "agent-key")
	req.Header.Set("Cookie", "session=secret")
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("supported route status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(gotHeaders) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(gotHeaders))
	}
	for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Cookie"} {
		if v := gotHeaders[0].Get(h); v != "" {
			t.Fatalf("auth=none route leaked %s=%q", h, v)
		}
	}
}
