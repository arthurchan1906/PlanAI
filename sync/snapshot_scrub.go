package sync

import (
	"database/sql"
	"fmt"
	"strings"
)

// sharedSnapshotTables are the only tables whose rows belong in the uploaded
// shared baseline (the synced tables in Registry; schema v16 has 22).
var sharedSnapshotTables = func() map[string]bool {
	tables := make(map[string]bool, len(syncedTables))
	for _, spec := range syncedTables {
		tables[spec.name] = true
	}
	return tables
}()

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
		case o.name == "shared_session_summaries":
			// Fail before upload if a local extension would expose extra fields.
			var columns string
			if err := d.QueryRow(`SELECT group_concat(name, ',') FROM
 (SELECT name FROM pragma_table_xinfo('shared_session_summaries') ORDER BY name)`).Scan(&columns); err != nil {
				return fmt.Errorf("inspect shared_session_summaries: %w", err)
			}
			if o.kind != "table" || columns != "created_at,session_id,source,summary" {
				return fmt.Errorf("unexpected shared_session_summaries schema")
			}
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
			if o.kind != "table" {
				return fmt.Errorf("fts5_index is not a virtual table")
			}
			// Drop and recreate instead of DELETE: FTS5 DELETE only writes
			// tombstones into the shadow tables, leaving old index content in the
			// uploaded file. Dropping the virtual table removes all shadow tables;
			// recreating gives a clean canonical empty index.
			if _, err := d.Exec("DROP TABLE fts5_index"); err != nil {
				return fmt.Errorf("drop fts5_index: %w", err)
			}
			if _, err := d.Exec(`CREATE VIRTUAL TABLE fts5_index USING fts5(content, entity_type UNINDEXED, entity_id UNINDEXED, title, tokenize='unicode61')`); err != nil {
				return fmt.Errorf("recreate fts5_index: %w", err)
			}
		case strings.HasPrefix(o.name, "fts5_index_"):
			// Dropped/recreated together with the virtual table above.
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
	if err := scrubDerivedColumns(d); err != nil {
		return err
	}
	// Filtering shared rows (e.g. dropping local short-hash commits) fires the
	// normal search triggers on the snapshot copy, which re-enqueue IDs into
	// commit_search_pending after the table loop cleared it. Clear the derived
	// queues again so the uploaded seed contains only shared table data.
	for _, table := range []string{"commit_search_pending", "task_search_pending"} {
		var exists int
		if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			continue
		}
		if _, err := d.Exec("DELETE FROM " + quoteIdent(table)); err != nil {
			return fmt.Errorf("clear %s after row filters: %w", table, err)
		}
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
	for _, spec := range syncedTables {
		if spec.where == "" {
			continue
		}
		if _, err := d.Exec("DELETE FROM " + quoteIdent(spec.name) + " WHERE NOT COALESCE((" + spec.where + "),0)"); err != nil {
			return fmt.Errorf("filter %s: %w", spec.name, err)
		}
	}
	return nil
}

// scrubDerivedColumns clears derived (device-local) columns inside shared
// tables before upload. discussion_log.embedding_json holds locally computed
// vectors (DATA-CLASSIFICATION.md: derived, must not propagate to the shared
// baseline or other devices).
func scrubDerivedColumns(d *sql.DB) error {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('discussion_log') WHERE name='embedding_json'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if _, err := d.Exec(`UPDATE discussion_log SET embedding_json='' WHERE embedding_json IS NOT NULL AND embedding_json <> ''`); err != nil {
		return fmt.Errorf("clear discussion_log.embedding_json: %w", err)
	}
	return nil
}
