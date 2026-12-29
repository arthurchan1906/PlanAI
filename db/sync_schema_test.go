package db

import (
	"database/sql"
	"strings"
	"testing"
)

func TestSyncSchemaAndTriggers(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	var version int
	if err := d.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != SCHEMA_VERSION {
		t.Fatalf("user_version = %d %v, want %d", version, err, SCHEMA_VERSION)
	}
	for _, tbl := range []string{
		"_aipmc_sync_state", "_aipmc_sync_revisions", "_aipmc_sync_outbox",
		"_aipmc_sync_shadow", "_aipmc_sync_conflicts", "_aipmc_fts_queue",
	} {
		if !tableOrVTableExists(d, tbl) {
			t.Fatalf("missing sync table %s", tbl)
		}
	}
	// Capture is opt-in: disabled by default.
	mustExecT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&n); err != nil || n != 0 {
		t.Fatalf("disabled capture produced %d rows (err=%v)", n, err)
	}

	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)
	mustExecT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d2','s1','user','claude-code','hi','2026-12-28T00:00:01Z')`)
	var tableName, key, op, txn string
	var payload sql.NullString
	if err := d.QueryRow("SELECT table_name, record_key, op, payload_json, txn_id FROM _aipmc_sync_outbox").
		Scan(&tableName, &key, &op, &payload, &txn); err != nil {
		t.Fatal(err)
	}
	if tableName != "discussion_log" || key != `["d2"]` || op != "insert" || payload.Valid || txn != "" {
		t.Fatalf("discussion outbox = %q %q %q payload=%v txn=%q", tableName, key, op, payload, txn)
	}

	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','note-1','2026-12-28T00:00:00Z')`)
	if err := d.QueryRow("SELECT record_key, op, payload_json FROM _aipmc_sync_outbox WHERE table_name='links'").
		Scan(&key, &op, &payload); err != nil {
		t.Fatal(err)
	}
	if key != `["task","t1","rel","idea","i1"]` || op != "insert" || !payload.Valid || !strings.Contains(payload.String, `"note":"note-1"`) {
		t.Fatalf("links insert outbox = %q %q %v", key, op, payload.String)
	}
	mustExecT(t, d, `UPDATE links SET note='note-2' WHERE id='link-1'`)
	mustExecT(t, d, `DELETE FROM links WHERE id='link-1'`)
	rows, err := d.Query("SELECT op FROM _aipmc_sync_outbox WHERE table_name='links' ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			t.Fatal(err)
		}
		ops = append(ops, o)
	}
	rows.Close()
	if strings.Join(ops, ",") != "insert,update,delete" {
		t.Fatalf("links ops = %v", ops)
	}

	// remote=1 suppresses capture.
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET remote=1 WHERE id=1`)
	mustExecT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d3','s1','user','claude-code','x','2026-12-28T00:00:02Z')`)
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE record_key='["d3"]'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("remote=1 capture produced %d rows (err=%v)", n, err)
	}

	// txn_id is copied into outbox by the trigger.
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET remote=0, txn_id='tx-1' WHERE id=1`)
	mustExecT(t, d, `UPDATE discussion_log SET metadata='{"k":1}' WHERE id='d2'`)
	if err := d.QueryRow("SELECT op, txn_id FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND op='update'").
		Scan(&op, &txn); err != nil {
		t.Fatal(err)
	}
	if op != "update" || txn != "tx-1" {
		t.Fatalf("discussion update outbox: op=%q txn=%q", op, txn)
	}
}

func TestUpgradeV9ToV10CreatesSyncSchema(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	// Simulate a v9 database: remove v10 sync objects and reset user_version.
	for _, q := range []string{
		"DROP TRIGGER IF EXISTS sync_discussion_log_insert",
		"DROP TRIGGER IF EXISTS sync_discussion_log_update",
		"DROP TRIGGER IF EXISTS sync_links_insert",
		"DROP TRIGGER IF EXISTS sync_links_update",
		"DROP TRIGGER IF EXISTS sync_links_delete",
		"DROP TABLE IF EXISTS _aipmc_sync_state",
		"DROP TABLE IF EXISTS _aipmc_sync_revisions",
		"DROP TABLE IF EXISTS _aipmc_sync_outbox",
		"DROP TABLE IF EXISTS _aipmc_sync_shadow",
		"DROP TABLE IF EXISTS _aipmc_sync_conflicts",
		"DROP TABLE IF EXISTS _aipmc_fts_queue",
		"PRAGMA user_version = 9",
	} {
		mustExecT(t, d, q)
	}
	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("v9 upgrade: %v", err)
	}
	var v int
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != SCHEMA_VERSION {
		t.Fatalf("version = %d %v, want %d", v, err, SCHEMA_VERSION)
	}
	for _, tbl := range requiredSyncTables {
		if !tableOrVTableExists(d, tbl) {
			t.Fatalf("missing %s after v9→v10 upgrade", tbl)
		}
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'sync_%'").Scan(&n); err != nil || n != 15 {
		t.Fatalf("sync triggers = %d %v, want 15 (discussion_log 2 + links 3 + tasks 3 + task_notes 1 + commits 3 + commit_tasks 3)", n, err)
	}
}

func TestEnsureSchemaIfNeededRepairsMissingV10Table(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, "DROP TABLE _aipmc_fts_queue")
	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("repair missing v10 table: %v", err)
	}
	if !tableOrVTableExists(d, "_aipmc_fts_queue") {
		t.Fatal("_aipmc_fts_queue not recreated")
	}
}

// TestTasksSyncTriggers covers M2b: tasks INSERT/UPDATE/DELETE are captured as
// full-row JSON payloads (field-level three-way merge needs all columns).
func TestTasksSyncTriggers(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)
	mustExecT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	var op, key string
	var payload sql.NullString
	if err := d.QueryRow("SELECT op, record_key, payload_json FROM _aipmc_sync_outbox WHERE table_name='tasks'").Scan(&op, &key, &payload); err != nil {
		t.Fatal(err)
	}
	if op != "insert" || key != `["t1"]` || !payload.Valid ||
		!strings.Contains(payload.String, `"title":"Task 1"`) ||
		!strings.Contains(payload.String, `"plan_id":"plan-1"`) ||
		!strings.Contains(payload.String, `"roadmap_id":null`) {
		t.Fatalf("tasks insert outbox = %q %q %v", op, key, payload)
	}
	mustExecT(t, d, `UPDATE tasks SET status='done' WHERE id='t1'`)
	if err := d.QueryRow("SELECT op, payload_json FROM _aipmc_sync_outbox WHERE table_name='tasks' ORDER BY rowid DESC LIMIT 1").Scan(&op, &payload); err != nil {
		t.Fatal(err)
	}
	if op != "update" || !strings.Contains(payload.String, `"status":"done"`) {
		t.Fatalf("tasks update outbox = %q %v", op, payload)
	}
	mustExecT(t, d, `DELETE FROM tasks WHERE id='t1'`)
	if err := d.QueryRow("SELECT op, payload_json FROM _aipmc_sync_outbox WHERE table_name='tasks' ORDER BY rowid DESC LIMIT 1").Scan(&op, &payload); err != nil {
		t.Fatal(err)
	}
	if op != "delete" || payload.Valid {
		t.Fatalf("tasks delete outbox = %q %v", op, payload)
	}
	// task_notes: append-only, key capture (payload frozen at push time).
	mustExecT(t, d, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('tn1','t1','note 1','append','2026-12-28T00:00:01Z')`)
	if err := d.QueryRow("SELECT op, record_key, payload_json FROM _aipmc_sync_outbox WHERE table_name='task_notes'").Scan(&op, &key, &payload); err != nil {
		t.Fatal(err)
	}
	if op != "insert" || key != `["tn1"]` || payload.Valid {
		t.Fatalf("task_notes outbox = %q %q %v", op, key, payload)
	}
}

