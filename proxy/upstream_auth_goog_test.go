package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCopyUpstreamHeadersPreservesInboundGoogKey(t *testing.T) {
	src := http.Header{}
	src.Set("X-Goog-Api-Key", "gemini-agent-key")
	src.Set("Cookie", "session=secret")
	src.Set("X-Custom", "not-forwarded")

	dst := http.Header{}
	copyUpstreamHeadersWithAuth(dst, src, "gemini-agent-key", false, false)
	if got := dst.Get("X-Goog-Api-Key"); got != "gemini-agent-key" {
		t.Fatalf("X-Goog-Api-Key = %q, want gemini-agent-key", got)
	}
	if got := dst.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q, want empty (key must stay in x-goog-api-key)", got)
	}
	if dst.Get("Cookie") != "" || dst.Get("X-Custom") != "" {
		t.Fatalf("non-auth headers forwarded blindly: %v", dst)
	}

	// Route-resolved keys keep the existing Authorization + X-Api-Key
	// behavior and must not leak the route key into X-Goog-Api-Key.
	dstRoute := http.Header{}
	copyUpstreamHeadersWithAuth(dstRoute, src, "route-key", false, true)
	if dstRoute.Get("Authorization") != "Bearer route-key" || dstRoute.Get("X-Api-Key") != "route-key" {
		t.Fatalf("route key not applied to existing headers: %v", dstRoute)
	}
	if dstRoute.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("route key leaked into X-Goog-Api-Key: %v", dstRoute)
	}

	// auth=none still strips the inbound Gemini key.
	dstNone := http.Header{}
	copyUpstreamHeadersWithAuth(dstNone, src, "route-key", true, true)
	if dstNone.Get("X-Goog-Api-Key") != "" || dstNone.Get("Authorization") != "" || dstNone.Get("X-Api-Key") != "" {
		t.Fatalf("auth=none leaked auth headers: %v", dstNone)
	}
}

func TestUnifiedGeminiForwardsXGoogAPIKey(t *testing.T) {
	isolateUsage(t)
	t.Setenv("PMAI_HOME", t.TempDir())
	defer storeCfg(loadCfg())

	var gotHeader http.Header
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		gotPath = r.URL.Path
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	storeCfg(&proxyCfg{upstreamURL: upstream.URL + "/v1", startTime: time.Now()})
	req := httptest.NewRequest(http.MethodPost, "/v1/models/gemini-2.5-pro:generateContent",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req.Header.Set("X-Goog-Api-Key", "gemini-secret")
	req.Header.Set("Cookie", "session=secret")
	rec := httptest.NewRecorder()
	handler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("gemini unified status = %d: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want /v1/chat/completions", gotPath)
	}
	if got := gotHeader.Get("X-Goog-Api-Key"); got != "gemini-secret" {
		t.Fatalf("upstream X-Goog-Api-Key = %q, want gemini-secret", got)
	}
	if got := gotHeader.Get("Authorization"); got != "" {
		t.Fatalf("upstream Authorization = %q, want empty", got)
	}
	if got := gotHeader.Get("Cookie"); got != "" {
		t.Fatalf("upstream Cookie leaked: %q", got)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("gemini response not JSON: %v (%s)", err, rec.Body.String())
	}
}
