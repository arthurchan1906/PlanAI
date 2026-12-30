package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// PMAI_HOME env-mode projects store the database at <root>/data/pmai.db (no
// .pmai layer), while sync enable still creates <root>/.pmai. The project
// discussion writer must resolve the actual env layout.
func TestLogDiscussionForProjectPMAIHOMELayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "envproj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", root)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	// sync enable creates <root>/.pmai even in env mode; the DB is still at
	// <root>/data/pmai.db.
	if err := os.MkdirAll(filepath.Join(root, ".pmai", "sync"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(discussionSpoolPath())

	res, err := LogDiscussionForProject(root, "sess-env", "assistant", "codex-cli", "env mode message", `{"k":"v"}`)
	if err != nil {
		t.Fatalf("LogDiscussionForProject: %v", err)
	}
	if res["status"] != "created" {
		t.Fatalf("result = %v", res)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var content string
	if err := db.QueryRow(`SELECT content FROM discussion_log WHERE session_id='sess-env'`).Scan(&content); err != nil {
		t.Fatalf("row missing from env-mode project DB: %v", err)
	}
	if content != "env mode message" {
		t.Fatalf("content = %q", content)
	}
}

// Hook-captured messages during a maintenance window (sync bind replaces the
// DB) must spool with their project root and replay into the right project DB
// once maintenance ends.
func TestLogDiscussionSpoolsDuringMaintenanceAndFlushesToProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", root)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPath, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(discussionSpoolPath())

	lock, err := pmdb.BeginMaintenance(dbPath, "test bind replace")
	if err != nil {
		t.Fatal(err)
	}
	res, err := LogDiscussionForProject(root, "sess-maint", "assistant", "codex-cli", "during maintenance", "")
	if err != nil {
		t.Fatalf("LogDiscussionForProject during maintenance: %v", err)
	}
	if res["status"] != "spooled" {
		t.Fatalf("project message during maintenance = %v, want spooled", res)
	}
	// The cwd writer uses the same lock/spool path.
	res, err = LogDiscussion("sess-maint-cwd", "user", "codex-cli", "cwd during maintenance", "")
	if err != nil {
		t.Fatalf("LogDiscussion during maintenance: %v", err)
	}
	if res["status"] != "spooled" {
		t.Fatalf("cwd message during maintenance = %v, want spooled", res)
	}
	spool, err := os.ReadFile(discussionSpoolPath())
	if err != nil {
		t.Fatalf("spool missing: %v", err)
	}
	if !strings.Contains(string(spool), `"project_root":"`+root+`"`) {
		t.Fatalf("spool entry lacks project root: %s", spool)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := FlushDiscussionSpool(); err != nil {
		t.Fatalf("flush after maintenance: %v", err)
	}
	if _, err := os.Stat(discussionSpoolPath()); !os.IsNotExist(err) {
		left, _ := os.ReadFile(discussionSpoolPath())
		t.Fatalf("spool not cleared after flush: %q", string(left))
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sid := range []string{"sess-maint", "sess-maint-cwd"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM discussion_log WHERE session_id=?`, sid).Scan(&n); err != nil || n != 1 {
			t.Fatalf("row %s after flush = %d %v", sid, n, err)
		}
	}
}
