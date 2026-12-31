package sync

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func countOutbox(t *testing.T, d *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name=?", table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestV16MemoryTablesCaptureAndSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, path := newLocalDevice(t, home, "v16cap")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	// A device-local row that must not enter the shared snapshot.
	execT(t, d, `INSERT INTO inject_log (id, agent, session_id, req_id, ts, hash) VALUES ('inj-local','codex','s','r','t','h')`)

	execT(t, d, `INSERT INTO idea_comments (id, idea_id, author_type, author_name, kind, content, created_at) VALUES ('ic-1','idea-1','human','u','review','note text','2026-12-30T00:00:00Z')`)
	execT(t, d, `INSERT INTO daily_notes (note_date, completed_json, problems_json, risks_json, next_json, updated_at) VALUES ('2026-12-30','["a"]','[]','[]','["b"]','t1')`)
	execT(t, d, `INSERT INTO threads (id, title, summary, status, source, created_at, updated_at) VALUES ('th-1','topic','sum','active','manual','t0','t0')`)
	execT(t, d, `UPDATE threads SET title='topic2', updated_at='t1' WHERE id='th-1'`)
	execT(t, d, `INSERT INTO thread_items (thread_id, entity_type, entity_id, added_at, note) VALUES ('th-1','task','task-1','t0','n')`)
	execT(t, d, `INSERT INTO canon (id, updated_at, product_goal, engineering_focus, architecture) VALUES (1,'t0','goal','focus','arch')`)
	execT(t, d, `UPDATE canon SET product_goal='goal2', updated_at='t1' WHERE id=1`)
	execT(t, d, `INSERT INTO canon_items (item_type, position, value) VALUES ('scope',0,'v0'),('scope',1,'v1')`)
	execT(t, d, `DELETE FROM canon_items WHERE item_type='scope' AND position=1`)
	execT(t, d, `INSERT INTO doc_records (path, type, status, layer, source_of_truth, last_reviewed, superseded_by) VALUES ('docs/a.md','doc','active','core',1,'2026-12-30',NULL)`)
	execT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES ('gedge-c1','task','t1','relates_to','idea','i1',0.5,'{"via":"link_entities"}','t0')`)
	execT(t, d, `UPDATE graph_edges SET weight=0.8, evidence_json='{"via":"link_entities","note":"n"}' WHERE id='gedge-c1'`)

	// Trigger capture: keys and full-row payloads.
	checks := []struct {
		table, key, payloadContains string
		want                        int
	}{
		{"idea_comments", `["ic-1"]`, `"content":"note text"`, 1},
		{"daily_notes", `["2026-12-30"]`, `"completed_json":"[\"a\"]"`, 1},
		{"threads", `["th-1"]`, `"title":"topic2"`, 2},
		{"thread_items", `["th-1","task","task-1"]`, `"added_at":"t0"`, 1},
		{"canon", `[1]`, `"product_goal":"goal2"`, 2},
		{"canon_items", `["scope",0]`, `"value":"v0"`, 3},
		{"doc_records", `["docs/a.md"]`, `"source_of_truth":1`, 1},
		{"graph_edges", `["gedge-c1"]`, `"edge_type":"relates_to"`, 2},
	}
	for _, c := range checks {
		if got := countOutbox(t, d, c.table); got != c.want {
			t.Errorf("%s outbox ops = %d, want %d", c.table, got, c.want)
		}
		var payload string
		if err := d.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=? ORDER BY rowid DESC LIMIT 1`, c.table, c.key).Scan(&payload); err != nil {
			t.Errorf("%s latest outbox key %s: %v", c.table, c.key, err)
			continue
		}
		if !strings.Contains(payload, c.payloadContains) {
			t.Errorf("%s payload = %s, want %s", c.table, payload, c.payloadContains)
		}
	}
	// canon is single-row but v17 propagates deletes like every shared table.
	var canonTriggers int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name IN ('sync_canon_insert','sync_canon_update','sync_canon_delete')`).Scan(&canonTriggers); err != nil || canonTriggers != 3 {
		t.Fatalf("canon triggers = %d %v, want 3 (insert+update+delete)", canonTriggers, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'sync_%'", 68)

	// Snapshot keeps shared rows and strips device-local rows.
	snapPath := filepath.Join(home, "v16-snap.db")
	if _, err := CreateSnapshot(path, snapPath, "prj_v16", "dev_v16"); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	sdb, err := sql.Open("sqlite", snapPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	for table, want := range map[string]int{
		"idea_comments": 1, "daily_notes": 1, "threads": 1, "thread_items": 1,
		"canon": 1, "canon_items": 1, "doc_records": 1, "graph_edges": 1, "inject_log": 0,
	} {
		assertCount(t, sdb, "SELECT COUNT(*) FROM "+table, want)
	}
	var goal string
	if err := sdb.QueryRow("SELECT product_goal FROM canon WHERE id=1").Scan(&goal); err != nil || goal != "goal2" {
		t.Fatalf("snapshot canon = %q %v", goal, err)
	}
}

func TestV15ToV16MigrationQueuesHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, path := newLocalDevice(t, home, "v16mig")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	execT(t, d, `INSERT INTO idea_comments (id, idea_id, author_type, author_name, kind, content, created_at) VALUES ('ic-m','idea-m','human','u','review','old comment','2026-12-29T00:00:00Z')`)
	execT(t, d, `INSERT INTO canon (id, updated_at, product_goal, engineering_focus, architecture) VALUES (1,'t0','G','F','A')`)
	execT(t, d, `INSERT INTO canon_items (item_type, position, value) VALUES ('scope',0,'s0')`)
	execT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES ('gedge-legacy-m','task','t1','relates_to','idea','i1',0.5,'{}','t0')`)
	execT(t, d, `UPDATE _aipmc_sync_state SET cursor=5, enabled=0 WHERE id=1`)
	execT(t, d, `PRAGMA user_version = 15`)
	if err := pmdb.EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("migrate v15->v16: %v", err)
	}
	// The legacy random edge id is canonicalized before history is queued.
	var edgeKey, edgeID string
	if err := d.QueryRow("SELECT json_array(source_type,source_id,edge_type,target_type,target_id), id FROM graph_edges").Scan(&edgeKey, &edgeID); err != nil {
		t.Fatal(err)
	}
	if edgeID != pmdb.CanonicalGraphEdgeID(edgeKey) {
		t.Fatalf("graph edge id = %q, want canonical %q", edgeID, pmdb.CanonicalGraphEdgeID(edgeKey))
	}
	// Capture was off during the upgrade: nothing queued yet.
	if n := countOutbox(t, d, "idea_comments"); n != 0 {
		t.Fatalf("outbox queued while disabled: %d", n)
	}
	// Resuming capture queues the pre-existing rows once, at base 0.
	if err := pmdb.ResumeSyncCapture(d, 5); err != nil {
		t.Fatalf("resume: %v", err)
	}
	for table, want := range map[string]int{"idea_comments": 1, "canon": 1, "canon_items": 1, "graph_edges": 1} {
		if got := countOutbox(t, d, table); got != want {
			t.Fatalf("%s outbox = %d, want %d", table, got, want)
		}
	}
	assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name IN ('idea_comments','canon','canon_items','graph_edges') AND base_version=0 AND op='insert'", 4)
	// Idempotent on a second resume.
	if err := pmdb.ResumeSyncCapture(d, 5); err != nil {
		t.Fatalf("second resume: %v", err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name IN ('idea_comments','canon','canon_items','graph_edges')", 4)
}

func TestV16MemoryTablesSyncRoundTrip(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFreshFakeServer()
	rootA, hc := bootstrapMaster(t, f, home, "v16master")
	dbA, err := pmdb.OpenProject(rootA)
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	execT(t, dbA, `INSERT INTO idea_comments (id, idea_id, author_type, author_name, kind, content, created_at) VALUES ('ic-s','idea-1','human','u','review','c','2026-12-30T00:00:00Z')`)
	execT(t, dbA, `INSERT INTO daily_notes (note_date, completed_json, problems_json, risks_json, next_json, updated_at) VALUES ('2026-12-30','["c"]','[]','[]','["n"]','t1')`)
	execT(t, dbA, `INSERT INTO threads (id, title, summary, status, source, created_at, updated_at) VALUES ('th-s','T','S','active','manual','t0','t0')`)
	execT(t, dbA, `INSERT INTO thread_items (thread_id, entity_type, entity_id, added_at, note) VALUES ('th-s','task','task-1','t0','note')`)
	execT(t, dbA, `INSERT INTO canon (id, updated_at, product_goal, engineering_focus, architecture) VALUES (1,'t0','G','F','A')`)
	execT(t, dbA, `INSERT INTO canon_items (item_type, position, value) VALUES ('scope',0,'x'),('avoid',0,'y')`)
	execT(t, dbA, `INSERT INTO doc_records (path, type, status, layer, source_of_truth, last_reviewed, superseded_by) VALUES ('docs/x.md','doc','active','core',1,'2026-12-30',NULL)`)

	cfgA, err := LoadConfig(rootA)
	if err != nil {
		t.Fatal(err)
	}
	clientA := NewClient("https://aipmc.test", "tok")
	clientA.HTTP = hc
	var st WorkerStats
	if st, err = SyncOnce(ctx, WorkerOptions{DB: dbA, ProjectID: "prj_test", Client: clientA, BaselineEpoch: cfgA.BaselineEpoch}); err != nil {
		t.Fatalf("push master: %v", err)
	}
	if st.Accepted != 8 || st.Errors != 0 || st.Conflicts != 0 {
		t.Fatalf("push stats = %+v", st)
	}

	// Second device joins from the baseline and pulls the new table rows.
	rootB, pathB := newLocalDevice(t, home, "v16join")
	if _, err := Bind(ctx, BindOptions{ProjectRoot: rootB, DBPath: pathB, ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_b", AllowDiscard: true, HTTP: hc}); err != nil {
		t.Fatalf("bind joiner: %v", err)
	}
	dbB, err := pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	cfgB, err := LoadConfig(rootB)
	if err != nil {
		t.Fatal(err)
	}
	clientB := NewClient("https://aipmc.test", "tok")
	clientB.HTTP = hc
	if st, err = SyncOnce(ctx, WorkerOptions{DB: dbB, ProjectID: "prj_test", Client: clientB, BaselineEpoch: cfgB.BaselineEpoch}); err != nil {
		t.Fatalf("pull joiner: %v", err)
	}
	if st.Applied != 8 || st.Errors != 0 {
		t.Fatalf("pull stats = %+v", st)
	}
	var goal, arch string
	if err := dbB.QueryRow("SELECT product_goal, architecture FROM canon WHERE id=1").Scan(&goal, &arch); err != nil || goal != "G" || arch != "A" {
		t.Fatalf("joiner canon = %q/%q %v", goal, arch, err)
	}
	assertCount(t, dbB, "SELECT COUNT(*) FROM canon_items", 2)
	assertCount(t, dbB, "SELECT COUNT(*) FROM canon_items WHERE item_type='scope' AND position=0 AND value='x'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM thread_items WHERE thread_id='th-s' AND note='note'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM doc_records WHERE path='docs/x.md' AND superseded_by IS NULL AND source_of_truth=1", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM daily_notes WHERE note_date='2026-12-30' AND next_json='[\"n\"]'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM idea_comments WHERE idea_id='idea-1'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM threads WHERE title='T'", 1)

	// Follow-up edits: canon update (integer PK), thread item delete, thread update.
	execT(t, dbA, `UPDATE canon SET product_goal='G2', updated_at='t1' WHERE id=1`)
	execT(t, dbA, `DELETE FROM thread_items WHERE thread_id='th-s' AND entity_type='task' AND entity_id='task-1'`)
	execT(t, dbA, `UPDATE threads SET title='T2', updated_at='t1' WHERE id='th-s'`)
	execT(t, dbA, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES ('gedge-r1','task','t1','depends_on','task','t2',0.5,'{}','t0')`)
	execT(t, dbA, `UPDATE graph_edges SET weight=0.75, evidence_json='{"note":"upd"}' WHERE id='gedge-r1'`)
	if st, err = SyncOnce(ctx, WorkerOptions{DB: dbA, ProjectID: "prj_test", Client: clientA, BaselineEpoch: cfgA.BaselineEpoch}); err != nil || st.Accepted != 4 || st.Errors != 0 {
		t.Fatalf("push edits = %+v %v", st, err)
	}
	if st, err = SyncOnce(ctx, WorkerOptions{DB: dbB, ProjectID: "prj_test", Client: clientB, BaselineEpoch: cfgB.BaselineEpoch}); err != nil || st.Applied != 4 || st.Errors != 0 {
		t.Fatalf("pull edits = %+v %v", st, err)
	}
	if err := dbB.QueryRow("SELECT product_goal FROM canon WHERE id=1").Scan(&goal); err != nil || goal != "G2" {
		t.Fatalf("joiner canon after update = %q %v", goal, err)
	}
	assertCount(t, dbB, "SELECT COUNT(*) FROM thread_items", 0)
	assertCount(t, dbB, "SELECT COUNT(*) FROM threads WHERE title='T2'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM graph_edges WHERE id='gedge-r1' AND weight=0.75 AND evidence_json LIKE '%upd%'", 1)

	// Read-only audit agrees end to end (including integer PK rows).
	rep, err := Audit(ctx, dbB, clientB, cfgB)
	if err != nil || !rep.Match {
		t.Fatalf("audit after round trip: %+v %v", rep, err)
	}
}
