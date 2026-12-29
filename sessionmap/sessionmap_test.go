package sessionmap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecordLookupDelete(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Record("sess-1", "claude-code", "", root); err != nil {
		t.Fatalf("Record: %v", err)
	}
	e, ok := Lookup("sess-1")
	if !ok || e.ProjectRoot != root || e.Agent != "claude-code" {
		t.Fatalf("Lookup = %+v %v", e, ok)
	}
	// Empty/unknown session is ignored.
	if err := Record("", "claude-code", root, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup("missing"); ok {
		t.Fatal("missing session found")
	}
	// Expired entry (manually backdate) is rejected and pruned on next write.
	m := readAllUnlocked()
	e.UpdatedAt = time.Now().UTC().Add(-TTL - time.Hour).Format(time.RFC3339)
	m["sess-1"] = e
	writeRawForTest(t, m)
	if _, ok := Lookup("sess-1"); ok {
		t.Fatal("expired session returned")
	}
	if err := Record("sess-2", "codex-cli", root, root); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup("sess-1"); ok {
		t.Fatal("expired session not pruned")
	}
	if err := Delete("sess-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup("sess-2"); ok {
		t.Fatal("deleted session returned")
	}
}

func writeRawForTest(t *testing.T, m map[string]Entry) {
	t.Helper()
	mapPath, _, err := mapPaths()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(mapPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
