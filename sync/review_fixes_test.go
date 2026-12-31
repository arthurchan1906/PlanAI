package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pmdb "aipmc/db"
)

func TestSchemaVersionsInSync(t *testing.T) {
	if SchemaVersion != pmdb.SCHEMA_VERSION {
		t.Fatalf("sync.SchemaVersion=%d != db.SCHEMA_VERSION=%d", SchemaVersion, pmdb.SCHEMA_VERSION)
	}
	if SchemaVersion != 17 {
		t.Fatalf("schema version drifted: %d (expected 17; bump client+server together)", SchemaVersion)
	}
}

type pushHookTransport struct {
	h          http.Handler
	beforePush func()
}

func (t *pushHookTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/sync/push") && t.beforePush != nil {
		fn := t.beforePush
		t.beforePush = nil
		fn()
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

// C1: a key with pending outbox rows both inside and beyond the LIMIT page must
// be coalesced to its newest snapshot, and the field3 merge must not leave a
// stale sibling that reverts remote fields on the next push.
func TestPushMergesNewestSiblingBeyondLimit(t *testing.T) {
	f := newFakeServer()
	f.mu.Lock()
	f.head = 5
	f.baseline = 1
	f.revs[`tasks|["t1"]`] = 5
	f.cur[`tasks|["t1"]`] = strp(taskPayload("t1", "Remote Title", "todo"))
	f.mu.Unlock()

	d := newTestDB(t)
	execT(t, d, doneGateTaskInsert, "t1")
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE tasks SET status='in_progress' WHERE id='t1'`)
	for i := 0; i < 5; i++ {
		execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES (?, 's1','user','claude-code','x','2026-01-01')`, fmt.Sprintf("d%d", i))
	}
	execT(t, d, `UPDATE tasks SET last_note='local note' WHERE id='t1'`)

	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Conflict != 1 || sum.Merged != 1 {
		t.Fatalf("first push summary = %+v, want Conflict=1 Merged=1", sum)
	}
	if list, _ := ListConflicts(d); len(list) != 0 {
		t.Fatalf("unexpected conflicts: %+v", list)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("task outbox rows = %d %v, want 1", n, err)
	}
	var payload string
	if err := d.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "Remote Title") || !strings.Contains(payload, "local note") || !strings.Contains(payload, "in_progress") {
		t.Fatalf("merged payload = %s", payload)
	}
	for i := 0; i < 5; i++ {
		sum, err = eng.PushOnce(context.Background(), 3)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Sent == 0 {
			break
		}
	}
	f.mu.Lock()
	cur := f.cur[`tasks|["t1"]`]
	f.mu.Unlock()
	if cur == nil || !strings.Contains(*cur, "Remote Title") || !strings.Contains(*cur, "local note") || !strings.Contains(*cur, "in_progress") {
		t.Fatalf("server task after drain = %v (remote title must not be reverted)", cur)
	}
}

// C1 (concurrent variant): a local edit landing while the conflicting push is
// in flight must be folded into the merge; its stale sibling must be removed.
func TestPushConcurrentEditDuringConflictPreserved(t *testing.T) {
	f := newFakeServer()
	f.mu.Lock()
	f.head = 5
	f.revs[`tasks|["t1"]`] = 5
	f.cur[`tasks|["t1"]`] = strp(taskPayload("t1", "Remote Title", "todo"))
	f.mu.Unlock()

	d := newTestDB(t)
	execT(t, d, doneGateTaskInsert, "t1")
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE tasks SET status='in_progress' WHERE id='t1'`)
	tr := &pushHookTransport{h: f, beforePush: func() {
		execT(t, d, `UPDATE tasks SET last_note='concurrent note' WHERE id='t1'`)
	}}
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: tr}}}
	sum, err := eng.PushOnce(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Conflict != 1 || sum.Merged != 1 {
		t.Fatalf("first push summary = %+v", sum)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("outbox rows after concurrent collapse = %d %v, want 1", n, err)
	}
	var payload string
	if err := d.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "Remote Title") || !strings.Contains(payload, "concurrent note") {
		t.Fatalf("payload = %s", payload)
	}
	for i := 0; i < 3; i++ {
		sum, err = eng.PushOnce(context.Background(), 200)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Sent == 0 {
			break
		}
	}
	f.mu.Lock()
	cur := f.cur[`tasks|["t1"]`]
	f.mu.Unlock()
	if cur == nil || !strings.Contains(*cur, "Remote Title") || !strings.Contains(*cur, "concurrent note") {
		t.Fatalf("server task = %v", cur)
	}
}

// C2: a conflict at server version 0 (server has no revision for the key, e.g.
// a pre-upgrade seed for a post-baseline row) must auto-rebase to base 0 and
// converge instead of producing an unresolvable version-0 conflict.
func TestPushConflictVersionZeroRebasesAndConverges(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, doneGateTaskInsert, "t1")
	execT(t, d, doneGateTaskInsert, "t2")
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE tasks SET title='Post-baseline edit' WHERE id='t1'`)
	execT(t, d, `DELETE FROM tasks WHERE id='t2'`)

	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:  time.Millisecond, BaselineEpoch: 1,
	}
	if _, err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	var conflicts, outbox int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts`).Scan(&conflicts); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if conflicts != 0 || outbox != 0 {
		t.Fatalf("conflicts=%d outbox=%d, want 0/0", conflicts, outbox)
	}
	f.mu.Lock()
	cur := f.cur[`tasks|["t1"]`]
	rev := f.revs[`tasks|["t1"]`]
	f.mu.Unlock()
	if cur == nil || !strings.Contains(*cur, "Post-baseline edit") {
		t.Fatalf("server task = %v", cur)
	}
	var version int64
	if err := d.QueryRow(`SELECT version FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&version); err != nil || version != rev {
		t.Fatalf("local revision version = %d %v, want %d", version, err, rev)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='t2'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("t2 should stay deleted: %d %v", n, err)
	}
}

