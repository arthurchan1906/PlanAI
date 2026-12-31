package sync

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	pmdb "aipmc/db"
	"aipmc/u"
)

// SchemaVersion is the aipmc DB schema version expected by M3 sync.
const SchemaVersion = 17

type tableSpec struct {
	name        string
	pk          []string
	capture     string // "key" | "full"
	conflict    string // "lww" | "field3"
	allowDelete bool
	// purge marks hard-delete tables: the server drops payloads from history,
	// change-log rows and baselines (only a delete tombstone propagates).
	// Structured entities keep soft-delete history for audit/recovery.
	purge bool
	where string // optional local row filter (commits: full SHA only)
}

// pendingOp is one coalesced batch op plus the outbox rows it represents.
type pendingOp struct {
	op    Op
	spec  tableSpec
	rowid int64
	opIDs []string // every outbox row coalesced into this op
}

const (
	commitSyncWhere     = `length(commit_hash) IN (40,64) AND commit_hash NOT GLOB '*[^0-9a-f]*'`
	commitTaskSyncWhere = `EXISTS (SELECT 1 FROM commits c WHERE c.id=commit_tasks.commit_id AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*')`

	// pushFilterSQL selects outbox rows eligible for pushing (skips keys with a
	// conflict and ops whose txn group is paused). Used by the initial page
	// query and by the txn/key group expansions below.
	pushFilterSQL = `NOT EXISTS (SELECT 1 FROM _aipmc_sync_conflicts c WHERE c.table_name=o.table_name AND c.record_key=o.record_key)
   AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_conflicts c2
     JOIN _aipmc_sync_outbox ob ON ob.op_id=c2.op_id
     WHERE ob.txn_id<>'' AND ob.txn_id=o.txn_id)`

	// Server push caps (aipmc-server/server/sync.go): >1000 ops or >8 MiB
	// body returns HTTP 413. We leave headroom and split oversized txn groups.
	pushMaxOps        = 1000
	pushMaxBodyBytes  = 7 << 20
	pushTxnChunkOps   = 300
	pushTxnChunkBytes = 3 << 20
)

var syncedTables = []tableSpec{
	{name: "discussion_log", pk: []string{"id"}, capture: "key", conflict: "lww", allowDelete: true, purge: true},
	{name: "links", pk: []string{"source_type", "source_id", "relation", "target_type", "target_id"}, capture: "full", conflict: "lww", allowDelete: true},
	{name: "tasks", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "task_notes", pk: []string{"id"}, capture: "key", conflict: "append", allowDelete: true, purge: true},
	{name: "commits", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true, where: commitSyncWhere},
	{name: "commit_tasks", pk: []string{"commit_id", "task_id"}, capture: "full", conflict: "field3", allowDelete: true, where: commitTaskSyncWhere},
	{name: "decisions", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "bugs", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "plans", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "roadmap", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "visions", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "principles", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "ideas", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "verification_log", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "shared_session_summaries", pk: []string{"session_id"}, capture: "full", conflict: "field3", allowDelete: true, purge: true},
	// v16: project memory batch (comments/daily notes/threads/canon/docs).
	{name: "idea_comments", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true, purge: true},
	{name: "daily_notes", pk: []string{"note_date"}, capture: "full", conflict: "field3", allowDelete: true, purge: true},
	{name: "threads", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "thread_items", pk: []string{"thread_id", "entity_type", "entity_id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "canon", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "canon_items", pk: []string{"item_type", "position"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "doc_records", pk: []string{"path"}, capture: "full", conflict: "field3", allowDelete: true},
	{name: "graph_edges", pk: []string{"id"}, capture: "full", conflict: "field3", allowDelete: true},
}

func specFor(table string) (tableSpec, bool) {
	for _, s := range syncedTables {
		if s.name == table {
			return s, true
		}
	}
	return tableSpec{}, false
}

// LocalState is the device-side sync state.
type LocalState struct {
	Cursor    int64 `json:"cursor"`
	Enabled   bool  `json:"enabled"`
	Outbox    int   `json:"outbox"`
	Conflicts int   `json:"conflicts"`
	Shadow    int   `json:"shadow"`
}

// Engine performs one push or pull against the server for a local database.
type Engine struct {
	DB            *sql.DB
	ProjectID     string
	Client        *Client
	BaselineEpoch int64
}

// LocalState reads the current device-side sync counters.
func LocalStateOf(db *sql.DB) (LocalState, error) {
	var st LocalState
	var enabled int
	if err := db.QueryRow("SELECT cursor, enabled FROM _aipmc_sync_state WHERE id=1").Scan(&st.Cursor, &enabled); err != nil {
		return st, err
	}
	st.Enabled = enabled == 1
	if err := db.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&st.Outbox); err != nil {
		return st, err
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_conflicts").Scan(&st.Conflicts); err != nil {
		return st, err
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_shadow").Scan(&st.Shadow); err != nil {
		return st, err
	}
	return st, nil
}

// InitLocal initializes local revisions/base_json/cursor from the current
// local rows for the given baseline_seq (idempotent; requires empty outbox).
func InitLocal(db *sql.DB, baselineSeq int64) error { return initLocal(db, baselineSeq, false) }

// InitLocalForce is InitLocal with an explicit override that allows rolling
// the local cursor/revisions back to baselineSeq.
func InitLocalForce(db *sql.DB, baselineSeq int64) error { return initLocal(db, baselineSeq, true) }

func initLocal(db *sql.DB, baselineSeq int64, force bool) error {
	var pending int
	if err := db.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&pending); err != nil {
		return err
	}
	if pending > 0 {
		return fmt.Errorf("local outbox is not empty (%d pending ops); push or resolve before init-local", pending)
	}
	if !force {
		var cursor int64
		if err := db.QueryRow("SELECT cursor FROM _aipmc_sync_state WHERE id=1").Scan(&cursor); err != nil {
			return err
		}
		if cursor > baselineSeq {
			return fmt.Errorf("local cursor %d is ahead of baseline_seq %d; refusing to roll back (use InitLocalForce)", cursor, baselineSeq)
		}
		var maxVersion int64
		if err := db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM _aipmc_sync_revisions").Scan(&maxVersion); err != nil {
			return err
		}
		if maxVersion > baselineSeq {
			return fmt.Errorf("local revisions version %d is ahead of baseline_seq %d; refusing to roll back (use InitLocalForce)", maxVersion, baselineSeq)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_revisions"); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_shadow"); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_conflicts"); err != nil {
		return err
	}
	for _, spec := range syncedTables {
		rows, err := selectRowKeys(tx, spec)
		if err != nil {
			return fmt.Errorf("init-local %s: %w", spec.name, err)
		}
		stmt, err := tx.Prepare(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, 0, ?)`)
		if err != nil {
			return err
		}
		for _, r := range rows {
			var base *string
			if spec.capture == "full" {
				base = r.payload
			}
			if _, err := stmt.Exec(spec.name, r.key, baselineSeq, base); err != nil {
				stmt.Close()
				return fmt.Errorf("insert revision %s %s: %w", spec.name, r.key, err)
			}
		}
		stmt.Close()
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO _aipmc_sync_state (id, cursor, remote, txn_id, enabled) VALUES (1, 0, 0, '', 1)`); err != nil {
		return fmt.Errorf("init state insert: %w", err)
	}
	if _, err := tx.Exec(`UPDATE _aipmc_sync_state SET cursor=?, remote=0, txn_id='', enabled=1 WHERE id=1`, baselineSeq); err != nil {
		return fmt.Errorf("init state update: %w", err)
	}
	return tx.Commit()
}

type snapshotRow struct {
	key     string
	payload *string
}

