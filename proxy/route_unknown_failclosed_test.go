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

// When virtual routing is active, an unknown model id must never fall back to
// the legacy global upstream. Every protocol entry point must fail closed.
func TestUnknownVirtualModelFailsClosedAcrossProtocols(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"x","choices":[],"content":[],"usage":{}}`)
	}))
	defer upstream.Close()

	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{{
			Name:         "cloud",
			OpenAIURL:    upstream.URL,
			AnthropicURL: upstream.URL,
			ResponsesURL: upstream.URL,
		}},
		Models: []pmdb.VirtualModel{{
			ID: "known-model",
			Routes: []pmdb.ModelRoute{{
				Provider:       "cloud",
				ModelOpenAI:    "known",
				ModelAnthropic: "known",
				ModelResponses: "known",
			}},
		}},
	}
	_, cleanup := testProxyRouter(t, reg)
	defer cleanup()
	storeCfg(&proxyCfg{
		upstreamURL:          upstream.URL,
		upstreamAnthropicURL: upstream.URL,
		proxyModel:           "legacy-fallback",
		router:               &ModelRouter{registry: reg},
	})

	cases := []struct {
		name string
		call func() *httptest.ResponseRecorder
	}{
		{
			name: "openai-chat",
			call: func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"typo-model","messages":[]}`))
				req.Header.Set("Authorization", "Bearer placeholder")
				rec := httptest.NewRecorder()
				handleOpenAIChatPassthrough(rec, req)
				return rec
			},
		},
		{
			name: "anthropic",
			call: func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"typo-model","messages":[]}`))
				rec := httptest.NewRecorder()
				handleAnthropicPassthrough(rec, req)
				return rec
			},
		},
		{
			name: "responses",
			call: func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"typo-model","input":"hi"}`))
				rec := httptest.NewRecorder()
				handleResponsesPassthrough(rec, req, "")
				return rec
			},
		},
		{
			name: "alpha-search",
			call: func() *httptest.ResponseRecorder {
				body := []byte(`{"model":"typo-model","input":"hi"}`)
				req := httptest.NewRequest(http.MethodPost, "/alpha/search", strings.NewReader(string(body)))
				rec := httptest.NewRecorder()
				handleAlphaSearch(rec, req, body)
				return rec
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := tc.call()
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "not registered") &&
				!strings.Contains(rec.Body.String(), "no available route") {
				t.Fatalf("body = %s, want unknown-model diagnostic", rec.Body.String())
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("unknown model fell back to global upstream %d times", hits.Load())
	}
}
