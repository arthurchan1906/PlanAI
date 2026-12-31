package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// pausedKeyHashTable is intentionally not prefixed with _aipmc_ so snapshot
// scrubbing drops it (as an unknown table) from uploaded shared snapshots
// instead of carrying an empty internal table into server seed validation.
const pausedKeyHashTable = "pmai_paused_key_hash"

// resumeSyncSpec describes one shared table for paused-capture reconciliation.
// It mirrors sync.syncedTables (client) so ResumeSyncCapture can detect rows
// created or edited while capture was disabled, when triggers were not firing.
type resumeSyncSpec struct {
	name    string
	capture string // "full" | "key"
	keyExpr string
	where   string
}

const (
	resumeCommitWhere     = `length(commit_hash) IN (40,64) AND commit_hash NOT GLOB '*[^0-9a-f]*'`
	resumeCommitTaskWhere = `EXISTS (SELECT 1 FROM commits c WHERE c.id=commit_tasks.commit_id AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*')`
)

var resumeSyncSpecs = []resumeSyncSpec{
	{name: "discussion_log", capture: "key", keyExpr: "json_array(id)"},
	{name: "links", capture: "full", keyExpr: "json_array(source_type, source_id, relation, target_type, target_id)"},
	{name: "tasks", capture: "full", keyExpr: "json_array(id)"},
	{name: "task_notes", capture: "key", keyExpr: "json_array(id)"},
	{name: "commits", capture: "full", keyExpr: "json_array(id)", where: resumeCommitWhere},
	{name: "commit_tasks", capture: "full", keyExpr: "json_array(commit_id, task_id)", where: resumeCommitTaskWhere},
	{name: "decisions", capture: "full", keyExpr: "json_array(id)"},
	{name: "bugs", capture: "full", keyExpr: "json_array(id)"},
	{name: "visions", capture: "full", keyExpr: "json_array(id)"},
	{name: "roadmap", capture: "full", keyExpr: "json_array(id)"},
	{name: "plans", capture: "full", keyExpr: "json_array(id)"},
	{name: "principles", capture: "full", keyExpr: "json_array(id)"},
	{name: "ideas", capture: "full", keyExpr: "json_array(id)"},
	{name: "verification_log", capture: "full", keyExpr: "json_array(id)"},
	{name: "shared_session_summaries", capture: "full", keyExpr: "json_array(session_id)"},
	{name: "idea_comments", capture: "full", keyExpr: "json_array(id)"},
	{name: "daily_notes", capture: "full", keyExpr: "json_array(note_date)"},
	{name: "threads", capture: "full", keyExpr: "json_array(id)"},
	{name: "thread_items", capture: "full", keyExpr: "json_array(thread_id, entity_type, entity_id)"},
	{name: "canon", capture: "full", keyExpr: "json_array(id)"},
	{name: "canon_items", capture: "full", keyExpr: "json_array(item_type, position)"},
	{name: "doc_records", capture: "full", keyExpr: "json_array(path)"},
	{name: "graph_edges", capture: "full", keyExpr: "json_array(id)"},
}

type resumeRevision struct {
	version int64
	deleted int
	base    sql.NullString
}

func resumeQuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func resumeJSONObject(cols []string) string {
	pairs := make([]string, len(cols))
	for i, c := range cols {
		pairs[i] = "'" + strings.ReplaceAll(c, "'", "''") + "', " + resumeQuoteIdent(c)
	}
	return "json_object(" + strings.Join(pairs, ", ") + ")"
}

