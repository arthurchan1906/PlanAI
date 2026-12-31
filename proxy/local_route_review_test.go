package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"

	pmdb "aipmc/db"
)

// Mixed routes: a rejected local route must fail closed instead of falling
// through to a remote direct route that happens to have a credential.
func TestResolveMixedLocalNonLoopbackDoesNotFallBack(t *testing.T) {
	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{
			{Name: "local-llm", OpenAIURL: "http://192.0.2.10:9/v1"},
			{Name: "cloud", OpenAIURL: "https://api.example.com/v1"},
		},
		Models: []pmdb.VirtualModel{{
			ID: "mixed",
			Routes: []pmdb.ModelRoute{
				{Provider: "local-llm", ModelOpenAI: "qwen", Route: "local", Auth: "none"},
				{Provider: "cloud", ModelOpenAI: "m", Route: "direct", Auth: "device_secret"},
			},
		}},
	}
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{"cloud": "sk-cloud"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	rt, err := (&ModelRouter{registry: reg}).Resolve("mixed", "openai")
	if rt != nil || err == nil {
		t.Fatalf("mixed route = %+v, %v; want local refusal (no remote fallback)", rt, err)
	}
	var re *RouteUnavailableError
	if !errors.As(err, &re) || re.Route != "local" {
		t.Fatalf("err = %T %v, want *RouteUnavailableError for local", err, err)
	}
}

// A rejected local route must not fall through to legacy credential-driven
// selection either.
func TestResolveMixedLocalDoesNotFallBackToLegacy(t *testing.T) {
	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{
			{Name: "local-llm", OpenAIURL: "http://192.0.2.10:9/v1"},
			{Name: "cloud", OpenAIURL: "https://api.example.com/v1"},
		},
		Models: []pmdb.VirtualModel{{
			ID: "mixed-legacy",
			Routes: []pmdb.ModelRoute{
				{Provider: "local-llm", ModelOpenAI: "qwen", Route: "local", Auth: "none"},
				{Provider: "cloud", ModelOpenAI: "m"},
			},
		}},
	}
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{"cloud": "sk-cloud"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	rt, err := (&ModelRouter{registry: reg}).Resolve("mixed-legacy", "openai")
	if rt != nil || err == nil {
		t.Fatalf("mixed legacy route = %+v, %v; want local refusal", rt, err)
	}
	var re *RouteUnavailableError
	if !errors.As(err, &re) || re.Route != "local" {
		t.Fatalf("err = %T %v, want *RouteUnavailableError for local", err, err)
	}
}

// A gateway route that cannot be served must not fall back to a local route
// (design §13: no automatic forwarding in either direction).
func TestResolveGatewayDoesNotFallBackToLocal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{
			{Name: "cloud", OpenAIURL: "https://api.example.com/v1"},
			{Name: "local-llm", OpenAIURL: "http://127.0.0.1:8080/v1"},
		},
		Models: []pmdb.VirtualModel{{
			ID: "mixed-gw",
			Routes: []pmdb.ModelRoute{
				{Provider: "cloud", ModelOpenAI: "m", Route: "gateway", Auth: "device_session"},
				{Provider: "local-llm", ModelOpenAI: "qwen", Route: "local", Auth: "none"},
			},
		}},
	}
	rt, err := (&ModelRouter{registry: reg}).Resolve("mixed-gw", "openai")
	if rt != nil || err == nil {
		t.Fatalf("gateway+local route = %+v, %v; want gateway refusal", rt, err)
	}
	var re *RouteUnavailableError
	if !errors.As(err, &re) || re.Route != "gateway" {
		t.Fatalf("err = %T %v, want *RouteUnavailableError for gateway", err, err)
	}
}

