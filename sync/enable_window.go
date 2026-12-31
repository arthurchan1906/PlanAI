package sync

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func enableCopyPath(root, id string) (string, error) {
	suffix, ok := strings.CutPrefix(id, "snap_")
	if _, err := hex.DecodeString(suffix); !ok || len(suffix) != 16 || err != nil {
		return "", errors.New("invalid pending snapshot id")
	}
	return filepath.Join(root, ".pmai", "sync", id+".db"), nil
}

func removeEnableCopy(root string, cfg Config) {
	if cfg.PendingSnapshotSHA == "" {
		return
	}
	if path, err := enableCopyPath(root, cfg.PendingSnapshotID); err == nil {
		_ = os.Remove(path)
	}
}

// cleanupEnableCopies removes stale pending-enable snapshot copies from
// <root>/.pmai/sync (e.g. left by a crash after config publication, or by an
// aborted enable). Only files whose name is a valid snap_<16hex>.db are
// touched; keepID (when non-empty) is preserved.
func cleanupEnableCopies(root, keepID string) {
	paths, err := filepath.Glob(filepath.Join(root, ".pmai", "sync", "snap_*.db"))
	if err != nil {
		return
	}
	for _, p := range paths {
		id := strings.TrimSuffix(filepath.Base(p), ".db")
		if id == keepID {
			continue
		}
		if _, err := enableCopyPath(root, id); err != nil {
			continue
		}
		_ = os.Remove(p)
	}
}

// The receipt commits with the outbox. If publishing sync.json then fails,
// retry must preserve those ops and any later edits captured by triggers.
func enableCommitted(d *sql.DB, id string) (bool, error) {
	var exists bool
	if err := d.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='_aipmc_sync_enable_receipt')").Scan(&exists); err != nil || !exists {
		return false, err
	}
	var done bool
	err := d.QueryRow("SELECT EXISTS(SELECT 1 FROM _aipmc_sync_enable_receipt WHERE snapshot_id=?)", id).Scan(&done)
	return done, err
}

// Seed revisions from the exact upload and enqueue differences under the
// same SQLite write lock that switches capture on. No lock spans network I/O.
func reconcileEnable(ctx context.Context, opts EnableOptions, cfg Config, seq int64) (err error) {
	if seq <= 0 {
		return errors.New("invalid server baseline sequence")
	}
	path, err := enableCopyPath(opts.ProjectRoot, cfg.PendingSnapshotID)
	if err != nil {
		return err
	}
	digest, _, err := fileDigest(path)
	if err != nil {
		return fmt.Errorf("read pending enable snapshot: %w", err)
	}
	if digest != cfg.PendingSnapshotSHA {
		return errors.New("pending enable snapshot checksum mismatch; keep local data and restore the original snapshot before retrying")
	}
	conn, err := opts.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "ATTACH DATABASE ? AS uploaded", path); err != nil {
		return err
	}
	defer func() {
		if _, e := conn.ExecContext(context.Background(), "DETACH DATABASE uploaded"); err == nil {
			err = e
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE main._aipmc_sync_state SET enabled=0 WHERE id=1"); err != nil {
		return err
	}
	// Refuse to reset the local sync state if it no longer matches a fresh
	// enable; report the specific invariant that failed so the operator knows
	// whether to bind/rebind, resolve conflicts or restore the snapshot copy.
	var n int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM main._aipmc_sync_state WHERE id=1 AND remote=0 AND cursor<=?`, seq).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("local sync state does not match a fresh enable (remote!=0 or cursor ahead of baseline_seq %d); refusing to reset sync state", seq)
	}
	if err = tx.QueryRow(`SELECT COUNT(*) FROM main._aipmc_sync_outbox`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("local outbox is not empty (%d pending ops); refusing to reset sync state", n)
	}
	if err = tx.QueryRow(`SELECT COUNT(*) FROM main._aipmc_sync_revisions WHERE version>?`, seq).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("local revisions are ahead of baseline_seq %d (%d rows); refusing to reset sync state", seq, n)
	}
	if err = tx.QueryRow(`SELECT COUNT(*) FROM main._aipmc_sync_conflicts`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("local sync conflicts are unresolved (%d); resolve or discard them before enabling", n)
	}
	var snapOK bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM uploaded._aipmc_snapshot_meta WHERE key='snapshot_id' AND value=?)`, cfg.PendingSnapshotID).Scan(&snapOK); err != nil {
		return err
	}
	if !snapOK {
		return errors.New("pending snapshot copy does not match this pending enable; refusing to reset sync state")
	}
	for _, stmt := range []string{"DELETE FROM _aipmc_sync_revisions", "DELETE FROM _aipmc_sync_shadow", "CREATE TABLE IF NOT EXISTS main._aipmc_sync_enable_receipt (id INTEGER PRIMARY KEY, snapshot_id TEXT NOT NULL)"} {
		if _, err = tx.Exec(stmt); err != nil {
			return err
		}
	}
	for _, spec := range syncedTables {
		if err := reconcileTable(tx, spec, seq); err != nil {
			return fmt.Errorf("enable reconcile %s: %w", spec.name, err)
		}
	}
	if _, err = tx.Exec("INSERT INTO main._aipmc_sync_enable_receipt(id,snapshot_id) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET snapshot_id=excluded.snapshot_id", cfg.PendingSnapshotID); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE _aipmc_sync_state SET enabled=1, cursor=?, txn_id='' WHERE id=1", seq); err != nil {
		return err
	}
	return tx.Commit()
}

