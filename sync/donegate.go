package sync

import (
	"database/sql"
	"encoding/json"

	pmdb "aipmc/db"
)

// keyComponent returns component i of a SQLite json_array record key as a
// string ("" when the key is malformed or the component is not a string).
func keyComponent(key string, i int) string {
	var parts []any
	if err := json.Unmarshal([]byte(key), &parts); err != nil || i < 0 || i >= len(parts) {
		return ""
	}
	if s, ok := parts[i].(string); ok {
		return s
	}
	return ""
}

// syncQueryer is satisfied by *sql.DB and *sql.Tx.
type syncQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

// taskHasVerifiedCommitTx re-runs the done-gate predicate for one task:
// at least one commit linked via commit_tasks that is committed/merged,
// approved, tested and has a full syncable git hash.
func taskHasVerifiedCommitTx(q syncQueryer, taskID string) (bool, error) {
	if taskID == "" {
		return false, nil
	}
	var n int
	err := q.QueryRow(`SELECT COUNT(DISTINCT c.id) FROM commits c
 JOIN commit_tasks ct ON ct.commit_id = c.id
 WHERE ct.task_id = ? AND `+pmdb.VerifiedCommitWhere, taskID).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// recheckDoneGate re-runs the done-gate over the task IDs touched by remote
// changes after the device has caught up (cross-device recheck, task-111925).
// It returns the IDs of tasks that are currently done but have no verified
// syncable commit.
func recheckDoneGate(q syncQueryer, taskIDs []string) ([]string, error) {
	seen := map[string]bool{}
	var violations []string
	for _, id := range taskIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var status string
		err := q.QueryRow(`SELECT COALESCE(status,'') FROM tasks WHERE id=?`, id).Scan(&status)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		if status != "done" {
			continue
		}
		ok, err := taskHasVerifiedCommitTx(q, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			violations = append(violations, id)
		}
	}
	return violations, nil
}

// touchedTaskIDs extracts the task IDs a remote change can affect:
//   - tasks: key [task_id]
//   - commit_tasks: key [commit_id, task_id] → task_id
//   - commits: key [commit_id] → every task currently linked via commit_tasks
func touchedTaskIDs(q syncQueryer, table, key string) ([]string, error) {
	switch table {
	case "tasks":
		if id := keyComponent(key, 0); id != "" {
			return []string{id}, nil
		}
	case "commit_tasks":
		if id := keyComponent(key, 1); id != "" {
			return []string{id}, nil
		}
	case "commits":
		commitID := keyComponent(key, 0)
		if commitID == "" {
			return nil, nil
		}
		rows, err := q.Query(`SELECT task_id FROM commit_tasks WHERE commit_id=?`, commitID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			if id != "" {
				ids = append(ids, id)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return ids, nil
	}
	return nil, nil
}

// doneGateConflict reports the synthetic "status" conflict when a field3 merge
// turns a non-done local task into done without a verified syncable commit in
// the local DB. Shared by push auto-merge, conflict field_select and rebind
// replay so all merge paths enforce the same cross-device done-gate rule.
func doneGateConflict(tx *sql.Tx, table string, localMap, mergedMap map[string]any) ([]string, error) {
	if table != "tasks" || asString(mergedMap["status"]) != "done" || asString(localMap["status"]) == "done" {
		return nil, nil
	}
	ok, err := taskHasVerifiedCommitTx(tx, asString(mergedMap["id"]))
	if err != nil {
		return nil, err
	}
	if ok {
		return nil, nil
	}
	return []string{"status"}, nil
}

// appendUniqueStrings appends extra entries not already present in list.
func appendUniqueStrings(list []string, extra ...string) []string {
	seen := make(map[string]bool, len(list))
	for _, s := range list {
		seen[s] = true
	}
	for _, s := range extra {
		if s != "" && !seen[s] {
			list = append(list, s)
			seen[s] = true
		}
	}
	return list
}
