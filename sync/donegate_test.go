package sync

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"
)

const doneGateTaskInsert = `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES (?, 'Task 1', 'todo', 'P1', 'phase1', '[]', '[]', '[]', '', '2026-12-28T00:00:00Z', NULL, 'plan-1', '2026-12-28T00:00:00Z')`

// Pull 追平后重跑 done-gate：被远端改动触及的 done 任务若没有 verified
// syncable commit，必须计入 DoneGateViolations；有证据的不报。
func TestPullDoneGateRecheck(t *testing.T) {
	f := newFakeServer()
	f.baseline, f.epoch = 5, 1
	f.chg = []Change{
		{Seq: 6, OpID: "o1", Table: "tasks", Key: `["t1"]`, Op: "update", Payload: strp(taskPayload("t1", "T1", "done"))},
		{Seq: 7, OpID: "o2", Table: "tasks", Key: `["t2"]`, Op: "update", Payload: strp(taskPayload("t2", "T2", "done"))},
	}
	f.head = 7

	d := newTestDB(t)
	if err := InitLocal(d, 5); err != nil {
		t.Fatal(err)
	}
	// t2 有 verified full-hash commit（不该报）；t1 没有。
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1`)
	execT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-2','c','main','`+strings.Repeat("a", 40)+`','committed','passed','approved','[]','2026-01-01','2026-01-01')`)
	execT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-2','t2','2026-01-01')`)
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)

	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client:        &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:         time.Millisecond,
		BaselineEpoch: 1,
	}
	st, err := SyncOnce(context.Background(), opts)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if st.Applied != 2 {
		t.Fatalf("applied = %d, want 2", st.Applied)
	}
	if st.DoneGateViolations != 1 {
		t.Fatalf("done_gate_violations = %d, want 1 (only t1)", st.DoneGateViolations)
	}
	// The recheck only flags — the pulled rows are still applied.
	assertRow(t, d, `SELECT status FROM tasks WHERE id='t1'`, "done")
	assertRow(t, d, `SELECT status FROM tasks WHERE id='t2'`, "done")
}

// Merge 把本地非 done 的任务合成为 done 时，若本地没有 verified syncable
// commit，必须回落到 status 字段冲突而不是静默接受。
func TestField3MergeIntoDoneRequiresVerifiedCommit(t *testing.T) {
	newCase := func(t *testing.T) (*fakeServer, *Engine, *sql.DB) {
		t.Helper()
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
		// Local changes only the title; merge would take status=done from remote.
		execT(t, d, `UPDATE tasks SET title='Local Title' WHERE id='t1'`)
		return f, newTestEngine(d, f), d
	}

	// Without a verified commit: fall back to a manual status conflict.
	_, eng, d := newCase(t)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Merged != 0 || sum.Conflict != 1 {
		t.Fatalf("merge without verified commit must conflict: %+v %v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 || list[0].Note != `["status"]` {
		t.Fatalf("conflicts = %+v %v, want fields [status]", list, err)
	}
	assertRow(t, d, `SELECT status FROM tasks WHERE id='t1'`, "todo")

	// With a verified syncable commit linked: the same merge auto-merges.
	_, eng2, d2 := newCase(t)
	execT(t, d2, `UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1`)
	execT(t, d2, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-1','c','main','`+strings.Repeat("b", 40)+`','committed','passed','approved','[]','2026-01-01','2026-01-01')`)
	execT(t, d2, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-1','t1','2026-01-01')`)
	execT(t, d2, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)
	sum2, err := eng2.PushOnce(context.Background(), 0)
	if err != nil || sum2.Merged != 1 {
		t.Fatalf("merge with verified commit must auto-merge: %+v %v", sum2, err)
	}
	if list2, _ := ListConflicts(d2); len(list2) != 0 {
		t.Fatalf("unexpected conflicts: %+v", list2)
	}
	assertRow(t, d2, `SELECT status FROM tasks WHERE id='t1'`, "done")
}

// commit_tasks 远端变更后必须重算 commits.task_id 旧镜像：否则没有关系行时
// commitTaskIDs/ListCommitsByTask 会回退到旧镜像，把已删关系“复活”。
func TestCommitTasksApplyRefreshesLegacyMirror(t *testing.T) {
	f := newFakeServer()
	f.baseline, f.epoch = 1, 1
	f.chg = []Change{{Seq: 2, OpID: "o1", Table: "commit_tasks", Key: `["commit-1","t1"]`, Op: "delete"}}
	f.head = 2

	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1`)
	execT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-1','c','main','`+strings.Repeat("c", 40)+`','committed','passed','approved','[]','2026-01-01','2026-01-01')`)
	// t2 更早，t1 更晚 → 删除 t1 后镜像应重算为 t2。
	execT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-1','t2','2026-01-01')`)
	execT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-1','t1','2026-01-02')`)
	execT(t, d, `UPDATE commits SET task_id='t2' WHERE id='commit-1'`)
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)

	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client:        &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:         time.Millisecond,
		BaselineEpoch: 1,
	}
	if _, err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("SyncOnce delete t1: %v", err)
	}
	assertRow(t, d, `SELECT task_id FROM commits WHERE id='commit-1'`, "t2")

	// Delete the last relation: mirror must become NULL (no phantom task link).
	f.chg = append(f.chg, Change{Seq: 3, OpID: "o2", Table: "commit_tasks", Key: `["commit-1","t2"]`, Op: "delete"})
	f.head = 3
	if _, err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("SyncOnce delete t2: %v", err)
	}
	var taskID sql.NullString
	if err := d.QueryRow(`SELECT task_id FROM commits WHERE id='commit-1'`).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if taskID.Valid && taskID.String != "" {
		t.Fatalf("commits.task_id mirror = %q, want NULL/empty after last relation deleted", taskID.String)
	}
}
