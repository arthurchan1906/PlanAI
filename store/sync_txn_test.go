package store

import (
	"database/sql"
	"fmt"
	"sync"
	"testing"
)

func TestWriteTxSetsAndResetsSyncTxnID(t *testing.T) {
	d := newIsolatedTestDB(t)
	writeFixture(t, d, "UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1")
	var during string
	if err := writeTx(d, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT txn_id FROM _aipmc_sync_state WHERE id=1").Scan(&during)
	}); err != nil {
		t.Fatal(err)
	}
	if during == "" {
		t.Fatal("txn_id was not set inside writeTx")
	}
	var after string
	if err := d.QueryRow("SELECT txn_id FROM _aipmc_sync_state WHERE id=1").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != "" {
		t.Fatalf("txn_id not reset after commit: %q", after)
	}
	// A rolled back transaction must also leave txn_id empty.
	errInjected := sql.ErrNoRows
	if err := writeTx(d, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
 VALUES ('l1','task','t1','rel','idea','i1','n','2026-12-28T00:00:00Z')`); err != nil {
			return err
		}
		return errInjected
	}); err == nil {
		t.Fatal("expected injected error")
	}
	if err := d.QueryRow("SELECT txn_id FROM _aipmc_sync_state WHERE id=1").Scan(&after); err != nil || after != "" {
		t.Fatalf("txn_id after rollback = %q %v", after, err)
	}
}

func TestWriteTxConcurrentWhenSyncEnabled(t *testing.T) {
	d := newIsolatedTestDB(t)
	writeFixture(t, d, "UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1")
	const n = 4
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- writeTx(d, func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
 VALUES (?,?,?,?,?,?,?,?)`,
					fmt.Sprintf("l%d", i), "task", fmt.Sprintf("t%d", i), "rel", "idea", "i", "n", "2026-12-28T00:00:00Z")
				return err
			})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent writeTx: %v", err)
		}
	}
	var rows, outbox, txns int
	if err := d.QueryRow("SELECT COUNT(*) FROM links").Scan(&rows); err != nil || rows != n {
		t.Fatalf("links = %d %v", rows, err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='links'").Scan(&outbox); err != nil || outbox != n {
		t.Fatalf("outbox = %d %v", outbox, err)
	}
	if err := d.QueryRow("SELECT COUNT(DISTINCT txn_id) FROM _aipmc_sync_outbox WHERE txn_id <> ''").Scan(&txns); err != nil || txns != n {
		t.Fatalf("distinct txn ids = %d %v", txns, err)
	}
	var txn string
	_ = d.QueryRow("SELECT txn_id FROM _aipmc_sync_state WHERE id=1").Scan(&txn)
	if txn != "" {
		t.Fatalf("txn_id left set: %q", txn)
	}
}
