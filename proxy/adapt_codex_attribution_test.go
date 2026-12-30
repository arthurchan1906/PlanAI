package proxy

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// An unattributable Codex request (no session mapping, no project path in the
// body) must NOT be attributed to the proxy process's current project: the
// emitter skips writing discussion rows when ProjectRoot is empty.
func TestCodexAdapterDoesNotGuessCurrentProject(t *testing.T) {
	a := &CodexAdapter{}
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"m","stream":false}`))
	if _, err := a.ParseRequest(r); err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if a.ProjectRoot != "" {
		t.Fatalf("unresolved request attributed to %q, want empty", a.ProjectRoot)
	}
}
