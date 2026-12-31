package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"aipmc/sessionmap"
)

// =============================================================================
// Unified → OpenAI Chat Completions conversion
// =============================================================================

// unifiedToOpenAI converts a UnifiedReq to an OpenAI Chat Completions request.
// This is a pure data transformation; no model-specific logic lives here.
func unifiedToOpenAI(req *UnifiedReq) *OpenAIRequest {
	openai := &OpenAIRequest{
		Model:           effectiveModel(req.Model),
		Stream:          req.Stream,
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		TopP:            req.TopP,
		Stop:            req.Stop,
		ReasoningEffort: req.ReasoningEffort,
		ToolChoice:      req.ToolChoice,
	}
	// GLM/ZhipuAI requires thinking:{"type":"enabled"} for reasoning.
	// Send it whenever reasoning is requested (DeepSeek ignores unknown fields).
	if req.ReasoningEffort != nil {
		openai.Thinking = &OpenAIThinking{Type: "enabled"}
	}

	// Convert messages
	for _, m := range req.Messages {
		omsg := OpenAIMessage{
			Role:             m.Role,
			ReasoningContent: m.Thinking,
			ToolCallID:       m.ToolCallID,
		}
		if m.Content != "" {
			omsg.Content = m.Content
		}
		for _, tc := range m.ToolCalls {
			omsg.ToolCalls = append(omsg.ToolCalls, OpenAIToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: OpenAIToolCallFunction{
					Name:      tc.Name,
					Arguments: tc.Arguments,
				},
			})
		}
		openai.Messages = append(openai.Messages, omsg)
	}

	// Convert tools
	for _, t := range req.Tools {
		openai.Tools = append(openai.Tools, OpenAITool{
			Type: "function",
			Function: OpenAIFuncDecl{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}

	// Ensure max_tokens is never null (llama.cpp rejects null)
	if openai.MaxTokens == nil {
		defaultMax := 65536
		openai.MaxTokens = &defaultMax
	}

	return openai
}

// =============================================================================
// HTTP transport — send requests to upstream LLM
// =============================================================================

// resolveVirtualRoute applies virtual model routing to the request URL, body, and API key.
// It modifies url, bodyJSON, and apiKey in-place. When virtual routing is inactive
// or the model is unknown, the parameters are left unchanged.
// keyFromRoute reports whether apiKey was replaced by a route-resolved key
// (callers must not treat the agent's inbound placeholder key as authoritative).
// resolved is the matched route (nil for the legacy/global upstream path); for
// gateway routes resolved.Gateway is true and the request body is replaced.
func resolveVirtualRoute(virtualModel, endpoint, agent string, bodyJSON []byte, apiKey *string, projectRoot string) (url string, body []byte, auth string, keyFromRoute bool, resolved *Route, err error) {
	url = loadCfg().upstreamURL + "/" + endpoint
	body = bodyJSON

	// currentModel override: when a user has selected a model via Web UI or CLI,
	// force all requests for this agent to use that model.
	// Empty ("") means Auto mode — passthrough, no override.
	if cm := loadCurrentModel(agent); cm != "" {
		virtualModel = cm
		body = replaceModelInBody(bodyJSON, cm)
	}
	router := loadCfg().router
	if router == nil || !router.IsActive() {
		// No active virtual registry: preserve the legacy global-upstream path.
		return
	}
	route, rerr := router.ResolveStrictForProject(virtualModel, "openai", projectRoot)
	if rerr != nil {
		err = rerr
		return
	}
	if route == nil {
		// Defensive: ResolveStrict only returns nil for an inactive router.
		return
	}
	resolved = route
	if route.Gateway {
		body = replaceModelInBody(bodyJSON, route.GatewayModel)
		return
	}
	url = strings.TrimRight(route.BaseURL, "/") + "/" + endpoint
	body = replaceModelInBody(bodyJSON, route.RealModel)
	auth = route.Auth
	if route.APIKey != "" {
		*apiKey = route.APIKey
		keyFromRoute = true
	}
	return
}

// stripInboundAuthHeaders removes every credential-bearing header an agent
// might send so it is never leaked to a local (auth=none) or key-overridden
// upstream.
func stripInboundAuthHeaders(h http.Header) {
	for _, k := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Cookie", "Proxy-Authorization"} {
		h.Del(k)
	}
}

// upstreamErrorStatus maps route-resolution failures to 503 (fail closed with
// an actionable diagnostic) and other upstream failures to 502.
func upstreamErrorStatus(err error) int {
	var re *RouteUnavailableError
	if errors.As(err, &re) {
		return http.StatusServiceUnavailable
	}
	var ge *GatewayHTTPError
	if errors.As(err, &ge) && ge.Status >= 400 && ge.Status <= 599 {
		return ge.Status
	}
	return http.StatusBadGateway
}

// GatewayHTTPError is a non-2xx response from aipmc-server's model gateway.
// Its HTTP status is surfaced to the calling agent (401/403/404/429/...),
// with the sanitized error envelope from the server as the message.
type GatewayHTTPError struct {
	Status  int
	Message string
}

func (e *GatewayHTTPError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("aipmc-server gateway returned %d: %s", e.Status, msg)
}

func readGatewayError(status int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	var envelope struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		if envelope.Error != "" {
			msg = envelope.Error
		}
		if envelope.Detail != "" {
			msg += ": " + envelope.Detail
		}
	}
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return &GatewayHTTPError{Status: status, Message: msg}
}

