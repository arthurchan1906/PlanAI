package sync

import (
	"context"
	"database/sql"
	"fmt"

	pmdb "aipmc/db"
)

// RebindSummary reports what Bind preserved from the old local database when
// rebinding a previously synced device after a server rebaseline.
type RebindSummary struct {
	NonSyncedTables []string `json:"non_synced_tables,omitempty"`
	LocalOnlyRows   int      `json:"local_only_rows"`
	ReplayedOps     int      `json:"replayed_ops"`
	Inserted        int      `json:"inserted"`
	Updated         int      `json:"updated"`
	Deleted         int      `json:"deleted"`
	Merged          int      `json:"merged"`
	LocalWins       int      `json:"local_wins"`
	Conflicts       int      `json:"conflicts"`
	Dropped         int      `json:"dropped"`
}

// rebindNonSyncedTables are the device-local (never synced) business tables
// carried over wholesale from the old database on rebind. They are device
// local authority: no cross-device merge happens.
var rebindNonSyncedTables = []string{
	"canon", "canon_items", "visions", "roadmap", "plans", "principles", "decisions",
	"ideas", "idea_comments", "doc_records", "daily_notes", "bugs", "events", "threads",
	"thread_items", "inject_log", "verification_log", "agent_profiles", "agent_status",
	"audit_log", "graph_edges", "session_summaries",
}

// isRebindScenario reports whether a Bind with an existing local database is a
// rebind of a previously synced device after a server rebaseline (as opposed
// to a first-time bind of a device with local data).
func isRebindScenario(cfg Config, st RemoteStatus, projectID, serverURL string, localExists bool) bool {
	if !localExists || cfg.BaselineEpoch <= 0 {
		return false
	}
	if cfg.ProjectID == "" || cfg.ProjectID != projectID {
		return false
	}
	if !sameServerURL(cfg.ServerURL, serverURL) {
		return false
	}
	return NormalizeEpoch(cfg.BaselineEpoch) != NormalizeEpoch(st.BaselineEpoch)
}

// applyRebindPreservation carries local-only data from the archived old DB
// into the freshly installed baseline DB. Task 13 adds the outbox replay.
func applyRebindPreservation(db *sql.DB, oldDBPath string, projectRoot string, baselineSeq int64) (RebindSummary, error) {
	var sum RebindSummary
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return sum, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS old", oldDBPath); err != nil {
		return sum, fmt.Errorf("attach old db: %w", err)
	}
	defer conn.ExecContext(ctx, "DETACH DATABASE old")
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()

	for _, t := range rebindNonSyncedTables {
		okMain, err := sqliteTableExistsTx(tx, "main", t)
		if err != nil {
			return sum, err
		}
		okOld, err := sqliteTableExistsTx(tx, "old", t)
		if err != nil {
			return sum, err
		}
		if !okMain || !okOld {
			continue
		}
		colsMain, err := sqliteTableColsTx(tx, "main", t)
		if err != nil {
			return sum, err
		}
		colsOld, err := sqliteTableColsTx(tx, "old", t)
		if err != nil {
			return sum, err
		}
		if !equalStringSlices(colsMain, colsOld) {
			return sum, fmt.Errorf("column mismatch for %s between old and new db", t)
		}
		if _, err := tx.Exec("DELETE FROM main." + quoteIdent(t)); err != nil {
			return sum, fmt.Errorf("clear %s: %w", t, err)
		}
		if _, err := tx.Exec("INSERT INTO main." + quoteIdent(t) + " SELECT * FROM old." + quoteIdent(t)); err != nil {
			return sum, fmt.Errorf("copy %s: %w", t, err)
		}
		sum.NonSyncedTables = append(sum.NonSyncedTables, t)
	}

	// Local-only rows of synced tables: commits outside the sync filter
	// (short/empty/invalid hash) and commit_tasks referencing them.
	if ok, err := sqliteTableExistsTx(tx, "old", "commits"); err != nil {
		return sum, err
	} else if ok {
		res, err := tx.Exec(`INSERT OR REPLACE INTO main.commits SELECT * FROM old.commits WHERE NOT (` + commitSyncWhere + `)`)
		if err != nil {
			return sum, fmt.Errorf("preserve local-only commits: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			sum.LocalOnlyRows += int(n)
		}
	}
	if ok, err := sqliteTableExistsTx(tx, "old", "commit_tasks"); err != nil {
		return sum, err
	} else if ok {
		res, err := tx.Exec(`INSERT OR REPLACE INTO main.commit_tasks SELECT * FROM old.commit_tasks ct
 WHERE NOT EXISTS (SELECT 1 FROM old.commits c WHERE c.id=ct.commit_id AND ` + commitSyncWhere + `)`)
		if err != nil {
			return sum, fmt.Errorf("preserve local-only commit_tasks: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			sum.LocalOnlyRows += int(n)
		}
	}

	if err := tx.Commit(); err != nil {
		return sum, err
	}
	if err := pmdb.RebuildFTS5Index(db); err != nil {
		return sum, fmt.Errorf("rebuild fts: %w", err)
	}
	return sum, nil
}

func sqliteTableExistsTx(tx *sql.Tx, schema, table string) (bool, error) {
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM "+schema+".sqlite_master WHERE type='table' AND name=?", table).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func sqliteTableColsTx(tx *sql.Tx, schema, table string) ([]string, error) {
	rows, err := tx.Query("PRAGMA " + schema + ".table_info(" + quoteIdent(table) + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
