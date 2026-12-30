package sync

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	pmdb "aipmc/db"
	"aipmc/store"
)

func taskCols() []string {
	return []string{
		"id", "title", "status", "priority", "phase",
		"acceptance_json", "related_docs_json", "related_decisions_json",
		"last_note", "updated_at", "roadmap_id", "plan_id", "created_at",
	}
}

func baseTaskMap() map[string]any {
	return map[string]any{
		"id": "t1", "title": "Task 1", "status": "todo", "priority": "P1", "phase": "phase1",
		"acceptance_json": "[]", "related_docs_json": "[]", "related_decisions_json": "[]",
		"last_note": "", "updated_at": "2026-12-28T00:00:00Z", "roadmap_id": nil,
		"plan_id": "plan-1", "created_at": "2026-12-28T00:00:00Z",
	}
}

func TestField3MergeUnits(t *testing.T) {
	base := baseTaskMap()
	local := baseTaskMap()
	local["status"] = "in_progress"
	local["last_note"] = "local note"
	local["updated_at"] = "2026-12-28T01:00:00Z"
	remote := baseTaskMap()
	remote["title"] = "Remote Title"
	remote["updated_at"] = "2026-12-28T02:00:00Z"

	mergedJSON, conflicts, err := field3Merge(base, local, remote, taskCols())
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("clean merge: conflicts=%v err=%v", conflicts, err)
	}
	m, err := parseJSONObject(mergedJSON)
	if err != nil {
		t.Fatal(err)
	}
	if m["title"] != "Remote Title" || m["status"] != "in_progress" || m["last_note"] != "local note" {
		t.Fatalf("merged = %v", m)
	}
	if m["updated_at"] != "2026-12-28T02:00:00Z" {
		t.Fatalf("updated_at = %v, want later timestamp", m["updated_at"])
	}

	// Both sides changed title differently → field conflict; updated_at is
	// metadata and still must not conflict.
	local["title"] = "Local Title"
	remote["title"] = "Other Title"
	_, conflicts, err = field3Merge(base, local, remote, taskCols())
	if err != nil || len(conflicts) != 1 || conflicts[0] != "title" {
		t.Fatalf("conflict merge: conflicts=%v err=%v", conflicts, err)
	}
}

func commitCols() []string {
	return []string{
		"id", "title", "summary", "evidence_summary", "review_notes", "branch",
		"commit_hash", "task_id", "decision_id", "status", "test_status",
		"review_status", "files_json", "created_at", "updated_at",
	}
}

func TestCommitField3MergeStrictStatusesAndLegacyTaskID(t *testing.T) {
	hash := strings.Repeat("a", 40)
	base := map[string]any{
		"id": "commit-9501b2e105d86031", "title": "T", "summary": "", "evidence_summary": "",
		"review_notes": "", "branch": "main", "commit_hash": hash, "task_id": "task-1",
		"decision_id": "", "status": "committed", "test_status": "failed", "review_status": "pending",
		"files_json": "[]", "created_at": "2026-01-01", "updated_at": "2026-01-01",
	}
	local := map[string]any{}
	remote := map[string]any{}
	for k, v := range base {
		local[k], remote[k] = v, v
	}
	local["review_status"], remote["review_status"] = "approved", "rejected"
	local["test_status"], remote["test_status"] = "auto", "passed"
	local["task_id"], remote["task_id"] = "task-2", "task-3"

	mergedJSON, conflicts, err := field3MergeTable("commits", base, local, remote, commitCols())
	if err != nil || len(conflicts) != 1 || conflicts[0] != "review_status" {
		t.Fatalf("commit merge: conflicts=%v err=%v (approved vs rejected must be a manual conflict)", conflicts, err)
	}
	m, err := parseJSONObject(mergedJSON)
	if err != nil {
		t.Fatal(err)
	}
	if m["review_status"] != "approved" || m["test_status"] != "passed" || m["task_id"] != "task-2" {
		t.Fatalf("merged commit = %v", m)
	}
	// approved vs rejected and passed vs failed are contradictory: both
	// columns must surface as conflicts instead of auto-picking a pass value.
	base["review_status"], base["test_status"] = "pending", "not_run"
	local["review_status"], remote["review_status"] = "approved", "rejected"
	local["test_status"], remote["test_status"] = "passed", "failed"
	_, conflicts, err = field3MergeTable("commits", base, local, remote, commitCols())
	if err != nil || len(conflicts) != 2 || conflicts[0] != "review_status" || conflicts[1] != "test_status" {
		t.Fatalf("contradictory commit merge: conflicts=%v err=%v", conflicts, err)
	}
	// Base-aware regression (Claude 09:32 P0): local unchanged from base,
	// remote explicitly downgraded to rejected/failed. The remote edit must
	// win — strictest ranking only applies when BOTH sides changed.
	base["review_status"], base["test_status"] = "auto", "auto"
	local["review_status"], local["test_status"] = "auto", "auto"
	remote["review_status"], remote["test_status"] = "rejected", "failed"
	mergedJSON, conflicts, err = field3MergeTable("commits", base, local, remote, commitCols())
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("base-aware commit merge: conflicts=%v err=%v", conflicts, err)
	}
	m, _ = parseJSONObject(mergedJSON)
	if m["review_status"] != "rejected" || m["test_status"] != "failed" {
		t.Fatalf("remote downgrade lost: %v", m)
	}
	// When both sides change differently, auto must not outrank an explicit
	// rejected review.
	base["review_status"], base["test_status"] = "pending", "not_run"
	local["review_status"], local["test_status"] = "auto", "auto"
	remote["review_status"], remote["test_status"] = "rejected", "failed"
	mergedJSON, conflicts, err = field3MergeTable("commits", base, local, remote, commitCols())
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("both-changed commit merge: conflicts=%v err=%v", conflicts, err)
	}
	m, _ = parseJSONObject(mergedJSON)
	if m["review_status"] != "rejected" || m["test_status"] != "failed" {
		t.Fatalf("strictest commit merge = %v", m)
	}
	if bad := validateMergedRow("commits", map[string]any{"id": "x", "commit_hash": "abc"}); len(bad) == 0 {
		t.Fatal("short commit_hash must fail validation")
	}
}

