package sync

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
)

func countOn(t *testing.T, db *sql.DB, q string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// CreateSnapshot must ship only the registered shared tables' rows: device-local
// business tables are emptied, FTS index rows cleared, unknown user tables
// dropped, and no deleted plaintext may remain in the file's free pages.
func TestCreateSnapshotStripsNonSharedData(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, "proj")
	pmai := filepath.Join(root, ".pmai")
	t.Setenv("PMAI_HOME", pmai)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Shared data (must be kept)
	exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('task-keep','Keep task','todo','P1','p','[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`)
	exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('disc-keep','s1','user','claude-code','shared discussion','2026-01-01T00:00:00Z')`)
	// Shared project memory (kept since R5): decisions and bugs
	exec(`INSERT INTO bugs (id, title, description, severity, status, created_at, updated_at) VALUES ('bug-local','BUGSHAREDMARKER','d','major','open','2026-01-01','2026-01-01')`)
	exec(`INSERT INTO decisions (id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json) VALUES ('dec-local','DECISIONSHAREDMARKER','2026-01-01','accepted','b','d','[]','[]','[]')`)
	// Device-local / non-synced data (must be stripped) with unique markers
	exec(`INSERT INTO session_summaries (session_id, summary, created_at) VALUES ('sess-local','SESSIONSECRETMARKER','2026-01-01')`)
	exec(`INSERT INTO inject_log (id, agent, session_id, req_id, ts, hash) VALUES ('inj-1','claude','s1','r1','2026-01-01','h')`)
	exec(`CREATE TABLE user_scratch (k TEXT, v TEXT)`)
	exec(`INSERT INTO user_scratch VALUES ('USERSECRETMARKER','v')`)
	exec(`INSERT INTO fts5_index(content, entity_type, entity_id, title) VALUES ('FTSECRETMARKER','bug','bug-local','b')`)
	// An unsynced local commit (short hash) must also not be shipped
	exec(`INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('c-short','short','main','deadbeef','committed','auto','auto','[]','2026-01-01','2026-01-01')`)
	preview, err := PreviewCounts(db)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	dbPath := filepath.Join(pmai, "data", "pmai.db")
	out := filepath.Join(t.TempDir(), "snap.db")
	meta, err := CreateSnapshot(dbPath, out, "prj_x", "dev_x")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if meta.SHA256 == "" || meta.SizeBytes == 0 {
		t.Fatalf("meta = %+v", meta)
	}
	// Raw file must not contain any stripped plaintext marker (free-page residue).
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"SESSIONSECRETMARKER", "USERSECRETMARKER", "FTSECRETMARKER"} {
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("snapshot file still contains %q (stripped data leaked)", marker)
		}
	}
	// Inspect the snapshot DB contents.
	sdb, err := pmdb.OpenPath(out)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer sdb.Close()
	if len(preview) != len(syncedTables) {
		t.Errorf("preview covers %d of %d tables", len(preview), len(syncedTables))
	}
	for _, spec := range syncedTables {
		got, ok := preview[spec.name]
		want := countOn(t, sdb, "SELECT COUNT(*) FROM "+quoteIdent(spec.name))
		if !ok || got != want {
			t.Errorf("preview %s present=%v count=%d, snapshot=%d", spec.name, ok, got, want)
		}
	}
	if n := countOn(t, sdb, `SELECT COUNT(*) FROM tasks WHERE id='task-keep'`); n != 1 {
		t.Fatalf("shared task lost: %d", n)
	}
	if n := countOn(t, sdb, `SELECT COUNT(*) FROM discussion_log WHERE id='disc-keep'`); n != 1 {
		t.Fatalf("shared discussion lost: %d", n)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM bugs WHERE id='bug-local'`,
		`SELECT COUNT(*) FROM decisions WHERE id='dec-local'`,
	} {
		if n := countOn(t, sdb, q); n != 1 {
			t.Fatalf("shared project memory lost (%s = %d)", q, n)
		}
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM session_summaries`,
		`SELECT COUNT(*) FROM inject_log`,
		`SELECT COUNT(*) FROM commits`,
		`SELECT COUNT(*) FROM _aipmc_sync_outbox`,
		`SELECT COUNT(*) FROM commit_search_pending`,
		`SELECT COUNT(*) FROM task_search_pending`,
		`SELECT COUNT(*) FROM fts5_index`,
	} {
		if n := countOn(t, sdb, q); n != 0 {
			t.Fatalf("%s = %d, want 0", q, n)
		}
	}
	// The single _aipmc_sync_state row is kept for snapshot self-consistency.
	if n := countOn(t, sdb, `SELECT COUNT(*) FROM _aipmc_sync_state`); n != 1 {
		t.Fatalf("_aipmc_sync_state rows = %d, want 1", n)
	}
	// Unknown user table is gone.
	if n := countOn(t, sdb, `SELECT COUNT(*) FROM sqlite_master WHERE name='user_scratch'`); n != 0 {
		t.Fatalf("user table still present: %d", n)
	}
	// Standard schema tables remain (empty) and triggers still valid.
	if n := countOn(t, sdb, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='bugs'`); n != 1 {
		t.Fatal("bugs table schema was dropped")
	}
	if n := countOn(t, sdb, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='fts5_index'`); n != 1 {
		t.Fatal("fts5_index virtual table should be kept (empty)")
	}
	// Shadow tables must be freshly recreated (no content/segment tombstones).
	for _, q := range []string{`SELECT COUNT(*) FROM fts5_index_content`, `SELECT COUNT(*) FROM fts5_index_idx`} {
		if n := countOn(t, sdb, q); n != 0 {
			t.Fatalf("FTS shadow table not clean (%s = %d)", q, n)
		}
	}

	// The live database is untouched.
	live, err := pmdb.OpenPath(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if n := countOn(t, live, `SELECT COUNT(*) FROM bugs WHERE id='bug-local'`); n != 1 {
		t.Fatalf("live DB modified: bugs=%d", n)
	}
	if n := countOn(t, live, `SELECT COUNT(*) FROM user_scratch`); n != 1 {
		t.Fatalf("live DB user table modified: %d", n)
	}
}
