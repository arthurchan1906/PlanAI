package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	pmdb "aipmc/db"
	"aipmc/u"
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
	// LocalEditsPreserved counts edits found in shared tables that were made
	// while sync capture was off (so no outbox row existed). They are replayed
	// through the same rebind merge as captured edits instead of being
	// silently replaced by the remote baseline.
	LocalEditsPreserved int      `json:"local_edits_preserved,omitempty"`
	LocalEditTables     []string `json:"local_edit_tables,omitempty"`
}

// rebindNonSyncedTables are the device-local (never synced) business tables
// carried over wholesale from the old database on rebind. They are device
// local authority: no cross-device merge happens.
var rebindNonSyncedTables = []string{
	"events", "inject_log", "agent_profiles", "agent_status",
	"audit_log", "session_summaries",
}

// isRebindScenario reports whether a Bind with an existing local database is a
// rebind of a previously synced device after a server rebaseline (as opposed
// to a first-time bind of a device with local data).
func isRebindScenario(cfg Config, st RemoteStatus, projectID, serverURL string, localExists bool) bool {
	if !localExists {
		return false
	}
	if cfg.ProjectID == "" || cfg.ProjectID != projectID {
		return false
	}
	if !sameServerURL(cfg.ServerURL, serverURL) {
		return false
	}
	// A changed server identity (rotate-instance / restored backup) is a
	// rebind condition even when the baseline epoch happens to be unchanged.
	if identityMismatch(cfg.ServerID, cfg.InstanceGeneration, st.ServerID, st.InstanceGeneration) {
		return true
	}
	if cfg.BaselineEpoch <= 0 {
		// A master whose `sync enable` crashed after bootstrap but before the
		// final config write still has PendingEnable + the project binding; if
		// the server was rebaselined in the meantime, preserve its local data
		// instead of treating the bind as first-time (which would discard it).
		return cfg.PendingEnable && st.HasBaseline
	}
	return NormalizeEpoch(cfg.BaselineEpoch) != NormalizeEpoch(st.BaselineEpoch)
}

