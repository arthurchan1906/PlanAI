package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// buildResponsesPassthrough 构造透传目标 URL（{baseURL}/responses）并替换 body 的 model 字段。
func buildResponsesPassthrough(baseURL, realModel string, body []byte) (string, []byte) {
	return strings.TrimRight(baseURL, "/") + "/responses", replaceModelInBody(body, realModel)
}

// handleResponsesPassthrough 把 Codex 的原生 Responses body 直接转发到
// provider 的 {ResponsesURL}/responses 端点，字节级 SSE 透传，不做协议翻译。
func handleResponsesPassthrough(w http.ResponseWriter, r *http.Request, block string) {
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()

	peekedModel := peekModel(body)
	if cm := loadCurrentModel("codex"); cm != "" {
		peekedModel = cm
		body = replaceModelInBody(body, cm)
	}

	var route *Route
	if router := loadCfg().router; router != nil && router.IsActive() {
		var rerr error
		projectRoot := requestedProjectRoot(body, r.Header, requestSessionIDFromContext(r.Context()))
		route, rerr = router.ResolveStrictForProject(peekedModel, "responses", projectRoot)
		if rerr != nil {
			http.Error(w, rerr.Error(), upstreamErrorStatus(rerr))
			return
		}
	}
	auth := ""
	if route != nil {
		auth = route.Auth
	}
	if route != nil {
		body = replaceModelInBody(body, route.RealModel)
	} else if loadCfg().proxyModel != "" {
		body = replaceModelInBody(body, loadCfg().proxyModel)
	}

	effectiveModelName := ""
	if route != nil {
		effectiveModelName = route.RealModel
	}
	if effectiveModelName == "" {
		effectiveModelName = loadCfg().proxyModel
	}
	if effectiveModelName == "" {
		effectiveModelName = peekedModel
	}

	if useDeepSeekPrefix(effectiveModelName) {
		body = deepSeekPrefix(body, block)
	} else if block != "" {
		body = injectCodex(body, block)
	}
	agent := "codex"
	body, stats := dedupeRequestBody(body, agent)
	sessionID := extractSessionID(body, r.Header)
	capID := startCapture(agent, r.Method, r.URL.Path, effectiveModelName, desktopCaptureBody(body), copyHeaders(r), nil, stats)
	startTime := time.Now()

	targetURL := loadCfg().upstreamURL + "/responses"
	apiKey := ""
	if route != nil {
		targetURL = strings.TrimRight(route.BaseURL, "/") + "/responses"
		if route.APIKey != "" {
			apiKey = route.APIKey
		}
	}

	var aliases codexToolAliases
	if route != nil && DeepSeekCodexModel(route.RealModel) != nil {
		body, aliases = prepareCodexTools(body)
	}

	if isStreamingResponses(body) {
		handleResponsesPassthroughStream(w, r, body, targetURL, apiKey, route, capID, effectiveModelName, startTime, agent, aliases)
		return
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), proxyNonStreamUpstreamTimeout)
	defer cancel()
	proxyReq, err := http.NewRequestWithContext(reqCtx, r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		finishCapture(capID, http.StatusInternalServerError, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Managed routes rebuild headers from the protocol allowlist (no inbound
	// credentials/cookies/custom auth headers leak); legacy paths clone as
	// before. Accept-Encoding is forced to identity (plaintext SSE).
	proxyReq.Header = passthroughHeadersForRoute(r, route, apiKey)
	if auth != "none" && apiKey != "" {
		proxyReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := upstreamClientFor(route).Do(proxyReq)
	if err != nil {
		finishCapture(capID, http.StatusBadGateway, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	respBody, rerr := io.ReadAll(io.LimitReader(resp.Body, proxyMaxResponseBytes+1))
	if rerr != nil || len(respBody) > proxyMaxResponseBytes {
		msg := "upstream response read failed"
		if rerr == nil {
			msg = "upstream response too large"
		}
		finishCapture(capID, http.StatusBadGateway, time.Since(startTime), nil, msg, "")
		http.Error(w, msg, http.StatusBadGateway)
		return
	}
	if resp.StatusCode >= 400 {
		finishCapture(capID, resp.StatusCode, time.Since(startTime), nil, string(respBody), "")
		w.WriteHeader(resp.StatusCode)
		w.Write(respBody)
		return
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if len(aliases) > 0 {
		respBody = aliases.restore(respBody)
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)
	finishCapture(capID, resp.StatusCode, time.Since(startTime), nil, string(respBody), "")

	recordUsage(r, capID, agent, sessionID, effectiveModelName, startTime, nativeUsage(string(respBody), false))
}

// isStreamingResponses 从 body 判断是否 streaming。
func isStreamingResponses(body []byte) bool {
	var peek struct {
		Stream bool `json:"stream"`
	}
	if json.Unmarshal(body, &peek) == nil {
		return peek.Stream
	}
	return false
}

// handleResponsesPassthroughStream 字节级 SSE 透传 streaming 响应。
func handleResponsesPassthroughStream(w http.ResponseWriter, r *http.Request, body []byte, targetURL, apiKey string, route *Route, capID string, model string, startTime time.Time, agent string, aliases codexToolAliases) {
	auth := ""
	if route != nil {
		auth = route.Auth
	}
	sessionID := extractSessionID(body, r.Header)
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		finishCapture(capID, http.StatusInternalServerError, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Managed routes rebuild headers from the protocol allowlist (no inbound
	// credentials/cookies/custom auth headers leak); legacy paths clone as
	// before. Accept-Encoding is forced to identity (plaintext SSE).
	proxyReq.Header = passthroughHeadersForRoute(r, route, apiKey)
	if auth != "none" && apiKey != "" {
		proxyReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := upstreamClientFor(route).Do(proxyReq)
	if err != nil {
		finishCapture(capID, http.StatusBadGateway, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if len(aliases) > 0 {
		w.Header().Del("Content-Length")
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	var captureBuf cappedBuffer
	captureBuf.limit = captureMaxEventsBytes
	feed := newSSELineFeed(false)
	isSSE := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	if isSSE {
		reader := bufio.NewReader(resp.Body)
		sawTerminal := false
		for {
			line, err := readBoundedLine(reader, proxyMaxSSELineBytes)
			if len(line) > 0 {
				if len(aliases) > 0 && bytes.HasPrefix(line, []byte("data:")) {
					raw := bytes.TrimSpace(line[5:])
					if fixed := aliases.restore(raw); !bytes.Equal(fixed, raw) {
						line = bytes.Replace(line, raw, fixed, 1)
					}
				}
				if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
					if responsesSSETerminal(bytes.TrimSpace(data)) {
						sawTerminal = true
					}
				}
				captureBuf.Write(line)
				feed.write(line)
				if _, werr := w.Write(line); werr != nil {
					break
				}
				if flusher != nil && len(bytes.TrimSpace(line)) == 0 {
					flusher.Flush()
				}
			}
			if err != nil {
				if err != io.EOF {
					log.Printf("[RESPONSES] stream line stopped: %v", err)
					writeResponsesStreamError(w, flusher, "upstream stream interrupted: "+err.Error())
				} else if !sawTerminal {
					// Clean EOF without response.completed/failed/incomplete
					// means the stream was truncated: surface an error frame
					// instead of letting the client see a normal end.
					writeResponsesStreamError(w, flusher, "upstream stream ended without terminal event")
				}
				break
			}
		}
	} else {
		tee := io.TeeReader(resp.Body, &captureBuf)
		buf := make([]byte, 4096)
		for {
			n, err := tee.Read(buf)
			if n > 0 {
				feed.write(buf[:n])
				if _, werr := w.Write(buf[:n]); werr != nil {
					// Client went away — stop reading the upstream stream.
					break
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				break
			}
		}
	}
	usage := feed.result()
	finishCapture(capID, resp.StatusCode, time.Since(startTime), nil, captureBuf.String(), "")
	recordUsage(r, capID, agent, sessionID, model, startTime, usage)
}

// responsesSSETerminal reports whether a Responses SSE data payload is a
// terminal event (response.completed/failed/incomplete or [DONE]).
func responsesSSETerminal(data []byte) bool {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return false
	}
	if string(data) == "[DONE]" {
		return true
	}
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	switch ev.Type {
	case "response.completed", "response.failed", "response.incomplete":
		return true
	}
	return false
}

// writeResponsesStreamError emits a Responses-style SSE error frame.
func writeResponsesStreamError(w io.Writer, flusher http.Flusher, msg string) {
	enc, _ := json.Marshal(msg)
	_, _ = fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"message\":%s}}\n\n", enc)
	if flusher != nil {
		flusher.Flush()
	}
}
