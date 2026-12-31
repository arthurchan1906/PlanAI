package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	pmdb "aipmc/db"
	"aipmc/u"
)

// retryOnBusy wraps a function with automatic retry on SQLITE_BUSY errors
// (exponential backoff: 100ms, 200ms, 400ms). 8/25 收敛到 db.RetryBusy（原双份同构实现）。
func retryOnBusy(fn func() error) error {
	return pmdb.RetryBusy(fn)
}

// execBusy 是带 BUSY 重试的 db.Exec 封装（D 线决策 B：retry 全覆盖，
// decision-20260827-144909-c3d06b）。SQLITE_BUSY_RECOVERY(261) busy handler
// 不等待，需调用方重试——store 写操作统一走此入口，避免裸 Exec 并发失败。
func execBusy(db *sql.DB, query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := retryOnBusy(func() error {
		var e error
		res, e = db.Exec(query, args...)
		return e
	})
	return res, err
}

// ============================================================
// Tasks
// ============================================================

type Task struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	Status           string `json:"status"`
	Priority         string `json:"priority"`
	Phase            string `json:"phase"`
	RoadmapID        string `json:"roadmap_id"`
	PlanID           string `json:"plan_id"`
	Acceptance       []any  `json:"acceptance"`
	Progress         int    `json:"progress"`
	RelatedDocs      []any  `json:"related_docs"`
	RelatedDecisions []any  `json:"related_decisions"`
	LastNote         string `json:"last_note"`
	UpdatedAt        string `json:"updated_at"`
	CreatedAt        string `json:"created_at"`
}

func ListTasks(status, planID string) ([]Task, error) {
	return ListTasksFor("", status, planID)
}