func commitPayloadJSON(t *testing.T, d *sql.DB, id string) string {
	t.Helper()
	var payload string
	if err := d.QueryRow(`SELECT json_object('id', id, 'title', title, 'summary', summary,
 'evidence_summary', evidence_summary, 'review_notes', review_notes, 'branch', branch,
 'commit_hash', commit_hash, 'task_id', task_id, 'decision_id', decision_id,
 'status', status, 'test_status', test_status, 'review_status', review_status,
 'files_json', files_json, 'created_at', created_at, 'updated_at', updated_at)
 FROM commits WHERE id=?`, id).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func commitTaskPayloadJSON(t *testing.T, d *sql.DB, commitID, taskID string) string {
	t.Helper()
	var payload string
	if err := d.QueryRow(`SELECT json_object('commit_id', commit_id, 'task_id', task_id, 'created_at', created_at)
 FROM commit_tasks WHERE commit_id=? AND task_id=?`, commitID, taskID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestCommitsAndCommitTasksSync(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	hash := strings.Repeat("c", 40)
	mkDevice := func() *sql.DB {
		d := newTestDB(t)
		for _, tid := range []string{"task-1", "task-2", "task-3"} {
			execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at)
 VALUES (?, ?, 'in_progress', 'P1', 'p', '[]', '[]', '[]', '', '2026-01-01', '2026-01-01')`, tid, tid)
		}
		return d
	}
	dA, dB := mkDevice(), mkDevice()
	key, err := pmdb.CommitRecordKey(dA, hash)
	if err != nil {
		t.Fatal(err)
	}
	cid := pmdb.CanonicalCommitID(key)
	insertCommit := `INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES (?, 'commit title', '', '', '', 'main', ?, 'task-1', '', 'committed', 'not_run', 'pending', '["a.go"]', '2026-01-01', '2026-01-01')`
	for _, d := range []*sql.DB{dA, dB} {
		execT(t, d, insertCommit, cid, hash)
		execT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, 'task-1', '2026-01-01')`, cid)
	}
	cKey := `["` + cid + `"]`
	ctKey := `["` + cid + `","task-1"]`
	f.seed("commits", cKey, strp(commitPayloadJSON(t, dA, cid)))
	f.seed("commit_tasks", ctKey, strp(commitTaskPayloadJSON(t, dA, cid, "task-1")))
	if err := InitLocal(dA, 1); err != nil {
		t.Fatal(err)
	}
	if err := InitLocal(dB, 1); err != nil {
		t.Fatal(err)
	}

	// A edits commit metadata and adds a second task relation.
	execT(t, dA, `UPDATE commits SET review_status='approved', test_status='passed', updated_at='2026-01-02' WHERE id=?`, cid)
	execT(t, dA, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, 'task-2', '2026-01-02')`, cid)
	engA, engB := newTestEngine(dA, f), newTestEngine(dB, f)
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Accepted != 2 {
		t.Fatalf("A push: %+v %v", sum, err)
	}
	if sum, err := engB.PullOnce(ctx, 0); err != nil || sum.Applied != 2 {
		t.Fatalf("B pull: %+v %v", sum, err)
	}
	assertRow(t, dB, "SELECT review_status FROM commits WHERE id='"+cid+"'", "approved")
	assertRow(t, dB, "SELECT test_status FROM commits WHERE id='"+cid+"'", "passed")
	if n := len(commitTaskIDsForTest(t, dB, cid)); n != 2 {
		t.Fatalf("B commit_tasks = %d, want 2", n)
	}

	// Both devices independently create the same relation with different
	// timestamps. The second push conflicts, auto-merges created_at (earliest),
	// rebases, and succeeds on retry.
	execT(t, dA, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, 'task-3', '2026-01-03')`, cid)
	execT(t, dB, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, 'task-3', '2026-01-04')`, cid)
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("A push task-3: %+v %v", sum, err)
	}
	if sum, err := engB.PushOnce(ctx, 0); err != nil || sum.Merged != 1 {
		t.Fatalf("B conflict merge: %+v %v", sum, err)
	}
	if sum, err := engB.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("B retry push: %+v %v", sum, err)
	}
	assertRow(t, dB, `SELECT created_at FROM commit_tasks WHERE commit_id='`+cid+`' AND task_id='task-3'`, "2026-01-03")

	// Legacy short hashes are local-only: updates do not enter the outbox.
	execT(t, dA, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-short','short','main','abc1234','committed','auto','auto','[]','2026-01-01','2026-01-01')`)
	execT(t, dA, `UPDATE commits SET title='short2' WHERE id='commit-short'`)
	if st, err := LocalStateOf(dA); err != nil || st.Outbox != 0 {
		t.Fatalf("legacy commit captured outbox=%d err=%v", st.Outbox, err)
	}
}

