package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	pmdb "aipmc/db"
)

// A commit_tasks relation whose parent commit op is already paused by a
// conflict must not be healed forever: the server keeps rejecting the relation
// while the parent insert is never sent, and heal used to report Merged>0 each
// cycle (infinite worker loop / endless server requests).
func TestHealMissingCommitParentStopsWhenParentPaused(t *testing.T) {
	f := newFakeServer()
	f.validateCommitTasks = true
	d := newTestDB(t)
	hash := strings.Repeat("e", 40)
	execT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('c1','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, hash)
	execT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('c1','t1','2026-01-01')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	// The parent commit insert is already paused (e.g. server holds a soft-
	// deleted tombstone at that key, so an insert can never be accepted).
	execT(t, d, `INSERT INTO _aipmc_sync_conflicts (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at) VALUES ('conf-parent','commits','["c1"]','op-parent',1,NULL,NULL,5,'parent deleted', '2026-01-01')`)
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-rel','commit_tasks','["c1","t1"]','insert',0,?,'','2026-01-01')`,
		`{"commit_id":"c1","task_id":"t1","created_at":"2026-01-02"}`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Merged != 0 || sum.Errors != 1 {
		t.Fatalf("push summary = %+v, want Merged=0 Errors=1 (no heal loop)", sum)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts WHERE table_name='commit_tasks'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("relation conflicts = %d %v, want 1", n, err)
	}
	// Next push must be a no-op: relation is paused, nothing re-queued.
	sum, err = eng.PushOnce(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sent != 0 || sum.Merged != 0 {
		t.Fatalf("second push sent=%d merged=%d, want 0/0", sum.Sent, sum.Merged)
	}
}

// A binding whose local cursor lags the server baseline_seq must be rejected
// instead of silently re-initializing cursor/revisions at baseline_seq.
func TestEnableRejectsLaggingCursorInsteadOfResetting(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	f.registered = true
	f.baseline, f.head, f.epoch = 3, 3, 1
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','T1','todo','P1','p','[]','[]','[]','','2026-01-01',NULL,'plan-1','2026-01-01')`)
	if err := InitLocal(d, 3); err != nil {
		t.Fatal(err)
	}
	// Simulate a lagging cursor with an otherwise matching binding.
	execT(t, d, `UPDATE _aipmc_sync_state SET cursor=1 WHERE id=1`)
	root := t.TempDir()
	if err := SaveConfig(root, Config{Enabled: true, ProjectID: "prj_test", ServerURL: "https://aipmc.test", BaselineSeq: 3, BaselineEpoch: 1, DeviceID: "dev_a"}); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, ".pmai", "data", "pmai.db")
	_, err := EnableSync(ctx, EnableOptions{
		DB: d, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_a",
		HTTP: &http.Client{Transport: handlerTransport{h: f}},
	})
	if err == nil || !strings.Contains(err.Error(), "behind server baseline_seq") || !strings.Contains(err.Error(), "sync bind") {
		t.Fatalf("EnableSync lagging cursor err = %v, want behind-baseline bind guidance", err)
	}
	st, _ := LocalStateOf(d)
	if st.Cursor != 1 || !st.Enabled {
		t.Fatalf("local state mutated by rejected enable: %+v", st)
	}
	var revs int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_revisions WHERE version=3`).Scan(&revs); err != nil || revs != 1 {
		t.Fatalf("revisions reset by rejected enable: version=3 count=%d %v", revs, err)
	}
}

// ResumeSyncCapture must synthesize outbox ops for local changes made while
// capture was disabled: edits to existing full rows, new rows in any table
// (including key-capture discussion_log), and local deletes.
func TestResumeSyncCaptureReconcilesChangesWhileDisabled(t *testing.T) {
	d := newTestDB(t)
	insertTask := `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES (?,?,'todo','P1','p','[]','[]','[]','','2026-01-01',NULL,'plan-1','2026-01-01')`
	execT(t, d, insertTask, "t-edit", "before")
	execT(t, d, insertTask, "t-del", "to delete")
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d-old','s1','user','claude-code','old','2026-01-01')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1`)
	execT(t, d, `UPDATE tasks SET title='after disable' WHERE id='t-edit'`)
	execT(t, d, `DELETE FROM tasks WHERE id='t-del'`)
	execT(t, d, insertTask, "t-new", "new while disabled")
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d-new','s1','user','claude-code','new while off','2026-01-02')`)
	if err := pmdb.ResumeSyncCapture(d, 1); err != nil {
		t.Fatalf("ResumeSyncCapture: %v", err)
	}
	counts := func() map[string]int {
		out := map[string]int{}
		rows, err := d.Query(`SELECT table_name, record_key, op, base_version FROM _aipmc_sync_outbox`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var tbl, key, op string
			var base int64
			if err := rows.Scan(&tbl, &key, &op, &base); err != nil {
				t.Fatal(err)
			}
			out[tbl+"|"+key+"|"+op] = int(base)
		}
		return out
	}
	got := counts()
	check := func(name, table, key, op string, base int) {
		t.Helper()
		k := table + "|" + key + "|" + op
		if v, ok := got[k]; !ok || v != base {
			t.Fatalf("%s: outbox[%s] = %d/%v, want base %d; all=%v", name, k, v, ok, base, got)
		}
	}
	check("task edit", "tasks", `["t-edit"]`, "update", 1)
	check("task delete", "tasks", `["t-del"]`, "delete", 1)
	check("task new", "tasks", `["t-new"]`, "insert", 0)
	check("discussion new", "discussion_log", `["d-new"]`, "insert", 0)
	var payload string
	if err := d.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t-edit"]'`).Scan(&payload); err != nil || !strings.Contains(payload, "after disable") {
		t.Fatalf("task edit payload = %q %v", payload, err)
	}
	if err := d.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND record_key='["d-new"]'`).Scan(&payload); err != nil || !strings.Contains(payload, "new while off") {
		t.Fatalf("discussion payload = %q %v", payload, err)
	}
	// Repeated resume must be idempotent.
	if err := pmdb.ResumeSyncCapture(d, 1); err != nil {
		t.Fatalf("second ResumeSyncCapture: %v", err)
	}
	var outbox int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&outbox); err != nil || outbox != 4 {
		t.Fatalf("outbox after second resume = %d %v, want 4", outbox, err)
	}
}

// DisableSync records key-row hashes so edits to an existing discussion_log
// row (metadata/session_id) during the disabled window are queued on resume.
func TestResumeSyncCaptureDetectsExistingKeyRowEdit(t *testing.T) {
	d := newTestDB(t)
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','hello','{}','2026-01-01')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := SaveConfig(root, Config{Enabled: true, ProjectID: "prj_test", ServerURL: "https://aipmc.test", BaselineSeq: 1, BaselineEpoch: 1, DeviceID: "dev_a"}); err != nil {
		t.Fatal(err)
	}
	if err := DisableSync(d, root); err != nil {
		t.Fatalf("DisableSync: %v", err)
	}
	execT(t, d, `UPDATE discussion_log SET session_id='s2', metadata='{"changed":"yes"}' WHERE id='d1'`)
	if err := pmdb.ResumeSyncCapture(d, 1); err != nil {
		t.Fatalf("ResumeSyncCapture: %v", err)
	}
	var op, payload string
	var base int64
	if err := d.QueryRow(`SELECT op, base_version, payload_json FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND record_key='["d1"]'`).Scan(&op, &base, &payload); err != nil {
		t.Fatalf("outbox update: %v", err)
	}
	if op != "update" || base != 1 || !strings.Contains(payload, `"session_id":"s2"`) || !strings.Contains(payload, "changed") {
		t.Fatalf("queued key update = op:%s base:%d payload:%s", op, base, payload)
	}
	if err := pmdb.ResumeSyncCapture(d, 1); err != nil {
		t.Fatalf("second ResumeSyncCapture: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='discussion_log'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("outbox after second resume = %d %v, want 1", n, err)
	}
}

// Rebind replay must keep a pending key-capture delete instead of dropping it
// and resurrecting the baseline row.
func TestRebindKeyCaptureDeleteNotDropped(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	execT(t, main, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d-del','s1','user','claude-code','server copy','2026-01-01')`)
	outboxRow(t, old, "o-del", "discussion_log", `["d-del"]`, "delete", 1, nil, "")
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()
	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM discussion_log WHERE id='d-del'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("discussion row resurrected after rebind: count=%d %v", n, err)
	}
	var base int64
	if err := main.QueryRow(`SELECT base_version FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND record_key='["d-del"]' AND op='delete'`).Scan(&base); err != nil || base != 5 {
		t.Fatalf("queued delete = base %d err=%v, want 5", base, err)
	}
	if sum.Deleted != 1 {
		t.Fatalf("rebind summary = %+v, want Deleted=1", sum)
	}
}

