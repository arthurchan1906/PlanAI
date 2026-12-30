package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowLocalModelRequest(t *testing.T) {
	cases := []struct {
		name                     string
		origin, referer, sfs     string
		host                     string
		want                     bool
	}{
		{"cli no browser headers", "", "", "", "example.com", true},
		{"evil origin", "http://evil.example", "", "", "127.0.0.1:19530", false},
		{"null origin", "null", "", "", "127.0.0.1:19530", false},
		{"cross-site fetch", "", "", "cross-site", "127.0.0.1:19530", false},
		{"local origin same-site", "http://127.0.0.1:8720", "", "same-site", "127.0.0.1:19530", false},
		{"same-origin local", "http://127.0.0.1:19530", "", "same-origin", "127.0.0.1:19530", true},
		{"localhost cross-port", "http://localhost:8720", "", "same-site", "localhost:19530", false},
		{"same-origin localhost", "http://localhost:19530", "", "same-origin", "localhost:19530", true},
		{"rebinding host", "http://evil.example:19530", "", "same-origin", "evil.example:19530", false},
		{"browser with non-loopback host", "http://127.0.0.1:19530", "", "same-origin", "evil.example:19530", false},
		{"evil referer", "", "http://evil.example/page", "", "127.0.0.1:19530", false},
		{"cross-port referer", "", "http://127.0.0.1:8720/", "", "127.0.0.1:19530", false},
		{"same-origin referer", "", "http://127.0.0.1:19530/inspect", "", "127.0.0.1:19530", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}"))
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			if tc.sfs != "" {
				req.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			if got := allowLocalModelRequest(req); got != tc.want {
				t.Fatalf("allowLocalModelRequest = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestModelEndpointRejectsCrossOriginBrowserRequest(t *testing.T) {
	var hits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{}`)
	}))
	defer upstream.Close()
	h := NewHandler(Options{UpstreamURL: upstream.URL + "/v1"})

	// Cross-origin browser request -> 403, upstream never contacted.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:19530/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin request = %d, want 403 body=%s", rec.Code, rec.Body.String())
	}
	if hits != 0 {
		t.Fatalf("upstream was contacted %d times for a rejected request", hits)
	}

	// Same request without browser headers (CLI/agent) is not blocked by the guard.
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:19530/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code == http.StatusForbidden {
		t.Fatalf("CLI request wrongly rejected: %s", rec2.Body.String())
	}
}