// applyRebindPreservation carries local-only data from the archived old DB
// into the freshly installed baseline DB (non-synced tables, local-only rows,
// pending outbox replay).
func applyRebindPreservation(db *sql.DB, oldDBPath string, baselineSeq int64) (sum RebindSummary, err error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return sum, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS old", oldDBPath); err != nil {
		return sum, fmt.Errorf("attach old db: %w", err)
	}
	defer func() {
		if _, derr := conn.ExecContext(context.Background(), "DETACH DATABASE old"); derr != nil && err == nil {
			err = fmt.Errorf("detach old db: %w", derr)
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()
	// Suppress trigger capture while we replay rows/outbox by hand.
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
		return sum, err
	}

	for _, t := range rebindNonSyncedTables {
		// Never replace shared baseline rows when promoting a private table.
		if _, shared := specFor(t); shared {
			continue
		}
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
		if !sameColumnSet(colsMain, colsOld) {
			return sum, fmt.Errorf("column mismatch for %s between old and new db", t)
		}
		// Copy by explicit column names (not SELECT *) so tables whose physical
		// column order differs (e.g. old DB upgraded via ALTER TABLE vs a fresh
		// v13 baseline) copy correctly instead of failing or misaligning.
		colList := quotedColumnList(colsMain)
		if _, err := tx.Exec("DELETE FROM main." + quoteIdent(t)); err != nil {
			return sum, fmt.Errorf("clear %s: %w", t, err)
		}
		if _, err := tx.Exec("INSERT INTO main." + quoteIdent(t) + " (" + colList + ") SELECT " + colList + " FROM old." + quoteIdent(t)); err != nil {
			return sum, fmt.Errorf("copy %s: %w", t, err)
		}
		sum.NonSyncedTables = append(sum.NonSyncedTables, t)
	}

	// Local-only rows of synced tables: commits outside the sync filter
	// (short/empty/invalid hash) and commit_tasks referencing them.
	if ok, err := sqliteTableExistsTx(tx, "old", "commits"); err != nil {
		return sum, err
	} else if ok {
		colsMain, cerr := sqliteTableColsTx(tx, "main", "commits")
		if cerr != nil {
			return sum, cerr
		}
		colsOld, cerr := sqliteTableColsTx(tx, "old", "commits")
		if cerr != nil {
			return sum, cerr
		}
		if !sameColumnSet(colsMain, colsOld) {
			return sum, fmt.Errorf("column mismatch for commits between old and new db")
		}
		cl := quotedColumnList(colsMain)
		// DELETE + INSERT (never INSERT OR REPLACE on synced tables — write-path
		// invariant: REPLACE breaks sync capture semantics).
		if _, err := tx.Exec(`DELETE FROM main.commits WHERE id IN (SELECT id FROM old.commits WHERE NOT (` + commitSyncWhere + `))`); err != nil {
			return sum, fmt.Errorf("clear local-only commits: %w", err)
		}
		res, err := tx.Exec(`INSERT INTO main.commits (` + cl + `) SELECT ` + cl + ` FROM old.commits WHERE NOT (` + commitSyncWhere + `)`)
		if err != nil {
			return sum, fmt.Errorf("preserve local-only commits: %w", err)
		}
		if n, nerr := res.RowsAffected(); nerr == nil {
			sum.LocalOnlyRows += int(n)
		}
	}
	if ok, err := sqliteTableExistsTx(tx, "old", "commit_tasks"); err != nil {
		return sum, err
	} else if ok {
		colsMain, cerr := sqliteTableColsTx(tx, "main", "commit_tasks")
		if cerr != nil {
			return sum, cerr
		}
		colsOld, cerr := sqliteTableColsTx(tx, "old", "commit_tasks")
		if cerr != nil {
			return sum, cerr
		}
		if !sameColumnSet(colsMain, colsOld) {
			return sum, fmt.Errorf("column mismatch for commit_tasks between old and new db")
		}
		cl := quotedColumnList(colsMain)
		const localOnlyRel = `NOT EXISTS (SELECT 1 FROM old.commits c WHERE c.id=old.commit_tasks.commit_id AND ` + commitSyncWhere + `)`
		if _, err := tx.Exec(`DELETE FROM main.commit_tasks WHERE EXISTS (SELECT 1 FROM old.commit_tasks ot WHERE ot.commit_id=main.commit_tasks.commit_id AND ot.task_id=main.commit_tasks.task_id AND ` + strings.ReplaceAll(localOnlyRel, "old.commit_tasks", "ot") + `)`); err != nil {
			return sum, fmt.Errorf("clear local-only commit_tasks: %w", err)
		}
		res, err := tx.Exec(`INSERT INTO main.commit_tasks (` + cl + `) SELECT ` + cl + ` FROM old.commit_tasks WHERE ` + localOnlyRel)
		if err != nil {
			return sum, fmt.Errorf("preserve local-only commit_tasks: %w", err)
		}
		if n, nerr := res.RowsAffected(); nerr == nil {
			sum.LocalOnlyRows += int(n)
		}
	}

	if err := replayRebindOutbox(tx, baselineSeq, &sum); err != nil {
		return sum, fmt.Errorf("replay pending outbox: %w", err)
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=0 WHERE id=1"); err != nil {
		return sum, err
	}
	if err := tx.Commit(); err != nil {
		return sum, err
	}
	if err := pmdb.RebuildFTS5Index(db); err != nil {
		return sum, fmt.Errorf("rebuild fts: %w", err)
	}
	if err := pmdb.PruneOrphanedVectors(db); err != nil {
		u.LogShared("REBIND", "prune orphaned vectors: %v", err)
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

// sameColumnSet compares column name sets ignoring physical order (ALTER TABLE
// upgraded DBs may have the same columns in a different order than a fresh
// CREATE TABLE schema).
func sameColumnSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, c := range a {
		counts[c]++
	}
	for _, c := range b {
		if counts[c] == 0 {
			return false
		}
		counts[c]--
	}
	return true
}

func quotedColumnList(cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = quoteIdent(c)
	}
	return strings.Join(parts, ", ")
}

// ── outbox replay (design §5.3) ─────────────────────────────────────

type rebindOutboxRow struct {
	opID        string
	table       string
	key         string
	op          string
	baseVersion int64
	payload     sql.NullString
	txnID       string
	// fromPausedSnapshot marks a synthetic row detected through
	// pmai_paused_key_hash rather than a captured outbox row.
	fromPausedSnapshot bool
}

