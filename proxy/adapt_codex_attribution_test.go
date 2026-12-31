package proxy

import (
	"net/http/httptest"
	"os"
	"path/filepath"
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

// A project path mentioned in the prompt/transcript must not select the write
// target when the persistent session -> project mapping missed.
func TestCodexAdapterIgnoresProjectPathsInPrompt(t *testing.T) {
	mentioned := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mentioned, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"m","stream":false,"input":"please inspect ` + filepath.Join(mentioned, "src", "main.go") + `"}`
	a := &CodexAdapter{}
	r := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	if _, err := a.ParseRequest(r); err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	if a.ProjectRoot != "" {
		t.Fatalf("prompt path attributed request to %q, want empty", a.ProjectRoot)
	}
}
