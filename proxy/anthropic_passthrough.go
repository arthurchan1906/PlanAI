package proxy

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

// handleAnthropicPassthrough forwards Claude Code's Anthropic request directly
// to a DeepSeek Anthropic endpoint, bypassing the OpenAI translation pipeline.
// This preserves thinking/signature, tool_use input structure, budget_tokens
// granularity, and stop_reason semantics.
func handleAnthropicPassthrough(w http.ResponseWriter, r *http.Request) {
	// 1. Read original request body
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()

	// 2. currentModel override: when user has selected a model via Web UI/CLI,
	// replace the peeked model and body before routing.
	peekedModel := peekModel(body)
	if cm := loadCurrentModel("claude"); cm != "" {
		peekedModel = cm
		body = replaceModelInBody(body, cm)
	}

	// 3. Resolve virtual model routing, or use proxyModel fallback
	var route *Route
	if router := loadCfg().router; router != nil && router.IsActive() {
		var rerr error
		projectRoot := requestedProjectRoot(body, r.Header, requestSessionIDFromContext(r.Context()))
		route, rerr = router.ResolveStrictForProject(peekedModel, "anthropic", projectRoot)
		if rerr != nil {
			http.Error(w, rerr.Error(), upstreamErrorStatus(rerr))
			return
		}
	}
	if route != nil {
		body = replaceModelInBody(body, route.RealModel)
	} else if loadCfg().proxyModel != "" {
		body = replaceModelInBody(body, loadCfg().proxyModel)
	}

	// 4. Determine effective model name for capture/token recording
	var effectiveModelName string
	if route != nil {
		effectiveModelName = route.RealModel
	}
	if effectiveModelName == "" {
		effectiveModelName = loadCfg().proxyModel
	}
	if effectiveModelName == "" {
		effectiveModelName = peekedModel
	}

	// 5. Start capture recording
	if useDeepSeekPrefix(effectiveModelName) {
		body = deepSeekPrefix(body, "")
	}
	agent := "claude"
	body, stats := dedupeRequestBody(body, agent)
	sessionID := extractSessionID(body, r.Header)
	capID := startCapture(agent, r.Method, r.URL.Path, effectiveModelName, body, copyHeaders(r), nil, stats)
	startTime := time.Now()

	// 6. Build upstream request URL
	targetURL := loadCfg().upstreamAnthropicURL + "/v1/messages"
	apiKey := ""
	if route != nil {
		targetURL = strings.TrimRight(route.BaseURL, "/") + "/v1/messages"
		if route.APIKey != "" {
			apiKey = route.APIKey
		}
	}
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		finishCapture(capID, http.StatusInternalServerError, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// 7. Build outbound request headers. Managed routes (explicit route/auth
	// or a route-resolved key) rebuild headers from the protocol allowlist so
	// inbound credentials, cookies and custom auth headers never reach the
	// upstream. Legacy paths clone inbound headers unchanged (the user may
	// have set a real key directly in the agent's environment).
	// Accept-Encoding is forced to identity: Go's Transport only
	// auto-decompresses when it sets it itself, and forwarding Claude Code's
	// "gzip, deflate, br, zstd" makes upstream return zstd-compressed SSE so
	// capture and usage parsing see binary garbage.
	proxyReq.Header = passthroughHeadersForRoute(r, route, apiKey)
	if route != nil && route.Auth != "none" && apiKey != "" {
		proxyReq.Header.Set("X-Api-Key", apiKey)
		proxyReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	// 8. Send request to upstream
	resp, err := upstreamClientFor(route).Do(proxyReq)
	if err != nil {
		finishCapture(capID, http.StatusBadGateway, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// 9. Copy response headers to downstream (Claude Code needs Content-Type: text/event-stream)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// 10. Stream SSE lines directly to Claude Code, capturing for inspector
	flusher, _ := w.(http.Flusher)
	var captureBuf cappedBuffer
	captureBuf.limit = captureMaxEventsBytes
	feed := newSSELineFeed(true)
	tee := io.TeeReader(resp.Body, &captureBuf)
	buf := make([]byte, 4096)
	var totalBytes int
	for {
		n, err := tee.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			feed.write(buf[:n])
			totalBytes += n
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}

	// 11. Complete capture with actual response body (display may be
	// truncated); usage comes from the incremental parser, not the capture.
	usage := feed.result()
	finishCapture(capID, resp.StatusCode, time.Since(startTime), nil, captureBuf.String(), "")

	recordUsage(r, capID, agent, sessionID, effectiveModelName, startTime, usage)
}
