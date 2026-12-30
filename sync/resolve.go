package sync

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Conflict is one row in _aipmc_sync_conflicts.
type Conflict struct {
	ID            string  `json:"id"`
	Table         string  `json:"table"`
	Key           string  `json:"key"`
	OpID          string  `json:"op_id"`
	BaseVersion   int64   `json:"base_version"`
	LocalJSON     *string `json:"local_json,omitempty"`
	RemoteJSON    *string `json:"remote_json,omitempty"`
	RemoteVersion int64   `json:"remote_version"`
	Note          string  `json:"note,omitempty"`
	CreatedAt     string  `json:"created_at"`
}

// Resolution choices for ResolveConflict.
const (
	ResolveKeepLocal    = "keep_local"
	ResolveAcceptRemote = "accept_remote"
	ResolveDiscardLocal = "discard_local" // poison/error markers only
)

// ListConflicts returns all unresolved sync conflicts, oldest first.
func ListConflicts(db *sql.DB) ([]Conflict, error) {
	rows, err := db.Query(`SELECT id, COALESCE(table_name,''), COALESCE(record_key,''), COALESCE(op_id,''),
 COALESCE(base_version,0), local_json, remote_json, COALESCE(remote_version,0), COALESCE(fields_json,''), COALESCE(created_at,'')
 FROM _aipmc_sync_conflicts ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conflict
	for rows.Next() {
		var c Conflict
		if err := rows.Scan(&c.ID, &c.Table, &c.Key, &c.OpID, &c.BaseVersion,
			&c.LocalJSON, &c.RemoteJSON, &c.RemoteVersion, &c.Note, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResolveConflict applies a user decision to one conflict row (M2-DESIGN §6.2):
//   - keep_local:    re-base the pending op on the remote version so the next
//     push wins (local wins on non-field3 tables); the local
//     working row is left untouched.
//   - accept_remote: overwrite the local row with the remote payload (or a
//     newer shadow change pulled while paused), update the
//     local revision and drop pending local ops for the key.
//   - discard_local: drop a poison/error marker and its outbox op (err-* only).
func ResolveConflict(db *sql.DB, conflictID, resolution string) error {
	if strings.TrimSpace(conflictID) == "" {
		return errors.New("conflict id is required")
	}
	switch resolution {
	case ResolveKeepLocal, ResolveAcceptRemote, ResolveDiscardLocal:
	default:
		return fmt.Errorf("unknown resolution %q (use keep_local, accept_remote or discard_local)", resolution)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var c Conflict
	if err := tx.QueryRow(`SELECT id, COALESCE(table_name,''), COALESCE(record_key,''), COALESCE(op_id,''),
 COALESCE(base_version,0), local_json, remote_json, COALESCE(remote_version,0), COALESCE(fields_json,'')
 FROM _aipmc_sync_conflicts WHERE id=?`, conflictID).Scan(
		&c.ID, &c.Table, &c.Key, &c.OpID, &c.BaseVersion,
		&c.LocalJSON, &c.RemoteJSON, &c.RemoteVersion, &c.Note); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("conflict %s not found", conflictID)
		}
		return err
	}
	spec, known := specFor(c.Table)

	// A newer remote change may have been pulled into shadow while this key
	// was paused. It is the freshest remote state we know about.
	remoteVersion := c.RemoteVersion
	remotePayload := c.RemoteJSON
	remoteDeleted := false
	// capture=full tables store payload_json only for live rows: a conflict at
	// a positive version with no payload means the row was deleted on the
	// server (current_payload=nil / reason=payload_unavailable). Without this,
	// accept_remote on an update-vs-remote-delete conflict failed forever.
	if remotePayload == nil && remoteVersion > 0 {
		remoteDeleted = true
	}
	if known && c.Key != "" {
		var seq sql.NullInt64
		var payload sql.NullString
		var deleted int
		err := tx.QueryRow(`SELECT seq, payload_json, deleted FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=?`,
			c.Table, c.Key).Scan(&seq, &payload, &deleted)
		switch {
		case err == nil:
			if seq.Valid && (seq.Int64 > remoteVersion || (seq.Int64 == remoteVersion && deleted == 1)) {
				remoteVersion = seq.Int64
				remoteDeleted = deleted == 1
				if remoteDeleted {
					remotePayload = nil
				} else if payload.Valid {
					v := payload.String
					remotePayload = &v
				} else {
					remotePayload = nil
				}
			}
		case errors.Is(err, sql.ErrNoRows):
		default:
			return err
		}
	}

	clearShadow := func() error {
		if !known || c.Key == "" {
			return nil
		}
		_, err := tx.Exec("DELETE FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=?", c.Table, c.Key)
		return err
	}
	clearConflicts := func() error {
		if known && c.Key != "" {
			if _, err := tx.Exec("DELETE FROM _aipmc_sync_conflicts WHERE table_name=? AND record_key=?", c.Table, c.Key); err != nil {
				return err
			}
		}
		_, err := tx.Exec("DELETE FROM _aipmc_sync_conflicts WHERE id=?", c.ID)
		return err
	}
	upsertRevision := func(version int64, deleted bool, base *string) error {
		_, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=excluded.deleted, base_json=excluded.base_json`,
			c.Table, c.Key, version, boolInt(deleted), base)
		return err
	}

	switch resolution {
	case ResolveKeepLocal:
		if !known {
			return fmt.Errorf("conflict %s: unknown synced table %q (use discard_local)", c.ID, c.Table)
		}
		if strings.HasPrefix(c.ID, "err-") || c.OpID == "" {
			return fmt.Errorf("conflict %s is an error marker, not a merge conflict; use discard_local", c.ID)
		}
		if remoteVersion <= 0 {
			return fmt.Errorf("conflict %s has no remote version; cannot re-base", c.ID)
		}
		// Re-base every pending op for this key (a coalesced group may hold
		// several rows) so the next push carries the latest local snapshot.
		res, err := tx.Exec("UPDATE _aipmc_sync_outbox SET base_version=? WHERE table_name=? AND record_key=?",
			remoteVersion, c.Table, c.Key)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return fmt.Errorf("conflict %s: pending outbox ops for %s are missing (use accept_remote)", c.ID, c.Key)
		}
		var base *string
		if spec.capture == "full" && !remoteDeleted {
			base = remotePayload
		}
		if err := upsertRevision(remoteVersion, false, base); err != nil {
			return err
		}
		if err := clearShadow(); err != nil {
			return err
		}
		if err := clearConflicts(); err != nil {
			return err
		}
		return tx.Commit()

	case ResolveAcceptRemote:
		if !known {
			return fmt.Errorf("conflict %s: unknown synced table %q (use discard_local)", c.ID, c.Table)
		}
		if remoteVersion <= 0 {
			return fmt.Errorf("conflict %s has no remote version; cannot apply remote", c.ID)
		}
		// Local writes made after the conflict paused the key appended newer
		// outbox rows. accept_remote would overwrite the working row with the
		// remote snapshot and delete every pending op, silently losing those
		// edits; require an explicit resolution that accounts for them first.
		if newer, nerr := countNewerPendingOutbox(tx, c); nerr != nil {
			return nerr
		} else if newer > 0 {
			return fmt.Errorf("conflict %s has %d newer pending local edit(s); resolve with keep_local or field_select instead (accept_remote would discard them)", c.ID, newer)
		}
		// Suppress capture while applying the remote value (all other apply
		// paths do this too): without remote=1, applying commit_tasks triggers
		// recomputeCommitTaskMirror's UPDATE commits, which would leak a
		// spurious commits outbox op under a different key.
		if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
			return err
		}
		if remoteDeleted {
			if !spec.allowDelete {
				return fmt.Errorf("remote delete is not supported for %s", c.Table)
			}
			// Route through applyChange so commit_tasks deletes recompute the
			// legacy commits.task_id mirror too.
			if err := applyChange(tx, spec, Change{Table: c.Table, Key: c.Key, Op: "delete"}); err != nil {
				return err
			}
		} else {
			if remotePayload == nil {
				return fmt.Errorf("conflict %s: remote payload unavailable (use keep_local or discard_local)", c.ID)
			}
			if err := applyChange(tx, spec, Change{Table: c.Table, Key: c.Key, Op: "update", Payload: remotePayload, Seq: remoteVersion}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=0 WHERE id=1"); err != nil {
			return err
		}
		var base *string
		if spec.capture == "full" && !remoteDeleted {
			base = remotePayload
		}
		if err := upsertRevision(remoteVersion, remoteDeleted, base); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?", c.Table, c.Key); err != nil {
			return err
		}
		if err := clearShadow(); err != nil {
			return err
		}
		if err := clearConflicts(); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if remoteDeleted {
			cleanupDerivedAfterDelete(db, c.Table, c.Key)
		}
		return nil

	case ResolveDiscardLocal:
		if !strings.HasPrefix(c.ID, "err-") {
			return fmt.Errorf("conflict %s is a merge conflict; use keep_local or accept_remote", c.ID)
		}
		// A poison result pauses the whole coalesced key; drop every pending
		// outbox row for that key (not just the latest op_id), otherwise older
		// coalesced siblings re-push and immediately become a new err- conflict.
		if c.OpID != "" {
			if c.Table != "" && c.Key != "" {
				if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=?", c.Table, c.Key); err != nil {
					return err
				}
			} else if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE op_id=?", c.OpID); err != nil {
				return err
			}
		}
		_, err := tx.Exec("DELETE FROM _aipmc_sync_conflicts WHERE id=?", c.ID)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	return errors.New("unreachable resolution")
}

