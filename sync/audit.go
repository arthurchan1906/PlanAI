package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	pmdb "aipmc/db"
)

// AuditReport contains only counts and sync coordinates. Match also requires
// an empty queue and matching cursors, not just equal row counts.
type AuditReport struct {
	Match         bool                  `json:"match"`
	BaselineEpoch int64                 `json:"baseline_epoch"`
	BaselineSeq   int64                 `json:"baseline_seq"`
	RemoteHead    int64                 `json:"remote_head"`
	LocalCursor   int64                 `json:"local_cursor"`
	LocalEnabled  bool                  `json:"local_enabled"`
	Pending       int                   `json:"pending"`
	Conflicts     int                   `json:"conflicts"`
	Shadow        int                   `json:"shadow"`
	Sessions      LocalSessionCoverage  `json:"local_session_coverage"`
	Tables        map[string]AuditTable `json:"tables"`
}

// LocalSessionCoverage measures local review coverage only. A summary may
// exist without any discussion retained on this device.
type LocalSessionCoverage struct {
	DiscussionSessions int `json:"discussion_sessions"`
	WithSummary        int `json:"sessions_with_summary"`
	SummaryRows        int `json:"summary_rows"`
	RawReviews         int `json:"raw_review_rows"`
	Unmatched          int `json:"unmatched_summary_rows"`
}

type AuditTable struct {
	Local      int `json:"local"`
	Remote     int `json:"remote"`
	LocalOnly  int `json:"local_only"`
	RemoteOnly int `json:"remote_only"`
	Different  int `json:"different"`
}

type auditIndex map[string]map[string][32]byte

