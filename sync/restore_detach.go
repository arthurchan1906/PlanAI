package sync

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	pmdb "aipmc/db"
)

// DetachRestoredProjectSync forces a restored live project through an explicit
// rebind: it snapshots key-capture rows so edits made before the next bind are
// detectable, disables capture in the restored database, and archives the old
// sync.json under a .before-restore-* name instead of auto-activating it.
func DetachRestoredProjectSync(root, dbPath, stamp string) error {
	root = strings.TrimSpace(root)
	dbPath = strings.TrimSpace(dbPath)
	if root == "" || dbPath == "" {
		return nil
	}
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("open restored database for sync detach: %w", err)
	}
	var exists int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_aipmc_sync_state'`).Scan(&exists); err != nil {
		db.Close()
		return fmt.Errorf("inspect restored sync state: %w", err)
	}
	if exists > 0 {
		// The backup may contain a stale paused-key snapshot from the source
		// device. Establish a fresh baseline for post-restore edits now,
		// before capture is disabled and before any bind preservation runs.
		if err := pmdb.SnapshotPausedKeyHashesFresh(db); err != nil {
			db.Close()
			return fmt.Errorf("snapshot restored paused key rows: %w", err)
		}
		if _, err := db.Exec(`UPDATE _aipmc_sync_state SET enabled=0, remote=0, cursor=0, txn_id='' WHERE id=1`); err != nil {
			db.Close()
			return fmt.Errorf("disable restored sync capture: %w", err)
		}
	}
	if err := db.Close(); err != nil {
		return err
	}

	cfgPath := ConfigPath(root)
	if _, err := os.Stat(cfgPath); err == nil {
		if cfg, lerr := LoadConfig(root); lerr == nil {
			if werr := WriteRestoreMarker(root, cfg); werr != nil {
				return fmt.Errorf("write restore marker: %w", werr)
			}
		}
		archived := cfgPath + ".before-restore-" + stamp
		if err := os.Rename(cfgPath, archived); err != nil {
			return fmt.Errorf("detach restored sync config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
