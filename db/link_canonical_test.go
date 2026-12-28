package db

import (
	"strings"
	"testing"
)

// TestCanonicalLinkIDVectors locks the cross-language vectors from
// M2-DESIGN §7: the record key is SQLite's json_array(...) text, and
// CanonicalLinkID hashes those exact bytes.
func TestCanonicalLinkIDVectors(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	vectors := []struct {
		src, sid, rel, tgt, tid string
		want                    string
	}{
		{"task", "t1", "rel", "idea", "i1", "link-a0205c25043d3f70"},
		{"task", `a"b`, "relates_to", "idea", "中文", "link-4da7f447a948432a"},
		{"", "", "", "", "", "link-6cfebf804e787d7f"},
	}
	for _, v := range vectors {
		var key string
		if err := d.QueryRow("SELECT json_array(?, ?, ?, ?, ?)", v.src, v.sid, v.rel, v.tgt, v.tid).Scan(&key); err != nil {
			t.Fatal(err)
		}
		if got := CanonicalLinkID(key); got != v.want {
			t.Fatalf("CanonicalLinkID(%s) = %s, want %s", key, got, v.want)
		}
	}
}

func TestMigrateLinkCanonicalIDsSuppressesCapture(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link_legacy1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link_legacy2','task','t2','rel','idea','i2','n2','2026-12-28T00:00:01Z')`)
	mustExecT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES ('gedge1','task','t1','rel','idea','i1',1.0,'{"via":"link_entities","link_id":"link_legacy1"}','2026-12-28T00:00:00Z')`)
	// Capture enabled: the migration must not emit outbox rows.
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)

	deduped, err := MigrateLinkCanonicalIDs(d)
	if err != nil {
		t.Fatalf("MigrateLinkCanonicalIDs: %v", err)
	}
	if deduped != 0 {
		t.Fatalf("deduped = %d, want 0 (idx_links_unique guarantees uniqueness)", deduped)
	}
	var key2, id1, id2 string
	if err := d.QueryRow("SELECT json_array('task','t2','rel','idea','i2')").Scan(&key2); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT id FROM links WHERE source_id='t1'`).Scan(&id1); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT id FROM links WHERE source_id='t2'`).Scan(&id2); err != nil {
		t.Fatal(err)
	}
	if id1 != "link-a0205c25043d3f70" || id2 != CanonicalLinkID(key2) || id2 == "link_legacy2" {
		t.Fatalf("ids after migration = %q, %q (want canonical)", id1, id2)
	}
	var ev string
	if err := d.QueryRow("SELECT evidence_json FROM graph_edges WHERE id='gedge1'").Scan(&ev); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ev, `"link_id":"link-a0205c25043d3f70"`) {
		t.Fatalf("graph_edges evidence not rewritten: %s", ev)
	}
	var outbox, remote int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&remote); err != nil {
		t.Fatal(err)
	}
	if outbox != 0 || remote != 0 {
		t.Fatalf("after migration outbox=%d remote=%d, want 0/0", outbox, remote)
	}
	// Idempotent: a second run is a no-op, and normal capture still works.
	if _, err := MigrateLinkCanonicalIDs(d); err != nil {
		t.Fatalf("second MigrateLinkCanonicalIDs: %v", err)
	}
	mustExecT(t, d, `UPDATE links SET note='n2b' WHERE source_id='t2'`)
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='links'").Scan(&outbox); err != nil || outbox != 1 {
		t.Fatalf("capture after migration = %d %v, want 1", outbox, err)
	}
}