func selectRowKeys(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, spec tableSpec) ([]snapshotRow, error) {
	cols, err := tableColumns(q, spec.name)
	if err != nil {
		return nil, err
	}
	keyExpr := keySQL(spec)
	sel := keyExpr
	if spec.capture == "full" {
		sel += ", " + jsonObjectSQL(cols)
	}
	query := "SELECT " + sel + " FROM " + quoteIdent(spec.name)
	if spec.where != "" {
		query += " WHERE " + spec.where
	}
	rows, err := q.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []snapshotRow
	for rows.Next() {
		var r snapshotRow
		if spec.capture == "full" {
			var p string
			if err := rows.Scan(&r.key, &p); err != nil {
				return nil, err
			}
			r.payload = &p
		} else {
			if err := rows.Scan(&r.key); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type pushSummary struct {
	Sent      int
	Accepted  int
	Duplicate int
	Conflict  int
	Merged    int
	Blocked   int
	Errors    int
}

// PushOnce sends one batch of pending outbox ops (skipping keys and txn
// groups with a conflict). Accepted/duplicate ops are removed from the
// outbox and their revision/base_json updated; conflicts pause that key (and
// every op sharing its txn_id).
func (e *Engine) PushOnce(ctx context.Context, limit int) (pushSummary, error) {
	var sum pushSummary
	if e.Client == nil {
		return sum, errors.New("sync client is nil")
	}
	if limit <= 0 {
		limit = 200
	}
	if err := e.splitOversizedTxnGroups(); err != nil {
		return sum, err
	}
	selectSQL := `SELECT o.rowid, o.op_id, o.table_name, o.record_key, o.op, o.base_version, o.payload_json, o.txn_id
 FROM _aipmc_sync_outbox o WHERE ` + pushFilterSQL + ` ORDER BY o.rowid LIMIT ?`
	rows, err := e.DB.Query(selectSQL, limit)
	if err != nil {
		return sum, err
	}
	var raw []pendingOp
	var unknown []Op
	seen := map[string]bool{}
	fetched := 0
	for rows.Next() {
		var op Op
		var tableName string
		var payload sql.NullString
		var rowid int64
		if err := rows.Scan(&rowid, &op.OpID, &tableName, &op.Key, &op.Op, &op.BaseVersion, &payload, &op.TxnID); err != nil {
			rows.Close()
			return sum, err
		}
		fetched++
		spec, ok := specFor(tableName)
		if !ok {
			op.Table = tableName
			unknown = append(unknown, op)
			seen[op.OpID] = true
			continue
		}
		op.Table = tableName
		if payload.Valid {
			v := payload.String
			op.Payload = &v
		}
		raw = append(raw, pendingOp{op: op, spec: spec, rowid: rowid})
		seen[op.OpID] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return sum, err
	}
	rows.Close()
	// Unknown synced tables: pause them (conflict marker) instead of
	// retrying the same poison row on every push.
	for _, op := range unknown {
		sum.Errors++
		if _, err := e.DB.Exec(`INSERT INTO _aipmc_sync_conflicts
 (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at)
 VALUES (?, ?, ?, ?, ?, NULL, NULL, 0, 'unknown synced table', ?)
 ON CONFLICT(id) DO NOTHING`, "err-"+op.OpID, op.Table, op.Key, op.OpID, op.BaseVersion, u.NowISO()); err != nil {
			return sum, err
		}
	}

	// Never cut a txn group or a (table, record_key) group across the LIMIT
	// boundary: expand every distinct txn_id and every distinct (table,key)
	// present in the first page, iteratively to a fixed point, so coalescing
	// always sees the newest snapshot of every key. Expanding only the very
	// last row's key left stale siblings for other keys in the outbox, which
	// a later push could use to overwrite fields a field3 merge just took
	// from the remote (Critical review finding 2026-12-29).
	if fetched == limit {
		type keyPair struct{ table, key string }
		keys := map[string]keyPair{}
		txns := map[string]bool{}
		register := func(op Op, tableName string) {
			keys[tableName+"\x00"+op.Key] = keyPair{tableName, op.Key}
			if op.TxnID != "" {
				txns[op.TxnID] = true
			}
		}
		for _, r := range raw {
			register(r.op, r.spec.name)
		}
		expandedTxn := map[string]bool{}
		expandedKey := map[string]bool{}
		scanExpanded := func(rows *sql.Rows) error {
			defer rows.Close()
			for rows.Next() {
				var op Op
				var tableName string
				var payload sql.NullString
				var rowid int64
				if err := rows.Scan(&rowid, &op.OpID, &tableName, &op.Key, &op.Op, &op.BaseVersion, &payload, &op.TxnID); err != nil {
					return err
				}
				if seen[op.OpID] {
					continue
				}
				spec, ok := specFor(tableName)
				if !ok {
					continue
				}
				op.Table = tableName
				if payload.Valid {
					v := payload.String
					op.Payload = &v
				}
				raw = append(raw, pendingOp{op: op, spec: spec, rowid: rowid})
				seen[op.OpID] = true
				register(op, tableName)
			}
			return rows.Err()
		}
		for {
			progress := false
			for txn := range txns {
				if expandedTxn[txn] {
					continue
				}
				expandedTxn[txn] = true
				progress = true
				erows, xerr := e.DB.Query(`SELECT o.rowid, o.op_id, o.table_name, o.record_key, o.op, o.base_version, o.payload_json, o.txn_id
 FROM _aipmc_sync_outbox o WHERE `+pushFilterSQL+` AND o.txn_id=? ORDER BY o.rowid`, txn)
				if xerr != nil {
					return sum, xerr
				}
				if err := scanExpanded(erows); err != nil {
					return sum, err
				}
			}
			for gk, kp := range keys {
				if expandedKey[gk] {
					continue
				}
				expandedKey[gk] = true
				progress = true
				erows, xerr := e.DB.Query(`SELECT o.rowid, o.op_id, o.table_name, o.record_key, o.op, o.base_version, o.payload_json, o.txn_id
 FROM _aipmc_sync_outbox o WHERE `+pushFilterSQL+` AND o.table_name=? AND o.record_key=? ORDER BY o.rowid`, kp.table, kp.key)
				if xerr != nil {
					return sum, xerr
				}
				if err := scanExpanded(erows); err != nil {
					return sum, err
				}
			}
			if !progress {
				break
			}
		}
		sort.Slice(raw, func(i, j int) bool { return raw[i].rowid < raw[j].rowid })
	}

	// Coalesce multiple pending ops for the same (table, record_key) into a
	// single op: the earliest base_version (conservative conflict detection)
	// and the latest snapshot (which already contains all local edits).
	// Without this, two pending ops for one key self-conflict inside a batch,
	// and a field3 merge of an older op would roll back fields changed by a
	// younger op (Claude 17:05 #1).
	var coalesced []pendingOp
	groupIdx := map[string]int{}
	for _, r := range raw {
		gk := r.spec.name + "\x00" + r.op.Key
		if idx, ok := groupIdx[gk]; ok {
			g := &coalesced[idx]
			if r.op.BaseVersion < g.op.BaseVersion {
				g.op.BaseVersion = r.op.BaseVersion
			}
			// A prior snapshot may have reached the server even if its reply
			// was lost. Associate the new snapshot with its own idempotency key.
			g.op.OpID = r.op.OpID
			g.op.Op = r.op.Op
			g.op.Payload = r.op.Payload
			g.op.TxnID = r.op.TxnID
			g.opIDs = append(g.opIDs, r.op.OpID)
			continue
		}
		groupIdx[gk] = len(coalesced)
		coalesced = append(coalesced, pendingOp{op: r.op, spec: r.spec, opIDs: []string{r.op.OpID}})
	}

	// Freeze capture=key payloads AFTER the outbox cursor is closed (never
	// mutate the table while iterating it).
	var pending []pendingOp
	for _, r := range coalesced {
		op := r.op
		// A lone delete of a key this device has never synced (base 0, no
		// preceding create/update in the same coalesced group) has nothing to
		// remove server-side; drop it locally so a local create+delete before
		// the first push converges silently. When the group also contains an
		// earlier insert/update, that op may have been accepted with its
		// response lost — send the delete so the server can confirm/deny
		// instead of silently leaving the remote row to reappear on pull.
		if op.Op == "delete" && op.BaseVersion == 0 && len(r.opIDs) == 1 {
			if _, derr := e.DB.Exec("DELETE FROM _aipmc_sync_outbox WHERE op_id IN ("+placeholders(len(r.opIDs))+")", anyStrings(r.opIDs)...); derr != nil {
				return sum, derr
			}
			if _, derr := e.DB.Exec("DELETE FROM _aipmc_sync_revisions WHERE table_name=? AND record_key=?", r.spec.name, op.Key); derr != nil {
				return sum, derr
			}
			continue
		}
		if r.spec.capture == "key" && op.Op != "delete" && op.Payload == nil {
			frozen, err := rowJSONByKey(e.DB, r.spec, op.Key)
			if err != nil {
				return sum, err
			}
			if frozen == nil {
				// Row disappeared before an insert/update could be frozen
				// (e.g. legacy binary without delete capture); drop the stale op.
				if _, derr := e.DB.Exec("DELETE FROM _aipmc_sync_outbox WHERE op_id IN ("+placeholders(len(r.opIDs))+")", anyStrings(r.opIDs)...); derr != nil {
					return sum, derr
				}
				continue
			}
			args := append([]any{*frozen}, anyStrings(r.opIDs)...)
			if _, uerr := e.DB.Exec("UPDATE _aipmc_sync_outbox SET payload_json=? WHERE op_id IN ("+placeholders(len(r.opIDs))+")", args...); uerr != nil {
				return sum, uerr
			}
			op.Payload = frozen
		}
		pending = append(pending, pendingOp{op: op, spec: r.spec, opIDs: r.opIDs})
	}
	if len(pending) == 0 {
		return sum, nil
	}
	var normal, large []pendingOp
	for _, p := range pending {
		// Oversized payloads must use the chunk endpoint even when they carry a
		// txn_id: keeping a >7MiB txn op in the normal batch makes the whole
		// request exceed the server's body cap forever (HTTP 413). Chunked ops
		// are applied one at a time, so a txn containing one is effectively split
		// (the same trade-off as splitOversizedTxnGroups' suffixed sub-groups).
		if p.op.Payload != nil && len(*p.op.Payload) > pushChunkThreshold {
			large = append(large, p)
		} else {
			normal = append(normal, p)
		}
	}
	if len(normal) > 0 {
		normal = trimPendingToPushLimits(normal)
		ops := make([]Op, len(normal))
		for i, p := range normal {
			ops[i] = p.op
		}
		sum.Sent += len(ops)
		res, err := e.Client.Push(ctx, e.ProjectID, SchemaVersion, e.BaselineEpoch, ops)
		if err != nil {
			if seq, ep, ok := epochMismatchFromErr(err); ok {
				return sum, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(ep), seq)
			}
			return sum, wrapInstanceAPIError(e.Client, err)
		}
		if res.BaselineEpoch != 0 && NormalizeEpoch(res.BaselineEpoch) != NormalizeEpoch(e.BaselineEpoch) {
			return sum, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(res.BaselineEpoch), res.BaselineSeq)
		}
		if len(res.Results) != len(ops) {
			return sum, fmt.Errorf("push response has %d results for %d ops", len(res.Results), len(ops))
		}
		// Commit each response before sending the next independent request.
		sum, err = e.applyPushResults(ctx, sum, normal, res.Results)
		if err != nil {
			return sum, err
		}
	}
	// Large payloads: upload in transport chunks; the final chunk applies the
	// op and returns its normal PushResult.
	for _, p := range large {
		payload := *p.op.Payload
		if len(payload) > maxChunkedPayload {
			// Permanently unsendable row: pause the key with an explicit err-
			// conflict instead of uploading chunks the server will reject on every
			// cycle (which used to spin the worker forever).
			msg := fmt.Sprintf("payload size %d exceeds the maximum chunked push size %d", len(payload), maxChunkedPayload)
			if perr := e.poisonOversizedOp(p, msg); perr != nil {
				return sum, perr
			}
			sum.Errors++
			continue
		}
		total := (len(payload) + pushChunkSize - 1) / pushChunkSize
		var final PushResult
		for idx := 0; idx < total; idx++ {
			lo := idx * pushChunkSize
			hi := lo + pushChunkSize
			if hi > len(payload) {
				hi = len(payload)
			}
			pr, err := e.Client.PushChunk(ctx, e.ProjectID, SchemaVersion, e.BaselineEpoch, PushChunkRequest{
				ChunkID: p.op.OpID, Index: idx, Total: total,
				Table: p.op.Table, Key: p.op.Key, Op: p.op.Op, BaseVersion: p.op.BaseVersion, TxnID: p.op.TxnID,
				Data: base64.StdEncoding.EncodeToString([]byte(payload[lo:hi])),
			})
			if err != nil {
				if seq, ep, ok := epochMismatchFromErr(err); ok {
					return sum, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(ep), seq)
				}
				return sum, wrapInstanceAPIError(e.Client, err)
			}
			if pr.BaselineEpoch != 0 && NormalizeEpoch(pr.BaselineEpoch) != NormalizeEpoch(e.BaselineEpoch) {
				return sum, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(pr.BaselineEpoch), pr.BaselineSeq)
			}
			final = pr
		}
		if len(final.Results) != 1 {
			return sum, fmt.Errorf("chunked push response has %d results for 1 op", len(final.Results))
		}
		if final.Results[0].Status == "chunk_pending" {
			return sum, fmt.Errorf("chunked push did not complete")
		}
		sum.Sent++
		var err error
		sum, err = e.applyPushResults(ctx, sum, []pendingOp{p}, final.Results)
		if err != nil {
			return sum, err
		}
	}
	return sum, nil
}

