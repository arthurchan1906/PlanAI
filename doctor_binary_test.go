package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDistBinaryWarning(t *testing.T) {
	dir := t.TempDir()
	distDir := filepath.Join(dir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "aipmc-old")
	dist := filepath.Join(distDir, "aipmc")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dist, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(exe, old, old); err != nil {
		t.Fatal(err)
	}

	// dist/aipmc 比当前运行二进制更新 → 必须警告。
	if w := distBinaryWarning(dir, exe); w == "" || !strings.Contains(w, "dist/aipmc") {
		t.Fatalf("expected dist stale-binary warning, got %q", w)
	}
	// 正在运行 dist/aipmc 本身 → 不警告。
	if w := distBinaryWarning(dir, dist); w != "" {
		t.Fatalf("running dist/aipmc should not warn, got %q", w)
	}
	// dist 更旧 → 不警告。
	older := old.Add(-time.Hour)
	if err := os.Chtimes(dist, older, older); err != nil {
		t.Fatal(err)
	}
	if w := distBinaryWarning(dir, exe); w != "" {
		t.Fatalf("older dist should not warn, got %q", w)
	}
	// 没有 dist → 不警告。
	if err := os.Remove(dist); err != nil {
		t.Fatal(err)
	}
	if w := distBinaryWarning(dir, exe); w != "" {
		t.Fatalf("missing dist should not warn, got %q", w)
	}
}
