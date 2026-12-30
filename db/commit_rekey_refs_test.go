package db

import (
	"strings"
	"testing"
)

func TestRekeyCommitIDRefusesSyncedBugReference(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	oldID := "commit-old-bug"
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES (?, 'c', 'main', ?, 'committed', 'auto', 'auto', '[]', '2026-01-01', '2026-01-01')`, oldID, strings.Repeat("a", 40))
	mustExecT(t, d, `INSERT INTO bugs (id, title, description, severity, status, commit_id, created_at, updated_at) VALUES ('b1', 'bug', 'desc', 'major', 'open', ?, '2026-01-01', '2026-01-01')`, oldID)
	mustExecT(t, d, `INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES ('bugs', '["b1"]', 1, 0, NULL)`)
	if err := RekeyCommitID(d, oldID, strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "bug referencing commit") {
		t.Fatalf("RekeyCommitID with synced bug err = %v, want refusal", err)
	}
	var commitID, bugCommit string
	if err := d.QueryRow(`SELECT id FROM commits`).Scan(&commitID); err != nil || commitID != oldID {
		t.Fatalf("commit id after refusal = %q %v, want %q", commitID, err, oldID)
	}
	if err := d.QueryRow(`SELECT commit_id FROM bugs WHERE id='b1'`).Scan(&bugCommit); err != nil || bugCommit != oldID {
		t.Fatalf("bug commit_id after refusal = %q %v, want %q", bugCommit, err, oldID)
	}
	if synced, err := CommitHasSyncState(d, oldID); err != nil || !synced {
		t.Fatalf("CommitHasSyncState = %v %v, want true (synced bug reference)", synced, err)
	}
}

func TestRekeyCommitIDRefusesSyncedGraphEdgeReference(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	oldID := "commit-old-edge"
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES (?, 'c', 'main', ?, 'committed', 'auto', 'auto', '[]', '2026-01-01', '2026-01-01')`, oldID, strings.Repeat("c", 40))
	mustExecT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES ('gedge-old', 'commit', ?, 'fixes', 'task', 't1', 1.0, '{}', '2026-01-01')`, oldID)
	mustExecT(t, d, `INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES ('graph_edges', '["gedge-old"]', 1, 0, NULL)`)
	if err := RekeyCommitID(d, oldID, strings.Repeat("d", 40)); err == nil || !strings.Contains(err.Error(), "graph edge referencing commit") {
		t.Fatalf("RekeyCommitID with synced graph edge err = %v, want refusal", err)
	}
	var edgeSource string
	if err := d.QueryRow(`SELECT source_id FROM graph_edges WHERE id='gedge-old'`).Scan(&edgeSource); err != nil || edgeSource != oldID {
		t.Fatalf("edge source_id after refusal = %q %v, want %q", edgeSource, err, oldID)
	}
}

func TestRekeyCommitIDRefusesSyncedThreadItemReference(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	oldID := "commit-old-thread"
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES (?, 'c', 'main', ?, 'committed', 'auto', 'auto', '[]', '2026-01-01', '2026-01-01')`, oldID, strings.Repeat("e", 40))
	mustExecT(t, d, `INSERT INTO threads (id, title, summary, status, source, created_at, updated_at) VALUES ('th1', 'thread', '', 'active', 'manual', '2026-01-01', '2026-01-01')`)
	mustExecT(t, d, `INSERT INTO thread_items (thread_id, entity_type, entity_id, added_at, note) VALUES ('th1', 'commit', ?, '2026-01-01', '')`, oldID)
	mustExecT(t, d, `INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) SELECT 'thread_items', json_array('th1','commit',?), 1, 0, NULL`, oldID)
	if err := RekeyCommitID(d, oldID, strings.Repeat("f", 40)); err == nil || !strings.Contains(err.Error(), "thread item referencing commit") {
		t.Fatalf("RekeyCommitID with synced thread item err = %v, want refusal", err)
	}
	var entID string
	if err := d.QueryRow(`SELECT entity_id FROM thread_items WHERE thread_id='th1'`).Scan(&entID); err != nil || entID != oldID {
		t.Fatalf("thread item entity_id after refusal = %q %v, want %q", entID, err, oldID)
	}
}
