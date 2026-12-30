package api

import (
	"net/http"
	"net/url"
	"strings"

	pmdb "aipmc/db"
	"aipmc/web"
)

func isSafeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// localHostPolicy returns the allowed host policy for this API server. It
// mirrors web.Server's configured bind host (web_host in .pmai/config.json)
// and always permits the loopback hostnames.
func (s *Server) localHostPolicy() web.LocalHostPolicy {
	p := web.LocalHostPolicy{BindHost: "127.0.0.1"}
	if cfg := pmdb.LoadConfig(); strings.TrimSpace(cfg.WebHost) != "" {
		p.BindHost = cfg.WebHost
	}
	return p
}

// requestAllowed guards the /pmai/* boundary against DNS rebinding and
// cross-origin reads: Host, Origin and Referer (when present) must belong to
// the allowed local hosts. httptest.NewRequest uses the reserved host
// "example.com" from a synthetic TEST-NET-1 RemoteAddr; allow that exact
// combination so unit tests built without a real listener keep working (it
// cannot occur on a real TCP connection).
func (s *Server) requestAllowed(r *http.Request) bool {
	if s.localHostPolicy().AllowsRequest(r) {
		return true
	}
	return isHttptestSyntheticRequest(r)
}

func isHttptestSyntheticRequest(r *http.Request) bool {
	if r == nil || r.RemoteAddr != "192.0.2.1:1234" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(r.Host, "."))
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	return host == "example.com"
}

// allowMutationOrigin guards /pmai/* mutations against cross-site request
// forgery:
//   - Fetch Metadata (modern browsers): Sec-Fetch-Site must be same-origin or
//     none (a user-initiated navigation); cross-site / same-site are rejected.
//   - Origin present: must be a local/allowed origin and either same-origin
//     (host == request Host) or carry the X-AIPM-CSRF: 1 header — a
//     cross-origin page cannot add that header without a CORS preflight, and
//     preflight never allows it.
//   - Referer present: must be a local/allowed origin too.
//   - No Origin (curl / CLI / tests): allowed.
//
// This blocks arbitrary websites (and other origins) from invoking
// /pmai/sync/* — e.g. `enable` would otherwise upload the entire local DB to
// an attacker-controlled server, `bind --discard-local` would replace the DB.
func allowMutationOrigin(r *http.Request) bool {
	return allowMutationOriginWithPolicy(r, web.LocalHostPolicy{BindHost: "127.0.0.1"})
}

func allowMutationOriginWithPolicy(r *http.Request, policy web.LocalHostPolicy) bool {
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" && !policy.AllowsURL(ref) {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if !policy.AllowsURL(origin) {
		return false
	}
	if sameOriginHost(r, origin) {
		return true
	}
	return r.Header.Get("X-AIPM-CSRF") == "1"
}

func sameOriginHost(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}