// newGatewayRequest builds the POST to aipmc-server's model gateway invoke
// endpoint. Only gateway credentials are attached — never the agent's
// placeholder auth or cookies.
func newGatewayRequest(ctx context.Context, route *Route, agent string, body []byte) (*http.Request, error) {
	endpoint := strings.TrimRight(route.GatewayServer, "/") + "/device/v1/models/" + url.PathEscape(route.GatewayModel) + "/invoke"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+route.GatewayToken)
	req.Header.Set("X-Aipmc-Project-Id", route.GatewayProject)
	if agent != "" {
		req.Header.Set("X-Aipmc-Agent", agent)
	}
	if route.GatewayServerID != "" {
		req.Header.Set("X-Aipmc-Expected-Server-Id", route.GatewayServerID)
	}
	if route.GatewayGen > 0 {
		req.Header.Set("X-Aipmc-Expected-Instance-Generation", strconv.FormatInt(route.GatewayGen, 10))
	}
	return req, nil
}

// copyUpstreamHeaders copies headers from the original agent request to the
// upstream request, preserving auth-related headers that the upstream may need.
// When apiKey is non-empty, it overrides Authorization with the real key.
// When src is nil, only Content-Type and Authorization (if apiKey) are set.
func copyUpstreamHeaders(dst http.Header, src http.Header, apiKey string) {
	copyUpstreamHeadersWithAuth(dst, src, apiKey, false, apiKey != "")
}

// copyUpstreamHeadersWithAuth is copyUpstreamHeaders with an explicit
// auth-none mode: authNone strips every inbound auth header (placeholders such
// as Authorization: Bearer local / X-Api-Key) and sends no upstream auth.
// routeKey reports whether apiKey was resolved from a route; only then does it
// override inbound auth headers. When false, inbound auth is preserved as-is
// (an inbound placeholder must never overwrite a real X-Api-Key).
func copyUpstreamHeadersWithAuth(dst http.Header, src http.Header, apiKey string, authNone, routeKey bool) {
	dst.Set("Content-Type", "application/json")
	if authNone {
		stripInboundAuthHeaders(dst)
		return
	}
	if src == nil {
		if apiKey != "" && routeKey {
			dst.Set("Authorization", "Bearer "+apiKey)
		}
		return
	}
	if apiKey != "" && routeKey {
		// Route resolved a real key — override every inbound auth header with
		// it (Anthropic-compatible upstreams may read X-Api-Key instead of
		// Authorization; forwarding the agent's placeholder would leak it and
		// cause 401s).
		stripInboundAuthHeaders(dst)
		dst.Set("Authorization", "Bearer "+apiKey)
		dst.Set("X-Api-Key", apiKey)
	} else {
		// No route-resolved key — forward the agent's own auth headers as-is.
		// Gemini clients authenticate with X-Goog-Api-Key (extractAPIKey reads
		// it); dropping it here made unified/upstream Gemini requests lose
		// authentication.
		if auth := src.Get("Authorization"); auth != "" {
			dst.Set("Authorization", auth)
		}
		if k := src.Get("X-Api-Key"); k != "" {
			dst.Set("X-Api-Key", k)
		}
		if k := src.Get("X-Goog-Api-Key"); k != "" {
			dst.Set("X-Goog-Api-Key", k)
		}
	}
}