// poisonOversizedOp pauses one op that can never fit the server's chunked
// payload limit, recording an error conflict so pushFilterSQL skips its key.
func (e *Engine) poisonOversizedOp(p pendingOp, msg string) error {
	_, err := e.DB.Exec(`INSERT INTO _aipmc_sync_conflicts
 (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at)
 VALUES (?, ?, ?, ?, ?, NULL, NULL, 0, ?, ?)
 ON CONFLICT(id) DO UPDATE SET base_version=excluded.base_version, fields_json=excluded.fields_json`,
		"err-"+p.op.OpID, p.op.Table, p.op.Key, p.op.OpID, p.op.BaseVersion, msg, u.NowISO())
	return err
}

// Bounds for omitted conflict payloads fetched via chunked current-chunk
// reads. Payloads are spooled to temp files (not materialized together in
// memory) and one push may spill at most maxOmittedConflictsPerPush conflicts
// / maxOmittedConflictBytesPerPush bytes.
const (
	maxOmittedConflictBytes        = 64 << 20
	maxOmittedConflictsPerPush     = 16
	maxOmittedConflictBytesPerPush = 256 << 20
)

// fetchOmittedConflictToFile downloads a conflict's current payload that the
// push response omitted (current_payload_omitted=true) into a temp file,
// streaming chunk by chunk so the full payload is not held in memory.
func (e *Engine) fetchOmittedConflictToFile(ctx context.Context, table, key string, version int64) (string, int64, error) {
	f, err := os.CreateTemp("", "aipmc-conflict-*.json")
	if err != nil {
		return "", 0, err
	}
	path := f.Name()
	cleanup := func(e2 error) (string, int64, error) {
		f.Close()
		_ = os.Remove(path)
		return "", 0, e2
	}
	var written int64
	for idx := 0; idx <= syncPullChunkTotalMax; idx++ {
		part, total, err := e.Client.CurrentChunk(ctx, e.ProjectID, table, key, version, e.BaselineEpoch, idx)
		if err != nil {
			return cleanup(err)
		}
		if total <= 0 || total > syncPullChunkTotalMax {
			return cleanup(fmt.Errorf("current payload chunk total %d out of range", total))
		}
		if written+int64(len(part)) > maxOmittedConflictBytes {
			return cleanup(fmt.Errorf("current payload exceeds %d bytes", maxOmittedConflictBytes))
		}
		n, werr := f.Write(part)
		if werr != nil {
			return cleanup(werr)
		}
		written += int64(n)
		if idx+1 >= total {
			break
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", 0, err
	}
	return path, written, nil
}

func (e *Engine) applyPushResults(ctx context.Context, sum pushSummary, pending []pendingOp, results []OpResult) (pushSummary, error) {
	// The server omits large conflict payloads from the push response
	// (current_payload_omitted). Fetch them BEFORE opening the DB transaction
	// (so the write lock is never held across network I/O), spooling each to a
	// temp file: only one payload is materialized at a time inside the loop,
	// preventing batch-wide memory amplification. A fetch failure aborts the
	// cycle with the outbox intact (retried next time).
	omitPath := map[int]string{}
	deferred := map[int]bool{}
	var spilled []string
	defer func() {
		for _, p := range spilled {
			_ = os.Remove(p)
		}
	}()
	omittedCount := 0
	var omittedBytes int64
	for i := range results {
		r := &results[i]
		if r.Status != "conflict" || !r.PayloadOmitted || r.CurrentPayload != nil {
			continue
		}
		// Over-budget omitted conflicts are deferred to a later sync cycle
		// instead of failing the whole batch: their outbox rows stay untouched
		// and are re-pushed next cycle. Conflict rows created for the other
		// keys pause those keys immediately, so each cycle makes progress and
		// a 17+ conflict batch can never wedge sync permanently.
		omittedCount++
		if omittedCount > maxOmittedConflictsPerPush {
			deferred[i] = true
			continue
		}
		p := pending[i]
		path, size, err := e.fetchOmittedConflictToFile(ctx, p.op.Table, p.op.Key, r.Version)
		if err != nil {
			return sum, fmt.Errorf("fetch omitted conflict payload %s %s: %w", p.op.Table, p.op.Key, err)
		}
		omittedBytes += size
		if omittedBytes > maxOmittedConflictBytesPerPush {
			_ = os.Remove(path)
			deferred[i] = true
			continue
		}
		spilled = append(spilled, path)
		omitPath[i] = path
	}
	tx, err := e.DB.Begin()
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()
	var processedDeletes [][2]string
	for i, r := range results {
		if deferred[i] {
			// Leave this op in the outbox (and unapplied) for the next cycle.
			continue
		}
		p := pending[i]
		if path, ok := omitPath[i]; ok {
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return sum, fmt.Errorf("read spilled conflict payload: %w", rerr)
			}
			_ = os.Remove(path)
			payload := string(raw)
			r.CurrentPayload = &payload
			results[i].CurrentPayload = r.CurrentPayload
		}
		switch r.Status {
		case "accepted", "duplicate":
			if r.Status == "accepted" {
				sum.Accepted++
			} else {
				sum.Duplicate++
			}
			if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE op_id IN ("+placeholders(len(p.opIDs))+")", anyStrings(p.opIDs)...); err != nil {
				return sum, err
			}
			deleted := 0
			var base *string
			if p.op.Op == "delete" {
				deleted = 1
			} else if p.spec.capture == "full" {
				base = p.op.Payload
			}
			if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=excluded.deleted, base_json=excluded.base_json`,
				p.op.Table, p.op.Key, r.Seq, deleted, base); err != nil {
				return sum, err
			}
			// Only this device's accepted predecessor advances queued siblings.
			if _, err := tx.Exec(`UPDATE _aipmc_sync_outbox SET base_version=?
 WHERE table_name=? AND record_key=? AND base_version < ?`, r.Seq, p.op.Table, p.op.Key, r.Seq); err != nil {
				return sum, err
			}
			if _, err := tx.Exec("DELETE FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=? AND seq<=?",
				p.op.Table, p.op.Key, r.Seq); err != nil {
				return sum, err
			}
		case "conflict":
			// A newer pending row for this key may have been appended while the
			// HTTP push was in flight (concurrent local write). Collapse the
			// key's pending rows to the newest snapshot so the merge/conflict
			// below never works from a stale payload and no stale sibling is
			// left to overwrite remote fields on the next push.
			crows, cerr := tx.Query(`SELECT o.rowid, o.op_id, o.table_name, o.record_key, o.op, o.base_version, o.payload_json, o.txn_id
 FROM _aipmc_sync_outbox o WHERE o.table_name=? AND o.record_key=? ORDER BY o.rowid`, p.op.Table, p.op.Key)
			if cerr != nil {
				return sum, cerr
			}
			var newest Op
			var priorPayload *string
			haveNewest := false
			for crows.Next() {
				var op Op
				var tableName string
				var payload sql.NullString
				var rowid int64
				if err := crows.Scan(&rowid, &op.OpID, &tableName, &op.Key, &op.Op, &op.BaseVersion, &payload, &op.TxnID); err != nil {
					crows.Close()
					return sum, err
				}
				op.Table = tableName
				if payload.Valid {
					v := payload.String
					op.Payload = &v
					if op.Op != "delete" {
						vv := v
						priorPayload = &vv
					}
				}
				newest = op
				haveNewest = true
			}
			if err := crows.Err(); err != nil {
				crows.Close()
				return sum, err
			}
			crows.Close()
			if haveNewest && (len(p.opIDs) > 1 || newest.OpID != p.op.OpID) {
				if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=? AND op_id<>?",
					p.op.Table, p.op.Key, newest.OpID); err != nil {
					return sum, err
				}
				if p.op.BaseVersion < newest.BaseVersion {
					newest.BaseVersion = p.op.BaseVersion
				}
				p.op = newest
				p.opIDs = []string{newest.OpID}
			}
			// A delete whose base is 0 can conflict on a row the server does
			// have because this device's earlier insert was accepted but its
			// response was lost. Resolve against the server state instead of
			// silently dropping the delete (which would let the row reappear
			// on the next pull).
			if p.op.Op == "delete" && r.Version > 0 {
				if r.CurrentPayload == nil {
					// Server already holds a delete tombstone; converge locally.
					if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?", p.op.Table, p.op.Key); err != nil {
						return sum, err
					}
					if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, 1, NULL)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=1, base_json=NULL`, p.op.Table, p.op.Key, r.Version); err != nil {
						return sum, err
					}
					sum.Merged++
					break
				}
				if priorPayload != nil && jsonPayloadsEqual(*priorPayload, *r.CurrentPayload) {
					// The server row is exactly the insert this device sent
					// (response lost); rebase the delete onto that version so
					// the next push removes it.
					if _, err := tx.Exec("UPDATE _aipmc_sync_outbox SET base_version=? WHERE table_name=? AND record_key=?", r.Version, p.op.Table, p.op.Key); err != nil {
						return sum, err
					}
					if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, 0, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=0, base_json=excluded.base_json`, p.op.Table, p.op.Key, r.Version, *r.CurrentPayload); err != nil {
						return sum, err
					}
					sum.Merged++
					break
				}
			}
			if r.Version == 0 {
				// The server has no revision for this key (cur == 0): the local
				// revision (e.g. a pre-upgrade seed of a row that was never part
				// of the server baseline) is ahead of the server. An update with
				// base 0 is accepted by the server (cur == 0), and a delete has
				// nothing to remove server-side — converge instead of dead-ending
				// in an unresolvable version-0 conflict.
				if p.op.Op == "delete" {
					if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?", p.op.Table, p.op.Key); err != nil {
						return sum, err
					}
					if _, err := tx.Exec("DELETE FROM _aipmc_sync_revisions WHERE table_name=? AND record_key=?", p.op.Table, p.op.Key); err != nil {
						return sum, err
					}
					sum.Merged++
					break
				}
				if _, err := tx.Exec("UPDATE _aipmc_sync_outbox SET base_version=0 WHERE table_name=? AND record_key=?", p.op.Table, p.op.Key); err != nil {
					return sum, err
				}
				var vbase *string
				if p.spec.capture == "full" {
					vbase = p.op.Payload
				}
				if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, 0, 0, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=0, deleted=0, base_json=excluded.base_json`, p.op.Table, p.op.Key, vbase); err != nil {
					return sum, err
				}
				sum.Merged++
				break
			}
			// Two devices may independently create the same semantic row
			// (notably commit_tasks): the server still reports a base-version
			// conflict even though both snapshots are identical. Converge
			// locally instead of leaving a spurious manual conflict.
			if p.spec.capture == "full" && p.op.Payload != nil && r.CurrentPayload != nil &&
				p.op.Op != "delete" && jsonPayloadsEqual(*p.op.Payload, *r.CurrentPayload) {
				if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE op_id IN ("+placeholders(len(p.opIDs))+")", anyStrings(p.opIDs)...); err != nil {
					return sum, err
				}
				if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, 0, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=0, base_json=excluded.base_json`,
					p.op.Table, p.op.Key, r.Version, *r.CurrentPayload); err != nil {
					return sum, err
				}
				if _, err := tx.Exec(`UPDATE _aipmc_sync_outbox SET base_version=?
 WHERE table_name=? AND record_key=? AND base_version < ?`, r.Version, p.op.Table, p.op.Key, r.Version); err != nil {
					return sum, err
				}
				if _, err := tx.Exec("DELETE FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=? AND seq<=?",
					p.op.Table, p.op.Key, r.Version); err != nil {
					return sum, err
				}
				sum.Merged++
				break
			}
			// field3 tables (tasks/commits/commit_tasks): if the merge is clean,
			// the merged row is written locally and the pending op is rebased so
			// the next push carries it.
			merged, fields, merr := e.tryField3Merge(tx, p.spec, p.op, r, p.opIDs)
			if merr != nil {
				return sum, merr
			}
			if merged {
				sum.Conflict++
				sum.Merged++
				break
			}
			sum.Conflict++
			fieldsJSON := ""
			if len(fields) > 0 {
				if b, jerr := json.Marshal(fields); jerr == nil {
					fieldsJSON = string(b)
				}
			}
			var local *string
			if p.op.Payload != nil {
				local = p.op.Payload
			}
			id := "conf-" + p.op.OpID
			if _, err := tx.Exec(`INSERT INTO _aipmc_sync_conflicts
 (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
 ON CONFLICT(id) DO UPDATE SET base_version=excluded.base_version, local_json=excluded.local_json,
 remote_json=excluded.remote_json, remote_version=excluded.remote_version, fields_json=excluded.fields_json`,
				id, p.op.Table, p.op.Key, p.op.OpID, p.op.BaseVersion, local, r.CurrentPayload, r.Version, fieldsJSON, u.NowISO()); err != nil {
				return sum, err
			}
		case "blocked":
			sum.Blocked++
		default:
			// Belt-and-suspenders for outbox rows created before the pre-send
			// drop above (or by an older binary): a delete the server has no
			// revision for is already converged — remove it instead of pausing
			// the key with an err- conflict.
			if p.op.Op == "delete" && (r.Reason == "delete_unknown_key" || strings.Contains(r.Error, "delete of unknown key")) {
				if _, derr := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?", p.op.Table, p.op.Key); derr != nil {
					return sum, derr
				}
				if _, derr := tx.Exec("DELETE FROM _aipmc_sync_revisions WHERE table_name=? AND record_key=?", p.op.Table, p.op.Key); derr != nil {
					return sum, derr
				}
				sum.Merged++
				break
			}
			// A commit_tasks op rejected because its parent commit does not
			// exist on the server (e.g. a pre-upgrade local-only commit seeded
			// at baseline_seq, or ordering across groups): queue the parent
			// commit insert ahead of the relation and retry instead of
			// poisoning the relation forever.
			if p.spec.name == "commit_tasks" && (r.Reason == "commit_missing" || strings.Contains(r.Error, "does not exist on server")) {
				healed, herr := e.healMissingCommitParent(tx, p)
				if herr != nil {
					return sum, herr
				}
				if healed {
					sum.Merged++
					break
				}
			}
			sum.Errors++
			// Poison op: pause the key so it does not spin on every push.
			id := "err-" + p.op.OpID
			if _, err := tx.Exec(`INSERT INTO _aipmc_sync_conflicts
 (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at)
 VALUES (?, ?, ?, ?, ?, ?, NULL, 0, ?, ?)
 ON CONFLICT(id) DO UPDATE SET base_version=excluded.base_version, fields_json=excluded.fields_json`,
				id, p.op.Table, p.op.Key, p.op.OpID, p.op.BaseVersion, p.op.Payload,
				strings.TrimSpace(r.Error+" "+r.Reason), u.NowISO()); err != nil {
				return sum, err
			}
		}
		// Local row is already gone whenever the final op is a delete, even if
		// the server returned a conflict/error; refresh derived indexes now.
		if p.op.Op == "delete" {
			processedDeletes = append(processedDeletes, [2]string{p.op.Table, p.op.Key})
		}
		if _, ok := omitPath[i]; ok {
			results[i].CurrentPayload = nil
		}
	}
	if err := tx.Commit(); err != nil {
		return sum, err
	}
	for _, d := range processedDeletes {
		cleanupDerivedAfterDelete(e.DB, d[0], d[1])
	}
	return sum, nil
}

// cleanupDerivedAfterDelete best-effort refreshes FTS/vector derived indexes
// after a shared row is deleted; corruption must never block sync.
func cleanupDerivedAfterDelete(d *sql.DB, table, key string) {
	if err := pmdb.CleanupDerivedAfterDelete(d, table, key); err != nil {
		u.LogShared("SYNC", "derived cleanup %s %s: %v", table, key, err)
	}
}

// healMissingCommitParent reacts to a commit_tasks push rejected because the
// parent commit does not exist on the server. It re-queues the parent commit
// insert (base 0) ahead of the relation op (rowid order) and rebases the
// relation to base 0, so the next push carries commit then relation.
func (e *Engine) healMissingCommitParent(tx *sql.Tx, p pendingOp) (bool, error) {
	cid := keyComponent(p.op.Key, 0)
	if cid == "" || p.op.Payload == nil {
		return false, nil
	}
	var fullHash string
	if err := tx.QueryRow(`SELECT commit_hash FROM commits WHERE id=?`, cid).Scan(&fullHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if len(fullHash) != 40 && len(fullHash) != 64 {
		return false, nil
	}
	for i := 0; i < len(fullHash); i++ {
		c := fullHash[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false, nil
		}
	}
	cKeyBytes, err := json.Marshal([]string{cid})
	if err != nil {
		return false, nil
	}
	cKey := string(cKeyBytes)
	// If the parent commit op is already paused by a conflict (e.g. the server
	// only has a soft-deleted tombstone at that key), re-inserting the relation
	// can never succeed: the commit push stays skipped forever while heal keeps
	// rewriting the relation and reporting progress -> infinite worker loop.
	// Stop healing and let the caller poison the relation instead.
	var parentPaused int
	if err := tx.QueryRow(`SELECT
 (SELECT COUNT(*) FROM _aipmc_sync_conflicts WHERE table_name='commits' AND record_key=?)
 + (SELECT COUNT(*) FROM _aipmc_sync_outbox o WHERE o.table_name='commits' AND o.record_key=?
      AND EXISTS (SELECT 1 FROM _aipmc_sync_conflicts c WHERE c.op_id=o.op_id))
 + (SELECT COUNT(*) FROM _aipmc_sync_outbox o WHERE o.table_name='commits' AND o.record_key=? AND o.txn_id<>''
      AND EXISTS (SELECT 1 FROM _aipmc_sync_conflicts c JOIN _aipmc_sync_outbox ob ON ob.op_id=c.op_id WHERE ob.txn_id=o.txn_id))`,
		cKey, cKey, cKey).Scan(&parentPaused); err != nil {
		return false, err
	}
	if parentPaused > 0 {
		return false, nil
	}
	// Drop all pending rows for the relation; re-insert it after the commit op.
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?", "commit_tasks", p.op.Key); err != nil {
		return false, err
	}
	var pend int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='commits' AND record_key=?`, cKey).Scan(&pend); err != nil {
		return false, err
	}
	if pend == 0 {
		cols, err := tableColumns(tx, "commits")
		if err != nil {
			return false, err
		}
		var payload sql.NullString
		if err := tx.QueryRow("SELECT "+jsonObjectSQL(cols)+" FROM commits WHERE id=?", cid).Scan(&payload); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if !payload.Valid {
			return false, nil
		}
		if _, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES (?, 'commits', ?, 'insert', 0, ?, '', ?)`,
			NewID("op"), cKey, payload.String, u.NowISO()); err != nil {
			return false, err
		}
	}
	relOp := p.op.Op
	if relOp == "" || relOp == "delete" {
		relOp = "update"
	}
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES (?, 'commit_tasks', ?, ?, 0, ?, '', ?)`,
		NewID("op"), p.op.Key, relOp, *p.op.Payload, u.NowISO()); err != nil {
		return false, err
	}
	return true, nil
}

