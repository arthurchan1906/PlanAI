package sync

import (
	"testing"

	pmdb "aipmc/db"
)

// Edits made to a key-capture row while sync capture is off are only
// detectable through the pause-time hash snapshot. Rebind must reproduce the
// edit instead of silently keeping the remote baseline row.
func TestRebindPreservesCaptureOffDiscussionLogEdit(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	execT(t, main, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','baseline','{}','2026-01-01')`)
	execT(t, old, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','before-off','{}','2026-01-01')`)
	oldRevisionRow(t, old, "discussion_log", `["d1"]`, 5, nil)
	if err := pmdb.SnapshotPausedKeyHashes(old); err != nil {
		t.Fatal(err)
	}
	execT(t, old, `UPDATE discussion_log SET content='edited-while-off' WHERE id='d1'`)
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()

	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	if err := main.QueryRow(`SELECT content FROM discussion_log WHERE id='d1'`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "edited-while-off" {
		t.Fatalf("discussion_log content = %q, want local paused edit", content)
	}
	var outbox int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND record_key='["d1"]' AND op='update'`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("discussion_log update outbox = %d, want 1", outbox)
	}
	if sum.Updated != 1 {
		t.Fatalf("summary = %+v, want one updated key row", sum)
	}
}

// A key-capture row deleted while capture was off must not be resurrected by
// the remote baseline during rebind.
func TestRebindPreservesCaptureOffKeyDelete(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	execT(t, main, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','baseline','{}','2026-01-01')`)
	execT(t, old, `INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES ('d1','s1','user','claude-code','before-off','{}','2026-01-01')`)
	oldRevisionRow(t, old, "discussion_log", `["d1"]`, 5, nil)
	if err := pmdb.SnapshotPausedKeyHashes(old); err != nil {
		t.Fatal(err)
	}
	execT(t, old, `DELETE FROM discussion_log WHERE id='d1'`)
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()

	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := main.QueryRow(`SELECT COUNT(*) FROM discussion_log WHERE id='d1'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("discussion_log row count = %d, want deleted paused row to stay deleted", rows)
	}
	var outbox int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='discussion_log' AND record_key='["d1"]' AND op='delete'`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("discussion_log delete outbox = %d, want 1", outbox)
	}
	if sum.Deleted != 1 {
		t.Fatalf("summary = %+v, want one deleted key row", sum)
	}
}

// task_notes is append-only for normal sync, but an edit made while capture
// was off is a user-visible difference. Rebind must surface it as a conflict
// instead of silently replacing the local note with the remote baseline.
func TestRebindReportsCaptureOffTaskNoteEdit(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	insertTaskRow(t, main, "t1", "T1", "todo")
	insertTaskRow(t, old, "t1", "T1", "todo")
	execT(t, main, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('n1','t1','remote-note','append','2026-01-01')`)
	execT(t, old, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('n1','t1','before-off','append','2026-01-01')`)
	oldRevisionRow(t, old, "task_notes", `["n1"]`, 5, nil)
	if err := pmdb.SnapshotPausedKeyHashes(old); err != nil {
		t.Fatal(err)
	}
	execT(t, old, `UPDATE task_notes SET content='edited-while-off' WHERE id='n1'`)
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()

	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	if err := main.QueryRow(`SELECT content FROM task_notes WHERE id='n1'`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "edited-while-off" {
		t.Fatalf("task_notes content = %q, want local paused edit retained for resolution", content)
	}
	var conflicts int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_conflicts WHERE table_name='task_notes' AND record_key='["n1"]'`).Scan(&conflicts); err != nil {
		t.Fatal(err)
	}
	if conflicts != 1 {
		t.Fatalf("task_notes conflicts = %d, want 1", conflicts)
	}
	var outbox int
	if err := main.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='task_notes' AND record_key='["n1"]' AND op='update'`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("task_notes update outbox = %d, want 1", outbox)
	}
	if sum.Conflicts != 1 {
		t.Fatalf("summary = %+v, want one conflict", sum)
	}
}
