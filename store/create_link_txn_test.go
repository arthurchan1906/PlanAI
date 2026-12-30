package store

import "testing"

// CreateLink writes a links row and a graph_edges row in one logical
// operation. Both outbox rows must share the same sync txn_id so a crash or
// partial sync batch cannot apply only half of the dual-write.
func TestCreateLinkGroupsOutboxRowsInOneTxn(t *testing.T) {
	d := newIsolatedTestDB(t)
	writeFixture(t, d, "UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1")

	if _, err := CreateLink("", "discussion", "sess-1", "relates_to", "doc", "docs/x.md", "note"); err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	rows, err := d.Query(`SELECT table_name, txn_id FROM _aipmc_sync_outbox WHERE table_name IN ('links','graph_edges') ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	counts := map[string]int{}
	var txnIDs = map[string]bool{}
	for rows.Next() {
		var table, txn string
		if err := rows.Scan(&table, &txn); err != nil {
			t.Fatal(err)
		}
		counts[table]++
		if txn == "" {
			t.Fatalf("%s outbox row has empty txn_id", table)
		}
		txnIDs[txn] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if counts["links"] != 1 || counts["graph_edges"] != 1 {
		t.Fatalf("outbox rows = %v, want one links + one graph_edges", counts)
	}
	if len(txnIDs) != 1 {
		t.Fatalf("links and graph_edges use %d distinct txn_ids, want 1: %v", len(txnIDs), txnIDs)
	}
	var stateTxn string
	if err := d.QueryRow("SELECT txn_id FROM _aipmc_sync_state WHERE id=1").Scan(&stateTxn); err != nil || stateTxn != "" {
		t.Fatalf("sync txn_id not reset after CreateLink: %q %v", stateTxn, err)
	}
}