// Fallback within the same transport class (local -> local) stays allowed.
func TestResolveLocalSameClassFallback(t *testing.T) {
	reg := &pmdb.ModelRegistry{
		Version: 1,
		Providers: []pmdb.Provider{
			{Name: "local-a", OpenAIURL: "http://127.0.0.1:8080/v1"},
			{Name: "local-b", OpenAIURL: "http://127.0.0.1:8081/v1"},
		},
		Models: []pmdb.VirtualModel{{
			ID: "local-two",
			Routes: []pmdb.ModelRoute{
				{Provider: "local-a", ModelOpenAI: "qwen", Route: "local", Auth: "device_secret"},
				{Provider: "local-b", ModelOpenAI: "qwen", Route: "local", Auth: "none"},
			},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(nil)
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	rt, err := (&ModelRouter{registry: reg}).Resolve("local-two", "openai")
	if err != nil || rt == nil {
		t.Fatalf("same-class local fallback failed: %v %v", rt, err)
	}
	if rt.Provider != "local-b" || rt.Auth != "none" {
		t.Fatalf("route = %+v, want local-b/none", rt)
	}
}

// A local URL carrying userinfo (http://user:pass@host) makes Go's HTTP
// client attach Basic auth automatically; it must be rejected.
func TestResolveLocalUserinfoURLFailsClosed(t *testing.T) {
	reg := localRouteTestRegistry("http://user:pass@127.0.0.1:8080/v1")
	if err := reg.Validate(); err == nil {
		t.Fatal("Validate should reject URL userinfo on a local route")
	}
	rt, err := (&ModelRouter{registry: reg}).Resolve("local-small", "openai")
	if rt != nil || err == nil {
		t.Fatalf("Resolve = %+v, %v; want RouteUnavailableError", rt, err)
	}
	var re *RouteUnavailableError
	if !errors.As(err, &re) {
		t.Fatalf("want RouteUnavailableError, got %T: %v", err, err)
	}
}

// passthroughMock records inbound headers per request and answers the three
// protocol endpoints with valid minimal responses.
type passthroughMock struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []http.Header
}

func newPassthroughMock(t *testing.T) *passthroughMock {
	t.Helper()
	m := &passthroughMock{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.seen = append(m.seen, r.Header.Clone())
		m.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/responses"):
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || strings.Contains(r.URL.RawQuery, "sse") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\"}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
		case strings.HasSuffix(r.URL.Path, "/v1/messages"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","model":"qwen","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *passthroughMock) headers() []http.Header {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]http.Header(nil), m.seen...)
}

var leakHeaderNames = []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Cookie", "X-Auth-Token", "X-Custom-Evil"}

// local/none passthrough must rebuild outbound headers from a protocol
// allowlist: inbound credentials, cookies and custom auth headers never reach
// the local model; protocol headers (Anthropic-Version/Beta, OpenAI-Beta,
// Session_id) still do.
func TestLocalNonePassthroughRebuildsHeaders(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	mock := newPassthroughMock(t)

	reg := localRouteTestRegistry(mock.srv.URL)
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	useLocalRouteTestCfg(t, reg)

	setLeak := func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer placeholder")
		req.Header.Set("X-Api-Key", "placeholder")
		req.Header.Set("X-Goog-Api-Key", "agent-key")
		req.Header.Set("Cookie", "session=secret")
		req.Header.Set("X-Auth-Token", "custom-secret")
		req.Header.Set("X-Custom-Evil", "nope")
	}

	// Anthropic passthrough.
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"local-small","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	setLeak(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Anthropic-Beta", "prompt-caching-2024-07-31")
	rec := httptest.NewRecorder()
	handleAnthropicPassthrough(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("anthropic passthrough status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Responses passthrough (non-stream).
	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"local-small","input":"hi"}`))
	setLeak(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("OpenAI-Beta", "responses=v1")
	req.Header.Set("session_id", "sess-123")
	rec = httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("responses passthrough status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Responses passthrough (stream).
	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"local-small","input":"hi","stream":true}`))
	setLeak(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("OpenAI-Beta", "responses=v1")
	req.Header.Set("session_id", "sess-456")
	rec = httptest.NewRecorder()
	handleResponsesPassthrough(rec, req, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("responses stream passthrough status=%d body=%s", rec.Code, rec.Body.String())
	}

	seen := mock.headers()
	if len(seen) != 3 {
		t.Fatalf("upstream saw %d requests, want 3", len(seen))
	}
	for i, h := range seen {
		for _, k := range leakHeaderNames {
			if v := h.Get(k); v != "" {
				t.Fatalf("request %d leaked %s=%q", i, k, v)
			}
		}
		if got := h.Get("Accept-Encoding"); got != "identity" {
			t.Fatalf("request %d Accept-Encoding=%q, want identity", i, got)
		}
	}
	if got := seen[0].Get("Anthropic-Version"); got != "2023-06-01" {
		t.Fatalf("anthropic passthrough dropped Anthropic-Version, got %q", got)
	}
	if got := seen[0].Get("Anthropic-Beta"); got != "prompt-caching-2024-07-31" {
		t.Fatalf("anthropic passthrough dropped Anthropic-Beta, got %q", got)
	}
	if got := seen[1].Get("OpenAI-Beta"); got != "responses=v1" {
		t.Fatalf("responses passthrough dropped OpenAI-Beta, got %q", got)
	}
	if got := seen[1].Get("Session_id"); got != "sess-123" {
		t.Fatalf("responses passthrough dropped session_id, got %q", got)
	}
	if got := seen[2].Get("Session_id"); got != "sess-456" {
		t.Fatalf("responses stream passthrough dropped session_id, got %q", got)
	}
}