// ListTasksFor reads tasks from a specific project's database;
// empty projectPath resolves to the cwd project.
func ListTasksFor(projectPath, status, planID string) ([]Task, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + taskColumns + " FROM tasks"
	var args []any
	var clauses []string
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if planID != "" {
		clauses = append(clauses, "plan_id = ?")
		args = append(args, planID)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY CASE status WHEN 'in_progress' THEN 0 WHEN 'todo' THEN 1 WHEN 'blocked' THEN 2 ELSE 3 END, priority, updated_at DESC"
	return ScanTasks(db.Query(q, args...))
}

func GetTaskSimple(id string) (map[string]any, error) {
	return GetTaskSimpleFor("", id)
}

// GetTaskSimpleFor reads a task from an explicit project. Empty projectPath
// preserves the legacy cwd/PMAI_HOME resolution used by single-project CLI
// callers.
func GetTaskSimpleFor(projectPath, id string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return readTaskSimple(db, id)
}

// Retry the entire transaction, including reads that informed the writes.
// Callbacks must not publish side effects outside tx.
func writeTx(db *sql.DB, fn func(*sql.Tx) error) error {
	txnID := u.Slug("txn")
	return retryOnBusy(func() error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := setSyncTxnID(tx, txnID); err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			return err
		}
		// Reset before commit so later single-statement writes (LogDiscussion
		// etc.) do not inherit this txn_id.
		if err := setSyncTxnID(tx, ""); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// setSyncTxnID records the transaction-group id read by the sync triggers.
// No-op on databases without the M2a sync schema, and when capture is
// disabled (enabled=0) — keeping the deferred read-then-write behavior of
// writeTx untouched until sync is turned on.
func setSyncTxnID(tx *sql.Tx, txnID string) error {
	var enabled int
	err := tx.QueryRow("SELECT enabled FROM _aipmc_sync_state WHERE id = 1").Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return err
	}
	if enabled == 0 {
		return nil
	}
	_, err = tx.Exec("UPDATE _aipmc_sync_state SET txn_id = ? WHERE id = 1", txnID)
	return err
}

// Preserve errors.Is(err, sql.ErrNoRows) without exposing driver text.
type missingTarget struct{ kind, id string }

func (e missingTarget) Error() string { return fmt.Sprintf("%s %q not found", e.kind, e.id) }
func (e missingTarget) Unwrap() error { return sql.ErrNoRows }

type rowQuerier interface{ QueryRow(string, ...any) *sql.Row }

func readTaskSimple(db rowQuerier, id string) (map[string]any, error) {
	task := map[string]any{}
	row := db.QueryRow("SELECT "+taskColumns+" FROM tasks WHERE id = ?", id)
	if err := ScanTaskRow(row, task); err != nil {
		return nil, err
	}
	return task, nil
}

func CreateTask(projectPath string, title, priority, status, phase, planID string, acceptance []string) (map[string]any, error) {
	if planID == "" {
		return nil, fmt.Errorf("task requires --plan-id. Find a plan: aipmc plan list")
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("task")
	now := u.NowISO()
	accJSON := "[]"
	if len(acceptance) > 0 {
		accJSON = u.JsonStr(acceptance)
	}
	var task map[string]any
	err = writeTx(db, func(tx *sql.Tx) error {
		var roadmapID, raw string
		if err := tx.QueryRow("SELECT COALESCE(roadmap_id,''), task_ids_json FROM plans WHERE id=?", planID).Scan(&roadmapID, &raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("plan '%s' not found: task requires a valid plan_id", planID)
			}
			return fmt.Errorf("plan '%s' lookup failed: %w", planID, err)
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			return fmt.Errorf("plan %s task IDs: %w", planID, err)
		}
		_, err := tx.Exec("INSERT INTO tasks (id, title, status, priority, phase, plan_id, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, title, status, priority, phase, planID, accJSON, "[]", "[]", "", u.Today(), roadmapID, now)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(insertEventSQL, u.Slug("evt"), "task_created", "task", id, "New task: "+title, now); err != nil {
			return fmt.Errorf("record task creation: %w", err)
		}
		if _, err = tx.Exec("UPDATE plans SET task_ids_json=?, updated_at=? WHERE id=?", u.JsonStr(append(ids, id)), now, planID); err != nil {
			return fmt.Errorf("link task to plan %s: %w", planID, err)
		}
		task, err = readTaskSimple(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

func UpdateTask(projectPath string, id, status, note string, allowWithoutCommit, appendNote bool) (map[string]any, error) {
	return UpdateTaskWithFields(projectPath, id, status, note, allowWithoutCommit, appendNote, nil)
}

// UpdateTaskWithFields commits a mixed edit and its notes as one operation.
// Status must go through the explicit parameter and the completion checks.
func UpdateTaskWithFields(projectPath, id, status, note string, allowWithoutCommit, appendNote bool, fields map[string]any) (map[string]any, error) {
	if _, ok := fields["status"]; ok {
		return nil, fmt.Errorf("pass status separately")
	}
	parts, values, err := taskAssignments(fields)
	if err != nil {
		return nil, err
	}

	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var task map[string]any
	requested := status
	err = writeTx(db, func(tx *sql.Tx) error {
		existing, err := readTaskSimple(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return missingTarget{"task", id}
		}
		if err != nil {
			return err
		}
		status := requested
		oldStatus, _ := existing["status"].(string)
		if status == "" {
			status = oldStatus
		}
		if status == "done" && oldStatus != "done" && !allowWithoutCommit {
			var count int
			if err := tx.QueryRow(verifiedCountSQL, id).Scan(&count); err != nil {
				return err
			}
			if count > 0 {
				u.LogShared("DONE-GATE", "pass task=%s commits=%d", id[:min(len(id), 12)], count)
			}
			if count == 0 {
				u.LogShared("DONE-GATE", "reject task=%s reason=no_verified_commit", id[:min(len(id), 12)])
				return fmt.Errorf("task cannot be marked done without at least one verified approved commit")
			}
		}
		nextNote, _ := existing["last_note"].(string)
		if note != "" {
			if appendNote && nextNote != "" {
				nextNote = strings.TrimRight(nextNote, "\n") + "\n\n" + note
			} else {
				nextNote = note
			}
		}

		set := append(parts, "status = ?", "last_note = ?", "updated_at = ?")
		args := append(values, status, nextNote, u.Today(), id)
		if _, err := tx.Exec("UPDATE tasks SET "+strings.Join(set, ", ")+" WHERE id = ?", args...); err != nil {
			return fmt.Errorf("update tasks %s: %w", id, err)
		}
		if status == "done" {
			if _, err := tx.Exec(processEventSQL, "task_stale_file", id); err != nil {
				return err
			}
		}
		addNote := func(content, mode string) error {
			_, err := tx.Exec("INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES (?, ?, ?, ?, ?)", u.Slug("task-note"), id, content, mode, u.NowISO())
			return err
		}
		if status != oldStatus {
			if err := addNote(fmt.Sprintf("Status changed from %s to %s", oldStatus, status), "system"); err != nil {
				return err
			}
		}
		if note != "" {
			mode := "replace"
			if appendNote {
				mode = "append"
			}
			if err := addNote(note, mode); err != nil {
				return err
			}
		}
		task, err = readTaskSimple(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

// UpdateTaskFields 更新 task 的可编辑字段（title/priority/phase）。
// 反馈 #47：aipm_update_task 声明了 title/priority/phase，但 handler 只读
// status/note，这些字段被静默丢弃却仍回 ✅。这里以显式白名单承接字段写入；
// 未知 key 直接报错（而非静默跳过），避免再次出现「调用成功但没改」。
func UpdateTaskFields(id string, payload map[string]any) (map[string]any, error) {
	return UpdateTaskFieldsFor("", id, payload)
}

// UpdateTaskFieldsFor applies the non-status task edits to an explicit
// project. Status changes are intentionally rejected here: they must pass
// through UpdateTask/UpdateTaskWithFields so the done-gate cannot be bypassed.
func UpdateTaskFieldsFor(projectPath, id string, payload map[string]any) (map[string]any, error) {
	if _, ok := payload["status"]; ok {
		return nil, fmt.Errorf("status must be updated through UpdateTask so the done-gate runs")
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts, args, err := taskAssignments(payload)
	if err != nil {
		return nil, err
	}
	if len(setParts) == 0 {
		return nil, fmt.Errorf("至少需要提供一个要更新的字段（title/priority/phase）")
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.Today())
	args = append(args, id)
	res, err := execBusy(db, fmt.Sprintf("UPDATE tasks SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, missingTarget{"task", id}
	}
	return GetTaskSimpleFor(projectPath, id)
}

func taskAssignments(payload map[string]any) ([]string, []any, error) {
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	setParts := []string{}
	args := []any{}
	for _, k := range keys {
		if !taskEditableFields[k] {
			return nil, nil, fmt.Errorf("不支持的 task 字段: %s（可改 title/priority/phase）", k)
		}
		setParts = append(setParts, k+" = ?")
		args = append(args, payload[k])
	}
	return setParts, args, nil
}

// taskEditableFields 是 UpdateTaskFields 的白名单——字段名直接进 SQL 列名，
// 因此必须闭集校验。
var taskEditableFields = map[string]bool{
	"title": true, "priority": true, "phase": true,
}

func AppendTaskNote(projectPath string, taskID, content string) (map[string]any, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, fmt.Errorf("note content cannot be empty")
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	noteID := u.Slug("task-note")
	if err := writeTx(db, func(tx *sql.Tx) error {
		result, err := tx.Exec(`UPDATE tasks SET last_note = CASE WHEN last_note = '' THEN ?
			ELSE rtrim(last_note, char(10)) || char(10) || char(10) || ? END, updated_at = ? WHERE id = ?`,
			content, content, u.Today(), taskID)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected == 0 {
			return sql.ErrNoRows
		}
		if _, err := tx.Exec("INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES (?, ?, ?, ?, ?)", noteID, taskID, content, "append", u.NowISO()); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return appendedTaskNoteReceipt(projectPath, taskID, noteID), nil
}

func appendedTaskNoteReceipt(projectPath, taskID, noteID string) map[string]any {
	task, err := getTaskWithRetry(projectPath, taskID)
	if err != nil {
		u.LogShared("TASK", "note committed; details unavailable task=%s note=%s err=%v", taskID, noteID, err)
		task = map[string]any{"id": taskID, "detail_status": "unavailable"}
	}
	task["note_id"] = noteID
	task["note_saved"] = true
	return task
}

func ListTaskNotes(taskID string, limit int) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return listTaskNotes(db, taskID, limit)
}

func listTaskNotes(db *sql.DB, taskID string, limit int) ([]map[string]any, error) {
	rows, err := db.Query("SELECT id, task_id, content, mode, created_at FROM task_notes WHERE task_id = ? ORDER BY created_at DESC, id DESC LIMIT ?", taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []map[string]any
	for rows.Next() {
		var id, tid, content, mode, createdAt string
		if err := rows.Scan(&id, &tid, &content, &mode, &createdAt); err != nil {
			return nil, err
		}
		notes = append(notes, map[string]any{"id": id, "task_id": tid, "content": content, "mode": mode, "created_at": createdAt})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if notes == nil {
		notes = []map[string]any{}
	}
	return notes, nil
}

func PlanTask(taskID string, steps []string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	items := make([]map[string]any, len(steps))
	for i, s := range steps {
		items[i] = map[string]any{"text": s, "done": false}
	}
	if _, err := execBusy(db, "UPDATE tasks SET acceptance_json = ?, updated_at = ? WHERE id = ?", u.JsonStr(items), u.Today(), taskID); err != nil {
		return nil, err
	}
	return GetTaskSimple(taskID)
}

func UpdateTaskCheckpoint(taskID string, index int, done bool) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	row := db.QueryRow("SELECT "+taskColumns+" FROM tasks WHERE id = ?", taskID)
	existing := map[string]any{}
	if err := ScanTaskRow(row, existing); err != nil {
		return nil, err
	}
	var acc []map[string]any
	accJSON, _ := existing["acceptance_json"].(string)
	json.Unmarshal([]byte(accJSON), &acc)
	if index < 0 || index >= len(acc) {
		return nil, fmt.Errorf("checkpoint index %d out of range", index)
	}
	if acc[index] == nil {
		acc[index] = map[string]any{}
	}
	acc[index]["done"] = done
	if _, err := execBusy(db, "UPDATE tasks SET acceptance_json = ?, updated_at = ? WHERE id = ?", u.JsonStr(acc), u.Today(), taskID); err != nil {
		return nil, err
	}
	return GetTaskSimple(taskID)
}

// ============================================================
// Commits
// ============================================================

type commitQueryer interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// canonicalCommitIDForHash asks SQLite for json_array(commit_hash) so the
// canonical id is byte-identical to the sync record key (M3 scheme A).
func canonicalCommitIDForHash(q commitQueryer, commitHash string) (string, error) {
	key, err := pmdb.CommitRecordKey(q, commitHash)
	if err != nil {
		return "", err
	}
	return pmdb.CanonicalCommitID(key), nil
}

// commitTaskIDs returns every task associated with a commit, deterministic
// (oldest relation first). commit_tasks is the source of truth; legacy
// commits.task_id is used only as a compatibility fallback when the relation
// row has not been backfilled.
func commitTaskIDs(q commitQueryer, commitID string) ([]string, error) {
	rows, err := q.Query(`SELECT task_id FROM commit_tasks WHERE commit_id=? ORDER BY created_at, task_id`, commitID)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, err
		}
		if tid != "" {
			ids = append(ids, tid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		var legacy string
		if err := q.QueryRow(`SELECT COALESCE(task_id,'') FROM commits WHERE id=?`, commitID).Scan(&legacy); err == nil && legacy != "" {
			ids = []string{legacy}
		}
	}
	return ids, nil
}

func enrichCommitTaskLinks(q commitQueryer, commits []map[string]any) error {
	for _, c := range commits {
		id, _ := c["id"].(string)
		if id == "" {
			continue
		}
		ids, err := commitTaskIDs(q, id)
		if err != nil {
			return err
		}
		c["task_ids"] = ids
		if len(ids) > 0 {
			c["task_id"] = ids[0]
		}
	}
	return nil
}

func linkCommitTaskTx(tx *sql.Tx, commitID, taskID, createdAt string) (bool, error) {
	if commitID == "" || taskID == "" {
		return false, nil
	}
	res, err := tx.Exec(`INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, ?, ?)
 ON CONFLICT(commit_id, task_id) DO NOTHING`, commitID, taskID, createdAt)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		// Keep commits.task_id as a display-only legacy mirror for the first
		// relation. Queries and sync semantics use commit_tasks exclusively.
		if _, err := tx.Exec(`UPDATE commits SET task_id=?
 WHERE id=? AND (task_id IS NULL OR task_id='')`, taskID, commitID); err != nil {
			return false, err
		}
	}
	return n > 0, nil
}

func findExistingCommitByHashQ(q commitQueryer, commitHash string) string {
	if commitHash == "" {
		return ""
	}
	var existingID string
	if err := q.QueryRow(`SELECT id FROM commits WHERE commit_hash=? LIMIT 1`, commitHash).Scan(&existingID); err == nil {
		return existingID
	}
	// Legacy short/full prefix compatibility. Empty stored hashes are excluded
	// so they never match every row.
	_ = q.QueryRow(`SELECT id FROM commits WHERE commit_hash IS NOT NULL AND commit_hash <> ''
 AND (? LIKE commit_hash || '%' OR commit_hash LIKE ? || '%') LIMIT 1`, commitHash, commitHash).Scan(&existingID)
	return existingID
}

// ensureCanonicalExistingCommit upgrades a legacy non-canonical row on the
// rare path where a client already at schema v13 still holds a pre-M3 commit
// id. The migration is idempotent and will rewrite all references too.
func ensureCanonicalExistingCommit(db *sql.DB, projectPath, commitHash, existingID string) (string, error) {
	if existingID == "" {
		return "", nil
	}
	want, err := canonicalCommitIDForHash(db, commitHash)
	if err != nil {
		return existingID, nil
	}
	if existingID == want {
		return existingID, nil
	}
	if _, err := pmdb.MigrateCommitCanonicalIDs(db, projectPath); err != nil {
		return "", err
	}
	if _, err := pmdb.MigrateLinkCanonicalIDs(db); err != nil {
		return "", err
	}
	if id := findExistingCommitByHashQ(db, commitHash); id != "" {
		if id != want {
			if err := pmdb.RekeyCommitID(db, id, commitHash); err != nil {
				return "", err
			}
			return want, nil
		}
		return id, nil
	}
	if existingID != want {
		if err := pmdb.RekeyCommitID(db, existingID, commitHash); err != nil {
			return "", err
		}
		return want, nil
	}
	return existingID, nil
}

func ListCommits(status, taskID, decisionID, since string, limit int) ([]map[string]any, error) {
	return ListCommitsFor("", status, taskID, decisionID, since, limit)
}

// ListCommitsFor reads commits from a specific project's database;
// empty projectPath resolves to the cwd project.
func ListCommitsFor(projectPath, status, taskID, decisionID, since string, limit int) ([]map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + commitColumns + " FROM commits"
	var args []any
	var clauses []string
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if taskID != "" {
		clauses = append(clauses, `(EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=commits.id AND ct.task_id=?)
   OR (commits.task_id = ? AND NOT EXISTS (SELECT 1 FROM commit_tasks ct0 WHERE ct0.commit_id=commits.id)))`)
		args = append(args, taskID, taskID)
	}
	if decisionID != "" {
		clauses = append(clauses, "decision_id = ?")
		args = append(args, decisionID)
	}
	if since != "" {
		if since == "today" {
			since = u.Today()
		}
		clauses = append(clauses, "created_at >= ?")
		args = append(args, since)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC, id DESC"
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commits, err := ScanCommitRows(rows)
	if err != nil {
		return nil, err
	}
	if err := enrichCommitTaskLinks(db, commits); err != nil {
		return nil, err
	}
	return commits, nil
}

func ListCommitsByTask(taskID string) ([]map[string]any, error) {
	return ListCommits("", taskID, "", "", 0)
}

// ListCommitsWithOffset extends ListCommits with offset for pagination.
func ListCommitsWithOffset(status, taskID, decisionID, since string, limit, offset int) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + commitColumns + " FROM commits"
	var args []any
	var clauses []string
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if taskID != "" {
		clauses = append(clauses, `(EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=commits.id AND ct.task_id=?)
   OR (commits.task_id = ? AND NOT EXISTS (SELECT 1 FROM commit_tasks ct0 WHERE ct0.commit_id=commits.id)))`)
		args = append(args, taskID, taskID)
	}
	if decisionID != "" {
		clauses = append(clauses, "decision_id = ?")
		args = append(args, decisionID)
	}
	if since != "" {
		if since == "today" {
			since = u.Today()
		}
		clauses = append(clauses, "created_at >= ?")
		args = append(args, since)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC, id DESC"
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	if offset > 0 {
		q += " OFFSET ?"
		args = append(args, offset)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commits, err := ScanCommitRows(rows)
	if err != nil {
		return nil, err
	}
	if err := enrichCommitTaskLinks(db, commits); err != nil {
		return nil, err
	}
	return commits, nil
}

// ListOrphanCommits returns commits that have no task_id (orphan commits).
func ListOrphanCommits(limit, offset int) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if limit <= 0 {
		limit = 50
	}
	q := "SELECT " + commitColumns + " FROM commits WHERE NOT EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=commits.id) AND (task_id IS NULL OR task_id = '') ORDER BY created_at DESC, id DESC LIMIT ?"
	args := []any{limit}
	if offset > 0 {
		q += " OFFSET ?"
		args = append(args, offset)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commits, err := ScanCommitRows(rows)
	if err != nil {
		return nil, err
	}
	if err := enrichCommitTaskLinks(db, commits); err != nil {
		return nil, err
	}
	return commits, nil
}

func GetCommit(id string) (map[string]any, error) {
	return GetCommitFor("", id)
}

// GetCommitFor reads a commit from a specific project's database;
// empty projectPath resolves to the cwd project.
func GetCommitFor(projectPath, id string) (map[string]any, error) {
	var c map[string]any
	err := retryOnBusy(func() error {
		var e error
		c, e = getCommitFor(projectPath, id)
		return e
	})
	return c, err
}

func getCommitFor(projectPath, id string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// 归一化查询键：允许按 PM commit id、完整 git SHA、或短 SHA 前缀查询。
	// 8/28 mcp_error 复盘：agent 从 git log 拿到短 SHA（如 e65ca3c）直接调
	// aipm_get_commit 时按 id 查不到（commits.id 是 PM id，commit_hash 存完整
	// git SHA）——归一化为 commit_hash 完整 SHA 后按 id OR hash 命中。
	lookup, err := resolveCommitLookupID(db, id)
	if err != nil {
		return nil, err
	}
	c := map[string]any{}
	row := db.QueryRow("SELECT "+commitColumns+" FROM commits WHERE id = ? OR commit_hash = ?", lookup, lookup)
	if err := ScanCommitRow(row, c); err != nil {
		return nil, err
	}
	if err := enrichCommitTaskLinks(db, []map[string]any{c}); err != nil {
		return nil, err
	}
	if tid, _ := c["task_id"].(string); tid != "" {
		var id2, title, status, priority, phase string
		if err := db.QueryRow("SELECT id, title, status, priority, phase FROM tasks WHERE id = ?", tid).Scan(&id2, &title, &status, &priority, &phase); err == nil {
			c["linked_task"] = map[string]any{"id": id2, "title": title, "status": status, "priority": priority, "phase": phase}
		}
	}
	if did, _ := c["decision_id"].(string); did != "" {
		var id2, title, status, date string
		if err := db.QueryRow("SELECT id, title, status, date FROM decisions WHERE id = ?", did).Scan(&id2, &title, &status, &date); err == nil {
			c["linked_decision"] = map[string]any{"id": id2, "title": title, "status": status, "date": date}
		}
	}
	return c, nil
}

// resolveCommitLookupID 将调用方传入的 commit id 归一化为可查询键。
// - 带 `commit-` 前缀的 PM id → 原样返回（按 id 精确查）。
// - 完整/短 git SHA（十六进制）→ 按 commit_hash 前缀匹配到唯一行的完整 SHA 返回。
// - 均不匹配 → 返回原 id（最终 WHERE 查询自然 no rows，语义正确）。
// 空 id 直接返回（防御：清空 commit_hash 行不参与 LIKE '%' 全表匹配）。
func resolveCommitLookupID(db *sql.DB, id string) (string, error) {
	if id == "" || strings.HasPrefix(strings.ToLower(id), "commit-") {
		return id, nil
	}
	var hash string
	err := db.QueryRow(
		"SELECT commit_hash FROM commits WHERE commit_hash IS NOT NULL AND commit_hash != '' AND commit_hash LIKE ? || '%' ORDER BY created_at DESC LIMIT 1",
		id,
	).Scan(&hash)
	if err == nil {
		return hash, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return "", err
}

// validCommitHash 报告 commitHash 是否为形如 git 对象 hash 的十六进制串。
// 兼容历史短 hash（≥4 位），一次性封死 "HEAD"、"$(cmd)"、空串、非十六进制等脏数据入口。
func validCommitHash(h string) bool {
	n := len(h)
	if n < 4 || n > 64 {
		return false
	}
	for i := 0; i < n; i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// canonicalCommitHash 把提交引用规范化成仓库内的完整 SHA（反馈 #40）。
//
// 背景：record_commit 此前只校验「是不是 hex」，不校验「仓库里有没有这个
// 对象」。EncryptDrive 实测 eb251bc06233b5b4c4b8b6ba4aa0f1c6f7e7b0f4 就是
// 一条被写入账本、但 `git cat-file` 找不到的提交（与真实提交共享前 12 位）。
// 后果有两层：① hash 去重匹配不上 hook 记的那条 → 同一提交落下两条记录，
// 简报把同一条标题报两遍 orphan；② 账本里多了一笔不存在的提交——正是
// C3 同族的「假绿灯」，只不过这次假的是记录本身。
//
// 判定（不阻断非 git 场景）：
//   - 不在 git 仓库内 / git 不可用 → 原样返回，保持旧行为
//   - 仓库内可解析 → 返回完整 SHA（短前缀也规范化，去重因此能命中 hook 行）
//   - 仓库内不存在 / 前缀有歧义 → 报错并给出取真实 hash 的方式
func canonicalCommitHash(projectPath, ref string) (string, error) {
	return pmdb.CanonicalCommitHash(projectPath, ref)
}

func CreateCommit(projectPath string, title, summary, evidenceSummary, reviewNotes, branch, commitHash, taskID, decisionID, status, testStatus, reviewStatus string, files []string) (map[string]any, error) {
	if commitHash == "" {
		return nil, fmt.Errorf("commit requires commit_hash — run `git rev-parse HEAD` and pass the full SHA")
	}
	if !validCommitHash(commitHash) {
		return nil, fmt.Errorf("invalid commit_hash %q: must be 4-64 lowercase hex (git object hash)", commitHash)
	}
	if canonical, cerr := canonicalCommitHash(projectPath, commitHash); cerr != nil {
		return nil, cerr
	} else {
		commitHash = canonical
	}
	if taskID == "" {
		return nil, fmt.Errorf("commit requires --task-id (or --task-ids for multi-task). Find a task: aipmc task list --status in_progress")
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer refreshCommitSearch(db)
	var _x int
	if err := db.QueryRow("SELECT 1 FROM tasks WHERE id = ?", taskID).Scan(&_x); err != nil {
		return nil, fmt.Errorf("task not found: %s", taskID)
	}
	now := u.NowISO()
	filesJSON := "[]"
	if len(files) > 0 {
		filesJSON = u.JsonStr(files)
	}
	// Dedup by normalized hash: one commits row per commit_hash, with any
	// number of task bindings in commit_tasks (M3 scheme A).
	if existingID := findExistingCommitByHashQ(db, commitHash); existingID != "" {
		existingID, err = ensureCanonicalExistingCommit(db, projectPath, commitHash, existingID)
		if err != nil {
			return nil, err
		}
		err = writeTx(db, func(tx *sql.Tx) error {
			var curTitle, curFiles, curHash string
			if err := tx.QueryRow(`SELECT COALESCE(title,''), COALESCE(files_json,''), COALESCE(commit_hash,'') FROM commits WHERE id=?`, existingID).
				Scan(&curTitle, &curFiles, &curHash); err != nil {
				return err
			}
			setParts := []string{}
			args := []any{}
			if curHash != commitHash && commitHash != "" {
				setParts = append(setParts, "commit_hash=?")
				args = append(args, commitHash)
			}
			if strings.TrimSpace(curTitle) == "" && strings.TrimSpace(title) != "" {
				setParts = append(setParts, "title=?")
				args = append(args, title)
			}
			if (curFiles == "" || curFiles == "[]" || curFiles == "null") && len(files) > 0 {
				setParts = append(setParts, "files_json=?")
				args = append(args, filesJSON)
			}
			if len(setParts) > 0 {
				setParts = append(setParts, "updated_at=?")
				args = append(args, now, existingID)
				if _, err := tx.Exec("UPDATE commits SET "+strings.Join(setParts, ", ")+" WHERE id=?", args...); err != nil {
					return err
				}
			}
			if _, err := linkCommitTaskTx(tx, existingID, taskID, now); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("merge existing commit %s: %w", existingID, err)
		}
		u.LogShared("MCP", "tool=aipm_record_commit status=dedup id=%s task=%s", existingID, taskID)
		markEventProcessed(db, "commit_orphan", existingID)
		return GetCommitFor(projectPath, existingID)
	}
	id, err := canonicalCommitIDForHash(db, commitHash)
	if err != nil {
		return nil, err
	}
	err = writeTx(db, func(tx *sql.Tx) error {
		if _, derr := tx.Exec("INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, title, summary, evidenceSummary, reviewNotes, branch, commitHash, taskID, decisionID, status, testStatus, reviewStatus, filesJSON, now, now); derr != nil {
			return derr
		}
		_, derr := linkCommitTaskTx(tx, id, taskID, now)
		return derr
	})
	if err != nil {
		return nil, err
	}
	if taskID != "" {
		// 2.3: a commit recorded with a task resolves any prior orphan event.
		markEventProcessed(db, "commit_orphan", id)
	}
	return GetCommitFor(projectPath, id)
}

// Refresh after the source transaction commits. Search retries any pending
// entries if the index is temporarily unavailable.
func refreshCommitSearch(db *sql.DB) {
	if err := pmdb.SyncPendingCommitSearch(db); err != nil {
		u.LogShared("FTS5", "commit sync pending err=%v", err)
	}
}

// BatchCreateCommits creates multiple commits in a single transaction.
// Uses "best-effort" strategy: individual failures do not block the batch.
type BatchCommitItem struct {
	Title      string   `json:"title"`
	CommitHash string   `json:"commit_hash"`
	Files      []string `json:"files"`
	Summary    string   `json:"summary"`
}

type BatchRecordResult struct {
	Total   int               `json:"total"`
	Success int               `json:"success"`
	Failed  int               `json:"failed"`
	Details []BatchRecordItem `json:"details"`
}

type BatchRecordItem struct {
	Index   int    `json:"index"`
	Success bool   `json:"success"`
	ID      string `json:"id,omitempty"`
	Error   string `json:"error,omitempty"`
}

func BatchCreateCommits(projectPath, taskID, branch, status, testStatus, reviewStatus string, items []BatchCommitItem) (*BatchRecordResult, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer refreshCommitSearch(db)

	// Validate task exists
	var _x int
	if err := db.QueryRow("SELECT 1 FROM tasks WHERE id = ?", taskID).Scan(&_x); err != nil {
		return nil, fmt.Errorf("task not found: %s", taskID)
	}
	result := &BatchRecordResult{Total: len(items), Details: make([]BatchRecordItem, len(items))}
	// Validate/canonicalize up front and upgrade any matched legacy row via
	// ensureCanonicalExistingCommit outside the write transaction. This keeps
	// the hot path light: no full-table migration when no legacy row matches.
	canonicalHashes := make([]string, len(items))
	for i, item := range items {
		if item.CommitHash == "" {
			result.Failed++
			result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: "commit requires commit_hash — run `git rev-parse HEAD` and pass the full SHA"}
			continue
		}
		if !validCommitHash(item.CommitHash) {
			result.Failed++
			result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: fmt.Sprintf("invalid commit_hash %q: must be 4-64 lowercase hex (git object hash)", item.CommitHash)}
			continue
		}
		commitHash, cerr := canonicalCommitHash(projectPath, item.CommitHash)
		if cerr != nil {
			result.Failed++
			result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: cerr.Error()}
			continue
		}
		if !validCommitHash(commitHash) {
			result.Failed++
			result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: fmt.Sprintf("invalid commit_hash %q: must be 4-64 lowercase hex (git object hash)", commitHash)}
			continue
		}
		canonicalHashes[i] = commitHash
		if existingID := findExistingCommitByHashQ(db, commitHash); existingID != "" {
			if _, uerr := ensureCanonicalExistingCommit(db, projectPath, commitHash, existingID); uerr != nil {
				return nil, fmt.Errorf("canonicalize existing commit %s: %w", existingID, uerr)
			}
		}
	}

	preFailed := result.Failed
	attemptSuccess, attemptFailed := 0, 0
	err = writeTx(db, func(tx *sql.Tx) error {
		attemptSuccess, attemptFailed = 0, 0
		now := u.NowISO()
		for i, item := range items {
			commitHash := canonicalHashes[i]
			if commitHash == "" {
				continue
			}
			// Dedup: same hash may already exist (hook/GITSYNC task-less
			// row) — add a commit_tasks relation and backfill gaps instead of
			// inserting a duplicate commits row.
			if existingID := findExistingCommitByHashQ(tx, commitHash); existingID != "" {
				upd := []string{}
				args := []any{}
				var curTitle, curFiles, curHash string
				tx.QueryRow("SELECT COALESCE(title,''), COALESCE(files_json,''), COALESCE(commit_hash,'') FROM commits WHERE id = ?", existingID).Scan(&curTitle, &curFiles, &curHash)
				if curHash != commitHash && commitHash != "" {
					upd = append(upd, "commit_hash = ?")
					args = append(args, commitHash)
				}
				if curTitle == "" && item.Title != "" {
					upd = append(upd, "title = ?")
					args = append(args, item.Title)
				}
				if (curFiles == "" || curFiles == "[]" || curFiles == "null") && len(item.Files) > 0 {
					upd = append(upd, "files_json = ?")
					args = append(args, u.JsonStr(item.Files))
				}
				if len(upd) > 0 {
					args = append(args, now, existingID)
					if _, uerr := tx.Exec("UPDATE commits SET "+strings.Join(upd, ", ")+", updated_at = ? WHERE id = ?", args...); uerr != nil {
						attemptFailed++
						result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: uerr.Error()}
						continue
					}
				}
				if _, lerr := linkCommitTaskTx(tx, existingID, taskID, now); lerr != nil {
					attemptFailed++
					result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: lerr.Error()}
					continue
				}
				u.LogShared("MCP", "tool=aipm_record_commits status=dedup id=%s task=%s", existingID, taskID)
				attemptSuccess++
				result.Details[i] = BatchRecordItem{Index: i, Success: true, ID: existingID}
				continue
			}
			id, ierr := canonicalCommitIDForHash(tx, commitHash)
			if ierr != nil {
				attemptFailed++
				result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: ierr.Error()}
				continue
			}
			filesJSON := "[]"
			if len(item.Files) > 0 {
				filesJSON = u.JsonStr(item.Files)
			}
			if _, ierr := tx.Exec("INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
				id, item.Title, item.Summary, "", "", branch, commitHash, taskID, "", status, testStatus, reviewStatus, filesJSON, now, now); ierr != nil {
				attemptFailed++
				result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: ierr.Error()}
				continue
			}
			if _, lerr := linkCommitTaskTx(tx, id, taskID, now); lerr != nil {
				attemptFailed++
				result.Details[i] = BatchRecordItem{Index: i, Success: false, Error: lerr.Error()}
				continue
			}
			attemptSuccess++
			result.Details[i] = BatchRecordItem{Index: i, Success: true, ID: id}
		}
		return nil
	})
	if err == nil {
		result.Success += attemptSuccess
		result.Failed = preFailed + attemptFailed
	}
	if err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}
	return result, nil
}

// StoreGitCommit creates or updates a commit entry from git data.
// Unlike CreateCommit, it does not require a task_id — suitable for
// git-log-synced commits that haven't been task-associated yet.
func StoreGitCommit(projectPath, title, commitHash, date string, files []string) (map[string]any, error) {
	if !validCommitHash(commitHash) {
		return nil, fmt.Errorf("invalid commit_hash %q: must be 4-64 lowercase hex (git object hash)", commitHash)
	}
	if canonical, cerr := canonicalCommitHash(projectPath, commitHash); cerr != nil {
		return nil, cerr
	} else {
		commitHash = canonical
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer refreshCommitSearch(db)

	// Check if commit_hash already exists. Empty/NULL hashes (e.g. commits
	// recorded via MCP without --commit-hash) must NOT match here — a bare
	// `? LIKE commit_hash || '%'` turns `'' || '%'` into `'%'`, which matches
	// every row, silently merging new hook-recorded commits into old rows
	// (data loss: hook reported success but no row was created).
	existingID := findExistingCommitByHash(db, commitHash)
	if existingID != "" {
		var cerr error
		existingID, cerr = ensureCanonicalExistingCommit(db, projectPath, commitHash, existingID)
		if cerr != nil {
			return nil, cerr
		}
	}

	filesJSON := "[]"
	if len(files) > 0 {
		filesJSON = u.JsonStr(files)
	}

	if existingID != "" {
		// Update existing — backfill files if empty and normalize the stored hash.
		var existingFiles, existingHash string
		db.QueryRow("SELECT COALESCE(files_json,''), COALESCE(commit_hash,'') FROM commits WHERE id = ?", existingID).Scan(&existingFiles, &existingHash)
		if existingFiles == "" || existingFiles == "[]" || existingFiles == "null" || (existingHash != "" && existingHash != commitHash) {
			if _, err := execBusy(db, "UPDATE commits SET files_json = CASE WHEN files_json IS NULL OR files_json IN ('','[]','null') THEN ? ELSE files_json END, commit_hash = ?, updated_at = ? WHERE id = ?",
				filesJSON, commitHash, u.NowISO(), existingID); err != nil {
				return nil, err
			}
		}
		return GetCommitFor(projectPath, existingID)
	}

	// Insert new
	id, err := canonicalCommitIDForHash(db, commitHash)
	if err != nil {
		return nil, err
	}
	now := u.NowISO()
	_, err = execBusy(db, "INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		id, title, "", "", "", "", commitHash, "", "", "committed", "auto", "auto", filesJSON, date, now)
	if err != nil {
		return nil, err
	}
	return GetCommitFor(projectPath, id)
}

// findExistingCommitByHash returns the id of a commit whose stored hash is a
// prefix of commitHash. Empty/NULL stored hashes never match: `” || '%'`
// would otherwise match every row and swallow new commits into old rows.
func findExistingCommitByHash(db *sql.DB, commitHash string) string {
	return findExistingCommitByHashQ(db, commitHash)
}

// countVerifiedCommits counts commits satisfying the done-gate: linked to the
// task, committed/merged, approved, tested, AND carrying a real *syncable*
// full git hash (40/64 lowercase hex, same predicate as the sync filter —
// see db.VerifiedCommitWhere). Empty hashes cannot be traced to a git object;
// short/non-hex hashes never sync, so accepting them would mark a task done
// locally and propagate status=done to peers with no evidence there.
const verifiedCountSQL = `SELECT COUNT(DISTINCT c.id) FROM commits c
 JOIN commit_tasks ct ON ct.commit_id = c.id
 WHERE ct.task_id = ?
   AND ` + pmdb.VerifiedCommitWhere

func countVerifiedCommits(db *sql.DB, taskID string) int {
	var count int
	db.QueryRow(verifiedCountSQL, taskID).Scan(&count)
	return count
}

func UpdateCommit(id string, payload map[string]any) (map[string]any, error) {
	return UpdateCommitFor("", id, payload)
}

// UpdateCommitFor updates a commit in a specific project's database;
// empty projectPath resolves to the cwd project.
func UpdateCommitFor(projectPath, id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer refreshCommitSearch(db)
	// 8/31 修复：aipm_update_commit 用短 SHA/短 commit 前缀时按 id 查不到报
	// "sql: no rows"——与 get_commit 一致，先归一化（短 SHA → 完整 commit_hash），
	// 再按 id OR commit_hash 命中，取回真实 PM id 以定位待更新行。
	lookup, err := resolveCommitLookupID(db, id)
	if err != nil {
		return nil, err
	}
	row := db.QueryRow("SELECT "+commitColumns+" FROM commits WHERE id = ? OR commit_hash = ?", lookup, lookup)
	existing := map[string]any{}
	if err := ScanCommitRow(row, existing); err != nil {
		return nil, err
	}
	existingID, _ := existing["id"].(string)
	if existingID == "" {
		existingID = id
	}
	taskIDValue, taskIDProvided := payload["task_id"].(string)
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		// 完整性收口：UpdateCommitFor 通用写路径也接受 commit_hash，
		// 非空则校验格式，封死把脏 hash 写回。
		if col == "commit_hash" {
			if s, ok := v.(string); ok && s != "" {
				if !validCommitHash(s) {
					return nil, fmt.Errorf("invalid commit_hash %q: must be 4-64 lowercase hex (git object hash)", s)
				}
				if canonical, cerr := canonicalCommitHash(projectPath, s); cerr != nil {
					return nil, cerr
				} else {
					v = canonical
					// M3: commit id is derived from commit_hash. A hash
					// correction that yields a different canonical id must
					// rekey the row and all references, never leave a
					// "full hash + legacy id" poison row.
					want, werr := canonicalCommitIDForHash(db, canonical)
					if werr != nil {
						return nil, werr
					}
					if want != existingID {
						if rerr := pmdb.RekeyCommitID(db, existingID, canonical); rerr != nil {
							return nil, rerr
						}
						existingID = want
						existing["id"] = want
					}
				}
			} else {
				// Clearing commit_hash (empty string / null) on a commit that is
				// already part of sync state would silently stop capture (the
				// commit triggers filter on new.commit_hash) and leave the
				// server/peers on the old hash. Refuse for synced rows; keep
				// allowing it for purely local dirty rows.
				if synced, serr := pmdb.CommitHasSyncState(db, existingID); serr != nil {
					return nil, serr
				} else if synced {
					return nil, fmt.Errorf("commit %s is already part of sync state; clearing commit_hash is not supported (create a new commit record instead)", existingID)
				}
			}
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 && !taskIDProvided {
		_ = enrichCommitTaskLinks(db, []map[string]any{existing})
		return existing, nil
	}
	now := u.NowISO()
	if !taskIDProvided || taskIDValue != "" || len(setParts) > 0 {
		setParts = append(setParts, "updated_at = ?")
		args = append(args, now)
	}
	err = writeTx(db, func(tx *sql.Tx) error {
		if len(setParts) > 0 {
			txArgs := append(append([]any{}, args...), existingID)
			if _, err := tx.Exec(fmt.Sprintf("UPDATE commits SET %s WHERE id = ?", strings.Join(setParts, ", ")), txArgs...); err != nil {
				return err
			}
		}
		if taskIDProvided {
			// aipm_update_commit task_id = explicit reassignment. commit_tasks
			// is authoritative; commits.task_id is kept as a legacy mirror.
			if _, err := tx.Exec("DELETE FROM commit_tasks WHERE commit_id=?", existingID); err != nil {
				return err
			}
			if taskIDValue != "" {
				if _, err := tx.Exec("INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, ?, ?) ON CONFLICT(commit_id, task_id) DO NOTHING",
					existingID, taskIDValue, now); err != nil {
					return err
				}
			}
			if _, err := tx.Exec("UPDATE commits SET task_id=?, updated_at=? WHERE id=?", taskIDValue, now, existingID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if taskIDProvided && taskIDValue != "" {
		// 2.3: binding an orphan commit to a task resolves its orphan event.
		markEventProcessed(db, "commit_orphan", existingID)
	}
	return GetCommitFor(projectPath, existingID)
}

// Backfill outcome codes for BackfillCommitTask.
const (
	BackfillNoop   = iota // already bound to taskID, nothing missing
	BackfillSynced        // already bound; empty title/files backfilled
	BackfillBound         // task_id was empty; now bound (orphan resolved)
)

// ErrCommitTaskConflict is returned when the commit is already bound to a
// different task than the incoming one.
var ErrCommitTaskConflict = errors.New("commit already bound to a different task")

// BackfillCommitTask binds task_id onto a commit recorded without one
// (typically by the git hook, which has no task context), and backfills
// title/files when empty. Idempotent: safe to call after every hook record.
// Binding resolves the commit's orphan event. projectPath overrides CWD for
// multi-project databases.
func BackfillCommitTask(projectPath, id, taskID, title string, files []string) (int, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return BackfillNoop, err
	}
	defer db.Close()
	defer refreshCommitSearch(db)

	return backfillCommitTask(projectPath, db, id, taskID, title, files, false)
}

// AttachCommitTask adds taskID to commit_tasks even when the commit already
// has another task relation. Explicit record_commit/record_commits calls use
// this (multi-task references are a legitimate many-to-many association).
func AttachCommitTask(projectPath, id, taskID, title string, files []string) (int, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return BackfillNoop, err
	}
	defer db.Close()
	defer refreshCommitSearch(db)
	return backfillCommitTask(projectPath, db, id, taskID, title, files, true)
}

func backfillCommitTask(projectPath string, db *sql.DB, id, taskID, title string, files []string, allowAdd bool) (int, error) {
	outcome := BackfillNoop
	err := writeTx(db, func(tx *sql.Tx) error {
		var existingTitle, existingFiles, legacyTask string
		if err := tx.QueryRow("SELECT COALESCE(title,''), COALESCE(files_json,''), COALESCE(task_id,'') FROM commits WHERE id = ?", id).
			Scan(&existingTitle, &existingFiles, &legacyTask); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT task_id FROM commit_tasks WHERE commit_id=? ORDER BY created_at, task_id", id)
		if err != nil {
			return err
		}
		var relations []string
		for rows.Next() {
			var tid string
			if err := rows.Scan(&tid); err != nil {
				rows.Close()
				return err
			}
			relations = append(relations, tid)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		hasTask := false
		hasOther := false
		for _, tid := range relations {
			if tid == taskID {
				hasTask = true
			} else if tid != "" {
				hasOther = true
			}
		}
		if len(relations) == 0 && legacyTask != "" && legacyTask != taskID {
			hasOther = true
		}
		if hasOther && !hasTask && !allowAdd {
			return ErrCommitTaskConflict
		}

		setParts := []string{}
		args := []any{}
		if !hasTask && taskID != "" {
			if _, err := linkCommitTaskTx(tx, id, taskID, u.NowISO()); err != nil {
				return err
			}
			outcome = BackfillBound
		}
		if existingTitle == "" && title != "" {
			setParts = append(setParts, "title = ?")
			args = append(args, title)
		}
		if (existingFiles == "" || existingFiles == "[]" || existingFiles == "null") && len(files) > 0 {
			setParts = append(setParts, "files_json = ?")
			args = append(args, u.JsonStr(files))
		}
		if legacyTask == "" && taskID != "" && !hasTask {
			setParts = append(setParts, "task_id = ?")
			args = append(args, taskID)
		}
		if len(setParts) > 0 {
			setParts = append(setParts, "updated_at = ?")
			args = append(args, u.NowISO(), id)
			if _, err := tx.Exec("UPDATE commits SET "+strings.Join(setParts, ", ")+" WHERE id = ?", args...); err != nil {
				return err
			}
			if outcome == BackfillNoop {
				outcome = BackfillSynced
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrCommitTaskConflict) {
			return BackfillNoop, ErrCommitTaskConflict
		}
		return BackfillNoop, err
	}
	if outcome == BackfillBound {
		markEventProcessed(db, "commit_orphan", id)
	}
	return outcome, nil
}

// ============================================================
// Plans
// ============================================================

func ListPlans(roadmapID, status string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + planColumns + " FROM plans"
	var args []any
	var clauses []string
	if roadmapID != "" {
		clauses = append(clauses, "roadmap_id = ?")
		args = append(args, roadmapID)
	}
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'draft' THEN 1 ELSE 2 END, priority, updated_at DESC"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanPlanRows(rows)
}

func GetPlan(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	p := map[string]any{}
	row := db.QueryRow("SELECT "+planColumns+" FROM plans WHERE id = ?", id)
	if err := ScanPlanRow(row, p); err != nil {
		return nil, err
	}
	return p, nil
}

func CreatePlan(title, goal, roadmapID, visionID, priority, status string, scope, risks, assumptions, taskIDs []string) (map[string]any, error) {
	if roadmapID == "" {
		return nil, fmt.Errorf("plan requires --roadmap-id. Find a roadmap: aipmc roadmap list")
	}
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("plan")
	now := u.NowISO()
	_, err = execBusy(db, "INSERT INTO plans (id, roadmap_id, vision_id, title, goal, status, priority, scope_json, risks_json, assumptions_json, task_ids_json, source, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, roadmapID, visionID, title, goal, status, priority, u.JsonStr(scope), u.JsonStr(risks), u.JsonStr(assumptions), u.JsonStr(taskIDs), "manual", now, now)
	if err != nil {
		return nil, err
	}
	// Auto-create event for PM tracking
	_ = pmdb.SyncFTS5Entity(db, "plan", id, title, title+" "+goal)
	CreateEvent("plan_created", "plan", id, fmt.Sprintf("New plan created: %s", title))
	return GetPlan(id)
}

func UpdatePlan(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetPlan(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE plans SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetPlan(id)
}

// ============================================================
// Bugs
// ============================================================

// ListBugsByTask 按 task_id 直连过滤 bug（P0④b：去 bugs→commits→task 两跳）。
// 供 agent_briefing 上下文卡做确定性「相关 bug」section。
func ListBugsByTask(taskID string, limit int) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + bugColumns + " FROM bugs"
	var args []any
	if taskID != "" {
		q += " WHERE task_id = ?"
		args = append(args, taskID)
	}
	q += " ORDER BY created_at DESC, id DESC"
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanBugRows(rows)
}

func ListBugs(status, severity, commitID string, limit, offset int) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + bugColumns + " FROM bugs"
	var args []any
	var clauses []string
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if severity != "" {
		clauses = append(clauses, "severity = ?")
		args = append(args, severity)
	}
	if commitID != "" {
		clauses = append(clauses, "commit_id = ?")
		args = append(args, commitID)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC, id DESC"
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
		if offset > 0 {
			q += " OFFSET ?"
			args = append(args, offset)
		}
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanBugRows(rows)
}

func GetBug(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	b := map[string]any{}
	row := db.QueryRow("SELECT "+bugColumns+" FROM bugs WHERE id = ?", id)
	if err := ScanBugRow(row, b); err != nil {
		return nil, err
	}
	if cid, _ := b["commit_id"].(string); cid != "" {
		var id2, title, status, chash string
		if err := db.QueryRow("SELECT id, title, status, commit_hash FROM commits WHERE id = ?", cid).Scan(&id2, &title, &status, &chash); err == nil {
			b["linked_commit"] = map[string]any{"id": id2, "title": title, "status": status, "commit_hash": chash}
		}
	}
	if tid, _ := b["task_id"].(string); tid != "" {
		var id2, title, status string
		if err := db.QueryRow("SELECT id, title, status FROM tasks WHERE id = ?", tid).Scan(&id2, &title, &status); err == nil {
			b["linked_task"] = map[string]any{"id": id2, "title": title, "status": status}
		}
	}
	return b, nil
}

// resolveCommitRef 归一化 commit 引用：接受 PM commit id（形如
// commit-20260922-140451-e58f9d）或 git SHA（完整/唯一前缀）。
// 反馈 #43：此前只做 id 精确匹配，传短 hash 直接报「commit not found」
// 且无任何格式指引；同族问题 8/28 已在 get_decision 上修过（前缀匹配）。
func resolveCommitRef(db *sql.DB, ref string) (string, error) {
	var id string
	if err := db.QueryRow("SELECT id FROM commits WHERE id = ? LIMIT 1", ref).Scan(&id); err == nil {
		return id, nil
	}
	rows, err := db.Query("SELECT id FROM commits WHERE commit_hash = ? OR commit_hash LIKE ? || '%' ORDER BY created_at DESC LIMIT 5", ref, ref)
	if err == nil {
		defer rows.Close()
		var hits []string
		for rows.Next() {
			var h string
			if scanErr := rows.Scan(&h); scanErr == nil {
				hits = append(hits, h)
			}
		}
		if len(hits) == 1 {
			return hits[0], nil
		}
		if len(hits) > 1 {
			return "", fmt.Errorf("commit 引用 %q 命中 %d 条提交，请传更长的 git SHA 前缀或 PM commit id", ref, len(hits))
		}
	}
	return "", fmt.Errorf("commit 不存在: %s。可传 PM commit id（形如 commit-20260922-140451-e58f9d）或 git SHA（完整或唯一前缀，如 ba6a67e）；用 aipm_list_commits 查真实 id", ref)
}

// validateLinkEntity 校验关联端实体存在（反馈 #38）。
// entityTable 返回空 = 非 PM 实体类型（discussion/session 等）→ 放行。
func validateLinkEntity(db *sql.DB, typ, id string) error {
	tbl := entityTable(strings.ToLower(typ))
	if tbl == "" {
		return nil
	}
	var n int
	if err := db.QueryRow("SELECT 1 FROM "+tbl+" WHERE id = ? LIMIT 1", id).Scan(&n); err != nil {
		return fmt.Errorf("关联失败：%s 实体不存在（%s / %s）。link_entities 拒绝写入悬空边——请先用 aipm_search_context 查真实 id", typ, typ, id)
	}
	return nil
}

func CreateBug(projectPath string, title, description, severity, status, commitID, taskID, errMsg, files, rootCause, fix, tags string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if commitID != "" {
		resolved, rerr := resolveCommitRef(db, commitID)
		if rerr != nil {
			return nil, rerr
		}
		commitID = resolved
	}
	if taskID != "" {
		var _x int
		if err := db.QueryRow("SELECT 1 FROM tasks WHERE id = ?", taskID).Scan(&_x); err != nil {
			return nil, fmt.Errorf("task not found: %s", taskID)
		}
	}
	id := u.Slug("bug")
	now := u.NowISO()
	_, err = execBusy(db, "INSERT INTO bugs (id, title, description, severity, status, commit_id, task_id, error, files, root_cause, fix, tags, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, title, description, severity, status, commitID, taskID, errMsg, files, rootCause, fix, tags, now, now)
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "bug", id, title, title+" "+description+" "+errMsg)
	return GetBug(id)
}

func UpdateBug(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if clear, _ := payload["clear_commit_id"].(bool); clear {
		payload["commit_id"] = nil
	}
	delete(payload, "clear_commit_id")
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetBug(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE bugs SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetBug(id)
}

// ============================================================
// Verification Logs
// ============================================================

func CreateVerificationLog(projectPath, scene, device, ksn, result, detail, sessionID, taskID string) (map[string]any, error) {
	if scene == "" {
		return nil, fmt.Errorf("scene 为必填字段")
	}
	result = strings.ToLower(strings.TrimSpace(result))
	if result == "" {
		return nil, fmt.Errorf("result 为必填字段")
	}
	switch result {
	case "pass", "fail", "skip":
	default:
		return nil, fmt.Errorf("result 取值非法: %s（可选 pass|fail|skip）", result)
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if taskID != "" {
		var _x int
		if err := db.QueryRow("SELECT 1 FROM tasks WHERE id = ?", taskID).Scan(&_x); err != nil {
			return nil, fmt.Errorf("task not found: %s", taskID)
		}
	}
	id := u.Slug("vf")
	now := u.NowISO()
	_, err = execBusy(db, "INSERT INTO verification_log (id, scene, device, ksn, result, detail, session_id, project, task_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, scene, device, ksn, result, detail, sessionID, projectPath, taskID, now, now)
	if err != nil {
		return nil, err
	}
	return GetVerificationLog(id)
}

func GetVerificationLog(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	m := map[string]any{}
	row := db.QueryRow("SELECT id, scene, device, ksn, result, detail, session_id, project, task_id, created_at, updated_at FROM verification_log WHERE id = ?", id)
	if err := ScanVerificationLogRow(row, m); err != nil {
		return nil, err
	}
	return m, nil
}

func ListVerificationLogs(project, taskID string, limit int) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT id, scene, device, ksn, result, detail, session_id, project, task_id, created_at, updated_at FROM verification_log"
	var args []any
	var clauses []string
	if project != "" {
		clauses = append(clauses, "project = ?")
		args = append(args, project)
	}
	if taskID != "" {
		clauses = append(clauses, "task_id = ?")
		args = append(args, taskID)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC, id DESC"
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanVerificationLogRows(rows)
}

func ScanVerificationLogRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var logs []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanVerificationLogRow(rows, m); err != nil {
			return nil, err
		}
		logs = append(logs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if logs == nil {
		logs = []map[string]any{}
	}
	return logs, nil
}

func ScanVerificationLogRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, scene, device, ksn, result, detail, sessionID, project, createdAt, updatedAt string
	var taskID sql.NullString
	if err := scanner.Scan(&id, &scene, &device, &ksn, &result, &detail, &sessionID, &project, &taskID, &createdAt, &updatedAt); err != nil {
		return err
	}
	m["id"] = id
	m["scene"] = scene
	m["device"] = device
	m["ksn"] = ksn
	m["result"] = result
	m["detail"] = detail
	m["session_id"] = sessionID
	m["project"] = project
	m["task_id"] = taskID.String
	m["created_at"] = createdAt
	m["updated_at"] = updatedAt
	return nil
}

// ============================================================
// Decisions
// ============================================================

func ListDecisions() ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT " + decisionColumns + " FROM decisions ORDER BY date DESC, id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanDecisionRows(rows)
}

func GetDecision(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	d := map[string]any{}
	row := db.QueryRow("SELECT "+decisionColumns+" FROM decisions WHERE id = ?", id)
	if err := ScanDecisionRow(row, d); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 8/28 A 前置修复：agent 常传缺 6 位后缀的前缀 id（如
			// decision-20260828-154653，实际 id 为 ...-334e73），或传短后缀
			// （334e73）。精确查找不到即归一化为完整 id 再查，避免 mcp_error
			// 「未找到该 decision」反复出现（Claude 曾因此误报决策未落盘）。
			lookup, rerr := resolveDecisionLookupID(db, id)
			if rerr != nil {
				return nil, rerr
			}
			if lookup != id {
				row = db.QueryRow("SELECT "+decisionColumns+" FROM decisions WHERE id = ?", lookup)
				if err := ScanDecisionRow(row, d); err != nil {
					return nil, err
				}
				return d, nil
			}
		}
		return nil, err
	}
	return d, nil
}

// resolveDecisionLookupID 将调用方传入的 decision id 归一化为完整可查询 key。
// - 空 id → 原样返回（防御：避免 LIKE '%' 全表匹配）。
// - 带 `decision-` 前缀（缺 6 位后缀，如 decision-YYYYMMDD-HHMMSS）→ 前缀匹配唯一完整 id。
// - 短后缀（6 位，如 334e73）→ 按 id 后缀 `'-'+suffix` 匹配。
// - 均不匹配 → 原样返回 id（最终 WHERE 查询自然 no rows，语义正确）。
func resolveDecisionLookupID(db *sql.DB, id string) (string, error) {
	if id == "" {
		return id, nil
	}
	var full string
	if strings.HasPrefix(strings.ToLower(id), "decision-") {
		err := db.QueryRow("SELECT id FROM decisions WHERE id LIKE ? || '%' ORDER BY date DESC, id DESC LIMIT 1", id).Scan(&full)
		if err == nil {
			return full, nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return id, nil
		}
		return "", err
	}
	// 短后缀：id 以 '-' + 后缀 结尾
	err := db.QueryRow("SELECT id FROM decisions WHERE id LIKE '%-' || ? ORDER BY date DESC, id DESC LIMIT 1", id).Scan(&full)
	if err == nil {
		return full, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return "", err
}

// resolveTaskLookupID 将调用方传入的 task id 归一化为完整可查询 key。
// - 空 id → 原样返回（防御：避免 LIKE '%' 全表匹配）。
// - 带 `task-` 前缀（缺 6 位后缀，如 task-YYYYMMDD-HHMMSS）→ 前缀匹配唯一完整 id。
// - 短后缀（6 位）→ 按 id 后缀 `'-'+suffix` 匹配。
// - 均不匹配 → 原样返回 id（最终 WHERE 查询自然 no rows，语义正确）。
func resolveTaskLookupID(db *sql.DB, id string) (string, error) {
	if id == "" {
		return id, nil
	}
	var full string
	if strings.HasPrefix(strings.ToLower(id), "task-") {
		err := db.QueryRow("SELECT id FROM tasks WHERE id LIKE ? || '%' ORDER BY updated_at DESC, id DESC LIMIT 1", id).Scan(&full)
		if err == nil {
			return full, nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return id, nil
		}
		return "", err
	}
	// 短后缀：id 以 '-' + 后缀 结尾
	err := db.QueryRow("SELECT id FROM tasks WHERE id LIKE '%-' || ? ORDER BY updated_at DESC, id DESC LIMIT 1", id).Scan(&full)
	if err == nil {
		return full, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return "", err
}

func CreateDecision(projectPath string, title, background, decision, status string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("decision")
	// C2 产出物 2（8/27）：裸 Exec 补 BUSY 重试（8/25 D 线诊断：store 裸调用
	// 无 retry，多 agent 并发写决策时 SQLITE_BUSY 直接失败）。retryOnBusy 委托
	// pmdb.RetryBusy（100/200/400ms 指数退避，BUSY_RECOVERY 需调用方重试）。
	err = retryOnBusy(func() error {
		_, err := execBusy(db, "INSERT INTO decisions (id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json, updates_canon) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, title, u.Today(), status, background, decision, "[]", "[]", "[]", 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "decision", id, title, title+" "+background+" "+decision)
	return GetDecision(id)
}

func UpdateDecisionStatus(id, status string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := execBusy(db, "UPDATE decisions SET status = ? WHERE id = ?", status, id); err != nil {
		return nil, err
	}
	return GetDecision(id)
}

// ============================================================
// Ideas
// ============================================================

func ListIdeas(status string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + ideaColumns + " FROM ideas"
	var args []any
	if status != "" {
		q += " WHERE status = ?"
		args = append(args, status)
	}
	q += " ORDER BY created_at DESC, id DESC"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ideas, err := ScanIdeaRows(rows)
	if err != nil {
		return nil, err
	}
	for _, idea := range ideas {
		var cc int
		db.QueryRow("SELECT COUNT(*) FROM idea_comments WHERE idea_id = ?", idea["id"]).Scan(&cc)
		idea["comment_count"] = cc
		idea["converted_to"] = nil
	}
	return ideas, nil
}

func GetIdea(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	idea := map[string]any{}
	row := db.QueryRow("SELECT "+ideaColumns+" FROM ideas WHERE id = ?", id)
	if err := ScanIdeaRow(row, idea); err != nil {
		return nil, err
	}
	return idea, nil
}

func CreateIdea(title, summary, impact, source string, canonConflict bool, currentSummary, mainQuestion, recommendedNextAction string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("idea")
	now := u.NowISO()
	cc := 0
	if canonConflict {
		cc = 1
	}
	_, err = execBusy(db, "INSERT INTO ideas (id, title, summary, impact, source, status, canon_conflict, current_summary, main_question, recommended_next_action, updated_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, title, summary, impact, source, "new", cc, currentSummary, mainQuestion, recommendedNextAction, now, now)
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "idea", id, title, title+" "+summary)
	return GetIdea(id)
}

func UpdateIdea(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetIdea(id)
	}
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE ideas SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetIdea(id)
}

func ReviewIdea(id, status, note string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	err = writeTx(db, func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE ideas SET status = ?, updated_at = ? WHERE id = ?", status, u.NowISO(), id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return missingTarget{"idea", id}
		}
		if note != "" {
			_, err = tx.Exec("INSERT INTO idea_comments (id, idea_id, author_type, author_name, kind, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)", u.Slug("ic"), id, "human", "reviewer", "review", note, u.NowISO())
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return GetIdea(id)
}

func CreateIdeaComment(ideaID, content, kind, authorType, authorName string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("ic")
	now := u.NowISO()
	if _, err := execBusy(db, "INSERT INTO idea_comments (id, idea_id, author_type, author_name, kind, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)", id, ideaID, authorType, authorName, kind, content, now); err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "idea_id": ideaID, "kind": kind, "content": content, "created_at": now}, nil
}

func ConvertIdeaToTask(ideaID, planID string) (map[string]any, error) {
	if planID == "" {
		return nil, fmt.Errorf("idea convert --to task requires --plan-id. Find a plan: aipmc plan list")
	}
	idea, err := GetIdea(ideaID)
	if err != nil {
		return nil, err
	}
	title, _ := idea["title"].(string)
	if title == "" {
		return nil, fmt.Errorf("idea %s has no title", ideaID)
	}
	task, err := CreateTask("", title, "P1", "todo", "general", planID, nil)
	if err != nil {
		return nil, err
	}
	taskID, _ := task["id"].(string)
	if taskID == "" {
		return nil, fmt.Errorf("created task for idea %s has no id", ideaID)
	}
	CreateLink("", "idea", ideaID, "converted_to", "task", taskID, "Converted from idea thread")
	UpdateIdea(ideaID, map[string]any{"status": "under_review", "recommended_next_action": "converted_to_task"})
	return map[string]any{"type": "task", "id": taskID, "title": title}, nil
}

func ConvertIdeaToDecision(ideaID string) (map[string]any, error) {
	idea, err := GetIdea(ideaID)
	if err != nil {
		return nil, err
	}
	title, _ := idea["title"].(string)
	if title == "" {
		return nil, fmt.Errorf("idea %s has no title", ideaID)
	}
	bg := title
	if cs, _ := idea["current_summary"].(string); cs != "" {
		bg = cs
	}
	dec, err := CreateDecision("", title, bg, title, "proposed")
	if err != nil {
		return nil, err
	}
	decID, _ := dec["id"].(string)
	if decID == "" {
		return nil, fmt.Errorf("created decision for idea %s has no id", ideaID)
	}
	CreateLink("", "idea", ideaID, "converted_to", "decision", decID, "Converted from idea thread")
	UpdateIdea(ideaID, map[string]any{"status": "accepted", "recommended_next_action": "converted_to_decision"})
	return map[string]any{"type": "decision", "id": decID, "title": title}, nil
}

// ============================================================
// Roadmaps
// ============================================================

func ListRoadmaps(visionID string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + roadmapColumns + " FROM roadmap"
	var args []any
	if visionID != "" {
		q += " WHERE vision_id = ?"
		args = append(args, visionID)
	}
	q += " ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'planned' THEN 1 ELSE 2 END, target_date ASC"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanRoadmapRows(rows)
}

func GetRoadmap(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	r := map[string]any{}
	row := db.QueryRow("SELECT "+roadmapColumns+" FROM roadmap WHERE id = ?", id)
	if err := ScanRoadmapRow(row, r); err != nil {
		return nil, err
	}
	return r, nil
}

func CreateRoadmap(title, targetDate, visionID, status, priority string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("rdm")
	now := u.NowISO()
	_, err = execBusy(db, "INSERT INTO roadmap (id, vision_id, title, target_date, status, priority, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)", id, visionID, title, targetDate, status, priority, now, now)
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "roadmap", id, title, title)
	return GetRoadmap(id)
}

func UpdateRoadmap(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetRoadmap(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE roadmap SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetRoadmap(id)
}

// ============================================================
// Principles
// ============================================================

func ListPrinciples(status, kind string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + principleColumns + " FROM principles"
	var args []any
	var clauses []string
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if kind != "" {
		clauses = append(clauses, "kind = ?")
		args = append(args, kind)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanPrincipleRows(rows)
}

func GetPrinciple(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	p := map[string]any{}
	row := db.QueryRow("SELECT "+principleColumns+" FROM principles WHERE id = ?", id)
	if err := ScanPrincipleRow(row, p); err != nil {
		return nil, err
	}
	return p, nil
}

func CreatePrinciple(title, summary, kind, status string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("prncpl")
	now := u.NowISO()
	_, err = execBusy(db, "INSERT INTO principles (id, title, summary, kind, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)", id, title, summary, kind, status, now, now)
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "principle", id, title, title+" "+summary)
	return GetPrinciple(id)
}

func UpdatePrinciple(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetPrinciple(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE principles SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetPrinciple(id)
}

// ============================================================
// Links
// ============================================================

func ListLinks(sourceID, targetID, relation string) ([]map[string]any, error) {
	return ListLinksFor("", sourceID, targetID, relation)
}

// ListLinksFor reads links from a specific project's database;
// empty projectPath resolves to the cwd project.
func ListLinksFor(projectPath, sourceID, targetID, relation string) ([]map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + linkColumns + " FROM links"
	var args []any
	var clauses []string
	if sourceID != "" {
		clauses = append(clauses, "source_id = ?")
		args = append(args, sourceID)
	}
	if targetID != "" {
		clauses = append(clauses, "target_id = ?")
		args = append(args, targetID)
	}
	if relation != "" {
		clauses = append(clauses, "relation = ?")
		args = append(args, relation)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var links []map[string]any
	for rows.Next() {
		var id, sourceType, sid, rel, targetType, tid, note, createdAt string
		if err := rows.Scan(&id, &sourceType, &sid, &rel, &targetType, &tid, &note, &createdAt); err != nil {
			return nil, err
		}
		links = append(links, map[string]any{"id": id, "source_type": sourceType, "source_id": sid, "relation": rel, "target_type": targetType, "target_id": tid, "note": note, "created_at": createdAt})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if links == nil {
		links = []map[string]any{}
	}
	return links, nil
}

func CreateLink(projectPath string, sourceType, sourceID, relation, targetType, targetID, note string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// Validate decision relationships before writing either graph.
	if relation == "supersedes" && (sourceType != "decision" || targetType != "decision" || sourceID == targetID) {
		return nil, fmt.Errorf("supersedes requires two different decisions")
	}
	if relation == "applies_to" && (sourceType != "decision" || (targetType != "task" && targetType != "plan")) {
		return nil, fmt.Errorf("applies_to requires a decision and a task or plan")
	}
	if targetType == "doc" && !filepath.IsLocal(targetID) {
		return nil, fmt.Errorf("doc target must be a project-relative path")
	}
	allowedLinks := map[string]bool{
		"relates_to":   true,
		"implements":   true,
		"fixes":        true,
		"blocked_by":   true,
		"depends_on":   true,
		"converted_to": true,
		"applies_to":   true,
		"supersedes":   true,
	}
	if !allowedLinks[relation] {
		return nil, fmt.Errorf("relation '%s' is not allowed. Valid options: relates_to, implements, fixes, blocked_by, depends_on, converted_to, applies_to, supersedes", relation)
	}

	// 账本完整性（反馈 #38）：拒绝指向不存在实体的悬空边。
	// 此前只校验 relation 白名单即写入，agent 猜错 id 也会返回「✅ 已关联」，
	// 之后 trace_context 会沿该边查到不存在的实体。仅对已知 PM 实体类型强
	// 校验；未知类型（discussion/session 等）放行，避免破坏自动关联路径。
	if err := validateLinkEntity(db, sourceType, sourceID); err != nil {
		return nil, err
	}
	if err := validateLinkEntity(db, targetType, targetID); err != nil {
		return nil, err
	}

	// Canonical id (M2-DESIGN §7): derived from SQLite's json_array() text so
	// every device computes the same id for the same semantic link.
	var id string
	now := u.NowISO()

	// Use writeTx (retryOnBusy + sync txn_id grouping) so the links and
	// graph_edges outbox rows created by this logical operation share one
	// txn_id and cannot be split across sync batches on crash/partial apply.
	err = writeTx(db, func(tx *sql.Tx) error {
		var recordKey string
		if txErr := tx.QueryRow("SELECT json_array(?, ?, ?, ?, ?)",
			sourceType, sourceID, relation, targetType, targetID).Scan(&recordKey); txErr != nil {
			return fmt.Errorf("links record key: %w", txErr)
		}
		id = pmdb.CanonicalLinkID(recordKey)

		if relation == "supersedes" {
			var createsCycle bool
			txErr := tx.QueryRow(`WITH RECURSIVE replaced(id) AS (
				SELECT ? UNION
				SELECT target_id FROM links JOIN replaced ON source_id = replaced.id
				WHERE relation = 'supersedes' AND source_type = 'decision' AND target_type = 'decision'
			) SELECT EXISTS (SELECT 1 FROM replaced WHERE id = ?)`, targetID, sourceID).Scan(&createsCycle)
			if txErr != nil {
				return txErr
			}
			if createsCycle {
				return fmt.Errorf("supersedes would create a decision cycle")
			}
		}
		_, txErr := tx.Exec("INSERT OR IGNORE INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)", id, sourceType, sourceID, relation, targetType, targetID, note, now)
		if txErr != nil {
			return fmt.Errorf("links write: %w", txErr)
		}
		// The insert may be ignored when the semantic link already exists with
		// a legacy (pre-canonical) id; return the id actually stored.
		var storedID string
		if txErr = tx.QueryRow(`SELECT id FROM links WHERE source_type=? AND source_id=? AND relation=? AND target_type=? AND target_id=?`,
			sourceType, sourceID, relation, targetType, targetID).Scan(&storedID); txErr != nil {
			return fmt.Errorf("links read-back: %w", txErr)
		}
		id = storedID

		// Dual-write to graph_edges for trace_context visibility. The edge id
		// is canonical (derived from the semantic tuple) so independently
		// created edges converge across devices and can be synced.
		if storeAllowedEdgeTypes[relation] {
			var edgeKey string
			if kerr := tx.QueryRow("SELECT json_array(?, ?, ?, ?, ?)", sourceType, sourceID, relation, targetType, targetID).Scan(&edgeKey); kerr != nil {
				return fmt.Errorf("graph_edges key: %w", kerr)
			}
			edgeID := pmdb.CanonicalGraphEdgeID(edgeKey)
			weight := relationWeight(relation)
			ev := map[string]any{"via": "link_entities", "link_id": id}
			if note != "" {
				ev["note"] = note
			}
			evJSON := u.JsonStr(ev)
			_, txErr = tx.Exec("INSERT OR IGNORE INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
				edgeID, sourceType, sourceID, relation, targetType, targetID, weight, evJSON, now)
			if txErr != nil {
				return fmt.Errorf("graph_edges write: %w", txErr)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return map[string]any{"id": id, "source_type": sourceType, "source_id": sourceID, "relation": relation, "target_type": targetType, "target_id": targetID}, nil
}

func DeleteLink(id string) error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = execBusy(db, "DELETE FROM links WHERE id = ?", id)
	return err
}

// ============================================================
// Docs
// ============================================================

func ListDocRecords(status, layer string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + docRecordColumns + " FROM doc_records"
	var args []any
	var clauses []string
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if layer != "" {
		clauses = append(clauses, "layer = ?")
		args = append(args, layer)
	}
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var docs []map[string]any
	for rows.Next() {
		var path, dtype, dstatus, layer, lastReviewed string
		var sourceOfTruth int
		var supersededBy sql.NullString
		if err := rows.Scan(&path, &dtype, &dstatus, &layer, &sourceOfTruth, &lastReviewed, &supersededBy); err != nil {
			return nil, err
		}
		d := map[string]any{"path": path, "type": dtype, "status": dstatus, "layer": layer, "source_of_truth": sourceOfTruth == 1, "last_reviewed": lastReviewed}
		if supersededBy.Valid {
			d["superseded_by"] = supersededBy.String
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if docs == nil {
		docs = []map[string]any{}
	}
	return docs, nil
}

func UpdateDocRecord(path string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		if k == "source_of_truth" {
			if b, ok := v.(bool); ok && b {
				v = 1
			} else {
				v = 0
			}
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return nil, fmt.Errorf("nothing to update")
	}
	args = append(args, path)
	_, err = execBusy(db, fmt.Sprintf("UPDATE doc_records SET %s WHERE path = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

// docPathWithin reports whether target stays inside root.
func docPathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ReadDocContent reads a project-relative Markdown document for the docs
// viewer. The path is confined to the project root: absolute paths, ".."
// traversal, symlinks escaping the root, and non-document extensions are
// rejected so /pmai/docs/content cannot be used as an arbitrary file read.
func ReadDocContent(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("invalid document path")
	}
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return "", fmt.Errorf("invalid document path %q", path)
		}
	}
	rel := filepath.Clean(filepath.FromSlash(path))
	if !filepath.IsLocal(rel) || rel == "." {
		return "", fmt.Errorf("invalid document path %q", path)
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".md", ".markdown", ".mdx":
	default:
		return "", fmt.Errorf("unsupported document type %q", filepath.Ext(path))
	}

	dbPath, err := pmdb.FindPath()
	if err != nil {
		return "", err
	}
	projectRoot := pmdb.ProjectRoot(dbPath)
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", err
	}
	fullPath := filepath.Join(absRoot, rel)
	if !docPathWithin(absRoot, fullPath) {
		return "", fmt.Errorf("document path escapes project root")
	}
	// Resolve symlinks on the target and require the resolved location to stay
	// inside the (resolved) project root.
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return "", err
	}
	if !docPathWithin(realRoot, resolved) {
		return "", fmt.Errorf("document path escapes project root")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("document path is not a regular file")
	}

	// Read through os.Root as a final defense against symlink/TOCTOU escapes.
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return "", err
	}
	defer root.Close()
	data, err := root.ReadFile(rel)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ============================================================
// Daily Notes
// ============================================================

func GetDailyNote(date string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if date == "" {
		date = u.Today()
	}
	return scanDailyNote(db.QueryRow("SELECT "+dailyNoteColumns+" FROM daily_notes WHERE note_date = ?", date), date)
}

// scanDailyNote decodes one daily_notes row. A missing row yields the empty
// note; any other read failure is propagated so callers never silently treat
// a broken read as "no data" and overwrite it.
func scanDailyNote(row *sql.Row, date string) (map[string]any, error) {
	var noteDate, completedJSON, problemsJSON, risksJSON, nextJSON, updatedAt string
	if err := row.Scan(&noteDate, &completedJSON, &problemsJSON, &risksJSON, &nextJSON, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return map[string]any{"note_date": date, "completed": []any{}, "problems": []any{}, "risks": []any{}, "next": []any{}}, nil
		}
		return nil, fmt.Errorf("daily note read: %w", err)
	}
	return map[string]any{"note_date": noteDate, "completed": u.ParseJSONList(completedJSON), "problems": u.ParseJSONList(problemsJSON), "risks": u.ParseJSONList(risksJSON), "next": u.ParseJSONList(nextJSON), "updated_at": updatedAt}, nil
}

func AppendDailyNote(date string, payload map[string][]string) (map[string]any, error) {
	return UpsertDaily(date, payload, true)
}
func ReplaceDailyNote(date string, payload map[string][]string) (map[string]any, error) {
	return UpsertDaily(date, payload, false)
}

func UpsertDaily(date string, payload map[string][]string, append_ bool) (map[string]any, error) {
	if date == "" {
		date = u.Today()
	}
	now := u.NowISO()
	var result map[string]any
	// Read-modify-write must be atomic: the read and the write run on one
	// dedicated connection inside a BEGIN IMMEDIATE transaction, so concurrent
	// append calls cannot overwrite each other with stale reads. Open + Conn are
	// inside the retry loop too: a fresh open can transiently hit SQLITE_BUSY
	// while another writer is acquiring its lock.
	err := retryOnBusy(func() error {
		db, err := pmdb.Open()
		if err != nil {
			return err
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			return fmt.Errorf("begin tx: %w", err)
		}
		rollback := true
		defer func() {
			if rollback {
				if _, rbErr := conn.ExecContext(context.Background(), "ROLLBACK"); rbErr != nil {
					u.LogShared("DB", "daily note rollback failed: %v", rbErr)
				}
			}
		}()

		existing, err := scanDailyNote(conn.QueryRowContext(context.Background(), "SELECT "+dailyNoteColumns+" FROM daily_notes WHERE note_date = ?", date), date)
		if err != nil {
			return err
		}
		merge := func(key string, newItems []string) []any {
			var base []any
			if append_ {
				if arr, ok := existing[key].([]any); ok {
					base = arr
				}
			}
			for _, s := range newItems {
				base = append(base, s)
			}
			return base
		}
		merged := map[string][]any{
			"completed": merge("completed", payload["completed"]),
			"problems":  merge("problems", payload["problems"]),
			"risks":     merge("risks", payload["risks"]),
			"next":      merge("next", payload["next"]),
		}
		if _, err := conn.ExecContext(context.Background(), `INSERT INTO daily_notes (note_date, completed_json, problems_json, risks_json, next_json, updated_at)
 VALUES (?, ?, ?, ?, ?, ?)
 ON CONFLICT(note_date) DO UPDATE SET
 completed_json=excluded.completed_json, problems_json=excluded.problems_json,
 risks_json=excluded.risks_json, next_json=excluded.next_json, updated_at=excluded.updated_at`, date, u.JsonStr(merged["completed"]), u.JsonStr(merged["problems"]), u.JsonStr(merged["risks"]), u.JsonStr(merged["next"]), now); err != nil {
			return fmt.Errorf("daily upsert: %w", err)
		}
		if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
			return fmt.Errorf("commit tx: %w", err)
		}
		rollback = false
		result = map[string]any{"note_date": date, "completed": merged["completed"], "problems": merged["problems"], "risks": merged["risks"], "next": merged["next"], "updated_at": now}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func ListDailyNotes() ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT " + dailyNoteColumns + " FROM daily_notes ORDER BY note_date DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []map[string]any
	for rows.Next() {
		var noteDate, completedJSON, problemsJSON, risksJSON, nextJSON, updatedAt string
		if err := rows.Scan(&noteDate, &completedJSON, &problemsJSON, &risksJSON, &nextJSON, &updatedAt); err != nil {
			return nil, err
		}
		notes = append(notes, map[string]any{"note_date": noteDate, "completed": u.ParseJSONList(completedJSON), "problems": u.ParseJSONList(problemsJSON), "risks": u.ParseJSONList(risksJSON), "next": u.ParseJSONList(nextJSON), "updated_at": updatedAt})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if notes == nil {
		notes = []map[string]any{}
	}
	return notes, nil
}

// ============================================================
// Visions
// ============================================================

func ListVisions() ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT " + visionColumns + " FROM visions ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanVisionRows(rows)
}

func GetVision(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	v := map[string]any{}
	row := db.QueryRow("SELECT "+visionColumns+" FROM visions WHERE id = ?", id)
	var id2, title, summary, status, horizon, createdAt, updatedAt string
	if err := row.Scan(&id2, &title, &summary, &status, &horizon, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	v["id"] = id2
	v["title"] = title
	v["summary"] = summary
	v["status"] = status
	v["horizon"] = horizon
	v["created_at"] = createdAt
	v["updated_at"] = updatedAt
	return v, nil
}

func CreateVision(title, summary, status, horizon string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("vision")
	now := u.NowISO()
	if _, err := execBusy(db, "INSERT INTO visions (id, title, summary, status, horizon, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)", id, title, summary, status, horizon, now, now); err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "vision", id, title, title+" "+summary)
	return GetVision(id)
}

func UpdateVision(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetVision(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE visions SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetVision(id)
}

// ============================================================
// Canon
// ============================================================

func GetCanon() (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return readCanon(tx)
}

// Read header and items from a single SQLite snapshot.
func readCanon(tx *sql.Tx) (map[string]any, error) {
	row := tx.QueryRow("SELECT " + canonColumns + " FROM canon WHERE id = 1")
	var id int
	var updatedAt, productGoal, engFocus, arch string
	if err := row.Scan(&id, &updatedAt, &productGoal, &engFocus, &arch); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return map[string]any{"id": "canon-current", "product_goal": "", "engineering_focus": "", "architecture": "", "updated_at": "", "version_scope": []any{}, "avoid_now": []any{}, "top_tasks": []any{}, "source_docs": []any{}, "related_decisions": []any{}}, nil
	}
	items := map[string][]string{}
	itemRows, err := tx.Query("SELECT item_type, value FROM canon_items ORDER BY item_type, position")
	if err != nil {
		return nil, err
	}
	defer itemRows.Close()
	for itemRows.Next() {
		var it, val string
		if err := itemRows.Scan(&it, &val); err != nil {
			return nil, err
		}
		items[it] = append(items[it], val)
	}
	if err := itemRows.Err(); err != nil {
		return nil, err
	}
	gi := func(k string) []any {
		if vals, ok := items[k]; ok {
			r := make([]any, len(vals))
			for i, v := range vals {
				r[i] = v
			}
			return r
		}
		return []any{}
	}
	return map[string]any{
		"id": "canon-current", "product_goal": productGoal, "engineering_focus": engFocus,
		"architecture": arch, "updated_at": updatedAt,
		"version_scope": gi("version_scope"), "avoid_now": gi("avoid_now"),
		"top_tasks": gi("top_tasks"), "source_docs": gi("source_docs"),
		"related_decisions": gi("related_decisions"),
	}, nil
}

func UpdateCanon(decisionID, productGoal, engFocus, arch string, addScope, addAvoid []string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	now := u.NowISO()
	var result map[string]any
	err = writeTx(db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO canon (id, updated_at, product_goal, engineering_focus, architecture)
 VALUES (1, ?, ?, ?, ?)
 ON CONFLICT(id) DO UPDATE SET updated_at=excluded.updated_at,product_goal=excluded.product_goal,
 engineering_focus=excluded.engineering_focus,architecture=excluded.architecture`, now, productGoal, engFocus, arch); err != nil {
			return err
		}
		// Only delete obsolete legacy keys. Unspecified positions are preserved.
		if _, err := tx.Exec("DELETE FROM canon_items WHERE item_type IN ('scope', 'avoid')"); err != nil {
			return err
		}
		for _, group := range []struct {
			kind   string
			values []string
		}{{"version_scope", addScope}, {"avoid_now", addAvoid}} {
			for i, v := range group.values {
				if _, err := tx.Exec(`INSERT INTO canon_items (item_type, position, value) VALUES (?, ?, ?)
 ON CONFLICT(item_type,position) DO UPDATE SET value=excluded.value`, group.kind, i, v); err != nil {
					return fmt.Errorf("canon %s[%d]: %w", group.kind, i, err)
				}
			}
		}
		var err error
		result, err = readCanon(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ============================================================
// Threads — 线索 (retrospective aggregation of related entities)
// ============================================================

type Thread struct {
	ID        string       `json:"id"`
	Title     string       `json:"title"`
	Summary   string       `json:"summary"`
	Status    string       `json:"status"`
	Source    string       `json:"source"`
	Items     []ThreadItem `json:"items"`
	CreatedAt string       `json:"created_at"`
	UpdatedAt string       `json:"updated_at"`
}

type ThreadItem struct {
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Note       string `json:"note"`
	AddedAt    string `json:"added_at"`
}

type ThreadSuggestion struct {
	SuggestedTitle string       `json:"suggested_title"`
	Rationale      string       `json:"rationale"`
	SourceEntities []ThreadItem `json:"source_entities"`
	Score          float64      `json:"score"`
}

func ListThreads(status string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + threadColumns + " FROM threads"
	var args []any
	if status != "" {
		q += " WHERE status = ?"
		args = append(args, status)
	}
	q += " ORDER BY updated_at DESC"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var threads []map[string]any
	for rows.Next() {
		var id, title, summary, status, source, createdAt, updatedAt string
		if err := rows.Scan(&id, &title, &summary, &status, &source, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		threads = append(threads, map[string]any{
			"id": id, "title": title, "summary": summary, "status": status,
			"source": source, "created_at": createdAt, "updated_at": updatedAt,
		})
	}
	if threads == nil {
		threads = []map[string]any{}
	}
	for _, t := range threads {
		items, _ := ListThreadItems(u.Str(t["id"]))
		t["items"] = items
	}
	return threads, nil
}

func GetThread(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	row := db.QueryRow("SELECT "+threadColumns+" FROM threads WHERE id = ?", id)
	var tid, title, summary, status, source, createdAt, updatedAt string
	if err := row.Scan(&tid, &title, &summary, &status, &source, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	items, _ := ListThreadItems(id)
	return map[string]any{
		"id": tid, "title": title, "summary": summary, "status": status,
		"source": source, "items": items, "created_at": createdAt, "updated_at": updatedAt,
	}, nil
}

func CreateThread(title, summary, source string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("thread")
	now := u.NowISO()
	if source == "" {
		source = "manual"
	}
	_, err = execBusy(db, "INSERT INTO threads (id, title, summary, status, source, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)", id, title, summary, "active", source, now, now)
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "thread", id, title, title+" "+summary)
	return GetThread(id)
}

func UpdateThread(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		col := MapKeyToColumn(k)
		if col == "" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, v)
	}
	if len(setParts) == 0 {
		return GetThread(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, fmt.Sprintf("UPDATE threads SET %s WHERE id = ?", strings.Join(setParts, ", ")), args...)
	if err != nil {
		return nil, err
	}
	return GetThread(id)
}

func DeleteThread(id string) error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := writeTx(db, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM thread_items WHERE thread_id = ?", id); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM threads WHERE id = ?", id)
		return err
	}); err != nil {
		return err
	}
	cleanupDerivedAfterDelete(db, "threads", id)
	return nil
}

func ListThreadItems(threadID string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT entity_type, entity_id, note, added_at FROM thread_items WHERE thread_id = ? ORDER BY added_at", threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []map[string]any
	for rows.Next() {
		var etype, eid, note, addedAt string
		if err := rows.Scan(&etype, &eid, &note, &addedAt); err != nil {
			return nil, err
		}
		title, status := ResolveEntityTitleStatus(etype, eid)
		items = append(items, map[string]any{
			"entity_type": etype, "entity_id": eid, "title": title, "status": status,
			"note": note, "added_at": addedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if items == nil {
		items = []map[string]any{}
	}
	return items, nil
}

func AddToThread(threadID, entityType, entityID, note string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	now := u.NowISO()
	err = writeTx(db, func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE threads SET updated_at = ? WHERE id = ?", now, threadID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return missingTarget{"thread", threadID}
		}
		_, err = tx.Exec(`INSERT INTO thread_items (thread_id, entity_type, entity_id, added_at, note) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(thread_id,entity_type,entity_id) DO UPDATE SET added_at=excluded.added_at,note=excluded.note`, threadID, entityType, entityID, now, note)
		return err
	})
	if err != nil {
		return nil, err
	}
	return GetThread(threadID)
}

func RemoveFromThread(threadID, entityType, entityID string) error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = execBusy(db, "DELETE FROM thread_items WHERE thread_id = ? AND entity_type = ? AND entity_id = ?", threadID, entityType, entityID)
	return err
}

func ResolveEntityTitleStatus(entityType, entityID string) (string, string) {
	switch entityType {
	case "task":
		if t, err := GetTask(entityID); err == nil {
			return u.Str(t["title"]), u.Str(t["status"])
		}
	case "plan":
		if p, err := GetPlan(entityID); err == nil {
			return u.Str(p["title"]), u.Str(p["status"])
		}
	case "commit":
		if c, err := GetCommit(entityID); err == nil {
			return u.Str(c["title"]), u.Str(c["status"])
		}
	case "decision":
		if d, err := GetDecision(entityID); err == nil {
			return u.Str(d["title"]), u.Str(d["status"])
		}
	case "idea":
		if i, err := GetIdea(entityID); err == nil {
			return u.Str(i["title"]), u.Str(i["status"])
		}
	case "bug":
		if b, err := GetBug(entityID); err == nil {
			return u.Str(b["title"]), u.Str(b["status"])
		}
	case "roadmap":
		if r, err := GetRoadmap(entityID); err == nil {
			return u.Str(r["title"]), u.Str(r["status"])
		}
	}
	return "", ""
}

// CommitContext wraps a commit with resolved task/plan/thread context for agent analysis.
type CommitContext struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Files     []string `json:"files"`
	TaskID    string   `json:"task_id"`
	TaskTitle string   `json:"task_title"`
	PlanID    string   `json:"plan_id"`
	PlanTitle string   `json:"plan_title"`
	CreatedAt string   `json:"created_at"`
	InThreads []string `json:"in_threads"`
}

// listRecentCommitsWithContext returns recent commits enriched with task/plan/file/thread
// information, ready for the AI agent to review and organize into threads.
func ListRecentCommitsWithContext(limit int) ([]CommitContext, error) {
	commits, err := ListCommits("", "", "", "", limit)
	if err != nil {
		return nil, err
	}

	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	taskCache := map[string]map[string]any{}
	planCache := map[string]map[string]any{}

	var results []CommitContext
	for _, c := range commits {
		cc := CommitContext{
			ID:        u.Str(c["id"]),
			Title:     u.Str(c["title"]),
			TaskID:    u.Str(c["task_id"]),
			CreatedAt: u.Str(c["created_at"]),
		}

		if rawFiles, ok := c["files"].([]any); ok {
			for _, f := range rawFiles {
				if s, ok := f.(string); ok {
					cc.Files = append(cc.Files, s)
				}
			}
		}

		// Resolve task
		if cc.TaskID != "" {
			if t, ok := taskCache[cc.TaskID]; ok {
				cc.TaskTitle = u.Str(t["title"])
				cc.PlanID = u.Str(t["plan_id"])
			} else {
				if t, err := GetTaskSimple(cc.TaskID); err == nil {
					taskCache[cc.TaskID] = t
					cc.TaskTitle = u.Str(t["title"])
					cc.PlanID = u.Str(t["plan_id"])
				}
			}
		}

		// Resolve plan
		if cc.PlanID != "" {
			if p, ok := planCache[cc.PlanID]; ok {
				cc.PlanTitle = u.Str(p["title"])
			} else {
				if p, err := GetPlan(cc.PlanID); err == nil && p != nil {
					planCache[cc.PlanID] = p
					cc.PlanTitle = u.Str(p["title"])
				}
			}
		}

		// Resolve existing thread memberships
		if tidRows, err := db.Query("SELECT thread_id FROM thread_items WHERE entity_type = 'commit' AND entity_id = ?", cc.ID); err == nil {
			for tidRows.Next() {
				var tid string
				if tidRows.Scan(&tid) == nil {
					cc.InThreads = append(cc.InThreads, tid)
				}
			}
			tidRows.Close()
		}

		if cc.InThreads == nil {
			cc.InThreads = []string{}
		}

		results = append(results, cc)
	}

	return results, nil
}

// ============================================================
// Helpers
// ============================================================

// ── 显式列清单（反馈 #48）────────────────────────────────────────────
// 这些表的读取此前用 `SELECT *` + 位置 Scan。SQLite 的 ALTER TABLE ADD
// COLUMN 会把新列追加到物理末尾，与 CREATE TABLE 的列序不一致（bugs
// 表在本机就是这种状态：task_id 在最后一列）；一旦某个二进制把库迁移
// 到新 schema，旧二进制的 `SELECT *` 与固定位置 Scan 立刻错位——反馈
// #48 的「expected 14 destination arguments in Scan, not 13」就是这么来的。
// 显式列出列名后，列序由 SQL 决定，不再依赖物理布局。
const (
	taskColumns      = "id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at"
	planColumns      = "id, roadmap_id, vision_id, title, goal, status, priority, scope_json, risks_json, assumptions_json, task_ids_json, source, created_at, updated_at"
	commitColumns    = "id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at"
	decisionColumns  = "id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json, updates_canon"
	bugColumns       = "id, title, description, severity, status, commit_id, task_id, error, files, root_cause, fix, tags, created_at, updated_at"
	ideaColumns      = "id, title, summary, impact, source, status, canon_conflict, current_summary, main_question, recommended_next_action, updated_at, created_at"
	roadmapColumns   = "id, vision_id, title, target_date, status, priority, created_at, updated_at"
	principleColumns = "id, title, summary, kind, status, created_at, updated_at"
	linkColumns      = "id, source_type, source_id, relation, target_type, target_id, note, created_at"
	docRecordColumns = "path, type, status, layer, source_of_truth, last_reviewed, superseded_by"
	dailyNoteColumns = "note_date, completed_json, problems_json, risks_json, next_json, updated_at"
	visionColumns    = "id, title, summary, status, horizon, created_at, updated_at"
	canonColumns     = "id, updated_at, product_goal, engineering_focus, architecture"
	threadColumns    = "id, title, summary, status, source, created_at, updated_at"
	eventColumns     = "id, type, entity_type, entity_id, summary, created_at, consumed_by_agent, processed_by_agent"
)

func MapKeyToColumn(k string) string {
	m := map[string]string{
		"title": "title", "summary": "summary", "status": "status", "priority": "priority",
		"phase": "phase", "goal": "goal", "roadmap_id": "roadmap_id", "plan_id": "plan_id",
		"vision_id": "vision_id", "task_id": "task_id", "decision_id": "decision_id",
		"commit_id": "commit_id", "description": "description", "severity": "severity",
		"error": "error", "files": "files_json", "root_cause": "root_cause", "fix": "fix", "tags": "tags",
		"branch": "branch", "commit_hash": "commit_hash", "test_status": "test_status", "review_status": "review_status",
		"evidence_summary": "evidence_summary", "review_notes": "review_notes",
		"kind": "kind", "source": "source", "impact": "impact",
		"current_summary": "current_summary", "main_question": "main_question",
		"recommended_next_action": "recommended_next_action",
		"task_ids":                "task_ids_json",
		"target_date":             "target_date", "horizon": "horizon",
		"note": "note", "content": "content",
	}
	if col, ok := m[k]; ok {
		return col
	}
	return ""
}

// ============================================================
// Row scanners
// ============================================================

func ScanTasks(rows *sql.Rows, err error) ([]Task, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		var t Task
		var acceptanceJSON, docsJSON, decsJSON string
		var roadmapID, planID sql.NullString
		if err := rows.Scan(&t.ID, &t.Title, &t.Status, &t.Priority, &t.Phase, &acceptanceJSON, &docsJSON, &decsJSON, &t.LastNote, &t.UpdatedAt, &roadmapID, &planID, &t.CreatedAt); err != nil {
			return nil, err
		}
		t.RoadmapID = roadmapID.String
		t.PlanID = planID.String
		t.Acceptance = u.ParseJSONList(acceptanceJSON)
		t.RelatedDocs = u.ParseJSONList(docsJSON)
		t.RelatedDecisions = u.ParseJSONList(decsJSON)
		tasks = append(tasks, t)
	}
	if tasks == nil {
		tasks = []Task{}
	}
	return tasks, nil
}

func ScanTaskRow(row *sql.Row, m map[string]any) error {
	var id, title, status, priority, phase, accJSON, docsJSON, decsJSON, lastNote, updatedAt, createdAt string
	var roadmapID, planID sql.NullString
	if err := row.Scan(&id, &title, &status, &priority, &phase, &accJSON, &docsJSON, &decsJSON, &lastNote, &updatedAt, &roadmapID, &planID, &createdAt); err != nil {
		return err
	}
	m["id"] = id
	m["title"] = title
	m["status"] = status
	m["priority"] = priority
	m["phase"] = phase
	m["acceptance_json"] = accJSON
	m["related_docs_json"] = docsJSON
	m["related_decisions_json"] = decsJSON
	m["last_note"] = lastNote
	m["updated_at"] = updatedAt
	m["roadmap_id"] = roadmapID.String
	m["plan_id"] = planID.String
	m["created_at"] = createdAt
	return nil
}

func ScanCommitRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var commits []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanCommitRow(rows, m); err != nil {
			return nil, err
		}
		commits = append(commits, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if commits == nil {
		commits = []map[string]any{}
	}
	return commits, nil
}

func ScanCommitRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, summary, evSum, revNotes, branch, chash, status, testStatus, reviewStatus, filesJSON, createdAt, updatedAt string
	var taskID, decID sql.NullString
	// Column order MUST match CREATE TABLE commits:
	// id, title, summary, evidence_summary, review_notes, branch, commit_hash,
	// task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at
	if err := scanner.Scan(&id, &title, &summary, &evSum, &revNotes, &branch, &chash, &taskID, &decID, &status, &testStatus, &reviewStatus, &filesJSON, &createdAt, &updatedAt); err != nil {
		return err
	}
	m["id"] = id
	m["title"] = title
	m["summary"] = summary
	m["evidence_summary"] = evSum
	m["review_notes"] = revNotes
	m["branch"] = branch
	m["commit_hash"] = chash
	m["task_id"] = taskID.String
	m["decision_id"] = decID.String
	m["status"] = status
	m["test_status"] = testStatus
	m["review_status"] = reviewStatus
	m["files"] = u.ParseJSONList(filesJSON)
	m["files_json"] = filesJSON
	m["created_at"] = createdAt
	m["updated_at"] = updatedAt
	return nil
}

func ScanPlanRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var plans []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanPlanRow(rows, m); err != nil {
			return nil, err
		}
		plans = append(plans, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if plans == nil {
		plans = []map[string]any{}
	}
	return plans, nil
}

func ScanPlanRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, goal, status, priority, scopeJSON, risksJSON, assumptionsJSON, taskIDsJSON, source, createdAt, updatedAt string
	var roadmapID, visionID sql.NullString
	if err := scanner.Scan(&id, &roadmapID, &visionID, &title, &goal, &status, &priority, &scopeJSON, &risksJSON, &assumptionsJSON, &taskIDsJSON, &source, &createdAt, &updatedAt); err != nil {
		return err
	}
	m["id"] = id
	m["roadmap_id"] = roadmapID.String
	m["vision_id"] = visionID.String
	m["title"] = title
	m["goal"] = goal
	m["status"] = status
	m["priority"] = priority
	m["scope"] = u.ParseJSONList(scopeJSON)
	m["risks"] = u.ParseJSONList(risksJSON)
	m["assumptions"] = u.ParseJSONList(assumptionsJSON)
	m["task_ids"] = u.ParseJSONStrList(taskIDsJSON)
	m["source"] = source
	m["created_at"] = createdAt
	m["updated_at"] = updatedAt
	return nil
}

func ScanBugRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var bugs []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanBugRow(rows, m); err != nil {
			return nil, err
		}
		bugs = append(bugs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if bugs == nil {
		bugs = []map[string]any{}
	}
	return bugs, nil
}

func ScanBugRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, desc, severity, status, errMsg, files, rootCause, fix, tags, createdAt, updatedAt string
	var commitID, taskID sql.NullString
	if err := scanner.Scan(&id, &title, &desc, &severity, &status, &commitID, &taskID, &errMsg, &files, &rootCause, &fix, &tags, &createdAt, &updatedAt); err != nil {
		return err
	}
	m["id"] = id
	m["title"] = title
	m["description"] = desc
	m["severity"] = severity
	m["status"] = status
	m["commit_id"] = commitID.String
	m["task_id"] = taskID.String
	m["error"] = errMsg
	m["files"] = files
	m["root_cause"] = rootCause
	m["fix"] = fix
	m["tags"] = tags
	m["created_at"] = createdAt
	m["updated_at"] = updatedAt
	return nil
}

func ScanDecisionRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var decisions []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanDecisionRow(rows, m); err != nil {
			return nil, err
		}
		decisions = append(decisions, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if decisions == nil {
		decisions = []map[string]any{}
	}
	return decisions, nil
}

func ScanDecisionRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, date, status, background, decisionText, impactJSON, altJSON, relTasksJSON string
	var updatesCanon int
	if err := scanner.Scan(&id, &title, &date, &status, &background, &decisionText, &impactJSON, &altJSON, &relTasksJSON, &updatesCanon); err != nil {
		return err
	}
	m["id"] = id
	m["title"] = title
	m["date"] = date
	m["status"] = status
	m["background"] = background
	m["decision"] = decisionText
	m["impact"] = u.ParseJSONList(impactJSON)
	m["alternatives"] = u.ParseJSONList(altJSON)
	m["related_tasks"] = u.ParseJSONList(relTasksJSON)
	m["updates_canon"] = updatesCanon == 1
	return nil
}

func ScanIdeaRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var ideas []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanIdeaRow(rows, m); err != nil {
			return nil, err
		}
		ideas = append(ideas, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if ideas == nil {
		ideas = []map[string]any{}
	}
	return ideas, nil
}

func ScanIdeaRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, summary, impact, source, status, currentSummary, mainQuestion, recommendedNextAction, updatedAt, createdAt string
	var canonConflict int
	if err := scanner.Scan(&id, &title, &summary, &impact, &source, &status, &canonConflict, &currentSummary, &mainQuestion, &recommendedNextAction, &updatedAt, &createdAt); err != nil {
		return err
	}
	m["id"] = id
	m["title"] = title
	m["summary"] = summary
	m["impact"] = impact
	m["source"] = source
	m["status"] = status
	m["canon_conflict"] = canonConflict == 1
	m["current_summary"] = currentSummary
	m["main_question"] = mainQuestion
	m["recommended_next_action"] = recommendedNextAction
	m["updated_at"] = updatedAt
	m["created_at"] = createdAt
	return nil
}

func ScanRoadmapRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var roadmaps []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanRoadmapRow(rows, m); err != nil {
			return nil, err
		}
		roadmaps = append(roadmaps, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if roadmaps == nil {
		roadmaps = []map[string]any{}
	}
	return roadmaps, nil
}

func ScanRoadmapRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, targetDate, status, priority, createdAt, updatedAt string
	var visionID sql.NullString
	if err := scanner.Scan(&id, &visionID, &title, &targetDate, &status, &priority, &createdAt, &updatedAt); err != nil {
		return err
	}
	m["id"] = id
	m["vision_id"] = visionID.String
	m["title"] = title
	m["target_date"] = targetDate
	m["status"] = status
	m["priority"] = priority
	m["created_at"] = createdAt
	m["updated_at"] = updatedAt
	return nil
}

func ScanPrincipleRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var principles []map[string]any
	for rows.Next() {
		m := map[string]any{}
		if err := ScanPrincipleRow(rows, m); err != nil {
			return nil, err
		}
		principles = append(principles, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if principles == nil {
		principles = []map[string]any{}
	}
	return principles, nil
}

func ScanPrincipleRow(scanner interface{ Scan(...any) error }, m map[string]any) error {
	var id, title, summary, kind, status, createdAt, updatedAt string
	if err := scanner.Scan(&id, &title, &summary, &kind, &status, &createdAt, &updatedAt); err != nil {
		return err
	}
	m["id"] = id
	m["title"] = title
	m["summary"] = summary
	m["kind"] = kind
	m["status"] = status
	m["created_at"] = createdAt
	m["updated_at"] = updatedAt
	return nil
}

func ScanVisionRows(rows *sql.Rows) ([]map[string]any, error) {
	defer rows.Close()
	var visions []map[string]any
	for rows.Next() {
		m := map[string]any{}
		var id, title, summary, status, horizon, createdAt, updatedAt string
		if err := rows.Scan(&id, &title, &summary, &status, &horizon, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		m["id"] = id
		m["title"] = title
		m["summary"] = summary
		m["status"] = status
		m["horizon"] = horizon
		m["created_at"] = createdAt
		m["updated_at"] = updatedAt
		visions = append(visions, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if visions == nil {
		visions = []map[string]any{}
	}
	return visions, nil
}

func GetTask(id string) (map[string]any, error) {
	return getTaskWithRetry("", id)
}

func getTaskWithRetry(projectPath, id string) (map[string]any, error) {
	var t map[string]any
	err := retryOnBusy(func() error {
		var e error
		t, e = getTask(projectPath, id)
		return e
	})
	return t, err
}

func getTask(projectPath, id string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// 8/31 修复：aipm_get_task 用短 task id（缺 6 位后缀）时按 id 查不到报
	// "sql: no rows"——与 get_decision 一致，先前缀归一化到完整 task id。
	lookup, err := resolveTaskLookupID(db, id)
	if err != nil {
		return nil, err
	}
	if lookup != id {
		id = lookup
	}
	task := map[string]any{}
	row := db.QueryRow("SELECT "+taskColumns+" FROM tasks WHERE id = ?", id)
	if err := ScanTaskRow(row, task); err != nil {
		return nil, err
	}
	commits, _ := ListCommitsFor(projectPath, "", id, "", "", 0)
	approved := 0
	for _, c := range commits {
		s, _ := c["status"].(string)
		rs, _ := c["review_status"].(string)
		if (s == "committed" || s == "merged") && rs == "approved" {
			approved++
		}
	}
	// can_mark_done must match the actual write-side done-gate predicate
	// (db.VerifiedCommitWhere via verifiedCountSQL): approved/auto, passed/auto
	// and a full syncable hash — not the old inline approved+passed check.
	verified := countVerifiedCommits(db, id)
	task["linked_commits"] = commits
	task["closure"] = map[string]any{"linked_commit_count": len(commits), "approved_commit_count": approved, "verified_approved_commit_count": verified, "can_mark_done": verified > 0}
	notes, _ := listTaskNotes(db, id, 20)
	task["note_history"] = notes
	return task, nil
}

// ============================================================
// Delete operations
// ============================================================

func DeleteTask(id string) error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = execBusy(db, "DELETE FROM tasks WHERE id = ?", id); err != nil {
		return err
	}
	cleanupDerivedAfterDelete(db, "tasks", id)
	return nil
}

func DeletePlan(id string) error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = execBusy(db, "DELETE FROM plans WHERE id = ?", id); err != nil {
		return err
	}
	cleanupDerivedAfterDelete(db, "plans", id)
	return nil
}

func DeleteBug(id string) error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = execBusy(db, "DELETE FROM bugs WHERE id = ?", id); err != nil {
		return err
	}
	cleanupDerivedAfterDelete(db, "bugs", id)
	return nil
}

// cleanupDerivedAfterDelete refreshes FTS/vector derived indexes after a
// delete. Best effort: a broken derived index must not fail the source delete.
func cleanupDerivedAfterDelete(db *sql.DB, table, id string) {
	if err := pmdb.CleanupDerivedAfterDeleteID(db, table, id); err != nil {
		u.LogShared("FTS5", "derived cleanup %s %s: %v", table, id, err)
	}
}

// ============================================================
// Events — PM intent change tracking (Phase 1)
// ============================================================

const insertEventSQL = "INSERT INTO events (id, type, entity_type, entity_id, summary, created_at, consumed_by_agent) VALUES (?, ?, ?, ?, ?, ?, 0)"

func CreateEvent(typ, entityType, entityID, summary string) (map[string]any, error) {
	return CreateEventFor("", typ, entityType, entityID, summary)
}

// CreateEventFor creates an event in a specific project's database;
// empty projectPath resolves to the cwd project.
func CreateEventFor(projectPath, typ, entityType, entityID, summary string) (map[string]any, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("evt")
	now := u.NowISO()
	_, err = execBusy(db, insertEventSQL, id, typ, entityType, entityID, summary, now)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "type": typ, "entity_type": entityType, "entity_id": entityID, "summary": summary, "created_at": now, "consumed_by_agent": false}, nil
}

// HasUnconsumedEvent checks if an unconsumed event of the given type+entity already exists.
func HasUnconsumedEvent(typ, entityID string) bool {
	return HasUnconsumedEventFor("", typ, entityID)
}

// HasUnconsumedEventFor checks for an unconsumed event in a specific project's
// database; empty projectPath resolves to the cwd project.
func HasUnconsumedEventFor(projectPath, typ, entityID string) bool {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return false
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM events WHERE type=? AND entity_id=? AND consumed_by_agent=0",
		typ, entityID).Scan(&count); err != nil {
		return false
	}
	if count > 0 {
		u.LogShared("EVENT", "dedup skip type=%s entity=%s", typ, entityID[:min(len(entityID), 12)])
	}
	return count > 0
}

// HasEvent checks if an event of the given type+entity already exists in any
// state (including consumed). Prevents duplicate events from being re-created
// after an agent has consumed them.
func HasEvent(typ, entityType, entityID string) bool {
	return HasEventFor("", typ, entityType, entityID)
}

// HasEventFor checks for an event in a specific project's database;
// empty projectPath resolves to the cwd project.
func HasEventFor(projectPath, typ, entityType, entityID string) bool {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return false
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM events WHERE type=? AND entity_type=? AND entity_id=?",
		typ, entityType, entityID).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// MarkEventProcessed marks matching events as processed (2.3: 已读/已处理分离).
// Returns the number of events marked. Processed means the agent has actually
// resolved the underlying issue (e.g. bound an orphan commit, done a task),
// as opposed to consumed_by_agent which only means the event was shown.
func MarkEventProcessed(typ, entityID string) (int64, error) {
	db, err := pmdb.Open()
	if err != nil {
		return 0, err
	}
	defer db.Close()
	return markEventProcessed(db, typ, entityID)
}

const processEventSQL = "UPDATE events SET processed_by_agent = 1 WHERE type = ? AND entity_id = ? AND processed_by_agent = 0"

func markEventProcessed(db *sql.DB, typ, entityID string) (int64, error) {
	var res sql.Result
	err := retryOnBusy(func() error {
		var e error
		res, e = execBusy(db, processEventSQL, typ, entityID)
		return e
	})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func ListEvents(consumedOnly string) ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := "SELECT " + eventColumns + " FROM events"
	if consumedOnly == "unconsumed" {
		// 2.3: "unconsumed" = 未读 AND 未处理。Agent 已处理的事件（processed_by_agent=1）
		// 不再注入/展示，避免已解决问题反复打扰（D2 已读/已处理分离）。
		q += " WHERE consumed_by_agent = 0 AND processed_by_agent = 0"
	}
	q += " ORDER BY created_at DESC LIMIT 50"
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []map[string]any
	for rows.Next() {
		var id, typ, entityType, entityID, summary, createdAt string
		var consumed, processed int
		if err := rows.Scan(&id, &typ, &entityType, &entityID, &summary, &createdAt, &consumed, &processed); err != nil {
			return nil, err
		}
		events = append(events, map[string]any{
			"id": id, "type": typ, "entity_type": entityType, "entity_id": entityID,
			"summary": summary, "created_at": createdAt, "consumed_by_agent": consumed == 1,
			"processed_by_agent": processed == 1,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if events == nil {
		events = []map[string]any{}
	}
	return events, nil
}

func MarkEventsConsumed() error {
	db, err := pmdb.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = execBusy(db, "UPDATE events SET consumed_by_agent = 1 WHERE consumed_by_agent = 0")
	if err != nil {
		return err
	}
	writeLastBriefingConsumedAt(u.NowISO())
	return nil
}

// LastBriefingConsumedAt returns the ISO timestamp of the last aipm_mark_consumed call.
func LastBriefingConsumedAt() string {
	dir, err := pmdb.RuntimeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, "cache", "last-briefing-consumed-at.txt"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func writeLastBriefingConsumedAt(iso string) {
	dir, err := pmdb.RuntimeDir()
	if err != nil || iso == "" {
		return
	}
	cacheDir := filepath.Join(dir, "cache")
	_ = os.MkdirAll(cacheDir, 0755)
	_ = os.WriteFile(filepath.Join(cacheDir, "last-briefing-consumed-at.txt"), []byte(iso), 0644)
}

func GetUnconsumedEvents() ([]map[string]any, error) {
	return ListEvents("unconsumed")
}

// ============================================================
// Feedback — delegated to remote API (feedback.go)
//   Compatible with Python pmai feedback server.
//   CLI: aipmc feedback add --label bug|suggestion --content "..."
//   CLI: aipmc feedback list [--label bug|suggestion]
// ============================================================

// ---- Agent Profiles ----

func CreateAgentProfile(name, role, capabilities string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	id := u.Slug("agent")
	now := u.NowISO()
	if role == "" {
		role = "coder"
	}
	if capabilities == "" {
		capabilities = "[]"
	}
	_, err = execBusy(db, "INSERT INTO agent_profiles (id, name, role, capabilities, status, created_at, updated_at) VALUES (?, ?, ?, ?, 'active', ?, ?)", id, name, role, capabilities, now, now)
	if err != nil {
		return nil, err
	}
	_ = pmdb.SyncFTS5Entity(db, "agent", id, name, name+" "+role)
	return GetAgentProfile(id)
}

func GetAgentProfile(id string) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	row := db.QueryRow("SELECT id, name, role, capabilities, status, created_at, updated_at FROM agent_profiles WHERE id = ?", id)
	a := map[string]any{}
	var caps string
	var aid, aname, arole, astatus, acreatedAt, aupdatedAt string
	if err := row.Scan(&aid, &aname, &arole, &caps, &astatus, &acreatedAt, &aupdatedAt); err != nil {
		return nil, err
	}
	a["id"] = aid
	a["name"] = aname
	a["role"] = arole
	a["status"] = astatus
	a["created_at"] = acreatedAt
	a["updated_at"] = aupdatedAt
	a["capabilities"] = u.ParseJSONList(caps)
	return a, nil
}

func ListAgentProfiles() ([]map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT id, name, role, capabilities, status, created_at, updated_at FROM agent_profiles ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []map[string]any
	for rows.Next() {
		a := map[string]any{}
		var caps string
		var id, name, role, status, createdAt, updatedAt string
		if err := rows.Scan(&id, &name, &role, &caps, &status, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		a["id"] = id
		a["name"] = name
		a["role"] = role
		a["status"] = status
		a["created_at"] = createdAt
		a["updated_at"] = updatedAt
		a["capabilities"] = u.ParseJSONList(caps)
		result = append(result, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if result == nil {
		result = []map[string]any{}
	}
	return result, nil
}

func UpdateAgentProfile(id string, payload map[string]any) (map[string]any, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	row := db.QueryRow("SELECT id, name, role, capabilities, status FROM agent_profiles WHERE id = ?", id)
	var existingName, existingRole string
	var caps string
	var existingStatus string
	var existingID string
	if err := row.Scan(&existingID, &existingName, &existingRole, &caps, &existingStatus); err != nil {
		return nil, err
	}
	setParts := []string{}
	args := []any{}
	for k, v := range payload {
		switch k {
		case "name", "role", "status":
			setParts = append(setParts, k+" = ?")
			args = append(args, v)
		}
	}
	if len(setParts) == 0 {
		return GetAgentProfile(id)
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, u.NowISO())
	args = append(args, id)
	_, err = execBusy(db, "UPDATE agent_profiles SET "+strings.Join(setParts, ", ")+" WHERE id = ?", args...)
	if err != nil {
		return nil, err
	}
	a, _ := GetAgentProfile(id)
	_ = pmdb.SyncFTS5Entity(db, "agent", id, u.Str(a["name"]), u.Str(a["name"])+" "+u.Str(a["role"]))
	return a, nil
}

// ============================================================
// Graph Edges
// ============================================================

// Allowed edge types for graph_edges (pipeline-auto-derived + agent-declared relationships).
var allowedEdgeTypes = map[string]bool{
	"file_touch":   true,
	"file_read":    true,
	"mentions":     true,
	"derived_from": true,
	"same_session": true,
	"implements":   true,
	// Agent-declared relations (mirrored from links table via CreateLink dual-write)
	"fixes":      true,
	"blocked_by": true,
	"depends_on": true,
	"relates_to": true,
	"applies_to": true,
	"supersedes": true,
}

// storeAllowedEdgeTypes mirrors allowedEdgeTypes for use within the store package.
var storeAllowedEdgeTypes = allowedEdgeTypes

// relationWeight maps a link relation type to a graph edge weight.
// Higher weight = stronger relationship.
func relationWeight(relation string) float64 {
	switch relation {
	case "implements", "fixes":
		return 1.0
	case "blocked_by", "depends_on":
		return 0.8
	case "relates_to":
		return 0.5
	default:
		return 0.5
	}
}

func CreateGraphEdge(sourceType, sourceID, edgeType, targetType, targetID string, weight float64, evidence map[string]any) error {
	return CreateGraphEdgeFor("", sourceType, sourceID, edgeType, targetType, targetID, weight, evidence)
}

// CreateGraphEdgeFor writes a graph edge into a specific project's database;
// empty projectPath resolves to the cwd project.
func CreateGraphEdgeFor(projectPath, sourceType, sourceID, edgeType, targetType, targetID string, weight float64, evidence map[string]any) error {
	if !allowedEdgeTypes[edgeType] {
		return fmt.Errorf("edge_type '%s' is not allowed", edgeType)
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return err
	}
	defer db.Close()
	var edgeKey string
	if err := db.QueryRow("SELECT json_array(?, ?, ?, ?, ?)", sourceType, sourceID, edgeType, targetType, targetID).Scan(&edgeKey); err != nil {
		return fmt.Errorf("graph edge key: %w", err)
	}
	id := pmdb.CanonicalGraphEdgeID(edgeKey)
	now := u.NowISO()
	evJSON := u.JsonStr(evidence)
	_, err = execBusy(db, "INSERT OR IGNORE INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
		id, sourceType, sourceID, edgeType, targetType, targetID, weight, evJSON, now)
	return err
}

func ListGraphEdges(sourceID, targetID, edgeType string) ([]map[string]any, error) {
	return ListGraphEdgesFor("", sourceID, targetID, edgeType)
}

// ListGraphEdgesFor reads graph edges from a specific project's database;
// empty projectPath resolves to the cwd project.
func ListGraphEdgesFor(projectPath, sourceID, targetID, edgeType string) ([]map[string]any, error) {
	var edges []map[string]any
	err := retryOnBusy(func() error {
		var e error
		edges, e = listGraphEdgesFor(projectPath, sourceID, targetID, edgeType)
		return e
	})
	return edges, err
}

func listGraphEdgesFor(projectPath, sourceID, targetID, edgeType string) ([]map[string]any, error) {
	// A 方案（8/27）：file_assoc 高频读改用进程内共享连接，去掉每请求 Open/Close。
	db, err := pmdb.SharedProject(projectPath)
	if err != nil {
		return nil, err
	}
	q := "SELECT id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at FROM graph_edges WHERE 1=1"
	var args []any
	if sourceID != "" {
		q += " AND source_id = ?"
		args = append(args, sourceID)
	}
	if targetID != "" {
		q += " AND target_id = ?"
		args = append(args, targetID)
	}
	if edgeType != "" {
		q += " AND edge_type = ?"
		args = append(args, edgeType)
	}
	q += " ORDER BY weight DESC LIMIT 200"
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var edges []map[string]any
	for rows.Next() {
		var id, st, sid, et, tt, tid, evJSON, ca string
		var w float64
		if err := rows.Scan(&id, &st, &sid, &et, &tt, &tid, &w, &evJSON, &ca); err != nil {
			return nil, err
		}
		edges = append(edges, map[string]any{
			"id": id, "source_type": st, "source_id": sid, "edge_type": et,
			"target_type": tt, "target_id": tid, "weight": w,
			"evidence_json": evJSON, "created_at": ca,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if edges == nil {
		edges = []map[string]any{}
	}
	return edges, nil
}

// ListTaskFileAssoc returns taskID → sorted []file paths for tasks of the given
// status, derived from graph_edges(file_touch) JOIN commits (commit.task_id).
// Unlike ListGraphEdges (ORDER BY weight DESC LIMIT 200), this is scoped by task
// status and NOT subject to the top-200 weight cap — P0 ④a agent_briefing needs
// ALL current-task file associations, not just the highest-weight edges.
// Returns an empty map on error (caller degrades gracefully, no injection budget).
func ListTaskFileAssoc(status string) map[string][]string {
	db, err := pmdb.OpenProject("")
	if err != nil {
		u.LogShared("STORE", "task_file_assoc open_err=%v", err)
		return map[string][]string{}
	}
	defer db.Close()
	q := `SELECT COALESCE(ct.task_id, c.task_id, ''), g.evidence_json
	      FROM graph_edges g
	      JOIN commits c ON c.id = g.target_id
	      LEFT JOIN commit_tasks ct ON ct.commit_id = c.id
	      WHERE g.edge_type = 'file_touch' AND COALESCE(ct.task_id, c.task_id, '') != ''`
	var args []any
	if status != "" {
		q += ` AND COALESCE(ct.task_id, c.task_id) IN (SELECT id FROM tasks WHERE status = ?)`
		args = append(args, status)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		u.LogShared("STORE", "task_file_assoc query_err=%v", err)
		return map[string][]string{}
	}
	defer rows.Close()

	files := map[string]map[string]bool{} // taskID → file set
	for rows.Next() {
		var tid, evJSON string
		if err := rows.Scan(&tid, &evJSON); err != nil {
			continue
		}
		if evJSON == "" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(evJSON), &ev) != nil {
			continue
		}
		intersect, _ := ev["intersect"].([]any)
		for _, f := range intersect {
			fp := u.Str(f)
			if fp == "" {
				continue
			}
			if files[tid] == nil {
				files[tid] = map[string]bool{}
			}
			files[tid][fp] = true
		}
	}
	result := make(map[string][]string, len(files))
	for tid, set := range files {
		lst := make([]string, 0, len(set))
		for f := range set {
			lst = append(lst, f)
		}
		sort.Strings(lst)
		result[tid] = lst
	}
	return result
}
