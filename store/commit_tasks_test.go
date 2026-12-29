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
	t.Cleanup(pmdb.ResetSharedForTest)
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("AIPMC_LOG", "off")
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
	// update_commit(task_id=...) is an explicit rebind: replace all relations
	// with the single chosen task.
	if _, err := UpdateCommitFor("", id, map[string]any{"task_id": "task-2"}); err != nil {
		t.Fatalf("UpdateCommitFor rebind: %v", err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM commit_tasks WHERE commit_id=?", id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("relations after rebind = %d %v, want 1", n, err)
	}
	var rebound string
	if err := d.QueryRow("SELECT task_id FROM commit_tasks WHERE commit_id=?", id).Scan(&rebound); err != nil || rebound != "task-2" {
		t.Fatalf("rebound task = %q %v, want task-2", rebound, err)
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

func insertLegacyCommit(t *testing.T, id, hash, taskID string) {
	t.Helper()
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES (?, 'legacy', '', '', '', 'main', ?, ?, '', 'committed', 'auto', 'auto', '[]', '2026-01-01', '2026-01-01')`, id, hash, taskID); err != nil {
		t.Fatal(err)
	}
	if taskID != "" {
		if _, err := d.Exec(`INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, ?, '2026-01-01')`, id, taskID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpdateCommitHashRekeysLegacyRow(t *testing.T) {
	setupProjectDB(t)
	insertLegacyCommit(t, "commit-legacy", "abc1234", "task-1")
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO bugs (id, title, description, severity, status, commit_id, created_at, updated_at)
 VALUES ('bug-1','b','d','major','open','commit-legacy','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	full := strings.Repeat("f", 40)
	update, err := UpdateCommitFor("", "commit-legacy", map[string]any{
		"commit_hash": full,
		"summary":     "corrected",
	})
	if err != nil {
		t.Fatalf("UpdateCommitFor: %v", err)
	}
	key, err := pmdb.CommitRecordKey(d, full)
	if err != nil {
		t.Fatal(err)
	}
	want := pmdb.CanonicalCommitID(key)
	if update["id"] != want || update["summary"] != "corrected" {
		t.Fatalf("updated = %+v, want id %s", update, want)
	}
	var count int
	if err := d.QueryRow("SELECT COUNT(*) FROM commits").Scan(&count); err != nil || count != 1 {
		t.Fatalf("commits count = %d %v, want 1", count, err)
	}
	var bugCommit, relCommit string
	if err := d.QueryRow("SELECT commit_id FROM bugs WHERE id='bug-1'").Scan(&bugCommit); err != nil || bugCommit != want {
		t.Fatalf("bug commit_id = %q %v, want %s", bugCommit, err, want)
	}
	if err := d.QueryRow("SELECT commit_id FROM commit_tasks WHERE task_id='task-1'").Scan(&relCommit); err != nil || relCommit != want {
		t.Fatalf("commit_tasks commit_id = %q %v, want %s", relCommit, err, want)
	}
}

func TestCreateCommitDedupRekeysUnresolvedShortRow(t *testing.T) {
	setupProjectDB(t)
	full := strings.Repeat("e", 40)
	insertLegacyCommit(t, "commit-legacy", full[:7], "")
	c, err := CreateCommit("", "dedup", "", "", "", "main", full, "task-1", "", "committed", "passed", "approved", nil)
	if err != nil {
		t.Fatalf("CreateCommit: %v", err)
	}
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	key, err := pmdb.CommitRecordKey(d, full)
	if err != nil {
		t.Fatal(err)
	}
	want := pmdb.CanonicalCommitID(key)
	if c["id"] != want {
		t.Fatalf("commit id = %v, want %s", c["id"], want)
	}
	var count int
	if err := d.QueryRow("SELECT COUNT(*) FROM commits").Scan(&count); err != nil || count != 1 {
		t.Fatalf("commits count = %d %v, want 1", count, err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM commit_tasks WHERE commit_id=? AND task_id='task-1'", want).Scan(&count); err != nil || count != 1 {
		t.Fatalf("relation count = %d %v", count, err)
	}
}

func TestUpdateCommitHashRejectsAlreadySyncedCommit(t *testing.T) {
	setupProjectDB(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 40)
	c, err := CreateCommit("", "synced", "", "", "", "main", hash, "task-1", "", "committed", "passed", "approved", nil)
	if err != nil {
		t.Fatalf("CreateCommit: %v", err)
	}
	id := c["id"].(string)
	other := strings.Repeat("7", 40)
	_, err = UpdateCommitFor("", id, map[string]any{"commit_hash": other})
	if err == nil || !strings.Contains(err.Error(), "already part of sync state") {
		t.Fatalf("UpdateCommitFor hash change err = %v, want already-synced rejection", err)
	}
	var gotID, gotHash string
	if err := d.QueryRow("SELECT id, commit_hash FROM commits").Scan(&gotID, &gotHash); err != nil {
		t.Fatal(err)
	}
	if gotID != id || gotHash != hash {
		t.Fatalf("row changed after rejected rekey: (%s,%s)", gotID, gotHash)
	}
}

func TestRekeyShortHashStaysLocalWhenSyncEnabled(t *testing.T) {
	setupProjectDB(t)
	insertLegacyCommit(t, "commit-legacy", "abc1234", "task-1")
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateCommitFor("", "commit-legacy", map[string]any{"commit_hash": "abc1234"}); err != nil {
		t.Fatalf("UpdateCommitFor short hash: %v", err)
	}
	var outbox int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&outbox); err != nil || outbox != 0 {
		t.Fatalf("short-hash rekey produced %d outbox rows (err=%v), want 0", outbox, err)
	}
	key, err := pmdb.CommitRecordKey(d, "abc1234")
	if err != nil {
		t.Fatal(err)
	}
	want := pmdb.CanonicalCommitID(key)
	var gotID string
	if err := d.QueryRow("SELECT id FROM commits").Scan(&gotID); err != nil || gotID != want {
		t.Fatalf("id = %q %v, want %q", gotID, err, want)
	}
}
