package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CleanupDerivedAfterDelete removes rows from local derived indexes (FTS5
// search, task/commit search queues, discussion vectors) after a shared row is
// deleted locally or by a pulled remote delete. It is intentionally separate
// from applyChange so a corrupt/absent derived index can never block deletion
// or sync; callers treat errors as best-effort and log them.
func CleanupDerivedAfterDelete(d *sql.DB, table, recordKey string) error {
	var firstErr error
	record := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	id, err := firstKeyComponent(recordKey)
	if err != nil {
		return err
	}
	switch table {
	case "discussion_log":
		// discussion_log is not projected into fts5_index (entity search
		// never reads it); only the local vector needs cleanup on delete.
		record(deleteVectorID(d, id))
	case "plans":
		record(DeleteFTS5Entity(d, "plan", id))
	case "bugs":
		record(DeleteFTS5Entity(d, "bug", id))
	case "decisions":
		record(DeleteFTS5Entity(d, "decision", id))
	case "ideas":
		record(DeleteFTS5Entity(d, "idea", id))
	case "roadmap":
		record(DeleteFTS5Entity(d, "roadmap", id))
	case "principles":
		record(DeleteFTS5Entity(d, "principle", id))
	case "threads":
		record(DeleteFTS5Entity(d, "thread", id))
	case "visions":
		record(DeleteFTS5Entity(d, "vision", id))
	case "tasks":
		// The search_tasks_delete trigger queues the id; drain it now so a
		// soft-deleted task does not linger in FTS until the next search.
		if _, err := d.Exec(`INSERT INTO task_search_pending(task_id) VALUES (?) ON CONFLICT(task_id) DO UPDATE SET task_id=excluded.task_id`, id); err != nil {
			record(err)
		} else {
			record(SyncPendingTaskSearch(d))
		}
	case "task_notes":
		// Task FTS content embeds note text; without the note's task_id on a
		// remote delete, refresh the whole task index (empty id = all tasks).
		if _, err := d.Exec(`INSERT INTO task_search_pending(task_id) VALUES ('') ON CONFLICT(task_id) DO UPDATE SET task_id=excluded.task_id`); err != nil {
			record(err)
		} else {
			record(SyncPendingTaskSearch(d))
		}
	case "commits":
		if _, err := d.Exec(`INSERT INTO commit_search_pending(commit_id) VALUES (?) ON CONFLICT(commit_id) DO UPDATE SET commit_id=excluded.commit_id`, id); err != nil {
			record(err)
		} else {
			record(SyncPendingCommitSearch(d))
		}
	}
	return firstErr
}

// CleanupDerivedAfterDeleteID is CleanupDerivedAfterDelete for a single-column
// text primary key, encoding the record key the same way sync triggers do.
func CleanupDerivedAfterDeleteID(d *sql.DB, table, id string) error {
	b, err := json.Marshal([]string{id})
	if err != nil {
		return err
	}
	return CleanupDerivedAfterDelete(d, table, string(b))
}

func firstKeyComponent(recordKey string) (string, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(recordKey), &parts); err != nil || len(parts) == 0 {
		return "", fmt.Errorf("invalid record key %q", recordKey)
	}
	var s string
	if err := json.Unmarshal(parts[0], &s); err != nil {
		// Numeric PK component (canon/canon_items): keep its literal JSON.
		return strings.TrimSpace(string(parts[0])), nil
	}
	return s, nil
}

// vectorsPathFor returns the vectors database next to the main project DB
// (both live in the same data directory), falling back to RuntimeDir when the
// main connection is in-memory/temp.
func vectorsPathFor(main *sql.DB) (string, error) {
	if main != nil {
		rows, err := main.Query("PRAGMA database_list")
		if err == nil {
			for rows.Next() {
				var seq int
				var name, file string
				if err := rows.Scan(&seq, &name, &file); err == nil && name == "main" && file != "" {
					rows.Close()
					return filepath.Join(filepath.Dir(file), "pmai_vectors.db"), nil
				}
			}
			rows.Close()
		}
	}
	dir, err := RuntimeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "data", "pmai_vectors.db"), nil
}

// deleteVectorID removes one discussion embedding from the separate vectors
// database when it exists. Missing tables/files are treated as success.
func deleteVectorID(main *sql.DB, id string) error {
	path, err := vectorsPathFor(main)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	d, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=secure_delete(1)")
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.Exec("DELETE FROM vectors WHERE id = ?", id); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil
		}
		return err
	}
	return nil
}

// PruneOrphanedVectors removes embeddings whose discussion_log row no longer
// exists in the main project database (e.g. after rebind replaced rows).
func PruneOrphanedVectors(main *sql.DB) error {
	if main == nil {
		return nil
	}
	var mainFile string
	rows, err := main.Query("PRAGMA database_list")
	if err != nil {
		return err
	}
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			rows.Close()
			return err
		}
		if name == "main" {
			mainFile = file
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if mainFile == "" {
		return nil
	}
	path, err := vectorsPathFor(main)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	ctx := context.Background()
	vdb, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=secure_delete(1)")
	if err != nil {
		return err
	}
	defer vdb.Close()
	vdb.SetMaxOpenConns(1)
	vdb.SetMaxIdleConns(1)
	conn, err := vdb.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS maindb", mainFile); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM vectors WHERE id NOT IN (SELECT id FROM maindb.discussion_log)`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "DETACH DATABASE maindb"); err != nil {
		return err
	}
	return nil
}