// The default sync HTTP client must not impose a 30s total-request timeout on
// large baseline/backup/chunk transfers, while still bounding response-header
// wait time.
func TestSyncHTTPClientNoTotalTimeout(t *testing.T) {
	c := NewClient("https://aipmc.test", "tok")
	if c.HTTP == nil || c.HTTP.Timeout != 0 {
		t.Fatalf("client HTTP timeout = %v, want 0 (no total limit)", c.HTTP)
	}
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout <= 0 {
		t.Fatalf("transport response header timeout missing: %#v", c.HTTP.Transport)
	}
}

// A large payload carrying a txn_id must still go through the chunk endpoint;
// otherwise a >7MiB txn op makes the normal push exceed the server body cap.
func TestEnginePushChunkedOpInsideTxn(t *testing.T) {
	d := newTestDB(t)
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=1, remote=0, cursor=1 WHERE id=1`)
	payload := `{"id":"d-big-txn","session_id":"s1","role":"user","source":"claude-code","content":"` + strings.Repeat("T", 600*1024) + `","metadata":"{}","created_at":"2026-12-28T00:00:02Z"}`
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-big-txn','discussion_log','["d-big-txn"]','insert',0,?,'txn-big','2026-01-01')`, payload)
	var mu sync.Mutex
	chunks := map[int]bool{}
	chunkPosts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects/prj_test/sync/chunk" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req struct {
			ChunkID string `json:"chunk_id"`
			Index   int    `json:"index"`
			Total   int    `json:"total"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		chunkPosts++
		chunks[req.Index] = true
		complete := len(chunks) == req.Total
		mu.Unlock()
		if !complete {
			_ = json.NewEncoder(w).Encode(PushResult{Results: []OpResult{{OpID: req.ChunkID, Status: "chunk_pending"}}, BaselineSeq: 1, HeadSeq: 1, BaselineEpoch: 1})
			return
		}
		_ = json.NewEncoder(w).Encode(PushResult{Results: []OpResult{{OpID: req.ChunkID, Status: "accepted", Seq: 2, Version: 2}}, BaselineSeq: 1, HeadSeq: 2, BaselineEpoch: 1})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok")
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: c, BaselineEpoch: 1}
	st, err := eng.PushOnce(context.Background(), 10)
	if err != nil {
		t.Fatalf("PushOnce: %v", err)
	}
	if st.Accepted != 1 || st.Sent != 1 || chunkPosts != 3 {
		t.Fatalf("summary=%+v chunkPosts=%d", st, chunkPosts)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox rows=%d err=%v", n, err)
	}
}

// A payload above the server's chunked-push limit must be paused as a clear
// err- conflict, not retried forever.
func TestEngineOversizedPayloadPoisonedNotRetried(t *testing.T) {
	oldMax := maxChunkedPayload
	maxChunkedPayload = pushChunkThreshold + 1
	defer func() { maxChunkedPayload = oldMax }()
	d := newTestDB(t)
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=1, remote=0, cursor=1 WHERE id=1`)
	payload := strings.Repeat("X", pushChunkThreshold+10)
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-huge','discussion_log','["d-huge"]','insert',0,?,'','2026-01-01')`, payload)
	eng := newTestEngine(d, newFakeServer())
	sum, err := eng.PushOnce(context.Background(), 10)
	if err != nil {
		t.Fatalf("PushOnce: %v", err)
	}
	if sum.Errors != 1 || sum.Sent != 0 {
		t.Fatalf("summary=%+v, want Errors=1 Sent=0", sum)
	}
	var note string
	if err := d.QueryRow(`SELECT fields_json FROM _aipmc_sync_conflicts WHERE table_name='discussion_log' AND record_key='["d-huge"]'`).Scan(&note); err != nil || !strings.Contains(note, "maximum chunked push size") {
		t.Fatalf("conflict note=%q err=%v", note, err)
	}
	sum, err = eng.PushOnce(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sent != 0 {
		t.Fatalf("oversized payload retried: %+v", sum)
	}
}

