package proxy

import (
	"net/http"
	"testing"
)

func TestCopyUpstreamHeadersOverridesAllInboundAuth(t *testing.T) {
	src := http.Header{}
	src.Set("Authorization", "Bearer local")
	src.Set("X-Api-Key", "local")
	src.Set("X-Goog-Api-Key", "agent-key")
	src.Set("Cookie", "session=secret")

	dst := http.Header{}
	copyUpstreamHeaders(dst, src, "real-upstream-key")
	if dst.Get("Authorization") != "Bearer real-upstream-key" {
		t.Fatalf("Authorization = %q", dst.Get("Authorization"))
	}
	if dst.Get("X-Api-Key") != "real-upstream-key" {
		t.Fatalf("X-Api-Key = %q, want real key", dst.Get("X-Api-Key"))
	}
	for _, h := range []string{"X-Goog-Api-Key", "Cookie"} {
		if v := dst.Get(h); v != "" {
			t.Fatalf("inbound %s leaked: %q", h, v)
		}
	}

	// Without a resolved key the agent's own auth headers are preserved.
	dst2 := http.Header{}
	copyUpstreamHeaders(dst2, src, "")
	if dst2.Get("Authorization") != "Bearer local" || dst2.Get("X-Api-Key") != "local" {
		t.Fatalf("client auth not preserved: %v", dst2)
	}

	// auth=none strips every inbound auth header (local model without auth).
	dst3 := http.Header{}
	copyUpstreamHeadersWithAuth(dst3, src, "real-upstream-key", true)
	for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Cookie"} {
		if v := dst3.Get(h); v != "" {
			t.Fatalf("auth=none leaked %s: %q", h, v)
		}
	}
	if dst3.Get("Content-Type") != "application/json" {
		t.Fatalf("auth=none Content-Type = %q", dst3.Get("Content-Type"))
	}
}