func resumeTableColumns(tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.Query("PRAGMA table_info(" + resumeQuoteIdent(table) + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func resumeTableExists(tx *sql.Tx, table string) (bool, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func resumeJSONSemanticallyEqual(a, b string) bool {
	var av, bv any
	if json.Unmarshal([]byte(a), &av) != nil || json.Unmarshal([]byte(b), &bv) != nil {
		return a == b
	}
	ab, err1 := json.Marshal(av)
	bb, err2 := json.Marshal(bv)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return string(ab) == string(bb)
}

func resumeHash(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// PausedKeyPayloadHash hashes a key-capture row payload using the same
// canonical representation as SnapshotPausedKeyHashes.
func PausedKeyPayloadHash(payload string) string {
	return resumeHash(payload)
}

// ReadPausedKeyHashesTx reads a pause-time key-capture hash snapshot from an
// attached database schema (for example "old" during rebind). It returns nil
// when no snapshot table exists.
func ReadPausedKeyHashesTx(tx *sql.Tx, schema string) (map[string]map[string]string, error) {
	if tx == nil || strings.TrimSpace(schema) == "" {
		return nil, fmt.Errorf("invalid paused-key hash query")
	}
	qs := resumeQuoteIdent(schema)
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM `+qs+`.sqlite_master WHERE type='table' AND name=?`, pausedKeyHashTable).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT table_name, record_key, hash FROM ` + qs + `.` + resumeQuoteIdent(pausedKeyHashTable))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var table, key, hash string
		if err := rows.Scan(&table, &key, &hash); err != nil {
			return nil, err
		}
		if out[table] == nil {
			out[table] = map[string]string{}
		}
		out[table][key] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SnapshotPausedKeyHashes records a hash of every key-capture row before
// capture is disabled. On ResumeSyncCapture these hashes let the reconciler
// detect edits to existing key-capture rows (discussion_log/task_notes have no
// base_json in revisions); without it those edits would be indistinguishable
// from remote progress. The table is local-only and cleared from uploads by
// snapshot scrubbing.
func SnapshotPausedKeyHashes(d *sql.DB) error {
	return snapshotPausedKeyHashes(d, false)
}

// SnapshotPausedKeyHashesFresh replaces any paused-key snapshot with the
// current key-capture rows. Backup restore uses this to establish a new
// baseline at detach time; an older snapshot carried inside the backup would
// otherwise misclassify restored rows or miss edits made before rebind.
func SnapshotPausedKeyHashesFresh(d *sql.DB) error {
	return snapshotPausedKeyHashes(d, true)
}

func snapshotPausedKeyHashes(d *sql.DB, replace bool) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replace {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + pausedKeyHashTable); err != nil {
			return err
		}
	}
	exists, err := resumeTableExists(tx, pausedKeyHashTable)
	if err != nil {
		return err
	}
	if exists {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + pausedKeyHashTable).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			// Repeated DisableSync calls must not overwrite the snapshot taken
			// at the first pause; edits made while paused must stay detectable.
			return nil
		}
	} else if _, err := tx.Exec(`CREATE TABLE ` + pausedKeyHashTable + ` (
 table_name TEXT NOT NULL, record_key TEXT NOT NULL, hash TEXT NOT NULL,
 PRIMARY KEY(table_name, record_key))`); err != nil {
		return err
	}
	for _, spec := range resumeSyncSpecs {
		if spec.capture != "key" {
			continue
		}
		exists, err := resumeTableExists(tx, spec.name)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		cols, err := resumeTableColumns(tx, spec.name)
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			continue
		}
		rows, err := tx.Query(`SELECT ` + spec.keyExpr + `, ` + resumeJSONObject(cols) + ` FROM ` + resumeQuoteIdent(spec.name))
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT INTO ` + pausedKeyHashTable + ` (table_name, record_key, hash) VALUES (?, ?, ?)`)
		if err != nil {
			rows.Close()
			return err
		}
		for rows.Next() {
			var key, payload string
			if err := rows.Scan(&key, &payload); err != nil {
				rows.Close()
				stmt.Close()
				return err
			}
			if _, err := stmt.Exec(spec.name, key, resumeHash(payload)); err != nil {
				rows.Close()
				stmt.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			stmt.Close()
			return err
		}
		rows.Close()
		if err := stmt.Close(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func enqueueResumeOp(tx *sql.Tx, table, key, op string, base int64, payload *string) error {
	_, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox
 (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
 VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, '', ?)`,
		table, key, op, base, payload, time.Now().UTC().Format("2006-01-02T15:04:05Z"))
	if err != nil {
		return fmt.Errorf("queue resumed %s %s: %w", table, key, err)
	}
	return nil
}