type rebindAction struct {
	opID        string
	table       string
	key         string
	op          string
	baseVersion int64
	payload     *string
	origTxn     string
	isConflict  bool
}

func rebindJSONObjectExpr(cols []string) string {
	pairs := make([]string, len(cols))
	for i, c := range cols {
		pairs[i] = quoteLit(c) + ", " + quoteIdent(c)
	}
	return "json_object(" + strings.Join(pairs, ", ") + ")"
}

// rebindRowJSONTx returns json_object(row) for the row whose record_key is
// key in schema.table, or nil when absent. schema is "main" or "old".
func rebindRowJSONTx(tx *sql.Tx, schema string, spec tableSpec, key string) (*string, error) {
	cols, err := sqliteTableColsTx(tx, schema, spec.name)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, nil
	}
	q := "SELECT " + rebindJSONObjectExpr(cols) + " FROM " + schema + "." + quoteIdent(spec.name) + " WHERE " + keySQL(spec) + " = ?"
	var ns sql.NullString
	err = tx.QueryRow(q, key).Scan(&ns)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !ns.Valid {
		return nil, nil
	}
	v := ns.String
	return &v, nil
}

func setRebindRevisionDeleted(tx *sql.Tx, table, key string, baselineSeq int64) error {
	_, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?,?,?,1,NULL)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=1, base_json=NULL`, table, key, baselineSeq)
	return err
}

func upsertRebindRevision(tx *sql.Tx, table, key string, baselineSeq int64, base *string) error {
	_, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?,?,?,0,?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=0, base_json=excluded.base_json`, table, key, baselineSeq, base)
	return err
}

