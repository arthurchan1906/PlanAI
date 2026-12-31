package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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

type ftsProjection struct {
	entity    string
	idColumn  string
	selectSQL string
}

var ftsProjections = []ftsProjection{
	{"plan", "id", "SELECT title || ' ' || COALESCE(goal, ''), 'plan', id, title FROM plans"},
	{"bug", "id", `SELECT title || ' ' || COALESCE(description, '') || ' ' || COALESCE(error, '') ||
		' ' || COALESCE(root_cause, '') || ' ' || COALESCE(fix, '') || ' ' || COALESCE(tags, ''),
		'bug', id, title FROM bugs`},
	{"decision", "id", "SELECT title || ' ' || COALESCE(background, '') || ' ' || COALESCE(decision_text, ''), 'decision', id, title FROM decisions"},
	{"idea", "id", "SELECT title || ' ' || COALESCE(summary, ''), 'idea', id, title FROM ideas"},
	{"thread", "id", "SELECT title || ' ' || COALESCE(summary, ''), 'thread', id, title FROM threads"},
	{"principle", "id", "SELECT title || ' ' || COALESCE(summary, ''), 'principle', id, title FROM principles"},
	{"vision", "id", "SELECT title || ' ' || COALESCE(summary, ''), 'vision', id, title FROM visions"},
	{"roadmap", "id", "SELECT title, 'roadmap', id, title FROM roadmap"},
	{"agent", "id", "SELECT name || ' ' || COALESCE(role, ''), 'agent', id, name FROM agent_profiles"},
}

var ftsProjectionByEntity = func() map[string]ftsProjection {
	out := make(map[string]ftsProjection, len(ftsProjections))
	for _, p := range ftsProjections {
		out[p.entity] = p
	}
	return out
}()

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

// SyncPendingSearchIndexes drains every lazy FTS refresh queue. Callers may
// invoke it after a pull or before search; failures leave queued rows intact
// so the next call can retry without blocking sync or local business writes.
func SyncPendingSearchIndexes(d *sql.DB) error {
	if err := SyncPendingTaskSearch(d); err != nil {
		return err
	}
	if err := SyncPendingCommitSearch(d); err != nil {
		return err
	}
	return SyncPendingFTSSearch(d)
}

// QueueDerivedSearchRefreshTx records the FTS work for a shared-table change
// inside the change transaction. task_notes refresh their parent task; other
// projected entities use the local-only _aipmc_fts_queue. parentTaskID is the
// pre-delete parent captured by delete callers (the note row is already gone
// when this helper runs).
func QueueDerivedSearchRefreshTx(tx *sql.Tx, table, recordKey, parentTaskID string) error {
	if tx == nil {
		return nil
	}
	id, err := firstKeyComponent(recordKey)
	if err != nil {
		return err
	}
	if table == "task_notes" {
		taskID := strings.TrimSpace(parentTaskID)
		if taskID == "" {
			var current sql.NullString
			err := tx.QueryRow(`SELECT task_id FROM task_notes WHERE id=?`, id).Scan(&current)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			taskID = strings.TrimSpace(current.String)
		}
		if taskID == "" {
			return nil
		}
		_, err = tx.Exec(`INSERT OR IGNORE INTO task_search_pending(task_id) VALUES (?)`, taskID)
		return err
	}
	entity, ok := ftsTableEntityTypes[table]
	if !ok {
		return nil
	}
	_, err = tx.Exec(`INSERT INTO _aipmc_fts_queue (entity_type, entity_id, op, created_at) VALUES (?, ?, 'refresh', ?)`,
		entity, id, u.NowISO())
	return err
}

var ftsTableEntityTypes = map[string]string{
	"plans":      "plan",
	"bugs":       "bug",
	"decisions":  "decision",
	"ideas":      "idea",
	"threads":    "thread",
	"principles": "principle",
	"visions":    "vision",
	"roadmap":    "roadmap",
}