// Audit reconstructs the server's shared rows without installing a baseline,
// executing remote triggers, pushing local work or changing the live cursor.
func Audit(ctx context.Context, d *sql.DB, c *Client, cfg Config) (AuditReport, error) {
	var rep AuditReport
	if cfg.ProjectID == "" || cfg.PendingEnable || cfg.BaselineSeq <= 0 || !sameServerURL(cfg.ServerURL, c.BaseURL) {
		return rep, errors.New("audit requires an established project binding")
	}
	st, err := c.Status(ctx, cfg.ProjectID)
	if err != nil {
		return rep, fmt.Errorf("audit status: %w", wrapInstanceError(cfg, err))
	}
	if !st.HasBaseline || st.SchemaVersion != SchemaVersion || st.BaselineSeq != cfg.BaselineSeq || NormalizeEpoch(st.BaselineEpoch) != NormalizeEpoch(cfg.BaselineEpoch) || st.HeadSeq < st.BaselineSeq {
		return rep, errors.New("audit requires matching server and local baseline and schema; check sync status")
	}
	if err := verifyServerIdentity(cfg, st); err != nil {
		return rep, err
	}
	rep.BaselineEpoch = NormalizeEpoch(st.BaselineEpoch)
	rep.BaselineSeq = st.BaselineSeq
	rep.RemoteHead = st.HeadSeq
	index, err := auditRemote(ctx, c, cfg.ProjectID, st)
	if err != nil {
		return rep, err
	}
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	var enabled int
	if err := tx.QueryRow(`SELECT cursor, enabled, (SELECT COUNT(*) FROM _aipmc_sync_outbox),
 (SELECT COUNT(*) FROM _aipmc_sync_conflicts), (SELECT COUNT(*) FROM _aipmc_sync_shadow)
 FROM _aipmc_sync_state WHERE id=1`).Scan(&rep.LocalCursor, &enabled, &rep.Pending, &rep.Conflicts, &rep.Shadow); err != nil {
		return rep, err
	}
	rep.LocalEnabled = enabled == 1
	coverage := &rep.Sessions
	if err := tx.QueryRowContext(ctx, `WITH sessions AS (
 SELECT DISTINCT session_id FROM discussion_log WHERE trim(session_id) NOT IN ('','unknown')
 )
 SELECT (SELECT count(*) FROM sessions),
 (SELECT count(*) FROM sessions JOIN session_summaries USING(session_id) WHERE trim(summary)<>''),
 count(*), count(*) FILTER(WHERE trim(review_json) NOT IN ('','{}','[]','null')),
 count(*) FILTER(WHERE NOT EXISTS(SELECT 1 FROM sessions WHERE sessions.session_id=session_summaries.session_id))
 FROM session_summaries`).Scan(&coverage.DiscussionSessions, &coverage.WithSummary, &coverage.SummaryRows, &coverage.RawReviews, &coverage.Unmatched); err != nil {
		return rep, err
	}
	rep.Tables = make(map[string]AuditTable)
	clean := rep.LocalEnabled && rep.LocalCursor == rep.RemoteHead && rep.Pending == 0 && rep.Conflicts == 0 && rep.Shadow == 0
	for _, spec := range syncedTables {
		expected := index[spec.name]
		counts := AuditTable{Remote: len(expected)}
		err := scanAuditTable(ctx, tx, spec, func(key string, sum [32]byte) {
			counts.Local++
			if other, ok := expected[key]; !ok {
				counts.LocalOnly++
			} else if sum != other {
				counts.Different++
			}
			delete(expected, key)
		})
		if err != nil {
			return rep, err
		}
		counts.RemoteOnly = len(expected)
		rep.Tables[spec.name] = counts
		if counts.LocalOnly+counts.RemoteOnly+counts.Different > 0 {
			clean = false
		}
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	end, err := c.Status(ctx, cfg.ProjectID)
	if err != nil {
		return rep, err
	}
	if !end.HasBaseline || end.BaselineSeq != st.BaselineSeq || end.BaselineEpoch != st.BaselineEpoch || end.HeadSeq != st.HeadSeq || end.BaselineSnapshotID != st.BaselineSnapshotID || end.SchemaVersion != st.SchemaVersion || end.ServerID != st.ServerID || end.InstanceGeneration != st.InstanceGeneration {
		return rep, errors.New("remote changed during audit; retry when writes settle")
	}
	rep.Match = clean
	return rep, nil
}

func auditRemote(ctx context.Context, c *Client, pid string, st RemoteStatus) (auditIndex, error) {
	dir, err := os.MkdirTemp("", "aipmc-audit-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "baseline.db")
	_, epoch, err := c.DownloadBaseline(ctx, pid, path)
	if err != nil {
		return nil, fmt.Errorf("audit baseline: %w", err)
	}
	if NormalizeEpoch(epoch) != NormalizeEpoch(st.BaselineEpoch) {
		return nil, errors.New("baseline changed during audit")
	}
	db, err := sql.Open("sqlite", pmdb.ReadOnlySQLiteDSN(path, ""))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var cursor int64
	var project string
	if err := db.QueryRowContext(ctx, `SELECT cursor,(SELECT value FROM _aipmc_snapshot_meta WHERE key='project_id') FROM _aipmc_sync_state WHERE id=1`).Scan(&cursor, &project); err != nil {
		return nil, err
	}
	if cursor != st.BaselineSeq || project != pid {
		return nil, errors.New("downloaded baseline does not match project or sequence")
	}
	index := make(auditIndex)
	for _, spec := range syncedTables {
		m := make(map[string][32]byte)
		index[spec.name] = m
		duplicate := false
		if err := scanAuditTable(ctx, db, spec, func(key string, sum [32]byte) {
			if _, exists := m[key]; exists {
				duplicate = true
			}
			m[key] = sum
		}); err != nil {
			return nil, err
		}
		if duplicate {
			return nil, fmt.Errorf("duplicate shared key in baseline table %s", spec.name)
		}
	}
	engine := Engine{Client: c, ProjectID: pid, BaselineEpoch: st.BaselineEpoch}
	for cursor < st.HeadSeq {
		page, err := engine.fetchChanges(ctx, cursor, 100)
		if err != nil {
			return nil, err
		}
		if page.HeadSeq != st.HeadSeq || page.BaselineSeq != st.BaselineSeq || len(page.Changes) == 0 {
			return nil, errors.New("remote changed or incomplete audit page; retry")
		}
		for _, ch := range page.Changes {
			m, ok := index[ch.Table]
			if !ok || ch.Seq != cursor+1 || ch.Seq > st.HeadSeq {
				return nil, errors.New("unexpected table or sequence gap in audit")
			}
			cursor = ch.Seq
			if ch.Op == "delete" {
				delete(m, ch.Key)
				continue
			}
			if ch.Payload == nil || (ch.Op != "insert" && ch.Op != "update") {
				return nil, errors.New("invalid audit change")
			}
			sum, err := auditDigest(*ch.Payload)
			if err != nil {
				return nil, err
			}
			m[ch.Key] = sum
		}
		if cursor != page.NextSeq {
			return nil, errors.New("invalid audit page cursor")
		}
	}
	return index, nil
}

type auditReader interface {
	queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func scanAuditTable(ctx context.Context, d auditReader, spec tableSpec, visit func(string, [32]byte)) error {
	cols, err := tableColumns(d, spec.name)
	if err != nil {
		return err
	}
	query := "SELECT " + keySQL(spec) + ", " + jsonObjectSQL(cols) + " FROM " + quoteIdent(spec.name)
	if spec.where != "" {
		query += " WHERE " + spec.where
	}
	rows, err := d.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("audit %s: %w", spec.name, err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, payload string
		if err := rows.Scan(&key, &payload); err != nil {
			return err
		}
		sum, err := auditDigest(payload)
		if err != nil {
			return err
		}
		visit(key, sum)
	}
	return rows.Err()
}

// Payload fields can arrive in a different order after a merge. Preserve
// integer precision while normalizing JSON escaping and object ordering.
func auditDigest(payload string) ([32]byte, error) {
	var row map[string]any
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&row); err != nil || row == nil || !json.Valid([]byte(payload)) {
		return [32]byte{}, errors.New("invalid audit row")
	}
	b, err := json.Marshal(normalizeAuditNumbers(row))
	return sha256.Sum256(b), err
}

// normalizeAuditNumbers canonicalizes JSON numbers so the same REAL value
// encoded differently by SQLite (1.0) and Go json.Marshal (1) produces the same
// digest, while integer tokens (including large int64 beyond 2^53) keep their
// exact original form.
func normalizeAuditNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, vv := range x {
			x[k] = normalizeAuditNumbers(vv)
		}
		return x
	case []any:
		for i, vv := range x {
			x[i] = normalizeAuditNumbers(vv)
		}
		return x
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			return s
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return s
		}
		return strconv.FormatFloat(f, 'g', -1, 64)
	default:
		return v
	}
}