// upstreamClientFor returns the HTTP client for a resolved route. Explicit
// local routes use the hardening client (no redirects, no system HTTP proxy);
// every other route keeps the shared upstream client.
func upstreamClientFor(route *Route) *http.Client {
	if route != nil && route.Route == "local" {
		return localUpstreamHTTPClient
	}
	return upstreamHTTPClient
}

// HTTPClientForRoute returns the route-specific transport policy for local AI
// consumers, matching proxy redirect and HTTP-proxy rules.
func HTTPClientForRoute(route *Route) *http.Client {
	return upstreamClientFor(route)
}

// requestSessionIDContext carries the session ID extracted by a protocol
// adapter into the shared upstream router. The ID is attribution only, never
// authentication.
type requestSessionIDContextKey struct{}

func withRequestSessionID(ctx context.Context, sessionID string) context.Context {
	if strings.TrimSpace(sessionID) == "" {
		return ctx
	}
	return context.WithValue(ctx, requestSessionIDContextKey{}, strings.TrimSpace(sessionID))
}

func requestSessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sid, _ := ctx.Value(requestSessionIDContextKey{}).(string)
	return strings.TrimSpace(sid)
}

// requestedProjectRoot returns the project attributed to this request. Only
// the persistent session -> project map is authoritative; process cwd and
// arbitrary paths mentioned in the conversation are deliberately ignored.
func requestedProjectRoot(bodyJSON []byte, header http.Header, sessionID string) string {
	if strings.TrimSpace(sessionID) == "" {
		sessionID = extractSessionID(bodyJSON, header)
	}
	if strings.TrimSpace(sessionID) == "" {
		return ""
	}
	e, ok := sessionmap.Lookup(sessionID)
	if !ok {
		return ""
	}
	return strings.TrimSpace(e.ProjectRoot)
}

func prepareChatUpstream(virtualModel, endpoint, agent string, body any, apiKey *string, sessionID string, header http.Header) (string, []byte, string, bool, *Route, error) {
	bodyJSON, _ := json.Marshal(body)
	projectRoot := requestedProjectRoot(bodyJSON, header, sessionID)
	url, bodyJSON, auth, keyFromRoute, route, err := resolveVirtualRoute(virtualModel, endpoint, agent, bodyJSON, apiKey, projectRoot)
	if err != nil {
		return "", nil, "", false, nil, err
	}
	if (route == nil || !route.Gateway) && bytes.Contains(bodyJSON, []byte(`"tools"`)) && useDeepSeekPrefix(peekModel(bodyJSON)) {
		bodyJSON = deepSeekPrefix(bodyJSON, "")
	}
	return url, bodyJSON, auth, keyFromRoute, route, nil
}

