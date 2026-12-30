package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Regression: state-changing /__proxy/* endpoints must require the proxy token.
// Previously any local process or cross-origin page could POST /__proxy/reload
// or /__proxy/capture/clear without credentials (Claude review).
func TestRequireProxyToken(t *testing.T) {
	old := proxyToken
	proxyToken = "aipmc-test-token"
	defer func() { proxyToken = old }()

	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	h := requireProxyToken(ok)

	// no token -> 401
	req := httptest.NewRequest(http.MethodPost, "/__proxy/capture/clear", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: got %d, want 401", rec.Code)
	}

	// wrong token -> 401
	req = httptest.NewRequest(http.MethodPost, "/__proxy/capture/clear?token=wrong", nil)
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d, want 401", rec.Code)
	}

	// correct query token -> pass
	req = httptest.NewRequest(http.MethodPost, "/__proxy/capture/clear?token="+proxyToken, nil)
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct query token: got %d, want 200", rec.Code)
	}

	// correct Bearer token -> pass
	req = httptest.NewRequest(http.MethodPost, "/__proxy/reload", nil)
	req.Header.Set("Authorization", "Bearer "+proxyToken)
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct bearer token: got %d, want 200", rec.Code)
	}
}

// Regression: captured request headers must not leak credentials into the
// inspect/capture log.
func TestCopyHeadersSanitizesCredentials(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer secret123")
	req.Header.Set("X-Goog-Api-Key", "googkey")
	req.Header.Set("X-Api-Key", "apikey")
	req.Header.Set("Cookie", "session=abc")
	req.Header.Set("X-Custom", "visible")

	h := copyHeaders(req)
	for _, k := range []string{"Authorization", "X-Goog-Api-Key", "X-Api-Key", "Cookie"} {
		if v := h[k]; v != "***" {
			t.Fatalf("%s: got %q, want ***", k, v)
		}
	}
	if v := h["X-Custom"]; v != "visible" {
		t.Fatalf("X-Custom: got %q, want visible", v)
	}
}

// Every /__proxy/* endpoint (reads include captured prompts) must require the
// local proxy token, not just the state-changing ones.
func TestAllProxyEndpointsRequireToken(t *testing.T) {
	old := proxyToken
	proxyToken = "aipmc-test-token"
	defer func() { proxyToken = old }()

	h := NewHandler(Options{})
	paths := []string{
		"/__proxy/status", "/__proxy/traffic", "/__proxy/capture",
		"/__proxy/inspect", "/__proxy/tokens", "/__proxy/models/reload",
	}
	for _, p := range paths {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without token: got %d, want 401", p, rec.Code)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p+"?token="+proxyToken, nil))
		if rec.Code == http.StatusUnauthorized {
			t.Fatalf("%s with token: got 401", p)
		}
	}
}

// The management token is shared across processes via ~/.aipmc/proxy.token
// (0600), so serve / standalone proxy / API forwarders agree on one value.
func TestLocalTokenSharedFile(t *testing.T) {
	old := proxyToken
	proxyToken = ""
	defer func() { proxyToken = old }()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_PROXY_TOKEN", "")

	tok := LocalToken()
	if !strings.HasPrefix(tok, "aipmc-") || len(tok) < 12 {
		t.Fatalf("LocalToken = %q", tok)
	}
	path := filepath.Join(home, ".aipmc", "proxy.token")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if strings.TrimSpace(string(b)) != tok {
		t.Fatalf("file token %q != %q", strings.TrimSpace(string(b)), tok)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Fatalf("token file perm = %o, want 600", perm)
	}
	if again := LocalToken(); again != tok {
		t.Fatalf("LocalToken not stable: %q vs %q", again, tok)
	}
	// Environment token overrides are intentionally not supported; the shared
	// 0600 file is the single source of truth.
	t.Setenv("AIPMC_PROXY_TOKEN", "env-token-override")
	if got := LocalToken(); got != tok {
		t.Fatalf("env must not override LocalToken: got %q want %q", got, tok)
	}
}