// TestRekeyCommitPushesCommitAndRelationToB covers Claude 10:05 P1: a legacy
// short-hash row rekeyed while sync is enabled must enqueue the new canonical
// commit and commit_tasks relation, and B must receive both.
func TestRekeyCommitPushesCommitAndRelationToB(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	dA := newTestDB(t)
	execT(t, dA, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at)
 VALUES ('task-1','t','in_progress','P1','p','[]','[]','[]','','2026-01-01','2026-01-01')`)
	full := strings.Repeat("e", 40)
	execT(t, dA, `INSERT INTO commits (id, title, branch, commit_hash, task_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-legacy','','main',?,'task-1','committed','auto','auto','[]','2026-01-01','2026-01-01')`, full[:7])
	execT(t, dA, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-legacy','task-1','2026-01-01')`)
	if err := InitLocal(dA, 1); err != nil {
		t.Fatal(err)
	}
	// The legacy short-hash row is filtered out of InitLocal revisions.
	if st, err := LocalStateOf(dA); err != nil || st.Outbox != 0 {
		t.Fatalf("initial outbox=%d err=%v", st.Outbox, err)
	}
	c, err := store.CreateCommit("", "dedup", "", "", "", "main", full, "task-1", "", "committed", "passed", "approved", nil)
	if err != nil {
		t.Fatalf("CreateCommit rekey: %v", err)
	}
	cid := c["id"].(string)
	key, err := pmdb.CommitRecordKey(dA, full)
	if err != nil {
		t.Fatal(err)
	}
	if cid != pmdb.CanonicalCommitID(key) {
		t.Fatalf("id = %s, want %s", cid, pmdb.CanonicalCommitID(key))
	}
	engA := newTestEngine(dA, f)
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Sent != 2 || sum.Accepted != 2 {
		t.Fatalf("A push rekeyed commit: %+v %v", sum, err)
	}
	dB := newTestDB(t)
	if err := InitLocal(dB, 1); err != nil {
		t.Fatal(err)
	}
	engB := newTestEngine(dB, f)
	if sum, err := engB.PullOnce(ctx, 0); err != nil || sum.Applied != 2 {
		t.Fatalf("B pull rekeyed commit: %+v %v", sum, err)
	}
	assertRow(t, dB, "SELECT title FROM commits WHERE id='"+cid+"'", "dedup")
	assertRow(t, dB, "SELECT commit_hash FROM commits WHERE id='"+cid+"'", full)
	assertRow(t, dB, "SELECT task_id FROM commit_tasks WHERE commit_id='"+cid+"'", "task-1")
}

func commitTaskIDsForTest(t *testing.T, d *sql.DB, commitID string) []string {
	t.Helper()
	rows, err := d.Query(`SELECT task_id FROM commit_tasks WHERE commit_id=? ORDER BY task_id`, commitID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			t.Fatal(err)
		}
		out = append(out, tid)
	}
	return out
}

// setupTaskConflict creates a task on both sides; remote (server) moves to
// version 2 changing `remoteField` to "Remote", local edits `localField` to
// "Local". The returned engine has a pending local outbox op based on v1.
func setupTaskConflict(t *testing.T, f *fakeServer, localField, remoteField string) (*Engine, *sql.DB) {
	t.Helper()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	var baseJSON string
	if err := d.QueryRow(`SELECT json_object('id', id, 'title', title, 'status', status, 'priority', priority, 'phase', phase,
 'acceptance_json', acceptance_json, 'related_docs_json', related_docs_json, 'related_decisions_json', related_decisions_json,
 'last_note', last_note, 'updated_at', updated_at, 'roadmap_id', roadmap_id, 'plan_id', plan_id, 'created_at', created_at) FROM tasks WHERE id='t1'`).Scan(&baseJSON); err != nil {
		t.Fatal(err)
	}
	remoteJSON := strings.Replace(baseJSON, `"`+remoteField+`":"`+taskFieldValue(remoteField)+`"`, `"`+remoteField+`":"Remote"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET `+localField+`='Local' WHERE id='t1'`)
	return newTestEngine(d, f), d
}

func taskFieldValue(field string) string {
	switch field {
	case "title":
		return "Task 1"
	case "status":
		return "todo"
	case "priority":
		return "P1"
	case "phase":
		return "phase1"
	case "last_note":
		return ""
	}
	return ""
}

func TestPushField3AutoMergesTasks(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	eng, d := setupTaskConflict(t, f, "status", "title")
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Conflict != 1 || sum.Merged != 1 || sum.Accepted != 0 {
		t.Fatalf("auto merge push: %+v %v", sum, err)
	}
	if list, _ := ListConflicts(d); len(list) != 0 {
		t.Fatalf("clean merge recorded a conflict: %+v", list)
	}
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t1'", "Remote")
	assertRow(t, d, "SELECT status FROM tasks WHERE id='t1'", "Local")
	var base int64
	if err := d.QueryRow("SELECT base_version FROM _aipmc_sync_outbox WHERE table_name='tasks'").Scan(&base); err != nil || base != 2 {
		t.Fatalf("rebased outbox base = %d %v, want 2", base, err)
	}
	// Next push carries the merged row and the server accepts it.
	sum, err = eng.PushOnce(ctx, 0)
	if err != nil || sum.Accepted != 1 {
		t.Fatalf("push merged: %+v %v", sum, err)
	}
	got := *f.cur[`tasks|["t1"]`]
	if !strings.Contains(got, `"title":"Remote"`) || !strings.Contains(got, `"status":"Local"`) {
		t.Fatalf("server task payload = %s", got)
	}
}

func TestPushField3ConflictThenResolve(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	eng, d := setupTaskConflict(t, f, "title", "title")
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Conflict != 1 || sum.Merged != 0 {
		t.Fatalf("field conflict push: %+v %v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 || list[0].Note != `["title"]` {
		t.Fatalf("conflict row: %+v %v", list, err)
	}
	if err := ResolveConflict(d, list[0].ID, ResolveKeepLocal); err != nil {
		t.Fatalf("keep_local: %v", err)
	}
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("push after keep_local: %+v %v", sum, err)
	}
	if got := *f.cur[`tasks|["t1"]`]; !strings.Contains(got, `"title":"Local"`) {
		t.Fatalf("server task payload after keep_local = %s", got)
	}
}

func TestResolveAcceptRemoteOnTaskConflict(t *testing.T) {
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
	if err := ResolveConflict(d, list[0].ID, ResolveAcceptRemote); err != nil {
		t.Fatalf("accept_remote: %v", err)
	}
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t1'", "Remote")
	if outbox, _ := LocalStateOf(d); outbox.Outbox != 0 {
		t.Fatalf("outbox after accept_remote = %d", outbox.Outbox)
	}
}

func taskJSON(t *testing.T, d *sql.DB) string {
	t.Helper()
	return taskJSONFor(t, d, "t1")
}

func taskJSONFor(t *testing.T, d *sql.DB, id string) string {
	t.Helper()
	var s string
	if err := d.QueryRow(`SELECT json_object('id', id, 'title', title, 'status', status, 'priority', priority, 'phase', phase,
 'acceptance_json', acceptance_json, 'related_docs_json', related_docs_json, 'related_decisions_json', related_decisions_json,
 'last_note', last_note, 'updated_at', updated_at, 'roadmap_id', roadmap_id, 'plan_id', plan_id, 'created_at', created_at) FROM tasks WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestResolveFieldSelectOnTaskConflict(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"title":"Task 1"`, `"title":"Remote Title"`, 1)
	remoteJSON = strings.Replace(remoteJSON, `"status":"todo"`, `"status":"done"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET title='Local Title', status='in_progress' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Conflict != 1 || sum.Merged != 0 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 || list[0].Note != `["status","title"]` {
		t.Fatalf("conflict fields = %+v", list)
	}
	if err := ResolveConflictSelect(d, list[0].ID, map[string]string{"title": "remote", "status": "local"}); err != nil {
		t.Fatalf("ResolveConflictSelect: %v", err)
	}
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t1'", "Remote Title")
	assertRow(t, d, "SELECT status FROM tasks WHERE id='t1'", "in_progress")
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("push after field_select: %+v %v", sum, err)
	}
	got := *f.cur[`tasks|["t1"]`]
	if !strings.Contains(got, `"title":"Remote Title"`) || !strings.Contains(got, `"status":"in_progress"`) {
		t.Fatalf("server task payload after field_select = %s", got)
	}
}

// TestField3CoalescesPendingOpsAndKeepsRemoteField covers Claude 17:05 #1:
// two pending full-row ops for the same task must be coalesced before pushing,
// otherwise the older op's snapshot rolls back a field changed remotely while
// the key was offline.
func TestField3CoalescesPendingOpsAndKeepsRemoteField(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task A','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"title":"Task A"`, `"title":"Remote Title"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 5
	f.revs[`tasks|["t1"]`] = 5
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	// Two local edits while offline → two pending full-row ops, both still
	// carrying title "Task A".
	execT(t, d, `UPDATE tasks SET status='in_progress' WHERE id='t1'`)
	execT(t, d, `UPDATE tasks SET last_note='local note' WHERE id='t1'`)
	var pending int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='tasks'").Scan(&pending); err != nil || pending != 2 {
		t.Fatalf("pending ops = %d %v, want 2", pending, err)
	}
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 1 || sum.Conflict != 1 || sum.Merged != 1 || sum.Accepted != 0 {
		t.Fatalf("coalesced merge push: %+v %v", sum, err)
	}
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t1'", "Remote Title")
	assertRow(t, d, "SELECT status FROM tasks WHERE id='t1'", "in_progress")
	assertRow(t, d, "SELECT last_note FROM tasks WHERE id='t1'", "local note")
	if st, _ := LocalStateOf(d); st.Outbox != 1 {
		t.Fatalf("outbox after coalesced merge = %d, want 1", st.Outbox)
	}
	if list, _ := ListConflicts(d); len(list) != 0 {
		t.Fatalf("coalesced merge left conflicts: %+v", list)
	}
	// Next push carries the merged snapshot; remote's title must survive.
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("push merged: %+v %v", sum, err)
	}
	got := *f.cur[`tasks|["t1"]`]
	if !strings.Contains(got, `"title":"Remote Title"`) || !strings.Contains(got, `"status":"in_progress"`) || !strings.Contains(got, `"last_note":"local note"`) {
		t.Fatalf("server payload after coalesced merge = %s", got)
	}
}

// TestSyncOnceDrainsAfterAutoMerge covers Claude 17:05 #2: a cycle whose push
// result is Merged>0 (Accepted=0) must keep draining instead of waiting for
// the next poll tick.
func TestSyncOnceDrainsAfterAutoMerge(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	eng, d := setupTaskConflict(t, f, "status", "title")
	st, err := SyncOnce(ctx, WorkerOptions{DB: d, ProjectID: "prj_test", Client: eng.Client, Pause: time.Millisecond})
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if st.Merged != 1 || st.Accepted != 1 {
		t.Fatalf("SyncOnce stats = %+v, want Merged=1 Accepted=1 in one cycle", st)
	}
	got := *f.cur[`tasks|["t1"]`]
	if !strings.Contains(got, `"title":"Remote"`) || !strings.Contains(got, `"status":"Local"`) {
		t.Fatalf("server payload = %s", got)
	}
}

// TestPushCoalescesKeyAcrossLimitBoundary covers Claude 17:14 #2: LIMIT must
// not split a key's pending ops across batches; the key's ops are fetched in
// full before coalescing so the newest snapshot wins.
func TestPushCoalescesKeyAcrossLimitBoundary(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t2','Task 2','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseT1 := taskJSONFor(t, d, "t1")
	baseT2 := taskJSONFor(t, d, "t2")
	remoteT2 := strings.Replace(baseT2, `"title":"Task 2"`, `"title":"Remote Task 2"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseT1))
	f.seed("tasks", `["t2"]`, strp(baseT2))
	f.mu.Lock()
	f.head = 5
	f.revs[`tasks|["t2"]`] = 5
	f.cur[`tasks|["t2"]`] = strp(remoteT2)
	f.mu.Unlock()

	// Outbox rowid order: t1 op, t2 op#1, t2 op#2 — LIMIT 2 lands inside t2.
	execT(t, d, `UPDATE tasks SET status='blocked' WHERE id='t1'`)
	execT(t, d, `UPDATE tasks SET status='in_progress' WHERE id='t2'`)
	execT(t, d, `UPDATE tasks SET last_note='note t2' WHERE id='t2'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(ctx, 2)
	if err != nil || sum.Sent != 2 || sum.Accepted != 1 || sum.Merged != 1 {
		t.Fatalf("boundary push: %+v %v", sum, err)
	}
	// The t2 merge must keep remote's title plus the latest local snapshot.
	assertRow(t, d, "SELECT title FROM tasks WHERE id='t2'", "Remote Task 2")
	assertRow(t, d, "SELECT status FROM tasks WHERE id='t2'", "in_progress")
	assertRow(t, d, "SELECT last_note FROM tasks WHERE id='t2'", "note t2")
	if sum, err := eng.PushOnce(ctx, 10); err != nil || sum.Accepted != 1 {
		t.Fatalf("push merged t2: %+v %v", sum, err)
	}
	got := *f.cur[`tasks|["t2"]`]
	if !strings.Contains(got, `"title":"Remote Task 2"`) || !strings.Contains(got, `"status":"in_progress"`) || !strings.Contains(got, `"last_note":"note t2"`) {
		t.Fatalf("server t2 payload = %s", got)
	}
	if !strings.Contains(*f.cur[`tasks|["t1"]`], `"status":"blocked"`) {
		t.Fatalf("server t1 payload = %s", *f.cur[`tasks|["t1"]`])
	}
}

// TestField3MergeRejectsInvalidMergedTask covers Claude 17:05 #5: a merged
// row that violates lightweight task constraints (priority ∉ P0/P1/P2) must
// become a field conflict instead of being silently applied.
func TestField3MergeRejectsInvalidMergedTask(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"priority":"P1"`, `"priority":"P9"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 5
	f.revs[`tasks|["t1"]`] = 5
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET status='in_progress' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Conflict != 1 || sum.Merged != 0 {
		t.Fatalf("invalid merge push: %+v %v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 || list[0].Note != `["priority"]` {
		t.Fatalf("conflicts = %+v %v, want fields [priority]", list, err)
	}
	assertRow(t, d, "SELECT priority FROM tasks WHERE id='t1'", "P1")
}

// TestTaskNotesSyncAppendOnly covers M2b task_notes sync: notes are append-only
// (key capture, payload frozen at push time) and propagate A → B.
func TestTaskNotesSyncAppendOnly(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	insertTask := `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`
	dA := newTestDB(t)
	execT(t, dA, insertTask)
	if err := InitLocal(dA, 1); err != nil {
		t.Fatal(err)
	}
	f.seed("tasks", `["t1"]`, strp(taskJSON(t, dA)))

	dB := newTestDB(t)
	execT(t, dB, insertTask)
	if err := InitLocal(dB, 1); err != nil {
		t.Fatal(err)
	}

	execT(t, dA, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('tn1','t1','note from A','append','2026-12-28T01:00:00Z')`)
	engA := newTestEngine(dA, f)
	engB := newTestEngine(dB, f)
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("A push note: %+v %v", sum, err)
	}
	if sum, err := engB.PullOnce(ctx, 0); err != nil || sum.Applied != 1 {
		t.Fatalf("B pull note: %+v %v", sum, err)
	}
	assertRow(t, dB, "SELECT content FROM task_notes WHERE id='tn1'", "note from A")
	assertRow(t, dB, "SELECT task_id FROM task_notes WHERE id='tn1'", "t1")
	// task_notes updates stay append-only (not captured); v17 captures DELETE
	// so hard deletion of note content propagates to other devices.
	execT(t, dA, `UPDATE task_notes SET content='changed' WHERE id='tn1'`)
	if st, _ := LocalStateOf(dA); st.Outbox != 0 {
		t.Fatalf("task_notes update captured %d outbox rows, want 0", st.Outbox)
	}
	execT(t, dA, `DELETE FROM task_notes WHERE id='tn1'`)
	var op string
	var payload sql.NullString
	if err := dA.QueryRow(`SELECT op, payload_json FROM _aipmc_sync_outbox WHERE table_name='task_notes' AND record_key='["tn1"]'`).Scan(&op, &payload); err != nil || op != "delete" || payload.Valid {
		t.Fatalf("task_notes delete outbox op=%q payload=%v err=%v", op, payload, err)
	}
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 {
		t.Fatalf("A push note delete: %+v %v", sum, err)
	}
	if sum, err := engB.PullOnce(ctx, 0); err != nil || sum.Applied != 1 {
		t.Fatalf("B pull note delete: %+v %v", sum, err)
	}
	assertCount(t, dB, "SELECT COUNT(*) FROM task_notes WHERE id='tn1'", 0)
}

