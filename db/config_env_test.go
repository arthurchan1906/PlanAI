package db

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The legacy AI_API_KEY environment override has been removed: it must not be
// merged into config or written back into .pmai/config.json when settings are saved.
func TestLoadConfigDoesNotPersistEnvAIKey(t *testing.T) {
	root := t.TempDir()
	pmaiHome := filepath.Join(root, ".pmai")
	if err := os.MkdirAll(pmaiHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", pmaiHome)
	t.Setenv("AI_API_KEY", "sk-env-only-marker-123")

	cfg := LoadConfigFor(root)
	if cfg.AIApiKey != "" {
		t.Fatalf("LoadConfigFor merged env AI_API_KEY into Config: %q", cfg.AIApiKey)
	}
	cfg.WebPort = 8799
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(pmaiHome, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-env-only-marker-123") {
		t.Fatalf("env AI_API_KEY leaked into config.json: %s", raw)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Fatalf("config.json perm = %o, want 600", perm)
	}

	// A key stored in the file (legacy) is still loaded as-is.
	if err := os.WriteFile(path, []byte(`{"web_port":8720,"ai_api_key":"sk-legacy-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadConfigFor(root).AIApiKey; got != "sk-legacy-file" {
		t.Fatalf("legacy file ai_api_key = %q", got)
	}
}