func insertRebindConflict(tx *sql.Tx, table, key, opID string, baselineSeq int64, local, remote, fields *string) error {
	var fv any
	if fields != nil {
		fv = *fields
	}
	_, err := tx.Exec(`INSERT INTO _aipmc_sync_conflicts (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		"conf-"+opID, table, key, opID, baselineSeq, local, remote, baselineSeq, fv, u.NowISO())
	return err
}

// replayRebindOutbox re-applies the old device's pending outbox against the
// new baseline (design §5.3): append-only by remote presence, field3 via
// three-way merge, lww via manual conflict, all with txn_id grouping rules.
func replayRebindOutbox(tx *sql.Tx, baselineSeq int64, sum *RebindSummary) error {
	rows, err := tx.Query(`SELECT op_id, table_name, record_key, op, base_version, payload_json, txn_id FROM old._aipmc_sync_outbox ORDER BY rowid`)
	if err != nil {
		return err
	}
	var order []string
	latest := map[string]rebindOutboxRow{}
	txnByKey := map[string]string{}
	for rows.Next() {
		var r rebindOutboxRow
		if err := rows.Scan(&r.opID, &r.table, &r.key, &r.op, &r.baseVersion, &r.payload, &r.txnID); err != nil {
			rows.Close()
			return err
		}
		k := r.table + "\x00" + r.key
		if _, seen := latest[k]; !seen {
			order = append(order, k)
		}
		latest[k] = r
		// The coalesced (latest) outbox row is the one replayed, so its txn_id
		// is authoritative — an older row's txn must not leak onto it.
		txnByKey[k] = r.txnID
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	ancestor := map[string]*string{}
	arows, err := tx.Query(`SELECT table_name, record_key, base_json FROM old._aipmc_sync_revisions`)
	if err != nil {
		return err
	}
	for arows.Next() {
		var table, key string
		var base sql.NullString
		if err := arows.Scan(&table, &key, &base); err != nil {
			arows.Close()
			return err
		}
		var bp *string
		if base.Valid {
			v := base.String
			bp = &v
		}
		ancestor[table+"\x00"+key] = bp
	}
	if err := arows.Err(); err != nil {
		arows.Close()
		return err
	}
	arows.Close()

	// Edits made to shared tables while capture was disabled have no outbox
	// rows. Detect them against the old device's last synced base_json and
	// replay them with the same merge/conflict semantics instead of letting
	// the freshly installed baseline silently overwrite them.
	existing := make(map[string]bool, len(latest))
	for k := range latest {
		existing[k] = true
	}
	synthetic, editTables, err := collectUncapturedSharedEdits(tx, existing)
	if err != nil {
		return err
	}
	for _, r := range synthetic {
		k := r.table + "\x00" + r.key
		order = append(order, k)
		latest[k] = r
		txnByKey[k] = ""
	}
	if len(synthetic) > 0 {
		sum.LocalEditsPreserved += len(synthetic)
		sum.LocalEditTables = editTables
	}

	var actions []rebindAction
	for _, k := range order {
		r := latest[k]
		spec, ok := specFor(r.table)
		if !ok {
			sum.Dropped++
			continue
		}
		anc := ancestor[k]
		origTxn := txnByKey[k]
		remote, err := rebindRowJSONTx(tx, "main", spec, r.key)
		if err != nil {
			return err
		}

		if spec.capture == "key" {
			local, err := rebindRowJSONTx(tx, "old", spec, r.key)
			if err != nil {
				return err
			}
			if local == nil {
				// A pending delete of a key-capture row (discussion_log /
				// task_notes) has no old row to read back. If the new baseline
				// still carries the row, drop it locally and queue the tombstone
				// at baselineSeq; otherwise the deleted row would be resurrected.
				if r.op == "delete" && remote != nil {
					if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "delete"}); err != nil {
						return err
					}
					if err := setRebindRevisionDeleted(tx, spec.name, r.key, baselineSeq); err != nil {
						return err
					}
					actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "delete", baseVersion: baselineSeq, origTxn: origTxn})
					sum.Deleted++
					continue
				}
				sum.Dropped++
				continue
			}
			if remote == nil {
				if r.fromPausedSnapshot && r.baseVersion > 0 {
					// The row existed at the last sync and was edited while
					// paused, but the remote baseline no longer has it. Keep
					// the local value and surface the edit-vs-delete conflict
					// instead of silently re-inserting it.
					opID := NewID("op")
					if err := insertRebindConflict(tx, spec.name, r.key, opID, baselineSeq, local, nil, nil); err != nil {
						return err
					}
					if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: local}); err != nil {
						return err
					}
					actions = append(actions, rebindAction{opID: opID, table: spec.name, key: r.key, op: "insert", baseVersion: 0, origTxn: origTxn, isConflict: true})
					sum.Conflicts++
					continue
				}
				if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: local}); err != nil {
					return err
				}
				actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "insert", baseVersion: 0, origTxn: origTxn})
				sum.Inserted++
				continue
			}
			if jsonPayloadsEqual(*local, *remote) {
				sum.Dropped++
				continue
			}
			if spec.name == "task_notes" {
				if r.fromPausedSnapshot {
					opID := NewID("op")
					if err := insertRebindConflict(tx, spec.name, r.key, opID, baselineSeq, local, remote, nil); err != nil {
						return err
					}
					if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: local}); err != nil {
						return err
					}
					actions = append(actions, rebindAction{opID: opID, table: spec.name, key: r.key, op: "update", baseVersion: baselineSeq, origTxn: origTxn, isConflict: true})
					sum.Conflicts++
					continue
				}
				// Explicit task_notes updates are append-only and intentionally
				// discarded; only capture-off edits get a conflict above.
				sum.Dropped++
				continue
			}
			if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: local}); err != nil {
				return err
			}
			actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "update", baseVersion: baselineSeq, origTxn: origTxn})
			sum.Updated++
			continue
		}

		var localStr *string
		if r.payload.Valid && r.op != "delete" {
			p := r.payload.String
			localStr = &p
		}
		isDelete := r.op == "delete" || localStr == nil
		if remote == nil {
			if isDelete {
				sum.Dropped++
				continue
			}
			if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: localStr}); err != nil {
				return err
			}
			actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "insert", baseVersion: 0, payload: localStr, origTxn: origTxn})
			sum.Inserted++
			continue
		}
		if isDelete {
			if anc != nil && jsonPayloadsEqual(*remote, *anc) {
				if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "delete"}); err != nil {
					return err
				}
				if err := setRebindRevisionDeleted(tx, spec.name, r.key, baselineSeq); err != nil {
					return err
				}
				actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "delete", baseVersion: baselineSeq, origTxn: origTxn})
				sum.Deleted++
				continue
			}
			opID := NewID("op")
			if err := insertRebindConflict(tx, spec.name, r.key, opID, baselineSeq, nil, remote, nil); err != nil {
				return err
			}
			if err := upsertRebindRevision(tx, spec.name, r.key, baselineSeq, anc); err != nil {
				return err
			}
			actions = append(actions, rebindAction{opID: opID, table: spec.name, key: r.key, op: "delete", baseVersion: baselineSeq, origTxn: origTxn, isConflict: true})
			sum.Conflicts++
			continue
		}
		if jsonPayloadsEqual(*localStr, *remote) {
			sum.Dropped++
			continue
		}
		if anc != nil && jsonPayloadsEqual(*remote, *anc) {
			if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: localStr}); err != nil {
				return err
			}
			actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "update", baseVersion: baselineSeq, payload: localStr, origTxn: origTxn})
			sum.LocalWins++
			continue
		}
		if spec.conflict == "field3" {
			baseMap := map[string]any{}
			if anc != nil && strings.TrimSpace(*anc) != "" {
				baseMap, err = parseJSONObject(*anc)
				if err != nil {
					return err
				}
			}
			localMap, err := parseJSONObject(*localStr)
			if err != nil {
				return err
			}
			remoteMap, err := parseJSONObject(*remote)
			if err != nil {
				return err
			}
			cols, err := tableColumns(tx, spec.name)
			if err != nil {
				return err
			}
			merged, fields, err := field3MergeTable(spec.name, baseMap, localMap, remoteMap, cols)
			if err != nil {
				return err
			}
			mm, perr := parseJSONObject(merged)
			if perr != nil {
				return perr
			}
			if len(fields) == 0 {
				fields = validateMergedRowWithBase(spec.name, mm, baseMap)
			}
			gateFields, gerr := doneGateConflict(tx, spec.name, localMap, mm)
			if gerr != nil {
				return gerr
			}
			fields = appendUniqueStrings(fields, gateFields...)
			sort.Strings(fields)
			if len(fields) == 0 {
				m := merged
				if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: &m}); err != nil {
					return err
				}
				actions = append(actions, rebindAction{opID: NewID("op"), table: spec.name, key: r.key, op: "update", baseVersion: baselineSeq, payload: &m, origTxn: origTxn})
				sum.Merged++
				continue
			}
			opID := NewID("op")
			fb, _ := json.Marshal(fields)
			fs := string(fb)
			if err := insertRebindConflict(tx, spec.name, r.key, opID, baselineSeq, localStr, remote, &fs); err != nil {
				return err
			}
			if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: localStr}); err != nil {
				return err
			}
			if err := upsertRebindRevision(tx, spec.name, r.key, baselineSeq, anc); err != nil {
				return err
			}
			actions = append(actions, rebindAction{opID: opID, table: spec.name, key: r.key, op: "update", baseVersion: baselineSeq, payload: localStr, origTxn: origTxn, isConflict: true})
			sum.Conflicts++
			continue
		}
		// lww (links): both sides changed differently → manual conflict.
		opID := NewID("op")
		if err := insertRebindConflict(tx, spec.name, r.key, opID, baselineSeq, localStr, remote, nil); err != nil {
			return err
		}
		if err := applyChange(tx, spec, Change{Table: spec.name, Key: r.key, Op: "update", Payload: localStr}); err != nil {
			return err
		}
		if err := upsertRebindRevision(tx, spec.name, r.key, baselineSeq, anc); err != nil {
			return err
		}
		actions = append(actions, rebindAction{opID: opID, table: spec.name, key: r.key, op: "update", baseVersion: baselineSeq, payload: localStr, origTxn: origTxn, isConflict: true})
		sum.Conflicts++
	}

	conflictedTxn := map[string]bool{}
	for _, a := range actions {
		if a.origTxn != "" && a.isConflict {
			conflictedTxn[a.origTxn] = true
		}
	}
	for _, a := range actions {
		txn := a.origTxn
		if txn != "" && conflictedTxn[txn] {
			txn = ""
		}
		var pl *string
		if a.payload != nil {
			pl = a.payload
		}
		if _, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES (?,?,?,?,?,?,?,?)`,
			a.opID, a.table, a.key, a.op, a.baseVersion, pl, txn, u.NowISO()); err != nil {
			return err
		}
	}
	sum.ReplayedOps = len(actions)
	return nil
}

