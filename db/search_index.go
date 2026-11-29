package db

import (
	"database/sql"
	"errors"
	"fmt"
)

const createSearchIndex = `CREATE VIRTUAL TABLE IF NOT EXISTS fts5_index
	USING fts5(content, entity_type UNINDEXED, entity_id UNINDEXED, title, tokenize='unicode61')`

// CheckSearchIndex probes the FTS virtual table without attempting a repair.
func CheckSearchIndex(d *sql.DB) error {
	var id int64
	err := d.QueryRow(`SELECT rowid FROM fts5_index WHERE fts5_index MATCH 'aipm_health_probe' LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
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
		{"commit", `SELECT title || ' ' || COALESCE(summary, '') || ' ' || COALESCE(evidence_summary, '') ||
			' ' || COALESCE(review_notes, '') || ' ' || COALESCE(NULLIF(files_json, '[]'), ''),
			'commit', id, title FROM commits`},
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
	var pendingTable bool
	if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'task_search_pending')").Scan(&pendingTable); err != nil {
		return err
	}
	if pendingTable {
		if _, err := tx.Exec("DELETE FROM task_search_pending"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
