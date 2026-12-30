package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func mkHostReq(host, origin, referer string) *http.Request {
	req := httptest.NewRequest("GET", "http://"+host+"/pmai/config", nil)
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	return req
}

func TestLocalHostPolicyAllowsLocalHostsAndRejectsRebinding(t *testing.T) {
	p := LocalHostPolicy{BindHost: "127.0.0.1", BindPort: 8720}
	for _, host := range []string{"localhost:8720", "127.0.0.1:8720", "[::1]:8720", "localhost", "127.0.0.1"} {
		if !p.AllowsRequest(mkHostReq(host, "", "")) {
			t.Fatalf("local host %q rejected", host)
		}
	}
	// DNS rebinding: attacker domain resolving to loopback.
	for _, host := range []string{"evil.example:8720", "rebind.attacker.test:8720", "localhost.evil.example:8720", "127.0.0.1:9999", "evil.example@127.0.0.1:8720"} {
		if p.AllowsRequest(mkHostReq(host, "", "")) {
			t.Fatalf("host %q allowed", host)
		}
	}
	// Origin / Referer must also be local/allowed.
	if p.AllowsRequest(mkHostReq("127.0.0.1:8720", "https://evil.example", "")) {
		t.Fatal("evil Origin allowed")
	}
	if p.AllowsRequest(mkHostReq("127.0.0.1:8720", "", "https://evil.example/page")) {
		t.Fatal("evil Referer allowed")
	}
	if !p.AllowsRequest(mkHostReq("127.0.0.1:8720", "http://localhost:5174", "http://localhost:5174/")) {
		t.Fatal("local dev Origin/Referer rejected")
	}
	if !p.AllowsRequest(mkHostReq("127.0.0.1:8720", "http://127.0.0.1:8720", "")) {
		t.Fatal("same-origin rejected")
	}
}

func TestLocalHostPolicyConfiguredBindHostAndBindAll(t *testing.T) {
	p := LocalHostPolicy{BindHost: "192.168.1.5", BindPort: 8720}
	if !p.AllowsRequest(mkHostReq("192.168.1.5:8720", "", "")) {
		t.Fatal("configured bind host rejected")
	}
	if p.AllowsRequest(mkHostReq("192.168.1.6:8720", "", "")) {
		t.Fatal("non-configured LAN host allowed")
	}
	if !p.AllowsRequest(mkHostReq("localhost:8720", "", "")) {
		t.Fatal("loopback rejected on configured bind host")
	}

	// Explicit wildcard bind preserves LAN hostname access.
	any := LocalHostPolicy{BindHost: "0.0.0.0", BindPort: 8720}
	if !any.AllowsRequest(mkHostReq("myhost.lan:8720", "", "")) {
		t.Fatal("bind-all hostname rejected")
	}
	if any.AllowsRequest(mkHostReq("myhost.lan:9999", "", "")) {
		t.Fatal("bind-all wrong port allowed")
	}
}

func TestServerRequestAllowedUsesBindPort(t *testing.T) {
	s := &Server{host: "127.0.0.1", port: 8720}
	if !s.requestAllowed(httptest.NewRequest("GET", "http://127.0.0.1:8720/health", nil)) {
		t.Fatal("valid local request rejected")
	}
	req := httptest.NewRequest("GET", "http://evil.example:8720/health", nil)
	if s.requestAllowed(req) {
		t.Fatal("DNS-rebinding Host allowed")
	}
}