// SyncPendingFTSSearch refreshes all non-task/non-commit entity projections
// queued by QueueDerivedSearchRefreshTx. Rows are removed only after their
// replacement projections are written in the same transaction.
func SyncPendingFTSSearch(d *sql.DB) error {
	var exists int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_aipmc_fts_queue'`).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return nil
	}
	return RetryBusy(func() error {
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		rows, err := tx.Query(`SELECT id, entity_type, entity_id FROM _aipmc_fts_queue ORDER BY id`)
		if err != nil {
			return err
		}
		type queued struct {
			queueID    int64
			entityType string
			entityID   string
		}
		var items []queued
		for rows.Next() {
			var q queued
			if err := rows.Scan(&q.queueID, &q.entityType, &q.entityID); err != nil {
				rows.Close()
				return err
			}
			items = append(items, q)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(items) == 0 {
			return nil
		}
		byEntity := map[string][]string{}
		seen := map[string]map[string]bool{}
		queueIDs := make([]any, 0, len(items))
		for _, it := range items {
			queueIDs = append(queueIDs, it.queueID)
			if seen[it.entityType] == nil {
				seen[it.entityType] = map[string]bool{}
			}
			if !seen[it.entityType][it.entityID] {
				seen[it.entityType][it.entityID] = true
				byEntity[it.entityType] = append(byEntity[it.entityType], it.entityID)
			}
		}
		for entity, ids := range byEntity {
			proj, ok := ftsProjectionByEntity[entity]
			if !ok || len(ids) == 0 {
				continue
			}
			ph := placeholderList(len(ids))
			args := make([]any, 0, len(ids)+1)
			args = append(args, entity)
			for _, id := range ids {
				args = append(args, id)
			}
			if _, err := tx.Exec(`DELETE FROM fts5_index WHERE entity_type=? AND entity_id IN (`+ph+`)`, args...); err != nil {
				return err
			}
			q := "INSERT INTO fts5_index(content, entity_type, entity_id, title) " + proj.selectSQL +
				" WHERE " + proj.idColumn + " IN (" + ph + ")"
			idArgs := make([]any, len(ids))
			for i, id := range ids {
				idArgs[i] = id
			}
			if _, err := tx.Exec(q, idArgs...); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM _aipmc_fts_queue WHERE id IN (`+placeholderList(len(queueIDs))+`)`, queueIDs...); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func placeholderList(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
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
// state intact. It preserves an existing FTS5 table definition and rebuilds
// its rows in place; legacy-discussion cleanup is the explicit caller that
// requests a fresh virtual table.
func RebuildFTS5Index(d *sql.DB) error {
	return rebuildFTS5Index(d, false)
}

func rebuildFTS5Index(d *sql.DB, fresh bool) error {
	ctx := context.Background()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := rebuildFTS5IndexTx(ctx, tx, fresh); err != nil {
		return err
	}
	return tx.Commit()
}

type sqlCtxExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func rebuildFTS5IndexTx(ctx context.Context, q sqlCtxExecer, fresh bool) error {
	var stmts []string
	if fresh {
		stmts = append(stmts, `DROP TABLE IF EXISTS fts5_index`)
	}
	stmts = append(stmts,
		createSearchIndex,
		`INSERT INTO fts5_index(fts5_index, rank) VALUES ('rebuild', 0)`,
		`DELETE FROM fts5_index`,
		insertTaskSearchRows,
	)
	for _, stmt := range stmts {
		if _, err := q.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("rebuild search index: %w", err)
		}
	}

	if _, err := q.ExecContext(ctx, "INSERT INTO fts5_index(content, entity_type, entity_id, title) "+commitSearchRows); err != nil {
		return fmt.Errorf("rebuild search index for commit: %w", err)
	}
	for _, entry := range ftsProjections {
		if _, err := q.ExecContext(ctx, "INSERT INTO fts5_index(content, entity_type, entity_id, title) "+entry.selectSQL); err != nil {
			return fmt.Errorf("rebuild search index for %s: %w", entry.entity, err)
		}
	}
	for _, queue := range []string{"task_search_pending", "commit_search_pending", "_aipmc_fts_queue"} {
		var exists bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", queue).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if _, err := q.ExecContext(ctx, "DELETE FROM "+queue); err != nil {
				return err
			}
		}
	}
	return nil
}

const legacyDiscussionFTSProbe = `SELECT EXISTS(SELECT 1 FROM fts5_index WHERE entity_type='discussion' LIMIT 1)`

// CleanupLegacyDiscussionSearch removes discussion rows that older versions
// mirrored into fts5_index (and whose shadow pages would otherwise remain).
// Current versions never write them; the read-only probe returns immediately
// on clean databases. When a rebuild is needed it takes BEGIN IMMEDIATE and
// re-checks under the write lock, so concurrent processes reaching an upgrade
// database do one rebuild; later waiters observe zero legacy rows and skip
// rebuilding. Waiters still block on the lock while the winner rebuilds.
// Callers treat failure as best-effort (the index is derived).
func CleanupLegacyDiscussionSearch(d *sql.DB) error {
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var exists int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='fts5_index')`).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return nil
	}
	var has int
	if err := conn.QueryRowContext(ctx, legacyDiscussionFTSProbe).Scan(&has); err != nil {
		return err
	}
	if has == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			if _, rbErr := conn.ExecContext(context.Background(), "ROLLBACK"); rbErr != nil {
				u.LogIgnore("FTS5", rbErr)
			}
		}
	}()
	if err := conn.QueryRowContext(ctx, legacyDiscussionFTSProbe).Scan(&has); err != nil {
		return err
	}
	if has == 0 {
		return nil
	}
	if err := rebuildFTS5IndexTx(ctx, conn, true); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	done = true
	return nil
}
