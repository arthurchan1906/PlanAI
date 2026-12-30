package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aipmc/proxy"
)

func TestProxyInspectURLHasNoTokenAndSetsSessionCookie(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PMAI_HOME", t.TempDir())

	s := New(Deps{})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8720/pmai/proxy-inspect", nil)
	req.Header.Set("X-AIPM-CSRF", "1")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy-inspect = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if resp.URL != "http://127.0.0.1:19530/__proxy/inspect" {
		t.Fatalf("url = %q, want clean loopback URL", resp.URL)
	}
	tok := proxy.LocalToken()
	if tok == "" {
		t.Fatal("LocalToken empty")
	}
	for _, banned := range []string{"token", tok, "?"} {
		if strings.Contains(resp.URL, banned) {
			t.Fatalf("url leaked %q: %s", banned, resp.URL)
		}
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "aipmc_proxy_inspect" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("inspect session cookie not set")
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/__proxy/" {
		t.Fatalf("inspect cookie = %+v", cookie)
	}
	if cookie.Value == "" || cookie.Value == tok {
		t.Fatalf("inspect cookie value must be a derived session value, got %q", cookie.Value)
	}

	// The cookie authenticates the actual proxy inspector page.
	h := proxy.NewHandler(proxy.Options{})
	pageReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19530/__proxy/inspect", nil)
	pageReq.Host = "127.0.0.1:19530"
	pageReq.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	pageReq.Header.Set("Sec-Fetch-Site", "same-site")
	pageReq.Header.Set("Referer", "http://127.0.0.1:8720/")
	pageRec := httptest.NewRecorder()
	h.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("proxied inspect page = %d: %s", pageRec.Code, pageRec.Body.String())
	}
	if strings.Contains(pageRec.Body.String(), tok) {
		t.Fatal("inspect page body contains management token")
	}
	if pageRec.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("inspect page missing CSP")
	}

	// Without the cookie the page stays protected.
	pageReq2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19530/__proxy/inspect", nil)
	pageRec2 := httptest.NewRecorder()
	h.ServeHTTP(pageRec2, pageReq2)
	if pageRec2.Code != http.StatusUnauthorized {
		t.Fatalf("inspect page without token/cookie = %d, want 401", pageRec2.Code)
	}
}

func TestProxyInspectUsesLocalhostHostAndRejectsCrossOrigin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PMAI_HOME", t.TempDir())
	s := New(Deps{})

	req := httptest.NewRequest(http.MethodGet, "http://localhost:8720/pmai/proxy-inspect", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("localhost proxy-inspect = %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.URL != "http://localhost:19530/__proxy/inspect" {
		t.Fatalf("localhost url = %q", resp.URL)
	}

	bad := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8720/pmai/proxy-inspect", nil)
	bad.Header.Set("Origin", "https://evil.example")
	badRec := httptest.NewRecorder()
	s.ServeHTTP(badRec, bad)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin proxy-inspect = %d, want 403", badRec.Code)
	}
	if len(badRec.Result().Cookies()) != 0 {
		t.Fatalf("cross-origin request received cookies: %v", badRec.Result().Cookies())
	}
}
