package db

import (
	"database/sql"
	"errors"
	"fmt"

	"aipmc/u"
)

const createSearchIndex = `CREATE VIRTUAL TABLE IF NOT EXISTS fts5_index
	USING fts5(content, entity_type UNINDEXED, entity_id UNINDEXED, title, tokenize='unicode61')`

// CheckSearchIndex probes the FTS virtual table without attempting a repair.
func CheckSearchIndex(d *sql.DB) error {
	var id int64
	err := d.QueryRow(`SELECT rowid FROM fts5_index WHERE fts5_index MATCH 'aipm_health_probe' LIMIT 1`).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Compare IDs, not totals. Duplicate hits can mask missing commits.
	var mismatch bool
	err = d.QueryRow(`WITH indexed AS (SELECT entity_id, count(*) n FROM fts5_index
 WHERE entity_type='commit' GROUP BY entity_id)
 SELECT EXISTS(SELECT id FROM commits EXCEPT SELECT entity_id FROM indexed)
 OR EXISTS(SELECT entity_id FROM indexed EXCEPT SELECT id FROM commits)
 OR EXISTS(SELECT 1 FROM indexed WHERE n<>1)`).Scan(&mismatch)
	if err != nil {
		return err
	}
	if mismatch {
		return errors.New("commit search coverage mismatch")
	}
	return nil
}

const commitSearchRows = `SELECT title || ' ' || COALESCE(summary, '') || ' ' || COALESCE(evidence_summary, '') ||
 ' ' || COALESCE(review_notes, '') || ' ' || COALESCE(NULLIF(files_json, '[]'), '') || ' ' || commit_hash,
 'commit', id, title FROM commits`

// Queue IDs in the same transaction as the source write. Broken FTS must
// never block Git sync, including clients writing a batch in one transaction.
func migrateCommitSearch(d *sql.DB) error {
	v, err := schemaVersion(d)
	if err != nil || v >= 9 {
		return err
	}
	err = RetryBusy(func() error {
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		const enqueue = `INSERT OR IGNORE INTO commit_search_pending(commit_id) VALUES(new.id);`
		for _, stmt := range []string{
			`CREATE TABLE IF NOT EXISTS commit_search_pending(commit_id TEXT PRIMARY KEY)`,
			`CREATE TRIGGER IF NOT EXISTS search_commits_insert AFTER INSERT ON commits BEGIN ` + enqueue + ` END`,
			`CREATE TRIGGER IF NOT EXISTS search_commits_update AFTER UPDATE OF title,summary,evidence_summary,review_notes,files_json,commit_hash ON commits BEGIN ` + enqueue + ` END`,
			`CREATE TRIGGER IF NOT EXISTS search_commits_delete AFTER DELETE ON commits BEGIN
 INSERT OR IGNORE INTO commit_search_pending(commit_id) VALUES(old.id); END`,
			`INSERT OR IGNORE INTO commit_search_pending(commit_id) VALUES('')`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	if err := SyncPendingCommitSearch(d); err != nil {
		u.LogShared("FTS5", "commit backfill pending err=%v", err)
	}
	return nil
}

func SyncPendingCommitSearch(d *sql.DB) error {
	return syncPendingSearch(d, "commit", "commit_search_pending", "commit_id", "INSERT INTO fts5_index(content, entity_type, entity_id, title) "+commitSearchRows)
}

// All SQL identifiers are internal constants. The empty ID requests a full
// refresh of one entity type, leaving the other types untouched.
func syncPendingSearch(d *sql.DB, entity, queue, column, insert string) error {
	var pending bool
	if err := d.QueryRow("SELECT EXISTS(SELECT 1 FROM " + queue + ")").Scan(&pending); err != nil || !pending {
		return err
	}
	return RetryBusy(func() error {
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		ids := "(SELECT " + column + " FROM " + queue + ")"
		all := "'' IN " + ids
		if _, err := tx.Exec("DELETE FROM fts5_index WHERE entity_type=? AND ("+all+" OR entity_id IN "+ids+")", entity); err != nil {
			return err
		}
		if _, err := tx.Exec(insert + " WHERE " + all + " OR id IN " + ids); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM " + queue); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// RebuildFTS5Index publishes a complete index or leaves the old transaction
// state intact. It also works when the virtual table was never created.
func RebuildFTS5Index(d *sql.DB) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		createSearchIndex,
		`INSERT INTO fts5_index(fts5_index, rank) VALUES ('rebuild', 0)`,
		`DELETE FROM fts5_index`,
		insertTaskSearchRows,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("rebuild search index: %w", err)
		}
	}

	projections := []struct {
		entity    string
		selectSQL string
	}{
		{"plan", "SELECT title || ' ' || COALESCE(goal, ''), 'plan', id, title FROM plans"},
		{"commit", commitSearchRows},
		{"bug", `SELECT title || ' ' || COALESCE(description, '') || ' ' || COALESCE(error, '') ||
			' ' || COALESCE(root_cause, '') || ' ' || COALESCE(fix, '') || ' ' || COALESCE(tags, ''),
			'bug', id, title FROM bugs`},
		{"decision", "SELECT title || ' ' || COALESCE(background, '') || ' ' || COALESCE(decision_text, ''), 'decision', id, title FROM decisions"},
		{"idea", "SELECT title || ' ' || COALESCE(summary, ''), 'idea', id, title FROM ideas"},
		{"thread", "SELECT title || ' ' || COALESCE(summary, ''), 'thread', id, title FROM threads"},
		{"principle", "SELECT title || ' ' || COALESCE(summary, ''), 'principle', id, title FROM principles"},
		{"vision", "SELECT title || ' ' || COALESCE(summary, ''), 'vision', id, title FROM visions"},
		{"roadmap", "SELECT title, 'roadmap', id, title FROM roadmap"},
		{"agent", "SELECT name || ' ' || COALESCE(role, ''), 'agent', id, name FROM agent_profiles"},
		{"discussion", `SELECT content, 'discussion', id, '[' || role || '][' || source || '] ' || substr(content, 1, 80) FROM discussion_log`},
	}
	for _, entry := range projections {
		if _, err := tx.Exec("INSERT INTO fts5_index(content, entity_type, entity_id, title) " + entry.selectSQL); err != nil {
			return fmt.Errorf("rebuild search index for %s: %w", entry.entity, err)
		}
	}
	for _, queue := range []string{"task_search_pending", "commit_search_pending"} {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", queue).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if _, err := tx.Exec("DELETE FROM " + queue); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