// tryField3Merge attempts an automatic column-level three-way merge for a
// conflicting field3 op (M2-DESIGN §6.2). On a clean merge it writes the
// merged row locally (capture suppressed via remote=1), advances the revision
// base to the remote row and rebases the pending outbox op on the remote
// version. When fields conflict it returns those column names for manual
// resolution.
func (e *Engine) tryField3Merge(tx *sql.Tx, spec tableSpec, op Op, r OpResult, opIDs []string) (bool, []string, error) {
	if spec.conflict != "field3" || op.Payload == nil || r.CurrentPayload == nil {
		return false, nil, nil
	}
	cols, err := tableColumns(tx, spec.name)
	if err != nil {
		return false, nil, err
	}
	baseMap := map[string]any{}
	var baseJSON sql.NullString
	err = tx.QueryRow("SELECT base_json FROM _aipmc_sync_revisions WHERE table_name=? AND record_key=?", op.Table, op.Key).Scan(&baseJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}
	if baseJSON.Valid && baseJSON.String != "" {
		if baseMap, err = parseJSONObject(baseJSON.String); err != nil {
			return false, nil, err
		}
	}
	localMap, err := parseJSONObject(*op.Payload)
	if err != nil {
		return false, nil, err
	}
	remoteMap, err := parseJSONObject(*r.CurrentPayload)
	if err != nil {
		return false, nil, err
	}
	merged, conflicts, err := field3MergeTable(spec.name, baseMap, localMap, remoteMap, cols)
	if err != nil {
		return false, nil, err
	}
	if mergedMap, perr := parseJSONObject(merged); perr == nil {
		if len(conflicts) == 0 {
			// Re-check lightweight business constraints on the merged row; any
			// violation becomes a field conflict for explicit resolution. Values
			// already present in the base row (legacy priorities) are allowed so
			// an unrelated merge is not blocked by old data.
			conflicts = validateMergedRowWithBase(spec.name, mergedMap, baseMap)
		}
		// Cross-device done-gate recheck (task-111925): a merge that turns a
		// non-done local task into done must be backed by a verified syncable
		// commit in the local DB; otherwise surface status as a synthetic
		// conflict — even when other fields already conflict, so a later
		// field_select cannot silently land done.
		gate, gerr := doneGateConflict(tx, spec.name, localMap, mergedMap)
		if gerr != nil {
			return false, nil, gerr
		}
		conflicts = appendUniqueStrings(conflicts, gate...)
		sort.Strings(conflicts)
	}
	if len(conflicts) > 0 {
		return false, conflicts, nil
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
		return false, nil, err
	}
	if err := applyChange(tx, spec, Change{Table: op.Table, Key: op.Key, Op: "update", Payload: &merged, Seq: r.Version}); err != nil {
		return false, nil, err
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=0 WHERE id=1"); err != nil {
		return false, nil, err
	}
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, 0, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=0, base_json=excluded.base_json`,
		op.Table, op.Key, r.Version, *r.CurrentPayload); err != nil {
		return false, nil, err
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_outbox SET base_version=?, payload_json=? WHERE op_id=?", r.Version, merged, op.OpID); err != nil {
		return false, nil, err
	}
	// Collapse the coalesced group: the single updated op now carries the
	// merged snapshot, so stale siblings must not be pushed later.
	if len(opIDs) > 1 {
		args := append(anyStrings(opIDs), op.OpID)
		if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE op_id IN ("+placeholders(len(opIDs))+") AND op_id<>?", args...); err != nil {
			return false, nil, err
		}
	}
	return true, nil, nil
}

type pullSummary struct {
	Fetched      int
	Applied      int
	Shadow       int
	NextSeq      int64
	HasMore      bool
	TouchedTasks []string // task IDs affected by applied remote changes
}

// fetchChanges validates the epoch and reassembles chunked payloads for
// both the normal pull path and read-only audits.
func (e *Engine) fetchChanges(ctx context.Context, cursor int64, limit int) (PullResult, error) {
	res, err := e.Client.Pull(ctx, e.ProjectID, cursor, limit, e.BaselineEpoch)
	if err != nil {
		if seq, ep, ok := epochMismatchFromErr(err); ok {
			return PullResult{}, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(ep), seq)
		}
		return PullResult{}, wrapInstanceAPIError(e.Client, err)
	}
	if res.BaselineEpoch != 0 && NormalizeEpoch(res.BaselineEpoch) != NormalizeEpoch(e.BaselineEpoch) {
		return PullResult{}, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(res.BaselineEpoch), res.BaselineSeq)
	}
	// Reassemble large payloads delivered as chunked placeholders.
	for i := range res.Changes {
		ch := &res.Changes[i]
		if ch.ChunkTotal <= 0 {
			continue
		}
		if ch.ChunkTotal > syncPullChunkTotalMax {
			return PullResult{}, fmt.Errorf("pull chunk count %d for seq %d exceeds limit %d", ch.ChunkTotal, ch.Seq, syncPullChunkTotalMax)
		}
		var buf bytes.Buffer
		for idx := 0; idx < ch.ChunkTotal; idx++ {
			part, total, err := e.Client.PullChunk(ctx, e.ProjectID, ch.Seq, idx, e.BaselineEpoch)
			if err != nil {
				if seq, ep, ok := epochMismatchFromErr(err); ok {
					return PullResult{}, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(ep), seq)
				}
				return PullResult{}, wrapInstanceAPIError(e.Client, err)
			}
			if total != ch.ChunkTotal {
				return PullResult{}, fmt.Errorf("pull chunk total changed for seq %d: %d != %d", ch.Seq, total, ch.ChunkTotal)
			}
			if buf.Len()+len(part) > syncPullChunkBytesMax {
				return PullResult{}, fmt.Errorf("pull payload for seq %d exceeds %d bytes", ch.Seq, syncPullChunkBytesMax)
			}
			buf.Write(part)
		}
		payload := buf.String()
		ch.Payload = &payload
	}
	return res, nil
}

// PullOnce fetches changes since the local cursor and applies them in one
// transaction with remote=1 (capture suppressed). Dirty keys go to shadow.
func (e *Engine) PullOnce(ctx context.Context, limit int) (pullSummary, error) {
	var sum pullSummary
	if e.Client == nil {
		return sum, errors.New("sync client is nil")
	}
	// Small default batch: SPIKE-ATTRIBUTION recommends ≤50 rows per batch and
	// a short pause between batches to avoid starving foreground hook writes.
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	var cursor int64
	if err := e.DB.QueryRow("SELECT cursor FROM _aipmc_sync_state WHERE id=1").Scan(&cursor); err != nil {
		return sum, err
	}
	res, err := e.fetchChanges(ctx, cursor, limit)
	if err != nil {
		return sum, err
	}
	sum.Fetched = len(res.Changes)
	sum.HasMore = res.HasMore
	sum.NextSeq = res.NextSeq
	if len(res.Changes) == 0 {
		return sum, nil
	}
	tx, err := e.DB.Begin()
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
		return sum, err
	}
	lastSeq := cursor
	var appliedDeletes [][2]string
	for _, ch := range res.Changes {
		spec, ok := specFor(ch.Table)
		if !ok {
			return sum, upgradeRequired("pull: unknown synced table %q", ch.Table)
		}
		dirty, err := keyIsDirty(tx, ch.Table, ch.Key)
		if err != nil {
			return sum, err
		}
		if dirty {
			if _, err := tx.Exec(`INSERT INTO _aipmc_sync_shadow (table_name, record_key, seq, payload_json, deleted) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET seq=excluded.seq, payload_json=excluded.payload_json, deleted=excluded.deleted`,
				ch.Table, ch.Key, ch.Seq, ch.Payload, boolInt(ch.Op == "delete")); err != nil {
				return sum, err
			}
			sum.Shadow++
		} else {
			// Collect task IDs affected by this remote change for the
			// post-catch-up done-gate recheck. For commits, resolve the
			// linked tasks *before* applying (a future cascade delete would
			// remove the relations first).
			tids, terr := touchedTaskIDs(tx, ch.Table, ch.Key)
			if terr != nil {
				return sum, terr
			}
			sum.TouchedTasks = append(sum.TouchedTasks, tids...)
			if err := applyChange(tx, spec, ch); err != nil {
				return sum, fmt.Errorf("pull apply %s %s: %w", ch.Table, ch.Key, err)
			}
			if ch.Op == "delete" {
				appliedDeletes = append(appliedDeletes, [2]string{ch.Table, ch.Key})
			}
			deleted := boolInt(ch.Op == "delete")
			var base *string
			if ch.Op != "delete" && spec.capture == "full" {
				base = ch.Payload
			}
			if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=excluded.deleted, base_json=excluded.base_json`,
				ch.Table, ch.Key, ch.Seq, deleted, base); err != nil {
				return sum, err
			}
			if _, err := tx.Exec("DELETE FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=?", ch.Table, ch.Key); err != nil {
				return sum, err
			}
			sum.Applied++
		}
		lastSeq = ch.Seq
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET cursor=?, remote=0 WHERE id=1", lastSeq); err != nil {
		return sum, err
	}
	if err := tx.Commit(); err != nil {
		return sum, err
	}
	for _, d := range appliedDeletes {
		cleanupDerivedAfterDelete(e.DB, d[0], d[1])
	}
	if err := pmdb.SyncPendingSearchIndexes(e.DB); err != nil {
		u.LogShared("SYNC", "refresh search index after pull: %v", err)
	}
	return sum, nil
}

