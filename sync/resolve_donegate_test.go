package sync

import (
	"context"
	"strings"
	"testing"
)

// Resolving a field conflict must re-check the done-gate after folding edits
// made while the conflict paused the key (and after applying explicit field
// choices): a merged status=done without a verified commit must be rejected.
func TestResolveConflictSelectRechecksDoneGateAfterNewerEdits(t *testing.T) {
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
	// Local changes only the title; the remote side moved status to done.
	execT(t, d, `UPDATE tasks SET title='Local Title' WHERE id='t1'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Conflict != 1 {
		t.Fatalf("push conflict = %+v %v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 {
		t.Fatalf("conflicts = %+v %v", list, err)
	}
	// A local edit made while the conflict paused the key sets status=done in
	// a newer outbox row.
	curJSON := taskJSON(t, d)
	newer := strings.Replace(curJSON, `"status":"todo"`, `"status":"done"`, 1)
	if newer == curJSON {
		t.Fatalf("fixture: status todo not found in %s", curJSON)
	}
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-newer','tasks','["t1"]','update',0,?,'','2026-01-02')`, newer)
	if err := ResolveConflictSelect(d, list[0].ID, map[string]string{"status": "local"}); err == nil || !strings.Contains(err.Error(), "verified commit") {
		t.Fatalf("ResolveConflictSelect err = %v, want verified-commit rejection", err)
	}
	assertRow(t, d, `SELECT status FROM tasks WHERE id='t1'`, "todo")
}
