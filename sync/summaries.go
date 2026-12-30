package sync

import (
	"database/sql"
	"errors"
	"strings"
)

const summaryCandidates = ` FROM session_summaries s
 LEFT JOIN shared_session_summaries h ON h.session_id=s.session_id
 WHERE trim(s.session_id) NOT IN ('','unknown') AND trim(s.summary, char(9,10,11,12,13,32)) <> ''
 AND (?='' OR s.session_id=?)
 AND (h.session_id IS NULL OR (?<>'' AND (s.summary<>h.summary OR s.source<>h.source OR s.created_at<>h.created_at)))
 AND (?<>'' OR (
 NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions WHERE table_name='shared_session_summaries' AND record_key=json_array(s.session_id))
 AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_outbox WHERE table_name='shared_session_summaries' AND record_key=json_array(s.session_id))))
 AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_conflicts WHERE table_name='shared_session_summaries' AND record_key=json_array(s.session_id))`

func summaryWrite(db *sql.DB, query string, args ...any) (int, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var ready bool
	if err := tx.QueryRow("SELECT enabled=1 AND remote=0 AND cursor>0 FROM _aipmc_sync_state WHERE id=1").Scan(&ready); err != nil {
		return 0, err
	}
	if !ready {
		return 0, errors.New("summary publication requires active sync")
	}
	r, err := tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}

// PublishSummaries copies only the approved fields. An empty ID selects new
// summaries only. Replacing an existing publication requires a specific ID.
func PublishSummaries(db *sql.DB, id string, confirm bool) (int, error) {
	if !confirm {
		var n int
		err := db.QueryRow("SELECT count(*)"+summaryCandidates, id, id, id, id).Scan(&n)
		return n, err
	}
	return summaryWrite(db, `INSERT INTO shared_session_summaries(session_id,source,summary,created_at)
 SELECT s.session_id,s.source,s.summary,s.created_at`+summaryCandidates+`
 ON CONFLICT(session_id) DO UPDATE SET source=excluded.source,summary=excluded.summary,created_at=excluded.created_at`, id, id, id, id)
}

func WithdrawSummary(db *sql.DB, id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("missing session ID")
	}
	n, err := summaryWrite(db, `DELETE FROM shared_session_summaries WHERE session_id=?
 AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_conflicts WHERE table_name='shared_session_summaries' AND record_key=json_array(?))`, id, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("summary missing or conflicted")
	}
	return nil
}

// VisitSummaries streams the same four columns for preview and shared reads.
func VisitSummaries(db *sql.DB, id string, preview bool, visit func(string, string, string, string) error) error {
	query := "SELECT s.session_id,s.source,s.summary,s.created_at"
	args := []any{id, id}
	if preview {
		query += summaryCandidates
		args = append(args, id, id)
	} else {
		query += " FROM shared_session_summaries s WHERE (?='' OR s.session_id=?)"
	}
	rows, err := db.Query(query+" ORDER BY s.created_at DESC,s.session_id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var session, source, summary, created string
		if err := rows.Scan(&session, &source, &summary, &created); err != nil {
			return err
		}
		if err := visit(session, source, summary, created); err != nil {
			return err
		}
	}
	return rows.Err()
}
