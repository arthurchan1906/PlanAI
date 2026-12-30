package sync

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// newReplayDBs creates two schema-initialised databases: main (the freshly
// installed baseline) and old (the archived pre-rebind local DB file).
func newReplayDBs(t *testing.T) (main, old *sql.DB, oldPath string) {
	t.Helper()
	dir := t.TempDir()
	open := func(name string) *sql.DB {
		p := filepath.Join(dir, name)
		d, err := sql.Open("sqlite", p+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		if err := pmdb.EnsureSchema(d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	main = open("main.db")
	old = open("old.db")
	oldPath = filepath.Join(dir, "old.db")
	t.Cleanup(func() { _ = main.Close(); _ = old.Close() })
	return main, old, oldPath
}

func taskPayload(id, title, status string) string {
	return fmt.Sprintf(`{"id":%q,"title":%q,"status":%q,"priority":"P1","phase":"p","acceptance_json":"[]","related_docs_json":"[]","related_decisions_json":"[]","last_note":"","updated_at":"2026-01-01","roadmap_id":null,"plan_id":"plan-1","created_at":"2026-01-01"}`, id, title, status)
}

// Edits made to shared tables while sync capture is off produce no outbox
// rows. Rebind must still preserve them (via the old revision base_json) while
// keeping remote-only progress and not resurrecting remotely deleted rows.
func TestRebindPreservesCaptureOffSharedEdits(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	// Baseline (main): t1 unchanged since ancestor; t2 advanced remotely.
	insertTaskRow(t, main, "t1", "T1 base", "todo")
	insertTaskRow(t, main, "t2", "T2 remote", "todo")
	// Old device DB: t1 edited locally with capture off; t2 untouched.
	insertTaskRow(t, old, "t1", "T1 local edit", "todo")
	insertTaskRow(t, old, "t2", "T2 base", "todo")
	oldRevisionRow(t, old, "tasks", `["t1"]`, 1, taskPayload("t1", "T1 base", "todo"))
	oldRevisionRow(t, old, "tasks", `["t2"]`, 1, taskPayload("t2", "T2 base", "todo"))
	// t3 created locally while capture off (never synced, no revision).
	insertTaskRow(t, old, "t3", "T3 local new", "todo")
	// Key-capture table: local-only insert while capture off.
	execT(t, old, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d-local','s1','user','claude-code','new while off','2026-01-02')`)
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()
	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var title string
	if err := main.QueryRow(`SELECT title FROM tasks WHERE id='t1'`).Scan(&title); err != nil || title != "T1 local edit" {
		t.Fatalf("t1 = %q %v, want captured-off local edit preserved", title, err)
	}
	if err := main.QueryRow(`SELECT title FROM tasks WHERE id='t2'`).Scan(&title); err != nil || title != "T2 remote" {
		t.Fatalf("t2 = %q %v, want remote progress kept (not replayed stale local)", title, err)
	}
	if err := main.QueryRow(`SELECT title FROM tasks WHERE id='t3'`).Scan(&title); err != nil || title != "T3 local new" {
		t.Fatalf("t3 = %q %v, want local insert preserved", title, err)
	}
	var content string
	if err := main.QueryRow(`SELECT content FROM discussion_log WHERE id='d-local'`).Scan(&content); err != nil || content != "new while off" {
		t.Fatalf("d-local = %q %v, want key-capture local insert preserved", content, err)
	}
	if sum.LocalEditsPreserved != 3 || strings.Join(sum.LocalEditTables, ",") != "discussion_log,tasks" {
		t.Fatalf("summary = %+v", sum)
	}
	// t1 -> update base 5; t3 -> insert base 0; d-local -> insert base 0 (key capture, payload frozen later).
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t1"]' AND op='update' AND base_version=5`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("t1 update outbox = %d %v", n, err)
	}
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t3"]' AND op='insert' AND base_version=0`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("t3 insert outbox = %d %v", n, err)
	}
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t2"]'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("t2 must not be replayed (remote-only change): %d %v", n, err)
	}
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND record_key='["d-local"]' AND op='insert'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("d-local insert outbox = %d %v", n, err)
	}
}