// ResolveConflictSelect resolves a field3 conflict per column (M2-DESIGN
// §6.2 step 5 `field_select`): choices maps a conflicting column to "local"
// or "remote" (unspecified columns default to local). Non-conflicting columns
// keep the automatic three-way merge result. The merged row is applied locally
// and queued for the next push (base = remote_version).
func ResolveConflictSelect(db *sql.DB, conflictID string, choices map[string]string) error {
	if strings.TrimSpace(conflictID) == "" {
		return errors.New("conflict id is required")
	}
	for field, side := range choices {
		if side != "local" && side != "remote" {
			return fmt.Errorf("field %q: choice must be local or remote, got %q", field, side)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var c Conflict
	var remoteVersion int64
	if err := tx.QueryRow(`SELECT id, COALESCE(table_name,''), COALESCE(record_key,''), COALESCE(op_id,''),
 COALESCE(base_version,0), local_json, remote_json, COALESCE(remote_version,0), COALESCE(fields_json,'')
 FROM _aipmc_sync_conflicts WHERE id=?`, conflictID).Scan(
		&c.ID, &c.Table, &c.Key, &c.OpID, &c.BaseVersion,
		&c.LocalJSON, &c.RemoteJSON, &remoteVersion, &c.Note); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("conflict %s not found", conflictID)
		}
		return err
	}
	spec, known := specFor(c.Table)
	if !known || spec.conflict != "field3" {
		return fmt.Errorf("conflict %s is not a field-level (field3) conflict", c.ID)
	}
	if c.OpID == "" || c.LocalJSON == nil || c.RemoteJSON == nil || remoteVersion <= 0 {
		return fmt.Errorf("conflict %s lacks local/remote payloads for field selection", c.ID)
	}
	cols, err := tableColumns(tx, spec.name)
	if err != nil {
		return err
	}
	baseMap := map[string]any{}
	var baseJSON sql.NullString
	err = tx.QueryRow("SELECT base_json FROM _aipmc_sync_revisions WHERE table_name=? AND record_key=?", c.Table, c.Key).Scan(&baseJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if baseJSON.Valid && baseJSON.String != "" {
		if baseMap, err = parseJSONObject(baseJSON.String); err != nil {
			return err
		}
	}
	localMap, err := parseJSONObject(*c.LocalJSON)
	if err != nil {
		return err
	}
	remoteMap, err := parseJSONObject(*c.RemoteJSON)
	if err != nil {
		return err
	}
	// Local edits made while the conflict paused this key sit in newer outbox
	// rows. Fold their changed columns into the selected merge instead of
	// deleting those rows and losing the edits.
	survivorOpID := c.OpID
	var newerMap map[string]any
	if newest, nerr := newestNewerPendingOutbox(tx, c); nerr != nil {
		return nerr
	} else if newest != nil {
		if newest.op == "delete" || newest.payload == nil {
			return fmt.Errorf("conflict %s has a newer pending delete for this key; use keep_local or accept_remote instead", c.ID)
		}
		newerMap, err = parseJSONObject(*newest.payload)
		if err != nil {
			return err
		}
		survivorOpID = newest.opID
	}
	mergedJSON, conflicts, err := field3MergeTable(c.Table, baseMap, localMap, remoteMap, cols)
	if err != nil {
		return err
	}
	mergedMap, err := parseJSONObject(mergedJSON)
	if err != nil {
		return err
	}
	// The done-gate fallback in tryField3Merge stores "status" as a synthetic
	// conflict even though the pure merge has no conflicting column. Recompute
	// it here so --select must make an explicit local/remote choice for status
	// (and cannot silently land done through another field's selection).
	if gate, gerr := doneGateConflict(tx, c.Table, localMap, mergedMap); gerr != nil {
		return gerr
	} else if len(gate) > 0 {
		conflicts = appendUniqueStrings(conflicts, gate...)
		sort.Strings(conflicts)
	}
	if len(conflicts) == 0 {
		return fmt.Errorf("conflict %s has no conflicting fields to select", c.ID)
	}
	conflictSet := map[string]bool{}
	for _, f := range conflicts {
		conflictSet[f] = true
	}
	for field := range choices {
		if !conflictSet[field] {
			return fmt.Errorf("field %q is not in this conflict's conflicting fields %v", field, conflicts)
		}
	}
	for _, f := range conflicts {
		if _, ok := choices[f]; !ok {
			return fmt.Errorf("field_select must choose local or remote for every conflicting field; missing %q (conflicting fields: %v)", f, conflicts)
		}
	}
	for _, f := range conflicts {
		if choices[f] == "remote" {
			mergedMap[f] = remoteMap[f]
		} else {
			mergedMap[f] = localMap[f]
		}
	}
	if newerMap != nil {
		// A column edited after the conflict snapshot wins over both the old
		// local snapshot and the remote value; other columns keep the merge.
		for _, col := range cols {
			if !reflect.DeepEqual(newerMap[col], localMap[col]) {
				mergedMap[col] = newerMap[col]
			}
		}
	}
	// Re-check the done-gate AFTER applying explicit choices and folding newer
	// outbox edits: either can introduce status=done (previously the gate was
	// only evaluated on the pre-choice merge), which must still be backed by a
	// verified commit.
	if gate, gerr := doneGateConflict(tx, c.Table, localMap, mergedMap); gerr != nil {
		return gerr
	} else if len(gate) > 0 {
		return fmt.Errorf("field_select result would set task status to done without a verified commit; verify a commit for the task first or choose a non-done status")
	}
	// Same lightweight business-constraint check as auto-merge: an explicit
	// field_select must not land an invalid task row (empty title, violating
	// priority, empty status). Legacy priorities unchanged from the base row
	// remain resolvable.
	if bad := validateMergedRowWithBase(spec.name, mergedMap, baseMap); len(bad) > 0 {
		return fmt.Errorf("field_select result violates task constraints on %v; choose valid local/remote values", bad)
	}
	b, err := json.Marshal(mergedMap)
	if err != nil {
		return err
	}
	merged := string(b)

	// Apply the merged row locally with capture suppressed.
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
		return err
	}
	if err := applyChange(tx, spec, Change{Table: c.Table, Key: c.Key, Op: "update", Payload: &merged, Seq: remoteVersion}); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=0 WHERE id=1"); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, 0, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=0, base_json=excluded.base_json`,
		c.Table, c.Key, remoteVersion, *c.RemoteJSON); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_outbox SET base_version=?, payload_json=? WHERE op_id=?", remoteVersion, merged, survivorOpID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_outbox WHERE table_name=? AND record_key=? AND op_id<>?", c.Table, c.Key, survivorOpID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=?", c.Table, c.Key); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_conflicts WHERE table_name=? AND record_key=?", c.Table, c.Key); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM _aipmc_sync_conflicts WHERE id=?", c.ID); err != nil {
		return err
	}
	return tx.Commit()
}

