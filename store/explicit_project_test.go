package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
)

func TestLogDiscussionForProjectUsesExplicitProjectDB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	projectRoot := filepath.Join(home, "proj")
	t.Setenv("PMAI_HOME", filepath.Join(projectRoot, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	res, err := LogDiscussionForProject(projectRoot, "sess-x", "assistant", "codex-cli", "hello project", `{"source":"test"}`)
	if err != nil {
		t.Fatalf("LogDiscussionForProject: %v", err)
	}
	if res["status"] != "created" {
		t.Fatalf("result = %v", res)
	}
	dbPath := filepath.Join(projectRoot, ".pmai", "data", "pmai.db")
	db, err := sql.Open("sqlite", dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var content string
	if err := db.QueryRow(`SELECT content FROM discussion_log WHERE session_id='sess-x'`).Scan(&content); err != nil {
		t.Fatalf("row not written to explicit project DB: %v", err)
	}
	if content != "hello project" {
		t.Fatalf("content = %q", content)
	}
}