func commitPayload(id, title, hash string) string {
	return fmt.Sprintf(`{"id":%q,"title":%q,"summary":"","evidence_summary":"","review_notes":"","branch":"main","commit_hash":%q,"task_id":null,"decision_id":"","status":"committed","test_status":"auto","review_status":"auto","files_json":"[]","created_at":"2026-01-01","updated_at":"2026-01-01"}`, id, title, hash)
}

func insertTaskRow(t *testing.T, d *sql.DB, id, title, status string) {
	t.Helper()
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES (?, ?, ?, 'P1', 'p', '[]', '[]', '[]', '', '2026-01-01', NULL, 'plan-1', '2026-01-01')`, id, title, status)
}

func outboxRow(t *testing.T, d *sql.DB, opID, table, key, op string, base int64, payload any, txn string) {
	t.Helper()
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES (?,?,?,?,?,?,?,'2026-01-01')`, opID, table, key, op, base, payload, txn)
}

func oldRevisionRow(t *testing.T, d *sql.DB, table, key string, version int64, base any) {
	t.Helper()
	execT(t, d, `INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?,?,?,0,?)`, table, key, version, base)
}

func TestRebindReplayAppendOnly(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	execT(t, main, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','base','{}','2026-01-01')`)
	execT(t, main, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('n1','t1','base-note','append','2026-01-01')`)
	// old: d9 created then metadata-updated (latest op=update, remote missing);
	// d1 updated; n1 already present remotely (append-only → drop).
	execT(t, old, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d9','s1','user','claude-code','v2','{"k":"v"}','2026-01-02')`)
	execT(t, old, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','updated','{}','2026-01-01')`)
	execT(t, old, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('n1','t1','stale-local','append','2026-01-01')`)
	outboxRow(t, old, "o1", "discussion_log", `["d9"]`, "insert", 0, `{"id":"d9","content":"v1"}`, "")
	outboxRow(t, old, "o2", "discussion_log", `["d9"]`, "update", 1, `{"id":"d9","content":"v2"}`, "")
	outboxRow(t, old, "o3", "task_notes", `["n1"]`, "insert", 0, `{"id":"n1"}`, "")
	outboxRow(t, old, "o4", "discussion_log", `["d1"]`, "update", 1, `{"id":"d1"}`, "")
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()
	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	if err := main.QueryRow(`SELECT content FROM discussion_log WHERE id='d9'`).Scan(&content); err != nil || content != "v2" {
		t.Fatalf("d9 content = %q %v", content, err)
	}
	if err := main.QueryRow(`SELECT content FROM discussion_log WHERE id='d1'`).Scan(&content); err != nil || content != "updated" {
		t.Fatalf("d1 content = %q %v", content, err)
	}
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("outbox rows = %d %v, want 2", n, err)
	}
	var op string
	var base int64
	var payload sql.NullString
	if err := main.QueryRow(`SELECT op, base_version, payload_json FROM _aipmc_sync_outbox WHERE record_key='["d9"]'`).Scan(&op, &base, &payload); err != nil || op != "insert" || base != 0 || payload.Valid {
		t.Fatalf("d9 op = %s/%d/%v %v", op, base, payload, err)
	}
	if err := main.QueryRow(`SELECT op, base_version, payload_json FROM _aipmc_sync_outbox WHERE record_key='["d1"]'`).Scan(&op, &base, &payload); err != nil || op != "update" || base != 5 || payload.Valid {
		t.Fatalf("d1 op = %s/%d/%v %v", op, base, payload, err)
	}
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='task_notes'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("task_notes outbox = %d %v, want 0", n, err)
	}
	if sum.Inserted != 1 || sum.Updated != 1 || sum.Dropped != 1 || sum.ReplayedOps != 2 {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestRebindReplayField3(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	insertTaskRow(t, main, "t1", "T1 base", "todo")
	insertTaskRow(t, main, "t2", "T2", "done")
	insertTaskRow(t, main, "t3", "T3 remote", "todo")
	insertTaskRow(t, main, "t4", "T4", "todo")
	insertTaskRow(t, main, "t5", "T5 remote", "todo")
	insertTaskRow(t, old, "t1", "T1 local", "todo")
	insertTaskRow(t, old, "t2", "T2 local", "todo")
	insertTaskRow(t, old, "t3", "T3 local", "todo")
	insertTaskRow(t, old, "t6", "T6 new", "todo")
	insertTaskRow(t, main, "t7", "T7", "done")
	insertTaskRow(t, old, "t7", "T7 local", "todo")
	oldRevisionRow(t, old, "tasks", `["t1"]`, 1, taskPayload("t1", "T1 base", "todo"))
	oldRevisionRow(t, old, "tasks", `["t2"]`, 1, taskPayload("t2", "T2", "todo"))
	oldRevisionRow(t, old, "tasks", `["t3"]`, 1, taskPayload("t3", "T3 base", "todo"))
	oldRevisionRow(t, old, "tasks", `["t4"]`, 1, taskPayload("t4", "T4", "todo"))
	oldRevisionRow(t, old, "tasks", `["t5"]`, 1, taskPayload("t5", "T5 ancestor", "todo"))
	outboxRow(t, old, "o1", "tasks", `["t1"]`, "update", 1, taskPayload("t1", "T1 local", "todo"), "")
	outboxRow(t, old, "o2", "tasks", `["t2"]`, "update", 1, taskPayload("t2", "T2 local", "todo"), "")
	outboxRow(t, old, "o3", "tasks", `["t3"]`, "update", 1, taskPayload("t3", "T3 local", "todo"), "")
	outboxRow(t, old, "o4", "tasks", `["t4"]`, "delete", 1, nil, "")
	outboxRow(t, old, "o5", "tasks", `["t5"]`, "delete", 1, nil, "")
	outboxRow(t, old, "o6", "tasks", `["t6"]`, "insert", 0, taskPayload("t6", "T6 new", "todo"), "")
	oldRevisionRow(t, old, "tasks", `["t7"]`, 1, taskPayload("t7", "T7", "todo"))
	outboxRow(t, old, "o7", "tasks", `["t7"]`, "update", 1, taskPayload("t7", "T7 local", "todo"), "")
	// Give t2 a verified syncable commit so its merge-to-done passes the
	// cross-device done-gate; t7 below covers the no-evidence fallback.
	execT(t, main, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-t2','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, strings.Repeat("e", 40))
	execT(t, main, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-t2','t2','2026-01-01')`)
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()
	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var title, status, payload string
	// t1: remote == ancestor → local wins.
	if err := main.QueryRow(`SELECT title, status FROM tasks WHERE id='t1'`).Scan(&title, &status); err != nil || title != "T1 local" || status != "todo" {
		t.Fatalf("t1 = %q/%q %v", title, status, err)
	}
	if err := main.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE record_key='["t1"]'`).Scan(&payload); err != nil || !strings.Contains(payload, "T1 local") {
		t.Fatalf("t1 outbox payload = %q %v", payload, err)
	}
	// t2: clean three-way merge (title local, status remote).
	if err := main.QueryRow(`SELECT title, status FROM tasks WHERE id='t2'`).Scan(&title, &status); err != nil || title != "T2 local" || status != "done" {
		t.Fatalf("t2 = %q/%q %v", title, status, err)
	}
	if err := main.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE record_key='["t2"]'`).Scan(&payload); err != nil || !strings.Contains(payload, "T2 local") || !strings.Contains(payload, `"status":"done"`) {
		t.Fatalf("t2 outbox payload = %q %v", payload, err)
	}
	// t7: merge would turn done without a verified syncable commit → falls
	// back to a status conflict (working row stays local/todo).
	var t7fields string
	if err := main.QueryRow(`SELECT fields_json FROM _aipmc_sync_conflicts WHERE record_key='["t7"]'`).Scan(&t7fields); err != nil {
		t.Fatalf("t7 conflict missing: %v", err)
	}
	if !strings.Contains(t7fields, "status") {
		t.Fatalf("t7 fields = %s", t7fields)
	}
	if err := main.QueryRow(`SELECT status, title FROM tasks WHERE id='t7'`).Scan(&status, &title); err != nil || status != "todo" || title != "T7 local" {
		t.Fatalf("t7 working row = %q/%q %v", status, title, err)
	}
	if err := main.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE record_key='["t7"]'`).Scan(&payload); err != nil || !strings.Contains(payload, `"status":"todo"`) {
		t.Fatalf("t7 outbox payload = %q %v", payload, err)
	}
	// t3: conflict on title; field_select local resolves it.
	var cid, fields string
	if err := main.QueryRow(`SELECT id, fields_json FROM _aipmc_sync_conflicts WHERE record_key='["t3"]'`).Scan(&cid, &fields); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cid, "conf-") || !strings.Contains(fields, "title") {
		t.Fatalf("t3 conflict = %s %s", cid, fields)
	}
	if err := ResolveConflictSelect(main, cid, map[string]string{"title": "local"}); err != nil {
		t.Fatalf("field_select: %v", err)
	}
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts WHERE record_key='["t3"]'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("t3 conflict not cleared: %d %v", n, err)
	}
	if err := main.QueryRow(`SELECT title FROM tasks WHERE id='t3'`).Scan(&title); err != nil || title != "T3 local" {
		t.Fatalf("t3 after resolve = %q %v", title, err)
	}
	// t4: delete applied.
	if err := main.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='t4'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("t4 should be deleted: %d %v", n, err)
	}
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE record_key='["t4"]' AND op='delete' AND base_version=5 AND payload_json IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("t4 outbox delete = %d %v", n, err)
	}
	var deleted int
	if err := main.QueryRow(`SELECT deleted FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key='["t4"]'`).Scan(&deleted); err != nil || deleted != 1 {
		t.Fatalf("t4 revision deleted = %d %v", deleted, err)
	}
	// t5: delete vs remote change → conflict, remote row kept.
	var local5 sql.NullString
	if err := main.QueryRow(`SELECT local_json, remote_json FROM _aipmc_sync_conflicts WHERE record_key='["t5"]'`).Scan(&local5, &payload); err != nil {
		t.Fatal(err)
	}
	if local5.Valid || !strings.Contains(payload, "T5 remote") {
		t.Fatalf("t5 conflict local=%v remote=%q", local5, payload)
	}
	if err := main.QueryRow(`SELECT title FROM tasks WHERE id='t5'`).Scan(&title); err != nil || title != "T5 remote" {
		t.Fatalf("t5 row = %q %v", title, err)
	}
	// t6: insert into empty remote.
	if err := main.QueryRow(`SELECT title FROM tasks WHERE id='t6'`).Scan(&title); err != nil || title != "T6 new" {
		t.Fatalf("t6 = %q %v", title, err)
	}
	var op string
	var base int64
	if err := main.QueryRow(`SELECT op, base_version FROM _aipmc_sync_outbox WHERE record_key='["t6"]'`).Scan(&op, &base); err != nil || op != "insert" || base != 0 {
		t.Fatalf("t6 outbox = %s/%d %v", op, base, err)
	}
	if sum.LocalWins != 1 || sum.Merged != 1 || sum.Conflicts != 3 || sum.Deleted != 1 || sum.Inserted != 1 {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestRebindReplayLinksLWW(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	linkBase := `{"id":"l1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"base","created_at":"2026-01-01"}`
	linkLocal := `{"id":"l1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"local-note","created_at":"2026-01-01"}`
	execT(t, main, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('l1','task','t1','rel','idea','i1','remote-note','2026-01-01')`)
	execT(t, old, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('l1','task','t1','rel','idea','i1','local-note','2026-01-01')`)
	oldRevisionRow(t, old, "links", `["task","t1","rel","idea","i1"]`, 1, linkBase)
	outboxRow(t, old, "o1", "links", `["task","t1","rel","idea","i1"]`, "update", 1, linkLocal, "")
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()
	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var cid string
	if err := main.QueryRow(`SELECT id FROM _aipmc_sync_conflicts WHERE table_name='links'`).Scan(&cid); err != nil {
		t.Fatalf("expected links conflict: %v", err)
	}
	if err := ResolveConflict(main, cid, ResolveAcceptRemote); err != nil {
		t.Fatalf("accept_remote: %v", err)
	}
	var note string
	if err := main.QueryRow(`SELECT note FROM links WHERE id='l1'`).Scan(&note); err != nil || note != "remote-note" {
		t.Fatalf("link note = %q %v", note, err)
	}
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox after accept_remote = %d %v", n, err)
	}
	if sum.Conflicts != 1 {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestRebindReplayTxnID(t *testing.T) {
	hashA := strings.Repeat("a", 40)
	t.Run("preserved_when_clean", func(t *testing.T) {
		main, old, oldPath := newReplayDBs(t)
		execT(t, old, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('cA','commit','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, hashA)
		execT(t, old, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('cA','t1','2026-01-01')`)
		outboxRow(t, old, "o1", "commits", `["cA"]`, "insert", 0, commitPayload("cA", "commit", hashA), "tx1")
		outboxRow(t, old, "o2", "commit_tasks", `["cA","t1"]`, "insert", 0, `{"commit_id":"cA","task_id":"t1","created_at":"2026-01-01"}`, "tx1")
		if err := InitLocal(main, 5); err != nil {
			t.Fatal(err)
		}
		old.Close()
		if _, err := applyRebindPreservation(main, oldPath, 5); err != nil {
			t.Fatal(err)
		}
		rows, err := main.Query(`SELECT table_name, txn_id FROM _aipmc_sync_outbox ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var tbl, txn string
			if err := rows.Scan(&tbl, &txn); err != nil {
				t.Fatal(err)
			}
			got = append(got, tbl+"|"+txn)
		}
		if len(got) != 2 || got[0] != "commits|tx1" || got[1] != "commit_tasks|tx1" {
			t.Fatalf("txn rows = %v", got)
		}
	})

	t.Run("flattened_when_group_has_conflict", func(t *testing.T) {
		main, old, oldPath := newReplayDBs(t)
		insertTaskRow(t, main, "tA", "TA base", "todo")
		insertTaskRow(t, main, "tB", "TB remote", "todo")
		insertTaskRow(t, old, "tA", "TA local", "todo")
		insertTaskRow(t, old, "tB", "TB local", "todo")
		oldRevisionRow(t, old, "tasks", `["tA"]`, 1, taskPayload("tA", "TA base", "todo"))
		oldRevisionRow(t, old, "tasks", `["tB"]`, 1, taskPayload("tB", "TB base", "todo"))
		outboxRow(t, old, "o1", "tasks", `["tA"]`, "update", 1, taskPayload("tA", "TA local", "todo"), "tx2")
		outboxRow(t, old, "o2", "tasks", `["tB"]`, "update", 1, taskPayload("tB", "TB local", "todo"), "tx2")
		if err := InitLocal(main, 5); err != nil {
			t.Fatal(err)
		}
		old.Close()
		if _, err := applyRebindPreservation(main, oldPath, 5); err != nil {
			t.Fatal(err)
		}
		rows, err := main.Query(`SELECT table_name, txn_id, op, base_version FROM _aipmc_sync_outbox ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var tbl, txn, op string
			var base int64
			if err := rows.Scan(&tbl, &txn, &op, &base); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s|%s|%s|%d", tbl, txn, op, base))
		}
		if len(got) != 2 || got[0] != "tasks||update|5" || got[1] != "tasks||update|5" {
			t.Fatalf("flattened rows = %v", got)
		}
		var n int
		if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts WHERE table_name='tasks' AND record_key='["tB"]'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("tB conflicts = %d %v, want 1", n, err)
		}
	})
}