type pendingOutboxEdit struct {
	opID    string
	op      string
	payload *string
}

// outboxRowsAfterConflict returns pending outbox rows for the conflict's key
// inserted after the conflict op. The push path collapses a conflicting key to
// a single outbox row, so the only rows beyond it are local edits that landed
// while the key was paused.
func outboxRowsAfterConflict(tx *sql.Tx, c Conflict) ([]pendingOutboxEdit, error) {
	if c.Table == "" || c.Key == "" {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT op_id, op, payload_json FROM _aipmc_sync_outbox
 WHERE table_name=? AND record_key=? ORDER BY rowid`, c.Table, c.Key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []pendingOutboxEdit
	targetIdx := -1
	for rows.Next() {
		var e pendingOutboxEdit
		var p sql.NullString
		if err := rows.Scan(&e.opID, &e.op, &p); err != nil {
			return nil, err
		}
		if p.Valid {
			v := p.String
			e.payload = &v
		}
		if e.opID == c.OpID {
			targetIdx = len(all)
		}
		all = append(all, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if targetIdx >= 0 {
		return all[targetIdx+1:], nil
	}
	if c.OpID == "" {
		return all, nil
	}
	return all, nil
}

func countNewerPendingOutbox(tx *sql.Tx, c Conflict) (int, error) {
	rows, err := outboxRowsAfterConflict(tx, c)
	if err != nil {
		return 0, err
	}
	return len(rows), nil
}

func newestNewerPendingOutbox(tx *sql.Tx, c Conflict) (*pendingOutboxEdit, error) {
	rows, err := outboxRowsAfterConflict(tx, c)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	e := rows[len(rows)-1]
	return &e, nil
}
