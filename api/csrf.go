package api

import (
	"net/http"
	"net/url"
	"strings"
)

func isSafeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// allowMutationOrigin guards /pmai/* mutations against cross-site request
// forgery:
//   - Fetch Metadata (modern browsers): Sec-Fetch-Site must be same-origin or
//     none (a user-initiated navigation); cross-site / same-site are rejected.
//   - Origin present: must be same-origin (host == request Host), or carry the
//     X-AIPM-CSRF: 1 header — a cross-origin page cannot add that header
//     without a CORS preflight, and preflight never allows it.
//   - No Origin (curl / CLI / tests): allowed.
//
// This blocks arbitrary websites (and other origins) from invoking
// /pmai/sync/* — e.g. `enable` would otherwise upload the entire local DB to
// an attacker-controlled server, `bind --discard-local` would replace the DB.
func allowMutationOrigin(r *http.Request) bool {
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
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
