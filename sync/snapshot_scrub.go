package sync

import (
	"database/sql"
	"fmt"
	"strings"
)

// sharedSnapshotTables are the only tables whose rows belong in the uploaded
// shared baseline (the synced tables in Registry; schema v14 has 14).
var sharedSnapshotTables = map[string]bool{
	"discussion_log":   true,
	"links":            true,
	"tasks":            true,
	"task_notes":       true,
	"commits":          true,
	"commit_tasks":     true,
	"decisions":        true,
	"bugs":             true,
	"plans":            true,
	"roadmap":          true,
	"visions":          true,
	"principles":       true,
	"ideas":            true,
	"verification_log": true,
}

// snapshotEmptyTables are standard-schema tables kept (schema only, rows
// cleared) in the uploaded snapshot: device-local business tables and derived
// queues.
var snapshotEmptyTables = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range businessTables {
		if !sharedSnapshotTables[t] {
			m[t] = true
		}
	}
	for _, t := range []string{
		// _aipmc_sync_state is kept (single row: cursor/remote/txn_id/enabled,
		// no device-local content) so the snapshot is self-consistent; the
		// server Bootstrap rewrites it to cursor=1.
		"_aipmc_sync_revisions", "_aipmc_sync_outbox",
		"_aipmc_sync_shadow", "_aipmc_sync_conflicts", "_aipmc_fts_queue",
		"commit_search_pending", "task_search_pending",
	} {
		m[t] = true
	}
	return m
}()

// scrubSnapshotDB removes everything that does not belong in the shared
// baseline from the VACUUMed snapshot copy: non-synced business tables are
// emptied (schema kept), FTS index rows cleared (virtual table + triggers kept
// valid), internal sync state reset, and unknown user tables/views dropped.
// secure_delete + VACUUM ensure deleted plaintext does not linger in free
// pages of the uploaded file. The caller's live database is never modified.
func scrubSnapshotDB(d *sql.DB) error {
	if _, err := d.Exec("PRAGMA secure_delete = ON"); err != nil {
		return fmt.Errorf("snapshot secure_delete: %w", err)
	}
	type obj struct{ name, kind string }
	rows, err := d.Query(`SELECT name, type FROM sqlite_master WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return err
	}
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.name, &o.kind); err != nil {
			rows.Close()
			return err
		}
		objs = append(objs, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, o := range objs {
		switch {
		case sharedSnapshotTables[o.name]:
			continue
		case o.name == snapshotMetaTable:
			// rewritten by CreateSnapshot after scrub
			if _, err := d.Exec("DELETE FROM " + quoteIdent(o.name)); err != nil {
				return fmt.Errorf("clear %s: %w", o.name, err)
			}
		case o.name == "_aipmc_sync_state":
			// Kept: a single state row (cursor/remote/txn_id/enabled) with no
			// device-local content; the server Bootstrap rewrites it to cursor=1.
			continue
		case strings.HasPrefix(o.name, "_aipmc_"):
			// Other internal sync tables (revisions/outbox/shadow/conflicts/
			// fts_queue): schema kept, rows cleared.
			if o.kind == "view" {
				continue
			}
			if _, err := d.Exec("DELETE FROM " + quoteIdent(o.name)); err != nil {
				return fmt.Errorf("clear %s: %w", o.name, err)
			}
		case o.name == "fts5_index":
			if _, err := d.Exec("DELETE FROM fts5_index"); err != nil {
				return fmt.Errorf("clear fts5_index: %w", err)
			}
		case strings.HasPrefix(o.name, "fts5_index_"):
			// FTS shadow tables are emptied by DELETE FROM fts5_index above.
			continue
		case snapshotEmptyTables[o.name]:
			if o.kind == "view" {
				continue
			}
			if _, err := d.Exec("DELETE FROM " + quoteIdent(o.name)); err != nil {
				return fmt.Errorf("clear %s: %w", o.name, err)
			}
		case o.kind == "view":
			if _, err := d.Exec("DROP VIEW IF EXISTS " + quoteIdent(o.name)); err != nil {
				return fmt.Errorf("drop view %s: %w", o.name, err)
			}
		default:
			// Unknown / user-created table: never ship it in the baseline.
			if _, err := d.Exec("DROP TABLE IF EXISTS " + quoteIdent(o.name)); err != nil {
				return fmt.Errorf("drop user table %s: %w", o.name, err)
			}
		}
	}
	if err := scrubSharedRowFilters(d); err != nil {
		return err
	}
	if _, err := d.Exec("VACUUM"); err != nil {
		return fmt.Errorf("snapshot vacuum: %w", err)
	}
	return nil
}

// scrubSharedRowFilters applies the per-table registry filters inside the
// shared tables so the baseline only carries rows that participate in sync:
// only canonical full 40/64 lowercase-hex commits (and their commit_tasks)
// are kept; local short-hash commits stay device-local.
func scrubSharedRowFilters(d *sql.DB) error {
	if _, err := d.Exec(`DELETE FROM commits WHERE length(commit_hash) NOT IN (40,64) OR commit_hash GLOB '*[^0-9a-f]*'`); err != nil {
		return fmt.Errorf("filter commits: %w", err)
	}
	if _, err := d.Exec(`DELETE FROM commit_tasks WHERE NOT EXISTS (SELECT 1 FROM commits c WHERE c.id=commit_tasks.commit_id)`); err != nil {
		return fmt.Errorf("filter commit_tasks: %w", err)
	}
	return nil
}
