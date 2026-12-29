package sync

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// 本地新建后立刻删除（还未推送过）：outbox 会 coalesce 成 delete base 0。
// 服务端对 cur==0 的 delete 返回 error（"delete of unknown key"），客户端必须
// 在发送前丢弃它，否则会产生无意义的 err- 毒丸冲突。
func TestPushDropsDeleteOfNeverSyncedKey(t *testing.T) {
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
	if sum.Sent != 0 || sum.Errors != 0 {
		t.Fatalf("delete of never-synced key must be dropped before send: %+v", sum)
	}
	if st, _ := LocalStateOf(d); st.Outbox != 0 || st.Conflicts != 0 {
		t.Fatalf("state after drop: %+v", st)
	}
	f.mu.Lock()
	head := f.head
	f.mu.Unlock()
	if head != 1 {
		t.Fatalf("server head changed to %d; delete must not be sent", head)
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
		Client:        &Client{BaseURL: "http://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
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
