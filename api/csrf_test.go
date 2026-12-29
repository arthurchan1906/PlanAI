package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowMutationOrigin(t *testing.T) {
	mk := func(method, origin, sfs, csrf string) *http.Request {
		req := httptest.NewRequest(method, "http://127.0.0.1:8720/pmai/sync/disable", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		if csrf != "" {
			req.Header.Set("X-AIPM-CSRF", csrf)
		}
		return req
	}
	// Same-origin browser request → allowed.
	if !allowMutationOrigin(mk("POST", "http://127.0.0.1:8720", "same-origin", "")) {
		t.Fatal("same-origin request rejected")
	}
	// Public website → rejected (Origin non-loopback + cross-site).
	if allowMutationOrigin(mk("POST", "https://evil.example", "cross-site", "")) {
		t.Fatal("cross-site public origin allowed")
	}
	// A different local origin (same-site, other port) → rejected without CSRF header.
	if allowMutationOrigin(mk("POST", "http://localhost:3000", "same-site", "")) {
		t.Fatal("same-site other origin allowed")
	}
	// Our own dev UI (vite proxy rewrites Host) proves itself with X-AIPM-CSRF.
	if !allowMutationOrigin(mk("POST", "http://localhost:5174", "same-origin", "1")) {
		t.Fatal("vite-style same-origin + CSRF header rejected")
	}
	// Non-browser clients (curl / tests / CLI) have no Origin → allowed.
	if !allowMutationOrigin(mk("POST", "", "", "")) {
		t.Fatal("non-browser request rejected")
	}
	if !allowMutationOrigin(mk("POST", "", "none", "")) {
		t.Fatal("user-initiated navigation rejected")
	}
}

func TestCSRFGuardBlocksSyncMutation(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	s := New(Deps{})
	req := httptest.NewRequest("POST", "/pmai/sync/disable", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site mutation status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}

	// GET is not blocked by the mutation guard (handler may 500 without a DB,
	// but must never be 403 from the CSRF guard).
	get := httptest.NewRequest("GET", "/pmai/sync/status", nil)
	get.Header.Set("Origin", "https://evil.example")
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, get)
	if rec2.Code == http.StatusForbidden {
		t.Fatalf("GET must not be rejected by the mutation guard")
	}
}
