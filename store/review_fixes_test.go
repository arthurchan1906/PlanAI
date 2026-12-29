package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"aipmc/db"
)

func setupReviewDB(t *testing.T) *sql.DB {
	t.Helper()
	t.Setenv("PMAI_HOME", t.TempDir())
	t.Setenv("AIPMC_LOG", "off")
	if _, err := db.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// I6: clearing commit_hash on a synced commit must be refused (it would stop
// capture triggers and leave server/peers stale); local unsynced rows may
// still be cleared.
func TestUpdateCommitClearingHashRefusedWhenSynced(t *testing.T) {
	d := setupReviewDB(t)
	full := strings.Repeat("a", 40)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-synced','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, full)
	mustExec(`INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-local','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, strings.Repeat("b", 40))
	mustExec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES ('commits', '["commit-synced"]', 1, 0, NULL)`)

	if _, err := UpdateCommitFor("", "commit-synced", map[string]any{"commit_hash": ""}); err == nil || !strings.Contains(err.Error(), "clearing commit_hash is not supported") {
		t.Fatalf("clear hash on synced commit err = %v, want refusal", err)
	}
	var hash string
	if err := d.QueryRow(`SELECT commit_hash FROM commits WHERE id='commit-synced'`).Scan(&hash); err != nil || hash != full {
		t.Fatalf("synced hash after refused clear = %q %v", hash, err)
	}
	if _, err := UpdateCommitFor("", "commit-local", map[string]any{"commit_hash": ""}); err != nil {
		t.Fatalf("clear hash on unsynced commit: %v", err)
	}
	if err := d.QueryRow(`SELECT commit_hash FROM commits WHERE id='commit-local'`).Scan(&hash); err != nil || hash != "" {
		t.Fatalf("unsynced hash after clear = %q %v, want empty", hash, err)
	}
}

// I10: getTask closure.can_mark_done must use the same predicate as the actual
// done-gate (approved/auto + passed/auto + full syncable hash via commit_tasks).
func TestGetTaskClosureMatchesDoneGate(t *testing.T) {
	d := setupReviewDB(t)
	ins := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ins(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('task-gate-ok','t','todo','P1','p','[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`)
	ins(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('task-gate-short','t2','todo','P1','p','[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`)
	// hook-recorded style: auto/auto + full hash → gate passes.
	ins(`INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('c-hook','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, strings.Repeat("c", 40))
	ins(`INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('c-hook','task-gate-ok','2026-01-01')`)
	// short-hash approved/passed commit → gate rejects (not syncable).
	ins(`INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('c-short','c','main','deadbeef','committed','passed','approved','[]','2026-01-01','2026-01-01')`)
	ins(`INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('c-short','task-gate-short','2026-01-01')`)

	task, err := GetTask("task-gate-ok")
	if err != nil {
		t.Fatal(err)
	}
	closure, _ := task["closure"].(map[string]any)
	if closure["can_mark_done"] != true {
		t.Fatalf("task-gate-ok closure = %v, want can_mark_done=true", closure)
	}
	task2, err := GetTask("task-gate-short")
	if err != nil {
		t.Fatal(err)
	}
	closure2, _ := task2["closure"].(map[string]any)
	if closure2["can_mark_done"] != false {
		t.Fatalf("task-gate-short closure = %v, want can_mark_done=false", closure2)
	}
}

// AppendTaskNote writes tasks.last_note + task_notes in one writeTx so the two
// captured ops share a txn_id (atomic delivery).
func TestAppendTaskNoteGroupsTxn(t *testing.T) {
	d := setupReviewDB(t)
	if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('task-nt','t','todo','P1','p','[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := AppendTaskNote("", "task-nt", "hello note"); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Query(`SELECT table_name, txn_id FROM _aipmc_sync_outbox ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type ob struct{ table, txn string }
	var obs []ob
	for rows.Next() {
		var o ob
		if err := rows.Scan(&o.table, &o.txn); err != nil {
			t.Fatal(err)
		}
		obs = append(obs, o)
	}
	if len(obs) < 2 {
		raw, _ := json.Marshal(obs)
		t.Fatalf("outbox rows = %s, want tasks+task_notes ops", raw)
	}
	if obs[0].txn == "" {
		t.Fatalf("outbox rows have empty txn_id: %+v", obs)
	}
	for _, o := range obs {
		if o.txn != obs[0].txn {
			t.Fatalf("outbox txn mismatch: %+v", obs)
		}
	}
}
