package web

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCORSForAllowsProjectContextHeaderWithoutOrigin(t *testing.T) {
	rec := httptest.NewRecorder()
	CORSFor(rec, httptest.NewRequest("GET", "/pmai/web/planning", nil))
	if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-AIPM-Project") {
		t.Fatalf("Access-Control-Allow-Headers = %q, want X-AIPM-Project", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got == "*" {
		t.Fatalf("wildcard ACAO must not be emitted, got %q", got)
	}
}

func TestCORSForRejectsNonLoopbackOrigin(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("OPTIONS", "/pmai/web/planning", nil)
	req.Header.Set("Origin", "https://evil.example")
	CORSFor(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("non-loopback origin must not be allowed, ACAO = %q", got)
	}
}

func TestCORSForReflectsLoopbackOrigins(t *testing.T) {
	for _, origin := range []string{
		"http://127.0.0.1:8720",
		"http://localhost:5174",
		"http://[::1]:3000",
		"https://LOCALHOST:8443",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/pmai/web/planning", nil)
		req.Header.Set("Origin", origin)
		CORSFor(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Fatalf("origin %q: ACAO = %q, want reflected origin", origin, got)
		}
		if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
			t.Fatalf("origin %q: Vary = %q, want Origin", origin, got)
		}
	}
}
