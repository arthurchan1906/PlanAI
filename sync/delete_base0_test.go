package sync

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// 本地新建后立刻删除（还未推送过）：outbox coalesce 成 delete base 0，且同组还有
// 先前 insert。该 insert 可能已被服务端接受但响应丢失，因此 delete 必须发给
// 服务端确认；服务端对 cur==0 的 delete 返回 "delete of unknown key"，客户端
// 静默收敛（清 outbox/revision），不产生 err- 毒丸冲突。
func TestPushDeleteOfNeverSyncedKeySendsAndHeals(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	execT(t, d, `DELETE FROM tasks WHERE id='t1'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Sent != 1 || sum.Errors != 0 || sum.Merged != 1 {
		t.Fatalf("delete of never-synced key must be confirmed by server then healed: %+v", sum)
	}
	if st, _ := LocalStateOf(d); st.Outbox != 0 || st.Conflicts != 0 {
		t.Fatalf("state after heal: %+v", st)
	}
	f.mu.Lock()
	head := f.head
	f.mu.Unlock()
	if head != 1 {
		t.Fatalf("server head changed to %d; unknown delete must not be applied", head)
	}
}

// 发布（insert）已被服务端接受但响应丢失，随后本地撤回（delete 同为 base 0）：
// 推送 delete 时服务端返回冲突（远端行 == 本地曾发送的 insert 内容），客户端
// 把 delete 重定基到服务端版本并再次推送，最终本地/服务端都删除该行，下一次
// pull 不会把它重新变回本地行。
func TestPushWithdrawAfterLostInsertResponseConverges(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO shared_session_summaries (session_id, source, summary, created_at) VALUES ('s1','codex','summary text','2026-01-01')`)
	key := `["s1"]`
	var insertOpID, insertPayload string
	if err := d.QueryRow(`SELECT op_id, payload_json FROM _aipmc_sync_outbox WHERE table_name='shared_session_summaries' AND op='insert'`).Scan(&insertOpID, &insertPayload); err != nil {
		t.Fatal(err)
	}
	// Simulate the server having accepted the insert (seq 2) while the
	// response was lost: local outbox/revision were not updated.
	f.mu.Lock()
	f.head = 2
	f.ops[insertOpID] = 2
	f.revs["shared_session_summaries|"+key] = 2
	p := insertPayload
	f.cur["shared_session_summaries|"+key] = &p
	f.chg = append(f.chg, Change{Seq: 2, OpID: insertOpID, Table: "shared_session_summaries", Key: key, Op: "insert", Payload: &p})
	f.mu.Unlock()

	if err := WithdrawSummary(d, "s1"); err != nil {
		t.Fatal(err)
	}
	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client:        &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:         time.Millisecond,
		BaselineEpoch: 1,
	}
	st, err := SyncOnce(context.Background(), opts)
	if err != nil {
		t.Fatalf("SyncOnce: %v (stats %+v)", err, st)
	}
	var rows int
	if err := d.QueryRow(`SELECT COUNT(*) FROM shared_session_summaries WHERE session_id='s1'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("withdrawn summary reappeared locally: rows=%d", rows)
	}
	if ls, _ := LocalStateOf(d); ls.Outbox != 0 || ls.Conflicts != 0 {
		t.Fatalf("state after converge: %+v", ls)
	}
	f.mu.Lock()
	cur := f.cur["shared_session_summaries|"+key]
	head := f.head
	f.mu.Unlock()
	if cur != nil || head != 3 {
		t.Fatalf("server not converged: cur=%v head=%d", cur, head)
	}
}

// 兜底：若服务端仍返回 "delete of unknown key"（旧 outbox 残留/老二进制），
// 客户端应静默收敛（清 outbox/revision），而不是落 err- 毒丸。
func TestPushHealsDeleteOfUnknownKeyError(t *testing.T) {
	f := newFakeServer()
	f.rejectUnknownDelete = true
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	// 模拟一条已经发出的 delete（base>0 以绕过发送前丢弃）。
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-del','tasks','["t1"]','delete',1,NULL,'','2026-01-01')`)
	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client:        &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:         time.Millisecond,
		BaselineEpoch: 1,
	}
	st, err := SyncOnce(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if st.Errors != 0 {
		t.Fatalf("errors = %d, want 0 after healing delete-of-unknown", st.Errors)
	}
	if ls, _ := LocalStateOf(d); ls.Outbox != 0 || ls.Conflicts != 0 {
		t.Fatalf("state after heal: %+v", ls)
	}
}
