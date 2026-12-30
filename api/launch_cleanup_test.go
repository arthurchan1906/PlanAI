package api

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupStaleLaunchSpecs(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	oldDir := filepath.Join(tmp, "aipmc-launch-old")
	freshDir := filepath.Join(tmp, "aipmc-launch-fresh")
	otherDir := filepath.Join(tmp, "unrelated-dir")
	for _, d := range []string{oldDir, freshDir, otherDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldDir, old, old); err != nil {
		t.Fatal(err)
	}
	CleanupStaleLaunchSpecs(time.Hour)
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("stale launch dir not removed: %v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("fresh launch dir removed: %v", err)
	}
	if _, err := os.Stat(otherDir); err != nil {
		t.Fatalf("unrelated dir removed: %v", err)
	}
}
