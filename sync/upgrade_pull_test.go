package sync

import (
	"context"
	"testing"

	pmdb "aipmc/db"
)

// TestPullLinksAfterV9ToV10Upgrade covers Claude's 16:05 #8: an old v9 DB
// upgraded to v10 (which rebuilds sync tables/indexes and canonicalizes
// links.id) must be able to apply a remote links change through
// ON CONFLICT(source_type, source_id, relation, target_type, target_id).
func TestPullLinksAfterV9ToV10Upgrade(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	// Downgrade the fresh v10 DB to a v9 layout and add one legacy link row.
	for _, q := range []string{
		"DROP TRIGGER IF EXISTS sync_discussion_log_insert",
		"DROP TRIGGER IF EXISTS sync_discussion_log_update",
		"DROP TRIGGER IF EXISTS sync_links_insert",
		"DROP TRIGGER IF EXISTS sync_links_update",
		"DROP TRIGGER IF EXISTS sync_links_delete",
		"DROP TABLE IF EXISTS _aipmc_sync_state",
		"DROP TABLE IF EXISTS _aipmc_sync_revisions",
		"DROP TABLE IF EXISTS _aipmc_sync_outbox",
		"DROP TABLE IF EXISTS _aipmc_sync_shadow",
		"DROP TABLE IF EXISTS _aipmc_sync_conflicts",
		"DROP TABLE IF EXISTS _aipmc_fts_queue",
		"PRAGMA user_version = 9",
	} {
		execT(t, d, q)
	}
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link_old','task','t1','rel','idea','i1','old','2026-12-28T00:00:00Z')`)
	if err := pmdb.EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("v9→v10 upgrade: %v", err)
	}
	// Canonical id migration ran as part of the upgrade.
	var id string
	if err := d.QueryRow("SELECT id FROM links WHERE source_id='t1'").Scan(&id); err != nil || id != "link-a0205c25043d3f70" {
		t.Fatalf("link id after upgrade = %q %v", id, err)
	}
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	// Remote update carries a different id; ON CONFLICT on the semantic tuple
	// must update the existing row's id (not duplicate or error).
	payload := `{"id":"link_remote","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"remote","created_at":"2026-12-28T00:00:00Z"}`
	linkKey := `["task","t1","rel","idea","i1"]`
	f.mu.Lock()
	f.head = 2
	f.revs["links|"+linkKey] = 2
	f.cur["links|"+linkKey] = strp(payload)
	f.chg = append(f.chg, Change{Seq: 2, OpID: "remote-2", Table: "links", Key: linkKey, Op: "update", Payload: strp(payload)})
	f.mu.Unlock()
	eng := newTestEngine(d, f)
	if sum, err := eng.PullOnce(ctx, 0); err != nil || sum.Applied != 1 {
		t.Fatalf("pull after upgrade: %+v %v", sum, err)
	}
	var note string
	var n int
	if err := d.QueryRow("SELECT note FROM links WHERE source_id='t1'").Scan(&note); err != nil || note != "remote" {
		t.Fatalf("note after pull = %q %v", note, err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM links WHERE source_id='t1'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("links count = %d %v, want 1", n, err)
	}
	if err := d.QueryRow("SELECT id FROM links WHERE source_id='t1'").Scan(&id); err != nil || id != "link_remote" {
		t.Fatalf("id after pull = %q %v, want link_remote", id, err)
	}
}
