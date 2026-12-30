package db

import "testing"

func TestCanonicalGraphEdgeIDAndMigration(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at)
	 VALUES ('gedge-legacy-1','task','t1','relates_to','idea','i1',0.5,'{}','2026-12-30')`)
	mustExecT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at)
	 VALUES ('gedge-20261230-000000-abcdef','session','s1','file_touch','commit','c1',0.9,'{}','2026-12-30')`)
	// Capture enabled: the id rewrite itself must not emit outbox rows.
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)

	var key1 string
	if err := d.QueryRow("SELECT json_array(source_type,source_id,edge_type,target_type,target_id) FROM graph_edges WHERE source_id='t1'").Scan(&key1); err != nil {
		t.Fatal(err)
	}
	renamed, err := MigrateGraphEdgeCanonicalIDs(d)
	if err != nil || renamed != 2 {
		t.Fatalf("MigrateGraphEdgeCanonicalIDs = %d %v, want 2", renamed, err)
	}
	var id1, id2 string
	if err := d.QueryRow("SELECT id FROM graph_edges WHERE source_id='t1'").Scan(&id1); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT id FROM graph_edges WHERE source_id='s1'").Scan(&id2); err != nil {
		t.Fatal(err)
	}
	if id1 != CanonicalGraphEdgeID(key1) || id1 == "gedge-legacy-1" {
		t.Fatalf("edge1 id = %q, want %q", id1, CanonicalGraphEdgeID(key1))
	}
	var key2 string
	if err := d.QueryRow("SELECT json_array(source_type,source_id,edge_type,target_type,target_id) FROM graph_edges WHERE source_id='s1'").Scan(&key2); err != nil {
		t.Fatal(err)
	}
	if id2 != CanonicalGraphEdgeID(key2) {
		t.Fatalf("edge2 id = %q, want %q", id2, CanonicalGraphEdgeID(key2))
	}
	var outbox, remote int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='graph_edges'").Scan(&outbox); err != nil || outbox != 0 {
		t.Fatalf("outbox = %d %v, want 0", outbox, err)
	}
	if err := d.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&remote); err != nil || remote != 0 {
		t.Fatalf("remote = %d %v, want 0", remote, err)
	}
	// Idempotent; a second run is a no-op.
	if renamed, err := MigrateGraphEdgeCanonicalIDs(d); err != nil || renamed != 0 {
		t.Fatalf("second migration = %d %v, want 0", renamed, err)
	}
}