func keyIsDirty(tx *sql.Tx, table, key string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT
 (SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?)
 + (SELECT COUNT(*) FROM _aipmc_sync_conflicts WHERE table_name=? AND record_key=?)`,
		table, key, table, key).Scan(&n)
	return n > 0, err
}

func applyChange(tx *sql.Tx, spec tableSpec, ch Change) error {
	var err error
	parentTaskID := ""
	if ch.Op == "delete" {
		if !spec.allowDelete {
			return fmt.Errorf("delete not supported for %s", spec.name)
		}
		// Capture the parent before deleting the note: after the DELETE the row
		// is gone and an empty task id would force a full task index rebuild.
		if spec.name == "task_notes" {
			var parent sql.NullString
			perr := tx.QueryRow(`SELECT task_id FROM task_notes WHERE id=?`, keyComponent(ch.Key, 0)).Scan(&parent)
			if perr != nil && !errors.Is(perr, sql.ErrNoRows) {
				return perr
			}
			if parent.Valid {
				parentTaskID = strings.TrimSpace(parent.String)
			}
		}
		_, err = tx.Exec("DELETE FROM "+quoteIdent(spec.name)+" WHERE "+keySQL(spec)+" = ?", ch.Key)
	} else {
		if ch.Payload == nil {
			return errors.New("missing payload")
		}
		cols, cerr := tableColumns(tx, spec.name)
		if cerr != nil {
			return cerr
		}
		// Remote payloads are untrusted input: require a JSON object with
		// exactly this table's columns and a primary key matching ch.Key, so a
		// malformed or forged change can never silently update the wrong row or
		// null out columns (the old code ignored INSERT ... DO NOTHING's 0 rows).
		var obj map[string]json.RawMessage
		if jerr := json.Unmarshal([]byte(*ch.Payload), &obj); jerr != nil || obj == nil {
			return fmt.Errorf("invalid payload json for %s: %v", spec.name, jerr)
		}
		if len(obj) != len(cols) {
			return upgradeRequired("payload for %s has %d columns, want %d", spec.name, len(obj), len(cols))
		}
		for _, c := range cols {
			if _, ok := obj[c]; !ok {
				return upgradeRequired("payload for %s missing column %s", spec.name, c)
			}
		}
		pkExprs := make([]string, len(spec.pk))
		pkArgs := make([]any, 0, len(spec.pk)*2+1)
		for i, c := range spec.pk {
			pkExprs[i] = "json_extract(?, ?)"
			pkArgs = append(pkArgs, *ch.Payload, jsonPathForColumn(c))
		}
		pkArgs = append(pkArgs, ch.Key)
		var pkMatch int
		if qerr := tx.QueryRow("SELECT json_array("+strings.Join(pkExprs, ", ")+") = ?", pkArgs...).Scan(&pkMatch); qerr != nil {
			return fmt.Errorf("payload primary key check for %s: %w", spec.name, qerr)
		}
		if pkMatch != 1 {
			return fmt.Errorf("payload primary key for %s does not match record key %s", spec.name, ch.Key)
		}
		// UPDATE first, INSERT only if absent: SQLite's INSERT ... ON CONFLICT DO
		// UPDATE combined with a trigger that runs INSERT OR IGNORE (the task
		// search queue) raises a spurious UNIQUE constraint error on the ignored
		// trigger row. A plain UPDATE avoids that quirk entirely.
		var setParts, whereParts []string
		var setArgs, whereArgs []any
		for _, c := range cols {
			path := jsonPathForColumn(c)
			if isPK(spec, c) {
				whereParts = append(whereParts, quoteIdent(c)+"=json_extract(?, ?)")
				whereArgs = append(whereArgs, *ch.Payload, path)
				continue
			}
			if spec.name == "discussion_log" && c == "embedding_json" {
				// Derived device-local column (DATA-CLASSIFICATION.md): remote
				// rows must not overwrite the local vector.
				continue
			}
			setParts = append(setParts, quoteIdent(c)+"=json_extract(?, ?)")
			setArgs = append(setArgs, *ch.Payload, path)
		}
		applied := false
		if len(setParts) > 0 && len(whereParts) > 0 {
			q := "UPDATE " + quoteIdent(spec.name) + " SET " + strings.Join(setParts, ", ") +
				" WHERE " + strings.Join(whereParts, " AND ")
			res, xerr := tx.Exec(q, append(setArgs, whereArgs...)...)
			if xerr != nil {
				return xerr
			}
			n, rerr := res.RowsAffected()
			if rerr != nil {
				return rerr
			}
			applied = n > 0
		}
		if !applied {
			vals := make([]string, len(cols))
			args := make([]any, 0, len(cols)*2)
			for i, c := range cols {
				if spec.name == "discussion_log" && c == "embedding_json" {
					// Never seed a local derived column from a synced payload.
					vals[i] = "''"
					continue
				}
				vals[i] = "json_extract(?, ?)"
				args = append(args, *ch.Payload, jsonPathForColumn(c))
			}
			q := "INSERT INTO " + quoteIdent(spec.name) + " (" + joinIdents(cols) + ") VALUES (" + strings.Join(vals, ", ") +
				") ON CONFLICT(" + joinIdents(spec.pk) + ") DO NOTHING"
			res, xerr := tx.Exec(q, args...)
			if xerr != nil {
				return xerr
			}
			n, rerr := res.RowsAffected()
			if rerr != nil {
				return rerr
			}
			if n != 1 {
				return fmt.Errorf("apply %s key %s: insert affected %d rows (conflicting primary key)", spec.name, ch.Key, n)
			}
		}
	}
	if err != nil {
		return err
	}
	if spec.name == "commit_tasks" {
		// commit_tasks is authoritative; keep the legacy commits.task_id mirror
		// in sync after relation changes so commitTaskIDs' fallback can never
		// resurrect a deleted relation (task-111925).
		if cid := keyComponent(ch.Key, 0); cid != "" {
			if rerr := recomputeCommitTaskMirror(tx, cid); rerr != nil {
				return rerr
			}
		}
	}
	if err := pmdb.QueueDerivedSearchRefreshTx(tx, spec.name, ch.Key, parentTaskID); err != nil {
		return err
	}
	return nil
}

// recomputeCommitTaskMirror rewrites commits.task_id from the authoritative
// commit_tasks rows (oldest relation first; NULL when none remain). The legacy
// mirror is only a display/fallback column, but commitTaskIDs and
// ListCommitsByTask fall back to it when a commit has no relations — a stale
// mirror would otherwise resurrect deleted links.
func recomputeCommitTaskMirror(tx *sql.Tx, commitID string) error {
	var first sql.NullString
	err := tx.QueryRow(`SELECT task_id FROM commit_tasks WHERE commit_id=? ORDER BY created_at, task_id LIMIT 1`, commitID).Scan(&first)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var v any
	if first.Valid && first.String != "" {
		v = first.String
	}
	_, err = tx.Exec(`UPDATE commits SET task_id=? WHERE id=?`, v, commitID)
	return err
}

func isPK(spec tableSpec, col string) bool {
	for _, p := range spec.pk {
		if p == col {
			return true
		}
	}
	return false
}

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func tableColumns(q queryer, table string) ([]string, error) {
	rows, err := q.Query("PRAGMA table_info(" + quoteIdent(table) + ")")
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

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func quoteLit(s string) string   { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

// jsonPathForColumn builds a SQLite JSON path for a column name. The path is
// passed as a bound parameter (never interpolated into SQL) so unusual schema
// column names cannot alter the statement. Backslash and double-quote are
// escaped per the SQLite JSON path quoted-label syntax.
func jsonPathForColumn(col string) string {
	escaped := strings.ReplaceAll(col, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `$."` + escaped + `"`
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func anyStrings(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

func keySQL(spec tableSpec) string {
	parts := make([]string, len(spec.pk))
	for i, c := range spec.pk {
		parts[i] = quoteIdent(c)
	}
	return "json_array(" + strings.Join(parts, ", ") + ")"
}

func jsonObjectSQL(cols []string) string {
	pairs := make([]string, len(cols))
	for i, c := range cols {
		pairs[i] = quoteLit(c) + ", " + quoteIdent(c)
	}
	return "json_object(" + strings.Join(pairs, ", ") + ")"
}

// jsonObjectSQLBlankColumn is jsonObjectSQL but emits ” for the named column
// (when present), so a derived local column is never copied into a payload.
func jsonObjectSQLBlankColumn(cols []string, blank string) string {
	pairs := make([]string, len(cols))
	for i, c := range cols {
		v := quoteIdent(c)
		if c == blank {
			v = "''"
		}
		pairs[i] = quoteLit(c) + ", " + v
	}
	return "json_object(" + strings.Join(pairs, ", ") + ")"
}

func joinIdents(cols []string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = quoteIdent(c)
	}
	return strings.Join(out, ", ")
}

// rowJSONByKey returns json_object(row) for the row whose record_key is key.
// For discussion_log the derived local vector column embedding_json is
// emitted as an empty string so it never enters the synced payload.
func rowJSONByKey(db *sql.DB, spec tableSpec, key string) (*string, error) {
	cols, err := tableColumns(db, spec.name)
	if err != nil {
		return nil, err
	}
	keyQ := quoteIdent(spec.name) + " WHERE " + keySQL(spec) + " = ?"
	var q string
	if spec.name == "discussion_log" {
		q = "SELECT " + jsonObjectSQLBlankColumn(cols, "embedding_json") + " FROM " + keyQ
	} else {
		q = "SELECT " + jsonObjectSQL(cols) + " FROM " + keyQ
	}
	var ns sql.NullString
	if err := db.QueryRow(q, key).Scan(&ns); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if !ns.Valid {
		return nil, nil
	}
	v := ns.String
	return &v, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func opWireBytes(op Op) int {
	n := len(op.Table) + len(op.Key) + len(op.OpID) + len(op.TxnID) + 128
	if op.Payload != nil {
		n += len(*op.Payload)
	}
	return n
}

// splitOversizedTxnGroups keeps any single transaction group within the
// server's per-request caps (1000 ops / 8 MiB body). Larger groups are split
// into ordered sub-groups (<txn>~1, <txn>~2, ...) that can each be pushed
// atomically; otherwise the whole group gets a permanent HTTP 413 and the
// outbox stalls forever (e.g. BatchCreateCommits with >=501 commits creates
// >1000 ops under one txn_id).
func (e *Engine) splitOversizedTxnGroups() error {
	rows, err := e.DB.Query(`SELECT op_id, table_name, record_key, payload_json, txn_id
 FROM _aipmc_sync_outbox WHERE txn_id<>'' ORDER BY rowid`)
	if err != nil {
		return err
	}
	type row struct {
		opID, table, key string
		payload          sql.NullString
	}
	groups := map[string][]row{}
	var order []string
	for rows.Next() {
		var r row
		var txn string
		if err := rows.Scan(&r.opID, &r.table, &r.key, &r.payload, &txn); err != nil {
			rows.Close()
			return err
		}
		if _, ok := groups[txn]; !ok {
			order = append(order, txn)
		}
		groups[txn] = append(groups[txn], r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	tx, err := e.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed := false
	for _, txn := range order {
		rs := groups[txn]
		total := 0
		for _, r := range rs {
			total += len(r.table) + len(r.key) + len(r.payload.String) + 96
		}
		if len(rs) <= pushTxnChunkOps && total <= pushTxnChunkBytes {
			continue
		}
		chunk := 0
		count, bytes := 0, 0
		for _, r := range rs {
			rb := len(r.table) + len(r.key) + len(r.payload.String) + 96
			if count > 0 && (count >= pushTxnChunkOps || bytes+rb > pushTxnChunkBytes) {
				chunk++
				count, bytes = 0, 0
			}
			if chunk > 0 {
				newTxn := fmt.Sprintf("%s~%d", txn, chunk)
				if _, err := tx.Exec("UPDATE _aipmc_sync_outbox SET txn_id=? WHERE op_id=?", newTxn, r.opID); err != nil {
					return err
				}
				changed = true
			}
			count++
			bytes += rb
		}
	}
	if !changed {
		return nil
	}
	return tx.Commit()
}

// trimPendingToPushLimits keeps a single push request under the server's
// op/body caps by taking a prefix of whole transaction groups (groups have
// already been capped by splitOversizedTxnGroups; this handles the case where
// expanding several keys/txns in one page pushes the batch over the limit).
func trimPendingToPushLimits(pending []pendingOp) []pendingOp {
	if len(pending) <= pushMaxOps {
		total := 0
		for _, p := range pending {
			total += opWireBytes(p.op)
		}
		if total <= pushMaxBodyBytes {
			return pending
		}
	}
	type unit struct{ idxs []int }
	var units []unit
	unitIdx := map[string]int{}
	for i, p := range pending {
		if p.op.TxnID == "" {
			units = append(units, unit{idxs: []int{i}})
			continue
		}
		if k, ok := unitIdx[p.op.TxnID]; ok {
			units[k].idxs = append(units[k].idxs, i)
			continue
		}
		unitIdx[p.op.TxnID] = len(units)
		units = append(units, unit{idxs: []int{i}})
	}
	out := make([]pendingOp, 0, len(pending))
	ops, bytes := 0, 0
	for _, u := range units {
		ub := 0
		for _, i := range u.idxs {
			ub += opWireBytes(pending[i].op)
		}
		if ops+len(u.idxs) > pushMaxOps || bytes+ub > pushMaxBodyBytes {
			break
		}
		for _, i := range u.idxs {
			out = append(out, pending[i])
		}
		ops += len(u.idxs)
		bytes += ub
	}
	if len(out) == 0 {
		return pending[:1] // safety valve; cannot happen after txn splitting
	}
	return out
}