// field_select must preserve local edits made after the conflict paused the
// key; accept_remote must refuse instead of silently discarding them.
func TestResolveFieldSelectPreservesNewerLocalEdit(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	eng, d := setupTaskConflict(t, f, "title", "title")
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Conflict != 1 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 {
		t.Fatalf("conflicts = %+v", list)
	}
	execT(t, d, `UPDATE tasks SET last_note='edited while paused' WHERE id='t1'`)
	if err := ResolveConflict(d, list[0].ID, ResolveAcceptRemote); err == nil || !strings.Contains(err.Error(), "newer pending local edit") {
		t.Fatalf("accept_remote with newer edit err=%v, want refusal", err)
	}
	if l, _ := ListConflicts(d); len(l) != 1 {
		t.Fatalf("refused accept_remote mutated conflicts: %+v", l)
	}
	if err := ResolveConflictSelect(d, list[0].ID, map[string]string{"title": "remote"}); err != nil {
		t.Fatalf("ResolveConflictSelect: %v", err)
	}
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t1'", "Remote")
	assertRow(t, d, "SELECT last_note FROM tasks WHERE id='t1'", "edited while paused")
	if err := func() error {
		if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
			if err != nil {
				return err
			}
			t.Fatalf("push after select: %+v", sum)
		}
		return nil
	}(); err != nil {
		t.Fatal(err)
	}
	got := *f.cur[`tasks|["t1"]`]
	if !strings.Contains(got, `"title":"Remote"`) || !strings.Contains(got, `"last_note":"edited while paused"`) {
		t.Fatalf("server payload = %s", got)
	}
}