// forwardToUpstream sends a non-streaming POST request to the upstream endpoint.
// origReq is the original agent request, used to copy relevant headers and
// carry its context/cancellation. A bounded timeout prevents a hung upstream
// from pinning the handler goroutine forever.
func forwardToUpstream(endpoint string, body any, apiKey string, virtualModel, agent string, origReq *http.Request) ([]byte, error) {
	ctx := context.Background()
	var srcHeader http.Header
	sessionID := ""
	if origReq != nil {
		ctx = origReq.Context()
		srcHeader = origReq.Header
		sessionID = requestSessionIDFromContext(ctx)
	}
	urlStr, bodyJSON, auth, routeKey, route, err := prepareChatUpstream(virtualModel, endpoint, agent, body, &apiKey, sessionID, srcHeader)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, proxyNonStreamUpstreamTimeout)
	defer cancel()

	gateway := route != nil && route.Gateway
	var req *http.Request
	if gateway {
		req, err = newGatewayRequest(ctx, route, agent, bodyJSON)
	} else {
		req, err = http.NewRequestWithContext(ctx, "POST", urlStr, strings.NewReader(string(bodyJSON)))
		if err == nil {
			copyUpstreamHeadersWithAuth(req.Header, srcHeader, apiKey, auth == "none", routeKey)
		}
	}
	if err != nil {
		return nil, err
	}
	resp, err := upstreamClientFor(route).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, proxyMaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(respBody) > proxyMaxResponseBytes {
		return nil, fmt.Errorf("upstream response exceeds %d bytes", proxyMaxResponseBytes)
	}

	if resp.StatusCode >= 400 {
		if gateway {
			return nil, readGatewayError(resp.StatusCode, respBody)
		}
		return nil, fmt.Errorf("upstream returned %d: %s", resp.StatusCode, string(respBody))
	}

	return respBody, nil
}

// forwardToUpstreamStream sends a streaming POST request to the upstream endpoint.
// The caller MUST close the returned body when done.
// origReq is the original agent request, used to copy relevant headers.
func forwardToUpstreamStream(endpoint string, body any, apiKey string, virtualModel, agent string, origReq *http.Request) (io.ReadCloser, error) {
	sessionID := ""
	var header http.Header
	if origReq != nil {
		sessionID = requestSessionIDFromContext(origReq.Context())
		header = origReq.Header
	}
	urlStr, bodyJSON, auth, routeKey, route, err := prepareChatUpstream(virtualModel, endpoint, agent, body, &apiKey, sessionID, header)
	if err != nil {
		return nil, err
	}
	gateway := route != nil && route.Gateway

	original := bodyJSON
	// Chat Completions only sends final usage when requested. Preserve
	// explicit opt-outs and any provider-specific stream options.
	if endpoint == "chat/completions" && !gateway {
		// Gateway invokes manage stream_options/include_usage server-side (and
		// may retry without it); only direct upstreams get the client hint.
		bodyJSON = withStreamUsage(bodyJSON)
	}
	for {
		var req *http.Request
		if gateway {
			req, err = newGatewayRequest(origReq.Context(), route, agent, bodyJSON)
		} else {
			req, err = http.NewRequestWithContext(origReq.Context(), "POST", urlStr, bytes.NewReader(bodyJSON))
			if err == nil {
				copyUpstreamHeadersWithAuth(req.Header, origReq.Header, apiKey, auth == "none", routeKey)
			}
		}
		if err != nil {
			return nil, err
		}
		resp, err := upstreamClientFor(route).Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 400 {
			return resp.Body, nil
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, proxyMaxUpstreamErrorBytes))
		resp.Body.Close()
		if gateway {
			// Gateway errors are authoritative (401/403/404/429/quota) —
			// never retried or redirected elsewhere.
			return nil, readGatewayError(resp.StatusCode, msg)
		}
		// Some compatible servers explicitly reject this optional parameter.
		// Only retry a rejected validation request that we changed.
		if (resp.StatusCode == 400 || resp.StatusCode == 422) && !bytes.Equal(original, bodyJSON) &&
			(bytes.Contains(msg, []byte("stream_options")) || bytes.Contains(msg, []byte("include_usage"))) {
			bodyJSON = original
			continue
		}
		return nil, fmt.Errorf("upstream returned %d: %s", resp.StatusCode, string(msg))
	}
}

func withStreamUsage(body []byte) []byte {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || string(request["stream"]) != "true" {
		return body
	}
	options := map[string]json.RawMessage{}
	if raw, exists := request["stream_options"]; exists {
		if json.Unmarshal(raw, &options) != nil || options == nil {
			return body
		}
		if _, set := options["include_usage"]; set {
			return body
		}
	}
	options["include_usage"] = json.RawMessage("true")
	request["stream_options"], _ = json.Marshal(options)
	b, err := json.Marshal(request)
	if err != nil {
		return body
	}
	return b
}
