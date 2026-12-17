package main

import (
	"testing"
)

func TestParseServeOptions(t *testing.T) {
	opts, err := parseServeOptions([]string{"--project", "/tmp/a", "--web-port", "9001", "--worker"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if opts.projectFlag != "/tmp/a" || opts.webPort != 9001 || !opts.worker {
		t.Fatalf("opts = %+v", opts)
	}
	opts, err = parseServeOptions([]string{"-p", "/tmp/b", "--profile", "work"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if opts.projectFlag != "/tmp/b" || opts.webPort != 0 || opts.worker || opts.profile != "work" {
		t.Fatalf("opts = %+v", opts)
	}
	if _, err := parseServeOptions([]string{"--web-port", "not-a-port"}); err == nil {
		t.Fatal("invalid --web-port must error")
	}
	if _, err := parseServeOptions([]string{"--web-port", "70000"}); err == nil {
		t.Fatal("out-of-range --web-port must error")
	}
	if _, err := parseServeOptions([]string{"--web-port"}); err == nil {
		t.Fatal("missing --web-port value must error")
	}
}

func TestNextFreePortSkipsOccupied(t *testing.T) {
	occupied := map[int]bool{8720: true, 8721: true}
	got := nextFreePort(8720, func(p int) bool { return occupied[p] }, 10)
	if got != 8722 {
		t.Fatalf("nextFreePort = %d, want 8722", got)
	}
	if got := nextFreePort(8720, func(int) bool { return true }, 5); got != 0 {
		t.Fatalf("all-occupied nextFreePort = %d, want 0", got)
	}
	if got := nextFreePort(8720, func(int) bool { return false }, 5); got != 8720 {
		t.Fatalf("free nextFreePort = %d, want 8720", got)
	}
}

func TestSameProjectInstanceUsesPathNotName(t *testing.T) {
	pathA := "/workspace/company-a/server"
	pathB := "/workspace/company-b/server"
	if !sameProjectInstance(pathA, "server", pathA, "server") {
		t.Fatal("same path must be the same project")
	}
	if sameProjectInstance(pathA, "server", pathB, "server") {
		t.Fatal("same directory name but different path must NOT be treated as same project")
	}
	if !sameProjectInstance("/workspace/company-a/server/", "other-name", pathA, "server") {
		t.Fatal("trailing slash path must normalize to same project")
	}
	// Legacy serve without path in /health falls back to project name.
	if !sameProjectInstance("", "server", pathB, "server") {
		t.Fatal("empty health path should fall back to name comparison")
	}
	if sameProjectInstance("", "other", pathB, "server") {
		t.Fatal("different fallback name must not match")
	}
}