// Legacy priority values that were already present in the base row must not
// block resolving an unrelated conflict (they remain untouched).
func TestResolveFieldSelectAllowsUnchangedLegacyPriority(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','high','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"title":"Task 1"`, `"title":"Remote"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET title='Local' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Conflict != 1 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 || list[0].Note != `["title"]` {
		t.Fatalf("conflicts = %+v", list)
	}
	if err := ResolveConflictSelect(d, list[0].ID, map[string]string{"title": "remote"}); err != nil {
		t.Fatalf("ResolveConflictSelect legacy priority: %v", err)
	}
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t1'", "Remote")
	assertRow(t, d, "SELECT priority FROM tasks WHERE id='t1'", "high")
}

// Bind must verify that the downloaded baseline belongs to the requested
// project/snapshot/seq, not blindly install whatever the server returned.
func TestBindRejectsBaselineProjectMismatch(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "bindMetaMaster")
	// Tamper the stored snapshot's embedded project_id metadata.
	f.mu.Lock()
	data := append([]byte(nil), f.snapshots[f.baselineSnap]...)
	f.mu.Unlock()
	tmp := filepath.Join(t.TempDir(), "tampered.db")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	tdb, err := sql.Open("sqlite", tmp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tdb.Exec(`UPDATE _aipmc_snapshot_meta SET value='other_project' WHERE key='project_id'`); err != nil {
		t.Fatal(err)
	}
	if err := tdb.Close(); err != nil {
		t.Fatal(err)
	}
	tampered, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.snapshots[f.baselineSnap] = tampered
	f.mu.Unlock()

	root, dbPath := newLocalDevice(t, home, "bindMetaDevice")
	_, err = Bind(ctx, BindOptions{
		ProjectRoot: root, DBPath: dbPath,
		ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_meta",
		HTTP: hc, AllowDiscard: true,
	})
	if err == nil || !strings.Contains(err.Error(), "baseline project_id") {
		t.Fatalf("Bind tampered baseline err = %v, want project_id mismatch", err)
	}
	ldb, oerr := sql.Open("sqlite", dbPath)
	if oerr != nil {
		t.Fatal(oerr)
	}
	defer ldb.Close()
	var baselineRows int
	if err := ldb.QueryRow(`SELECT COUNT(*) FROM discussion_log WHERE id='d1'`).Scan(&baselineRows); err != nil || baselineRows != 0 {
		t.Fatalf("Bind installed mismatched baseline rows: d1=%d err=%v", baselineRows, err)
	}
	var localContent string
	if err := ldb.QueryRow(`SELECT content FROM discussion_log WHERE id='local-only'`).Scan(&localContent); err != nil || localContent != "local" {
		t.Fatalf("local DB changed after rejected bind: %q %v", localContent, err)
	}
}