// A managed keyed route (direct/device_secret with a route-resolved key) also
// rebuilds outbound headers: the real key replaces inbound auth and custom
// inbound auth headers are not forwarded.
func TestKeyedPassthroughRebuildsHeaders(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	mock := newPassthroughMock(t)

	reg := &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "cloud", OpenAIURL: mock.srv.URL, AnthropicURL: mock.srv.URL, ResponsesURL: mock.srv.URL}},
		Models: []pmdb.VirtualModel{{
			ID: "cloud-big",
			Routes: []pmdb.ModelRoute{{
				Provider: "cloud", ModelOpenAI: "m", ModelAnthropic: "m", ModelResponses: "m",
				Route: "direct", Auth: "device_secret",
			}},
		}},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	prevStore := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{"cloud": "sk-cloud-secret"}, Profile: "default"})
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })
	useLocalRouteTestCfg(t, reg)

	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"cloud-big","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Authorization", "Bearer placeholder")
	req.Header.Set("X-Api-Key", "placeholder")
	req.Header.Set("X-Auth-Token", "custom-secret")
	req.Header.Set("Cookie", "session=secret")
	rec := httptest.NewRecorder()
	handleAnthropicPassthrough(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("keyed anthropic passthrough status=%d body=%s", rec.Code, rec.Body.String())
	}
	seen := mock.headers()
	if len(seen) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(seen))
	}
	h := seen[0]
	if got := h.Get("Authorization"); got != "Bearer sk-cloud-secret" {
		t.Fatalf("Authorization = %q, want route key", got)
	}
	if got := h.Get("X-Api-Key"); got != "sk-cloud-secret" {
		t.Fatalf("X-Api-Key = %q, want route key", got)
	}
	for _, k := range []string{"X-Auth-Token", "Cookie"} {
		if v := h.Get(k); v != "" {
			t.Fatalf("keyed passthrough leaked %s=%q", k, v)
		}
	}
	if got := h.Get("Anthropic-Version"); got != "2023-06-01" {
		t.Fatalf("keyed passthrough dropped Anthropic-Version, got %q", got)
	}
}

// Explicit local routes must not fall back to the Windows host by default;
// the user has to opt in (design §13 step 3).
func TestLocalUpstreamClientWSLFallbackIsOptIn(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close()

	newBase := func() (*http.Transport, *[]string) {
		dialed := []string{}
		base := &http.Transport{
			DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
				dialed = append(dialed, a)
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
			},
		}
		return base, &dialed
	}

	// Default: host resolver returns "" -> only the direct loopback dial.
	base, dialed := newBase()
	client := newLocalUpstreamHTTPClientWithBase(base, func() string { return "" })
	req, _ := http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", strings.NewReader("{}"))
	if _, err := client.Do(req); err == nil {
		t.Fatal("expected dial error for closed loopback port")
	}
	if len(*dialed) != 1 || (*dialed)[0] != addr {
		t.Fatalf("default local route dialed %v, want [%s] only", *dialed, addr)
	}

	// Opt-in: host resolver returns a gateway address -> retry reaches it.
	base, dialed = newBase()
	client = newLocalUpstreamHTTPClientWithBase(base, func() string { return "172.20.0.1" })
	req, _ = http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", strings.NewReader("{}"))
	if _, err := client.Do(req); err == nil {
		t.Fatal("expected dial error for closed loopback port")
	}
	_, port, _ := net.SplitHostPort(addr)
	want := net.JoinHostPort("172.20.0.1", port)
	if len(*dialed) != 1 || (*dialed)[0] != want {
		t.Fatalf("opted-in local route dialed %v, want [%s]", *dialed, want)
	}
}
