package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	pmdb "aipmc/db"
)

func hostReq(t *testing.T, method, host, origin, referer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+host+"/pmai/config", nil)
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	rec := httptest.NewRecorder()
	New(Deps{}).ServeHTTP(rec, req)
	return rec
}

func TestServerRejectsDNSRebindingHostAndCrossOrigin(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	for _, host := range []string{"localhost:8720", "127.0.0.1:8720", "[::1]:8720"} {
		if rec := hostReq(t, http.MethodGet, host, "", ""); rec.Code == http.StatusForbidden {
			t.Fatalf("local host %q rejected: %s", host, rec.Body.String())
		}
	}
	for _, host := range []string{"evil.example:8720", "rebind.attacker.test:8720"} {
		if rec := hostReq(t, http.MethodGet, host, "", ""); rec.Code != http.StatusForbidden {
			t.Fatalf("host %q = %d, want 403", host, rec.Code)
		}
	}
	if rec := hostReq(t, http.MethodGet, "127.0.0.1:8720", "https://evil.example", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("evil Origin GET = %d, want 403", rec.Code)
	}
	if rec := hostReq(t, http.MethodGet, "127.0.0.1:8720", "", "https://evil.example/x"); rec.Code != http.StatusForbidden {
		t.Fatalf("evil Referer GET = %d, want 403", rec.Code)
	}
	if rec := hostReq(t, http.MethodGet, "127.0.0.1:8720", "http://localhost:5174", "http://localhost:5174/x"); rec.Code == http.StatusForbidden {
		t.Fatalf("local dev Origin/Referer rejected: %s", rec.Body.String())
	}
}

func TestServerAllowsConfiguredWebHost(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if err := pmdb.SaveConfig(pmdb.Config{WebHost: "192.168.1.20", WebPort: 8720}); err != nil {
		t.Fatal(err)
	}
	if rec := hostReq(t, http.MethodGet, "192.168.1.20:8720", "", ""); rec.Code == http.StatusForbidden {
		t.Fatalf("configured web_host rejected: %s", rec.Body.String())
	}
	if rec := hostReq(t, http.MethodGet, "192.168.1.21:8720", "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("unconfigured host = %d, want 403", rec.Code)
	}
}
