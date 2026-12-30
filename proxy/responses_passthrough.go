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
		if peekedModel != "" {
			var rerr error
			route, rerr = router.Resolve(peekedModel, "responses")
			if rerr != nil {
				http.Error(w, rerr.Error(), upstreamErrorStatus(rerr))
				return
			}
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
		handleResponsesPassthroughStream(w, r, body, targetURL, apiKey, auth, capID, effectiveModelName, startTime, agent, aliases)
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
	proxyReq.Header = r.Header.Clone()
	// Keep upstream responses uncompressed so SSE capture and usage parsing see plaintext.
	proxyReq.Header.Set("Accept-Encoding", "identity")
	if auth == "none" {
		stripInboundAuthHeaders(proxyReq.Header)
	} else if apiKey != "" {
		stripInboundAuthHeaders(proxyReq.Header)
		proxyReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := upstreamHTTPClient.Do(proxyReq)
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
func handleResponsesPassthroughStream(w http.ResponseWriter, r *http.Request, body []byte, targetURL, apiKey, auth, capID string, model string, startTime time.Time, agent string, aliases codexToolAliases) {
	sessionID := extractSessionID(body, r.Header)
	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		finishCapture(capID, http.StatusInternalServerError, time.Since(startTime), nil, err.Error(), "")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	proxyReq.Header = r.Header.Clone()
	if len(aliases) > 0 {
		proxyReq.Header.Set("Accept-Encoding", "identity")
	}
	if auth == "none" {
		stripInboundAuthHeaders(proxyReq.Header)
	} else if apiKey != "" {
		stripInboundAuthHeaders(proxyReq.Header)
		proxyReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := upstreamHTTPClient.Do(proxyReq)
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
	if len(aliases) > 0 && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		reader := bufio.NewReader(resp.Body)
		for {
			line, err := readBoundedLine(reader, proxyMaxSSELineBytes)
			if len(line) > 0 {
				if bytes.HasPrefix(line, []byte("data:")) {
					raw := bytes.TrimSpace(line[5:])
					if fixed := aliases.restore(raw); !bytes.Equal(fixed, raw) {
						line = bytes.Replace(line, raw, fixed, 1)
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
					msg, _ := json.Marshal("upstream stream interrupted: " + err.Error())
					fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"message\":%s}}\n\n", msg)
					if flusher != nil {
						flusher.Flush()
					}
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