// TestResolveFieldSelectErrors covers Claude 17:35 #7: invalid choices, unknown
// fields and partial selections must be rejected without touching the conflict.
func TestResolveFieldSelectErrors(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"title":"Task 1"`, `"title":"Remote Title"`, 1)
	remoteJSON = strings.Replace(remoteJSON, `"status":"todo"`, `"status":"done"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET title='Local Title', status='in_progress' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Conflict != 1 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 {
		t.Fatalf("conflicts = %+v", list)
	}
	id := list[0].ID
	for name, choices := range map[string]map[string]string{
		"bad choice":    {"title": "both", "status": "local"},
		"unknown field": {"title": "remote", "status": "local", "bogus": "local"},
		"missing field": {"title": "remote"}, // no choice for status
		"empty":         {},
	} {
		if err := ResolveConflictSelect(d, id, choices); err == nil {
			t.Fatalf("%s: ResolveConflictSelect unexpectedly succeeded", name)
		}
	}
	if l, _ := ListConflicts(d); len(l) != 1 {
		t.Fatalf("failed selections modified conflicts: %+v", l)
	}
}

// TestResolveFieldSelectRejectsInvalidRow covers Claude 17:35 #1: an explicit
// selection must pass the same task-constraint check as automatic merge.
func TestResolveFieldSelectRejectsInvalidRow(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	baseJSON := taskJSON(t, d)
	remoteJSON := strings.Replace(baseJSON, `"priority":"P1"`, `"priority":"P9"`, 1)
	f.seed("tasks", `["t1"]`, strp(baseJSON))
	f.mu.Lock()
	f.head = 2
	f.revs[`tasks|["t1"]`] = 2
	f.cur[`tasks|["t1"]`] = strp(remoteJSON)
	f.mu.Unlock()
	execT(t, d, `UPDATE tasks SET priority='P8' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	if sum, err := eng.PushOnce(ctx, 0); err != nil || sum.Conflict != 1 || sum.Merged != 0 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	list, _ := ListConflicts(d)
	if len(list) != 1 || list[0].Note != `["priority"]` {
		t.Fatalf("conflicts = %+v", list)
	}
	for _, side := range []string{"local", "remote"} {
		if err := ResolveConflictSelect(d, list[0].ID, map[string]string{"priority": side}); err == nil || !strings.Contains(err.Error(), "constraint") {
			t.Fatalf("select %s: err = %v, want constraint error", side, err)
		}
	}
	if l, _ := ListConflicts(d); len(l) != 1 {
		t.Fatalf("failed select modified conflicts: %+v", l)
	}
}