// C2 (relation path): commit_tasks rejected because the parent commit does not
// exist on the server must self-heal by queueing the commit insert first and
// retrying the relation, instead of becoming a permanent err- poison.
func TestPushCommitTasksMissingParentHealsCommitFirst(t *testing.T) {
	f := newFakeServer()
	f.validateCommitTasks = true
	d := newTestDB(t)
	hash := strings.Repeat("d", 40)
	execT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('c1','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, hash)
	execT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('c1','t1','2026-01-01')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE commit_tasks SET created_at='2026-01-02' WHERE commit_id='c1' AND task_id='t1'`)
	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:  time.Millisecond, BaselineEpoch: 1,
	}
	if _, err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	var conflicts, outbox int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts`).Scan(&conflicts); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if conflicts != 0 || outbox != 0 {
		t.Fatalf("conflicts=%d outbox=%d, want 0/0", conflicts, outbox)
	}
	f.mu.Lock()
	commitRev := f.revs[`commits|["c1"]`]
	relRev := f.revs[`commit_tasks|["c1","t1"]`]
	f.mu.Unlock()
	if commitRev == 0 || relRev == 0 {
		t.Fatalf("server revisions commit=%d relation=%d", commitRev, relRev)
	}
	var created string
	if err := d.QueryRow(`SELECT created_at FROM commit_tasks WHERE commit_id='c1' AND task_id='t1'`).Scan(&created); err != nil || created != "2026-01-02" {
		t.Fatalf("local relation created_at = %q %v", created, err)
	}
}

