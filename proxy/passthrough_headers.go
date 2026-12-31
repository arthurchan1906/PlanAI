package proxy

import "net/http"

// passthroughAllowedHeaders lists the inbound headers copied to a protocol
// passthrough upstream when the route is managed (explicit route/auth or a
// route-resolved key). Everything else — Authorization, API keys, cookies,
// custom auth headers — is rebuilt by the caller or dropped, so arbitrary
// inbound headers never reach the upstream (design §13 step 5: 出站请求使用
// 协议允许的字段重新构造).
var passthroughAllowedHeaders = []string{
	"Content-Type",
	"Accept",
	"Anthropic-Version",
	"Anthropic-Beta",
	"OpenAI-Beta",
	"OpenAI-Organization",
	"OpenAI-Project",
	"Session_id",
}

// buildPassthroughHeaders builds an outbound header set from the protocol
// allowlist only. Accept-Encoding is forced to identity so SSE capture and
// usage parsing see plaintext.
func buildPassthroughHeaders(r *http.Request) http.Header {
	h := make(http.Header)
	for _, k := range passthroughAllowedHeaders {
		if v := r.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/json")
	}
	h.Set("Accept-Encoding", "identity")
	return h
}

// passthroughHeadersForRoute returns the outbound header set for a native
// passthrough request. Managed routes (explicit route/auth or a route-resolved
// key) rebuild headers from the protocol allowlist; legacy / user-managed-key
// paths keep cloning inbound headers as before.
func passthroughHeadersForRoute(r *http.Request, route *Route, apiKey string) http.Header {
	if route != nil && (route.Auth != "" || apiKey != "") {
		return buildPassthroughHeaders(r)
	}
	h := r.Header.Clone()
	h.Set("Accept-Encoding", "identity")
	return h
}
