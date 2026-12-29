package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func setupProjectDB(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if err := os.MkdirAll(filepath.Join(root, ".pmai", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, id := range []string{"task-1", "task-2", "task-3"} {
		if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at)
 VALUES (?, ?, 'in_progress', 'P1', 'p', '[]', '[]', '[]', '', '2026-01-01', '2026-01-01')`, id, id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCommitTasksOneRowPerHashAndMultiTask(t *testing.T) {
	setupProjectDB(t)
	hash := strings.Repeat("a", 40)
	c1, err := CreateCommit("", "first", "", "", "", "main", hash, "task-1", "", "committed", "passed", "approved", []string{"a.go"})
	if err != nil {
		t.Fatalf("CreateCommit task-1: %v", err)
	}
	id := c1["id"].(string)
	c2, err := CreateCommit("", "first", "", "", "", "main", hash, "task-2", "", "committed", "passed", "approved", nil)
	if err != nil {
		t.Fatalf("CreateCommit task-2: %v", err)
	}
	if c2["id"] != id {
		t.Fatalf("same hash produced two ids: %s vs %s", id, c2["id"])
	}
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var commits, relations int
	if err := d.QueryRow("SELECT COUNT(*) FROM commits WHERE commit_hash=?", hash).Scan(&commits); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM commit_tasks WHERE commit_id=?", id).Scan(&relations); err != nil {
		t.Fatal(err)
	}
	if commits != 1 || relations != 2 {
		t.Fatalf("commits=%d relations=%d, want 1/2", commits, relations)
	}
	for _, tid := range []string{"task-1", "task-2"} {
		list, err := ListCommitsByTask(tid)
		if err != nil || len(list) != 1 || list[0]["id"] != id {
			t.Fatalf("ListCommitsByTask(%s) = %+v %v", tid, list, err)
		}
		if got := countVerifiedCommits(d, tid); got != 1 {
			t.Fatalf("countVerifiedCommits(%s) = %d, want 1", tid, got)
		}
	}
	got, err := GetCommit(id)
	if err != nil {
		t.Fatal(err)
	}
	if ids, ok := got["task_ids"].([]string); !ok || len(ids) != 2 {
		t.Fatalf("task_ids = %#v", got["task_ids"])
	}

	// Hook-style binding rejects reusing the row for another task; explicit
	// AttachCommitTask adds a many-to-many relation.
	if _, err := BackfillCommitTask("", id, "task-3", "", nil); err != ErrCommitTaskConflict {
		t.Fatalf("BackfillCommitTask conflict = %v", err)
	}
	if _, err := AttachCommitTask("", id, "task-3", "", nil); err != nil {
		t.Fatalf("AttachCommitTask: %v", err)
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM commit_tasks WHERE commit_id=? AND task_id='task-3'", id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("task-3 relation = %d %v", n, err)
	}
}

func TestStoreGitCommitOrphanThenBackfillUsesCommitTasks(t *testing.T) {
	setupProjectDB(t)
	hash := strings.Repeat("b", 40)
	c, err := StoreGitCommit("", "hook", hash, "2026-01-01", []string{"b.go"})
	if err != nil {
		t.Fatalf("StoreGitCommit: %v", err)
	}
	id := c["id"].(string)
	orphans, err := ListOrphanCommits(10, 0)
	if err != nil || len(orphans) != 1 || orphans[0]["id"] != id {
		t.Fatalf("orphans before bind = %+v %v", orphans, err)
	}
	outcome, err := BackfillCommitTask("", id, "task-1", "", nil)
	if err != nil || outcome != BackfillBound {
		t.Fatalf("BackfillCommitTask = %d %v", outcome, err)
	}
	orphans, err = ListOrphanCommits(10, 0)
	if err != nil || len(orphans) != 0 {
		t.Fatalf("orphans after bind = %+v %v", orphans, err)
	}
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`UPDATE commits SET test_status='passed', review_status='approved' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if got := countVerifiedCommits(d, "task-1"); got != 1 {
		t.Fatalf("countVerifiedCommits = %d, want 1", got)
	}
}
