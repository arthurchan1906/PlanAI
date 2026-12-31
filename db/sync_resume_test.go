package db

import "testing"

func TestSnapshotPausedKeyHashesFreshReplacesOldSnapshot(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := Bootstrap(); err != nil {
		t.Fatal(err)
	}
	d, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at)
		VALUES ('d1','s1','user','claude-code','first','{}','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err := SnapshotPausedKeyHashes(d); err != nil {
		t.Fatal(err)
	}
	var first string
	if err := d.QueryRow(`SELECT hash FROM pmai_paused_key_hash WHERE table_name='discussion_log' AND record_key='["d1"]'`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE discussion_log SET content='second' WHERE id='d1'`); err != nil {
		t.Fatal(err)
	}
	// Normal pause snapshots are idempotent: a repeated disable must keep the
	// first pause baseline so edits made while paused stay detectable.
	if err := SnapshotPausedKeyHashes(d); err != nil {
		t.Fatal(err)
	}
	var preserved string
	if err := d.QueryRow(`SELECT hash FROM pmai_paused_key_hash WHERE table_name='discussion_log' AND record_key='["d1"]'`).Scan(&preserved); err != nil {
		t.Fatal(err)
	}
	if preserved != first {
		t.Fatalf("normal repeat changed paused snapshot: %q -> %q", first, preserved)
	}

	// Restore detach must establish a fresh baseline at the restored content.
	if err := SnapshotPausedKeyHashesFresh(d); err != nil {
		t.Fatal(err)
	}
	var fresh string
	if err := d.QueryRow(`SELECT hash FROM pmai_paused_key_hash WHERE table_name='discussion_log' AND record_key='["d1"]'`).Scan(&fresh); err != nil {
		t.Fatal(err)
	}
	if fresh == "" || fresh == first {
		t.Fatalf("fresh snapshot was not replaced: first=%q fresh=%q", first, fresh)
	}
}
