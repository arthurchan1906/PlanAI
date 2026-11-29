package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteResumeSkill(t *testing.T) {
	root := t.TempDir()
	if err := writeSkillFile(root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".claude", "skills", "aipm-resume", "SKILL.md")
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, resumeSkill) {
		t.Fatalf("installed skill does not match bundled content: %v", err)
	}
	if err := os.WriteFile(path, []byte("local edit"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeSkillFile(root); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "local edit" {
		t.Fatalf("reinstall replaced the local skill: %q, %v", got, err)
	}
}
