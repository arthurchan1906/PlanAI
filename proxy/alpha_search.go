package proxy

import (
	"bytes"
	"io"
	"net/http"
	"strings"
)

// Alpha is a separate, billable Codex request. Do not inject project context,
// capture search bodies or forward unrelated client credentials.
func handleAlphaSearch(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST required", 405)
		return
	}
	model := loadCurrentModel("codex")
	if model == "" {
		model = peekModel(body)
	}
	var route *Route
	router := loadCfg().router
	if router != nil && model != "" && router.ShouldPassthroughResponses(model) {
		var rerr error
		route, rerr = router.Resolve(model, "responses")
		if rerr != nil {
			http.Error(w, rerr.Error(), upstreamErrorStatus(rerr))
			return
		}
	} else if router != nil && router.IsActive() && model != "" {
		// Surface explicit-route fail-closed errors (gateway/locked) instead of
		// silently treating the model as unrouted.
		if rt, rerr := router.Resolve(model, "responses"); rerr != nil {
			http.Error(w, rerr.Error(), upstreamErrorStatus(rerr))
			return
		} else if rt != nil && rt.Gateway {
			http.Error(w, "alpha search is not supported for gateway-routed models", http.StatusServiceUnavailable)
			return
		}
	}
	if route == nil || DeepSeekCodexModel(route.RealModel) == nil {
		http.Error(w, "Alpha Search requires a DeepSeek Responses route", 400)
		return
	}
	target := strings.TrimRight(route.BaseURL, "/") + "/alpha/search"
	req, err := http.NewRequestWithContext(r.Context(), "POST", target, bytes.NewReader(replaceModelInBody(body, route.RealModel)))
	if err != nil {
		http.Error(w, "invalid Alpha Search endpoint", 502)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if route.Auth != "none" {
		if route.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+route.APIKey)
		} else if auth := r.Header.Get("Authorization"); auth != "" {
			req.Header.Set("Authorization", auth)
		}
	}
	resp, err := upstreamClientFor(route).Do(req)
	if err != nil {
		http.Error(w, "Alpha Search upstream unavailable", 502)
		return
	}
	defer resp.Body.Close()
	for _, k := range []string{"Content-Type", "Retry-After", "X-Request-Id"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}
