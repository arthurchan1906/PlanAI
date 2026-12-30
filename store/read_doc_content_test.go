package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadDocContentContainedUnderProjectRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "proj")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))

	doc := filepath.Join(root, "docs", "view.md")
	if err := os.WriteFile(doc, []byte("# hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("readme"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(parent, "secret.md")
	if err := os.WriteFile(secret, []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "notes.json"), []byte(`{"secret":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := ReadDocContent("docs/view.md"); err != nil || got != "# hello" {
		t.Fatalf("ReadDocContent valid = %q, %v", got, err)
	}
	if got, err := ReadDocContent("README.md"); err != nil || got != "readme" {
		t.Fatalf("ReadDocContent README = %q, %v", got, err)
	}

	for _, bad := range []string{
		"../secret.md",
		"docs/../../secret.md",
		"docs/../docs/view.md",
		`docs\..\secret.md`,
	} {
		if _, err := ReadDocContent(bad); err == nil {
			t.Fatalf("ReadDocContent(%q) succeeded, want traversal rejection", bad)
		}
	}
	if _, err := ReadDocContent(secret); err == nil {
		t.Fatal("absolute path read succeeded")
	}
	if _, err := ReadDocContent("docs/notes.json"); err == nil {
		t.Fatal("non-markdown document read succeeded")
	}

	link := filepath.Join(root, "docs", "escape.md")
	if err := os.Symlink(secret, link); err == nil {
		if _, err := ReadDocContent("docs/escape.md"); err == nil {
			t.Fatal("symlink escaping project root read succeeded")
		}
	} else {
		t.Logf("symlink test skipped: %v", err)
	}

	insideLink := filepath.Join(root, "docs", "inside.md")
	if err := os.Symlink("view.md", insideLink); err == nil {
		if got, err := ReadDocContent("docs/inside.md"); err != nil || got != "# hello" {
			t.Fatalf("in-root symlink = %q, %v", got, err)
		}
	}
}

func TestReadDocContentEnvModeProjectRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PMAI_HOME", root)
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "env.md"), []byte("env mode"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadDocContent("docs/env.md"); err != nil || got != "env mode" {
		t.Fatalf("ReadDocContent env mode = %q, %v", got, err)
	}
}