func reconcileTable(tx *sql.Tx, s tableSpec, seq int64) error {
	table, key := quoteIdent(s.name), keySQL(s)
	payload := "NULL"
	if s.capture == "full" {
		cols, err := tableColumns(tx, s.name)
		if err != nil {
			return err
		}
		payload = jsonObjectSQL(cols)
	}
	// Snapshot rows have already passed the shared filters. Only live rows
	// require filtering (especially commit_tasks referencing local commits).
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions(table_name,record_key,version,deleted,base_json)
 SELECT ?, `+key+`, ?, 0, `+payload+` FROM uploaded.`+table, s.name, seq); err != nil {
		return err
	}
	filter := ""
	if s.where != "" {
		filter = " WHERE " + s.where
	}
	const enqueue = `INSERT INTO _aipmc_sync_outbox(op_id,table_name,record_key,op,base_version,payload_json,txn_id,created_at)
 SELECT lower(hex(randomblob(16))), ?, `
	extra := ""
	changed := "r.base_json IS NOT live.payload"
	if s.name == "discussion_log" {
		// Key capture only tracks metadata/session edits; never materialize the
		// whole discussion log as JSON just to compare it.
		changed = `EXISTS(SELECT 1 FROM uploaded.discussion_log old WHERE old.id=live.id
 AND (old.metadata IS NOT live.metadata OR old.session_id IS NOT live.session_id))`
		extra = ",id,metadata,session_id"
	}
	if s.name == "task_notes" {
		// task_notes is append-only for normal capture, so revisions carry no
		// base_json. Compare the row columns directly against the uploaded
		// snapshot so an edit during the enable upload window is not lost.
		changed = `EXISTS(SELECT 1 FROM uploaded.task_notes old WHERE old.id=live.id
 AND (old.task_id IS NOT live.task_id OR old.content IS NOT live.content OR old.mode IS NOT live.mode OR old.created_at IS NOT live.created_at))`
		extra = ",id,task_id,content,mode,created_at"
	}
	_, err := tx.Exec(enqueue+`live.k, CASE WHEN r.version IS NULL THEN 'insert' ELSE 'update' END,
 COALESCE(r.version,0),live.payload,'',strftime('%Y-%m-%dT%H:%M:%SZ','now')
 FROM (SELECT `+key+` AS k,`+payload+` AS payload`+extra+` FROM main.`+table+filter+`) live
 LEFT JOIN _aipmc_sync_revisions r ON r.table_name=? AND r.record_key=live.k
 WHERE r.version IS NULL OR `+changed, s.name, s.name)
	if err != nil || !s.allowDelete {
		return err
	}
	_, err = tx.Exec(enqueue+`record_key,'delete',?,NULL,'',strftime('%Y-%m-%dT%H:%M:%SZ','now')
 FROM (SELECT record_key FROM _aipmc_sync_revisions WHERE table_name=? EXCEPT SELECT `+key+` FROM main.`+table+filter+`)`, s.name, seq, s.name)
	return err
}