// qualifyWhereSchema qualifies the commit_tasks subquery table reference so
// spec.where evaluates against the intended schema (old vs main).
func qualifyWhereSchema(where, schema string) string {
	if where == "" {
		return ""
	}
	return strings.ReplaceAll(where, "FROM commits c", "FROM "+schema+".commits c")
}

// collectUncapturedSharedEdits finds rows in the old live database's shared
// tables that differ from the new remote baseline because the user edited
// them while capture was disabled (enabled=0 means triggers write no outbox
// row and leave _aipmc_sync_revisions.base_json at the last synced snapshot).
//
// Detection:
//   - full capture: old row == old base_json → local did not edit it; any
//     difference from the new baseline is remote progress (including remote
//     delete) and is kept as remote truth. Old row != base_json (or no
//     revision / a deleted revision) → local insert/update, synthesized.
//   - key capture (discussion_log, task_notes): old-only inserts are
//     synthesized. When a pause-time pmai_paused_key_hash snapshot exists,
//     edited or deleted rows are also synthesized; without that snapshot
//     existing-row edits remain indistinguishable from remote changes.
func collectUncapturedSharedEdits(tx *sql.Tx, existing map[string]bool) ([]rebindOutboxRow, []string, error) {
	var out []rebindOutboxRow
	tables := map[string]bool{}
	pausedKeyHashes, err := pmdb.ReadPausedKeyHashesTx(tx, "old")
	if err != nil {
		return nil, nil, fmt.Errorf("read paused key hashes: %w", err)
	}
	for _, spec := range syncedTables {
		okOld, err := sqliteTableExistsTx(tx, "old", spec.name)
		if err != nil {
			return nil, nil, err
		}
		okMain, err := sqliteTableExistsTx(tx, "main", spec.name)
		if err != nil {
			return nil, nil, err
		}
		if !okOld || !okMain {
			continue
		}
		oldCols, err := sqliteTableColsTx(tx, "old", spec.name)
		if err != nil {
			return nil, nil, err
		}
		mainCols, err := sqliteTableColsTx(tx, "main", spec.name)
		if err != nil {
			return nil, nil, err
		}
		if !sameColumnSet(oldCols, mainCols) {
			return nil, nil, fmt.Errorf("column mismatch for %s between old and new db", spec.name)
		}

		revBase := map[string]*string{}
		revVer := map[string]int64{}
		revDeleted := map[string]bool{}
		rrows, err := tx.Query(`SELECT record_key, version, deleted, base_json FROM old._aipmc_sync_revisions WHERE table_name=?`, spec.name)
		if err != nil {
			return nil, nil, err
		}
		for rrows.Next() {
			var key string
			var ver int64
			var del int
			var base sql.NullString
			if err := rrows.Scan(&key, &ver, &del, &base); err != nil {
				rrows.Close()
				return nil, nil, err
			}
			revVer[key] = ver
			revDeleted[key] = del != 0
			if base.Valid {
				v := base.String
				revBase[key] = &v
			}
		}
		if err := rrows.Err(); err != nil {
			rrows.Close()
			return nil, nil, err
		}
		rrows.Close()

		mainPayload := map[string]string{}
		mainKeys := map[string]bool{}
		mq := "SELECT " + keySQL(spec)
		if spec.capture == "full" {
			mq += ", " + rebindJSONObjectExpr(mainCols)
		}
		mq += " FROM main." + quoteIdent(spec.name)
		if spec.where != "" {
			mq += " WHERE " + qualifyWhereSchema(spec.where, "main")
		}
		mrows, err := tx.Query(mq)
		if err != nil {
			return nil, nil, err
		}
		for mrows.Next() {
			var key string
			if spec.capture == "full" {
				var payload string
				if err := mrows.Scan(&key, &payload); err != nil {
					mrows.Close()
					return nil, nil, err
				}
				mainPayload[key] = payload
				mainKeys[key] = true
			} else {
				if err := mrows.Scan(&key); err != nil {
					mrows.Close()
					return nil, nil, err
				}
				mainKeys[key] = true
			}
		}
		if err := mrows.Err(); err != nil {
			mrows.Close()
			return nil, nil, err
		}
		mrows.Close()

		needKeyPayload := spec.capture == "key" && len(pausedKeyHashes[spec.name]) > 0
		oq := "SELECT " + keySQL(spec)
		if spec.capture == "full" || needKeyPayload {
			oq += ", " + rebindJSONObjectExpr(oldCols)
		}
		oq += " FROM old." + quoteIdent(spec.name)
		if spec.where != "" {
			oq += " WHERE " + qualifyWhereSchema(spec.where, "old")
		}
		orows, err := tx.Query(oq)
		if err != nil {
			return nil, nil, err
		}
		var pending []rebindOutboxRow
		oldKeys := map[string]bool{}
		for orows.Next() {
			var key string
			var oldPayload string
			if spec.capture == "full" || needKeyPayload {
				if err := orows.Scan(&key, &oldPayload); err != nil {
					orows.Close()
					return nil, nil, err
				}
			} else {
				if err := orows.Scan(&key); err != nil {
					orows.Close()
					return nil, nil, err
				}
			}
			oldKeys[key] = true
			if existing[spec.name+"\x00"+key] {
				continue
			}
			if spec.capture == "full" {
				mainP, inMain := mainPayload[key]
				if inMain && jsonPayloadsEqual(oldPayload, mainP) {
					continue
				}
				base := revBase[key]
				baseUnchanged := base != nil && !revDeleted[key] && jsonPayloadsEqual(oldPayload, *base)
				if baseUnchanged {
					// Local row is still the last synced snapshot: the
					// difference comes from remote progress (or a remote
					// delete); keep the remote baseline.
					continue
				}
				op := "update"
				baseVer := int64(0)
				if !inMain {
					op = "insert"
				} else if v, ok := revVer[key]; ok && !revDeleted[key] {
					baseVer = v
				}
				p := oldPayload
				pending = append(pending, rebindOutboxRow{
					opID: NewID("op"), table: spec.name, key: key, op: op,
					baseVersion: baseVer, payload: sql.NullString{String: p, Valid: true},
				})
			} else {
				hashes := pausedKeyHashes[spec.name]
				if mainKeys[key] {
					if hashes != nil {
						if hash, ok := hashes[key]; ok && hash != "" && hash != pmdb.PausedKeyPayloadHash(oldPayload) {
							baseVer := int64(0)
							if v, ok := revVer[key]; ok && !revDeleted[key] {
								baseVer = v
							}
							pending = append(pending, rebindOutboxRow{
								opID: NewID("op"), table: spec.name, key: key, op: "update",
								baseVersion: baseVer, fromPausedSnapshot: true,
							})
						}
					}
					continue
				}
				// The remote baseline no longer carries this key. An
				// unchanged previously-synced row must follow the remote
				// delete; only a genuine local insert/edit may be replayed.
				if hashes != nil {
					if hash, ok := hashes[key]; ok && hash != "" {
						currentHash := pmdb.PausedKeyPayloadHash(oldPayload)
						if hash == currentHash {
							if v, ok := revVer[key]; ok && v > 0 && !revDeleted[key] {
								continue
							}
						} else if v, ok := revVer[key]; ok && v > 0 && !revDeleted[key] {
							pending = append(pending, rebindOutboxRow{
								opID: NewID("op"), table: spec.name, key: key, op: "insert",
								baseVersion: v, fromPausedSnapshot: true,
							})
							continue
						}
					}
				}
				pending = append(pending, rebindOutboxRow{
					opID: NewID("op"), table: spec.name, key: key, op: "insert", baseVersion: 0,
				})
			}
		}
		if err := orows.Err(); err != nil {
			orows.Close()
			return nil, nil, err
		}
		orows.Close()
		if spec.capture == "key" {
			for key := range pausedKeyHashes[spec.name] {
				if oldKeys[key] || existing[spec.name+"\x00"+key] || !mainKeys[key] {
					continue
				}
				baseVer := int64(0)
				if v, ok := revVer[key]; ok && !revDeleted[key] {
					baseVer = v
				}
				pending = append(pending, rebindOutboxRow{
					opID: NewID("op"), table: spec.name, key: key, op: "delete",
					baseVersion: baseVer, fromPausedSnapshot: true,
				})
			}
		}
		if len(pending) > 0 {
			tables[spec.name] = true
			out = append(out, pending...)
		}
	}
	names := make([]string, 0, len(tables))
	for t := range tables {
		names = append(names, t)
	}
	sort.Strings(names)
	return out, names, nil
}
