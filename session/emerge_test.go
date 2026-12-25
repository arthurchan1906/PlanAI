package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	pmdb "aipmc/db"
	"aipmc/store"
	"aipmc/u"
)

func newEmergeTestProject(t *testing.T) string {
	t.Helper()
	proj := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(filepath.Join(proj, ".pmai", "data"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".pmai", "data", "pmai.db"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	return proj
}

func seedEmergeTask(t *testing.T, proj, id string) {
	t.Helper()
	db, err := pmdb.OpenProject(proj)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().Format("2006-01-02T15:04:05")
	_, err = db.Exec(`INSERT INTO tasks (id,title,status,priority,phase,acceptance_json,related_docs_json,related_decisions_json,last_note,updated_at,roadmap_id,plan_id,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, "t", "in_progress", "P1", "", "[]", "[]", "[]", "", now, "", "", now)
	if err != nil {
		t.Fatal(err)
	}
}

// 12/24 SecurityMailQt: 10/96 commit_orphan events were on commits that
// already carried a valid task_id but had no row in links; commitOrphans only
// checked links while eventStillActionable treats task_id as resolved.
func TestCommitOrphansHonorsTaskID(t *testing.T) {
	proj := newEmergeTestProject(t)
	seedEmergeTask(t, proj, "task-20261225-000000-aaaaaa")
	c, err := store.CreateCommit(proj, "bound by task_id", "", "", "", "main", "a1b2c3d4", "task-20261225-000000-aaaaaa", "", "committed", "auto", "auto", nil)
	if err != nil {
		t.Fatal(err)
	}
	commitOrphans(proj)
	if store.HasEventFor(proj, "commit_orphan", "commit", u.Str(c["id"])) {
		t.Fatalf("commit with task_id %q was flagged as orphan", u.Str(c["id"]))
	}
}

func TestCommitOrphansFlagsDanglingTaskID(t *testing.T) {
	proj := newEmergeTestProject(t)
	taskID := "task-20261225-000002-cccccc"
	seedEmergeTask(t, proj, taskID)
	c, err := store.CreateCommit(proj, "dangling task binding", "", "", "", "main", "d4e5f6a7", taskID, "", "committed", "auto", "auto", nil)
	if err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.OpenProject(proj)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM tasks WHERE id = ?`, taskID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	commitOrphans(proj)
	if !store.HasEventFor(proj, "commit_orphan", "commit", u.Str(c["id"])) {
		t.Fatalf("commit with dangling task_id %q was not flagged as orphan", taskID)
	}
}

func TestCommitOrphansStillFlagsUnboundCommit(t *testing.T) {
	proj := newEmergeTestProject(t)
	c, err := store.StoreGitCommit(proj, "no task anywhere", "b2c3d4e5", time.Now().Format("2006-01-02T15:04:05"), []string{"a.go"})
	if err != nil {
		t.Fatal(err)
	}
	commitOrphans(proj)
	if !store.HasEventFor(proj, "commit_orphan", "commit", u.Str(c["id"])) {
		t.Fatalf("commit without task_id or link was not flagged")
	}
}

func TestCommitOrphansHonorsTaskLink(t *testing.T) {
	proj := newEmergeTestProject(t)
	seedEmergeTask(t, proj, "task-20261225-000001-bbbbbb")
	c, err := store.StoreGitCommit(proj, "linked", "c3d4e5f6", time.Now().Format("2006-01-02T15:04:05"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateLink(proj, "commit", u.Str(c["id"]), "relates_to", "task", "task-20261225-000001-bbbbbb", ""); err != nil {
		t.Fatal(err)
	}
	commitOrphans(proj)
	if store.HasEventFor(proj, "commit_orphan", "commit", u.Str(c["id"])) {
		t.Fatalf("commit linked to a task was flagged as orphan")
	}
}
