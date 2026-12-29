package proxy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRequestProjectRootsWindowsAndPosix(t *testing.T) {
	root := filepath.Join(t.TempDir(), "winproj")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"instructions":"please edit ` + root + string(filepath.Separator) + `main.go"}`)
	got, mixed := requestProjectRoots(body)
	if mixed {
		t.Fatal("single project should not be mixed")
	}
	if filepath.Clean(got) != filepath.Clean(root) {
		t.Fatalf("project root = %q, want %q", got, root)
	}
	if runtime.GOOS == "windows" && got[1] != ':' {
		t.Fatalf("expected Windows drive path, got %q", got)
	}
}

func TestRequestProjectRootsAmbiguousTwoProjects(t *testing.T) {
	a := filepath.Join(t.TempDir(), "projA")
	b := filepath.Join(t.TempDir(), "projB")
	for _, p := range []string{a, b} {
		if err := os.MkdirAll(filepath.Join(p, ".pmai"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	body := []byte("compare " + filepath.Join(a, "x.go") + " with " + filepath.Join(b, "y.go"))
	root, mixed := requestProjectRoots(body)
	if !mixed || root != "" {
		t.Fatalf("ambiguous roots = %q mixed=%v, want mixed with empty root", root, mixed)
	}
}