// I3: conflict field_select must not silently land status=done when another
// field conflicts; the synthetic status conflict must require an explicit
// choice, and choosing local keeps the task todo.
func TestResolveConflictSelectRequiresExplicitStatusChoice(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, doneGateTaskInsert, "t1")
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(strings.Replace(baseJSON, `"title":"Task 1"`, `"title":"Remote Title"`, 1), `"status":"todo"`, `"status":"done"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET title='Local Title' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Conflict != 1 || sum.Merged != 0 {
		t.Fatalf("push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 {
		t.Fatalf("conflicts = %+v", list)
	}
	cid := list[0].ID
	if !strings.Contains(list[0].Note, "title") || !strings.Contains(list[0].Note, "status") {
		t.Fatalf("conflicting fields = %q, want title+status", list[0].Note)
	}
	if err := ResolveConflictSelect(d, cid, map[string]string{"title": "local"}); err == nil || !strings.Contains(err.Error(), "status") {
		t.Fatalf("select without status choice err = %v, want missing status", err)
	}
	if err := ResolveConflictSelect(d, cid, map[string]string{"title": "local", "status": "local"}); err != nil {
		t.Fatalf("select title=local,status=local: %v", err)
	}
	var status, title string
	if err := d.QueryRow(`SELECT status, title FROM tasks WHERE id='t1'`).Scan(&status, &title); err != nil || status != "todo" || title != "Local Title" {
		t.Fatalf("task = %q/%q %v", status, title, err)
	}
}

// I3: the synthetic ["status"] conflict produced by the push auto-merge guard
// must be resolvable via --select status=local (used to fail with "has no
// conflicting fields to select").
func TestSelectResolvesSyntheticStatusConflict(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, doneGateTaskInsert, "t1")
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"status":"todo"`, `"status":"done"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET last_note='local note' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Conflict != 1 || sum.Merged != 0 {
		t.Fatalf("push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 || list[0].Note != `["status"]` {
		t.Fatalf("conflicts = %+v", list)
	}
	if err := ResolveConflictSelect(d, list[0].ID, map[string]string{"status": "local"}); err != nil {
		t.Fatalf("select status=local: %v", err)
	}
	var status, note string
	if err := d.QueryRow(`SELECT status, last_note FROM tasks WHERE id='t1'`).Scan(&status, &note); err != nil || status != "todo" || note != "local note" {
		t.Fatalf("task = %q/%q %v", status, note, err)
	}
}

// I4: accept_remote on an update-vs-remote-delete conflict must delete the
// local row and mark the revision deleted instead of failing forever with
// "remote payload unavailable".
func TestResolveAcceptRemoteOnRemoteDelete(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, doneGateTaskInsert, "t1")
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE tasks SET title='local edit' WHERE id='t1'`)
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = nil
	f.mu.Unlock()
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Conflict != 1 {
		t.Fatalf("push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 {
		t.Fatalf("conflicts = %+v", list)
	}
	if err := ResolveConflict(d, list[0].ID, ResolveAcceptRemote); err != nil {
		t.Fatalf("accept_remote on remote delete: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='t1'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("local task should be deleted, rows = %d %v", n, err)
	}
	var deleted int
	if err := d.QueryRow(`SELECT deleted FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&deleted); err != nil || deleted != 1 {
		t.Fatalf("revision deleted = %d %v, want 1", deleted, err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox = %d %v", n, err)
	}
}

// I9: a transaction group larger than the server's request caps must be split
// into ordered sub-groups so the outbox drains instead of hitting HTTP 413
// forever (BatchCreateCommits with >=501 commits produces >1000 ops in one txn).
func TestPushSplitsOversizedTxnGroup(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	seed := func(txn string, n int) {
		for i := 0; i < n; i++ {
			execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES (?, 'discussion_log', ?, 'insert', 0, ?, ?, '2026-01-01')`,
				fmt.Sprintf("op-%s-%d", txn, i), fmt.Sprintf(`["d-%s-%d"]`, txn, i), fmt.Sprintf(`{"id":"d-%s-%d","session_id":"s1","role":"user","source":"claude-code","content":"x","embedding_json":"","metadata":"{}","thread_id":"","created_at":"2026-01-01"}`, txn, i), txn)
		}
	}
	seed("txn-big", 700)
	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:  time.Millisecond, BaselineEpoch: 1,
	}
	st, err := SyncOnce(context.Background(), opts)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if st.Accepted != 700 {
		t.Fatalf("accepted = %d, want 700", st.Accepted)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox left = %d %v", n, err)
	}
	f.mu.Lock()
	for _, c := range f.pushCounts {
		if c > 1000 {
			f.mu.Unlock()
			t.Fatalf("push request exceeded server cap: %d ops", c)
		}
	}
	f.mu.Unlock()

	// Verify the chunking itself: 700 ops → 300 + 300 + 100 sub-groups.
	seed("txn-big2", 700)
	if err := (&Engine{DB: d}).splitOversizedTxnGroups(); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Query(`SELECT txn_id, COUNT(*) FROM _aipmc_sync_outbox GROUP BY txn_id ORDER BY txn_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var txn string
		var cnt int
		if err := rows.Scan(&txn, &cnt); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s:%d", txn, cnt))
	}
	want := []string{"txn-big2:300", "txn-big2~1:300", "txn-big2~2:100"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chunked groups = %v, want %v", got, want)
	}
}

// discard_local on a coalesced poison key must drop every pending outbox row
// for that key, not only the latest op_id (older siblings would otherwise
// re-push and become a new err- conflict).
func TestDiscardLocalDropsAllCoalescedRows(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE _aipmc_sync_state SET remote=1 WHERE id=1`)
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-1','discussion_log','["d9"]','insert',0,'{"id":"d9"}','','2026-01-01')`)
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-2','discussion_log','["d9"]','update',0,'{"id":"d9"}','','2026-01-01')`)
	execT(t, d, `INSERT INTO _aipmc_sync_conflicts (id, table_name, record_key, op_id, base_version, fields_json, created_at) VALUES ('err-op-2','discussion_log','["d9"]','op-2',0,'poison','2026-01-01')`)
	if err := ResolveConflict(d, "err-op-2", ResolveDiscardLocal); err != nil {
		t.Fatalf("discard_local: %v", err)
	}
	var outbox, conflicts int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&outbox); err != nil || outbox != 0 {
		t.Fatalf("outbox rows after discard_local = %d %v, want 0", outbox, err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts`).Scan(&conflicts); err != nil || conflicts != 0 {
		t.Fatalf("conflicts after discard_local = %d %v", conflicts, err)
	}
}