// reconcilePausedLocalSync enqueues operations for local changes made while
// sync capture was disabled (triggers do not fire when enabled=0):
//   - new rows in every shared table (base 0 insert);
//   - full-capture rows whose current JSON differs from revisions.base_json;
//   - rows deleted locally whose revision was live (delete op);
//   - key-capture rows recreated after a known delete tombstone.
//
// Keys already present in the outbox/conflicts are skipped so repeated calls
// (idempotent resume) never amplify pending work or duplicate operations.
func reconcilePausedLocalSync(tx *sql.Tx) error {
	blocked := map[string]bool{}
	loadKeys := func(table string) error {
		rows, err := tx.Query(`SELECT table_name, record_key FROM ` + table)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t, k string
			if err := rows.Scan(&t, &k); err != nil {
				return err
			}
			blocked[t+"\x00"+k] = true
		}
		return rows.Err()
	}
	if err := loadKeys("_aipmc_sync_outbox"); err != nil {
		return err
	}
	if err := loadKeys("_aipmc_sync_conflicts"); err != nil {
		return err
	}
	snapHashes := map[string]map[string]string{}
	snapExists, err := resumeTableExists(tx, pausedKeyHashTable)
	if err != nil {
		return err
	}
	if snapExists {
		hrows, err := tx.Query(`SELECT table_name, record_key, hash FROM ` + pausedKeyHashTable)
		if err != nil {
			return err
		}
		for hrows.Next() {
			var t, k, h string
			if err := hrows.Scan(&t, &k, &h); err != nil {
				hrows.Close()
				return err
			}
			if snapHashes[t] == nil {
				snapHashes[t] = map[string]string{}
			}
			snapHashes[t][k] = h
		}
		if err := hrows.Err(); err != nil {
			hrows.Close()
			return err
		}
		hrows.Close()
	}

	for _, spec := range resumeSyncSpecs {
		exists, err := resumeTableExists(tx, spec.name)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		cols, err := resumeTableColumns(tx, spec.name)
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			continue
		}
		payloadExpr := resumeJSONObject(cols)

		revs := map[string]resumeRevision{}
		rrows, err := tx.Query(`SELECT record_key, version, deleted, base_json FROM _aipmc_sync_revisions WHERE table_name=?`, spec.name)
		if err != nil {
			return err
		}
		for rrows.Next() {
			var key string
			var r resumeRevision
			if err := rrows.Scan(&key, &r.version, &r.deleted, &r.base); err != nil {
				rrows.Close()
				return err
			}
			revs[key] = r
		}
		if err := rrows.Err(); err != nil {
			rrows.Close()
			return err
		}
		rrows.Close()

		seen := map[string]bool{}
		where := ""
		if spec.where != "" {
			where = " WHERE " + spec.where
		}

		if spec.capture == "key" {
			hashes := snapHashes[spec.name]
			if len(hashes) > 0 {
				// A hash snapshot was taken by DisableSync, so edits to existing
				// key-capture rows can be detected as well as new/recreated rows.
				krows, err := tx.Query(`SELECT ` + spec.keyExpr + `, ` + payloadExpr + ` FROM ` + resumeQuoteIdent(spec.name) + where)
				if err != nil {
					return err
				}
				type keyRow struct {
					key, payload string
				}
				var rows []keyRow
				for krows.Next() {
					var kr keyRow
					if err := krows.Scan(&kr.key, &kr.payload); err != nil {
						krows.Close()
						return err
					}
					rows = append(rows, kr)
				}
				if err := krows.Err(); err != nil {
					krows.Close()
					return err
				}
				krows.Close()
				for _, kr := range rows {
					seen[kr.key] = true
					if blocked[spec.name+"\x00"+kr.key] {
						continue
					}
					r, hasRev := revs[kr.key]
					payload := kr.payload
					switch {
					case !hasRev:
						if err := enqueueResumeOp(tx, spec.name, kr.key, "insert", 0, &payload); err != nil {
							return err
						}
					case r.deleted == 1:
						if err := enqueueResumeOp(tx, spec.name, kr.key, "insert", r.version, &payload); err != nil {
							return err
						}
					case hashes[kr.key] != "" && hashes[kr.key] != resumeHash(kr.payload):
						if err := enqueueResumeOp(tx, spec.name, kr.key, "update", r.version, &payload); err != nil {
							return err
						}
					default:
						continue
					}
					blocked[spec.name+"\x00"+kr.key] = true
				}
			} else {
				// No disable-time snapshot (older binding): new rows and recreated
				// rows are still reconciled; existing-row edits cannot be diffed.
				crows, err := tx.Query(`SELECT ` + spec.keyExpr + ` FROM ` + resumeQuoteIdent(spec.name) + where)
				if err != nil {
					return err
				}
				type keyRow struct{ key string }
				var candidates []keyRow
				for crows.Next() {
					var kr keyRow
					if err := crows.Scan(&kr.key); err != nil {
						crows.Close()
						return err
					}
					seen[kr.key] = true
					if blocked[spec.name+"\x00"+kr.key] {
						continue
					}
					r, hasRev := revs[kr.key]
					if hasRev && r.deleted == 0 {
						continue
					}
					candidates = append(candidates, kr)
				}
				if err := crows.Err(); err != nil {
					crows.Close()
					return err
				}
				crows.Close()
				for _, kr := range candidates {
					var payload string
					if err := tx.QueryRow(`SELECT `+payloadExpr+` FROM `+resumeQuoteIdent(spec.name)+` WHERE `+spec.keyExpr+` = ?`, kr.key).Scan(&payload); err != nil {
						if err == sql.ErrNoRows {
							continue
						}
						return err
					}
					base := int64(0)
					if r, ok := revs[kr.key]; ok && r.deleted == 1 {
						base = r.version
					}
					if err := enqueueResumeOp(tx, spec.name, kr.key, "insert", base, &payload); err != nil {
						return err
					}
					blocked[spec.name+"\x00"+kr.key] = true
				}
			}
		} else {
			rows, err := tx.Query(`SELECT ` + spec.keyExpr + `, ` + payloadExpr + ` FROM ` + resumeQuoteIdent(spec.name) + where)
			if err != nil {
				return err
			}
			type fullRow struct{ key, payload string }
			var cur []fullRow
			for rows.Next() {
				var fr fullRow
				if err := rows.Scan(&fr.key, &fr.payload); err != nil {
					rows.Close()
					return err
				}
				cur = append(cur, fr)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, fr := range cur {
				seen[fr.key] = true
				if blocked[spec.name+"\x00"+fr.key] {
					continue
				}
				r, hasRev := revs[fr.key]
				payload := fr.payload
				switch {
				case !hasRev:
					if err := enqueueResumeOp(tx, spec.name, fr.key, "insert", 0, &payload); err != nil {
						return err
					}
				case r.deleted == 1:
					if err := enqueueResumeOp(tx, spec.name, fr.key, "insert", r.version, &payload); err != nil {
						return err
					}
				case !r.base.Valid || r.base.String == "":
					if err := enqueueResumeOp(tx, spec.name, fr.key, "update", r.version, &payload); err != nil {
						return err
					}
				case !resumeJSONSemanticallyEqual(r.base.String, fr.payload):
					if err := enqueueResumeOp(tx, spec.name, fr.key, "update", r.version, &payload); err != nil {
						return err
					}
				default:
					continue
				}
				blocked[spec.name+"\x00"+fr.key] = true
			}
		}

		// Locally deleted rows: live revisions whose key is absent from the
		// current table (and not already queued/paused) get a delete op.
		for key, r := range revs {
			if r.deleted != 0 || seen[key] || blocked[spec.name+"\x00"+key] {
				continue
			}
			if err := enqueueResumeOp(tx, spec.name, key, "delete", r.version, nil); err != nil {
				return err
			}
			blocked[spec.name+"\x00"+key] = true
		}
	}
	if snapExists {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + pausedKeyHashTable); err != nil {
			return err
		}
	}
	return nil
}