// TestMigrateSyncSeedsExistingTasksAtBaseline covers the M2a→M2b upgrade: a
// synced DB (cursor>0) that predates the tasks registry gets tasks revisions
// at baseline version 1 with base_json = row JSON, matching the server-side
// EnsureRegistryTables backfill.
func TestMigrateSyncSeedsExistingTasksAtBaseline(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	// Unsynced (cursor=0): no backfill.
	if err := migrateSync(d); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_revisions WHERE table_name='tasks'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("unsynced backfill rows = %d %v, want 0", n, err)
	}
	// Synced DB upgrade: seed at version 1.
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET cursor=1 WHERE id=1`)
	if err := migrateSync(d); err != nil {
		t.Fatal(err)
	}
	var version int64
	var base sql.NullString
	if err := d.QueryRow(`SELECT version, base_json FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&version, &base); err != nil {
		t.Fatal(err)
	}
	if version != 1 || !base.Valid || !strings.Contains(base.String, `"title":"Task 1"`) {
		t.Fatalf("tasks revision = v%d %v", version, base)
	}
}

// TestCommitSyncTriggers covers M3: only normalized full-SHA commits enter
// sync, commit_tasks captures the many-to-many task relation, and legacy
// empty/short hashes stay local-only.
func TestCommitSyncTriggers(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)
	hash := strings.Repeat("a", 40)
	key, err := CommitRecordKey(d, hash)
	if err != nil {
		t.Fatal(err)
	}
	cid := CanonicalCommitID(key)
	mustExecT(t, d, `INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES (?,'c','','','','main',?,'task-1','','committed','auto','auto','[]','2026-01-01','2026-01-01')`, cid, hash)
	var tableName, recordKey, payload string
	if err := d.QueryRow("SELECT table_name, record_key, payload_json FROM _aipmc_sync_outbox WHERE table_name='commits'").Scan(&tableName, &recordKey, &payload); err != nil {
		t.Fatal(err)
	}
	if recordKey != `["`+cid+`"]` || !strings.Contains(payload, `"commit_hash":"`+hash+`"`) {
		t.Fatalf("commit outbox = %q %q", recordKey, payload)
	}
	mustExecT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, 'task-1', '2026-01-01')`, cid)
	if err := d.QueryRow("SELECT record_key, payload_json FROM _aipmc_sync_outbox WHERE table_name='commit_tasks'").Scan(&recordKey, &payload); err != nil {
		t.Fatal(err)
	}
	if recordKey != `["`+cid+`","task-1"]` || !strings.Contains(payload, `"task_id":"task-1"`) {
		t.Fatalf("commit_tasks outbox = %q %q", recordKey, payload)
	}
	// Short/legacy hashes must not enter sync.
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-short','short','main','abc1234','committed','auto','auto','[]','2026-01-01','2026-01-01')`)
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='commits' AND record_key='[\"commit-short\"]'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("short hash captured %d rows (err=%v)", n, err)
	}
}
