package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// CommitMigrationStats summarizes a MigrateCommitCanonicalIDs run.
type CommitMigrationStats struct {
	Renamed    int `json:"renamed"`    // legacy ids rewritten to canonical ids
	Merged     int `json:"merged"`     // duplicate hash rows collapsed
	Tasks      int `json:"tasks"`      // commit_tasks relations created
	Unresolved int `json:"unresolved"` // rows left alone (empty/short/invalid hash)
}

// CanonicalCommitID returns the deterministic commits.id for a semantic record
// key (the exact text produced by SQLite json_array(commit_hash)):
//
//	"commit-" + hex(sha256(recordKey))[:16]
func CanonicalCommitID(recordKey string) string {
	sum := sha256.Sum256([]byte(recordKey))
	return "commit-" + hex.EncodeToString(sum[:8])
}

// ValidCommitHash reports whether h is a lowercase git object hash of the
// historically accepted form (4–64 hex chars). It intentionally matches the
// store-level validator: new writes are normalized to a full SHA before use.
func ValidCommitHash(h string) bool {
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

func isFullCommitHash(h string) bool {
	return (len(h) == 40 || len(h) == 64) && ValidCommitHash(h)
}

// CommitRecordKey returns the SQLite json_array(commit_hash) text used as the
// semantic record key. Always ask SQLite for the exact JSON encoding instead
// of hand-building it in Go (same contract as CanonicalLinkID).
func CommitRecordKey(q interface {
	QueryRow(string, ...any) *sql.Row
}, commitHash string) (string, error) {
	var key string
	if err := q.QueryRow("SELECT json_array(?)", commitHash).Scan(&key); err != nil {
		return "", err
	}
	return key, nil
}

func repoRootForCommitCheck(projectPath string) string {
	if projectPath != "" {
		return projectPath
	}
	d, err := RuntimeDir()
	if err != nil {
		return ""
	}
	return filepath.Dir(d)
}

func gitTrimmedOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func gitRepoAvailable(root string) bool {
	if root == "" {
		return false
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return false
	}
	_, err := gitTrimmedOut(root, "rev-parse", "--git-dir")
	return err == nil
}

// CanonicalCommitHash resolves ref to the repository's full git SHA when git
// is available. It preserves the store-level safety contract from feedback #40:
// inside a git repository, a hash that git cannot resolve is rejected; outside
// a repository (tests / non-git projects) the validated input is returned as-is.
func CanonicalCommitHash(projectPath, ref string) (string, error) {
	root := repoRootForCommitCheck(projectPath)
	if !gitRepoAvailable(root) {
		return ref, nil
	}
	out, err := gitTrimmedOut(root, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err == nil && out != "" {
		return out, nil
	}
	if out != "" {
		return "", fmt.Errorf("commit_hash %q 在仓库 %s 中无法解析：%s（前缀有歧义时请传更长的 SHA）", ref, root, out)
	}
	return "", fmt.Errorf("commit_hash %q 在仓库 %s 中不存在——git 找不到该对象，账本拒绝记录一笔无法溯源的提交；"+
		"请用 `git rev-parse HEAD` 取本仓库完整 SHA，若该提交属于另一个仓库请把 project_path 指向那个仓库", ref, root)
}

// normalizeStoredCommitHash canonicalizes an existing commit_hash during
// migration. Full 40/64-char SHA values are accepted without a git lookup
// (they may come from another clone or a pruned history); short hashes are
// resolved through git only when a repository is available, and ambiguous /
// missing short hashes are left unresolved rather than guessed.
func normalizeStoredCommitHash(projectPath, raw string) (string, bool) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if !ValidCommitHash(h) {
		return raw, false
	}
	if isFullCommitHash(h) {
		return h, true
	}
	root := repoRootForCommitCheck(projectPath)
	if !gitRepoAvailable(root) {
		return h, false
	}
	out, err := gitTrimmedOut(root, "rev-parse", "--verify", "--quiet", h+"^{commit}")
	if err != nil || out == "" || !isFullCommitHash(out) {
		return h, false
	}
	return out, true
}

type commitMigrationRow struct {
	ID              string
	Title           string
	Summary         string
	EvidenceSummary string
	ReviewNotes     string
	Branch          string
	CommitHash      string
	TaskID          string
	DecisionID      string
	Status          string
	TestStatus      string
	ReviewStatus    string
	FilesJSON       string
	CreatedAt       string
	UpdatedAt       string
}

func loadCommitMigrationRows(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) ([]commitMigrationRow, error) {
	rows, err := q.Query(`SELECT id, COALESCE(title,''), COALESCE(summary,''), COALESCE(evidence_summary,''),
 COALESCE(review_notes,''), COALESCE(branch,''), COALESCE(commit_hash,''), COALESCE(task_id,''),
 COALESCE(decision_id,''), COALESCE(status,''), COALESCE(test_status,''), COALESCE(review_status,''),
 COALESCE(files_json,'[]'), COALESCE(created_at,''), COALESCE(updated_at,'')
 FROM commits`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []commitMigrationRow
	for rows.Next() {
		var r commitMigrationRow
		if err := rows.Scan(&r.ID, &r.Title, &r.Summary, &r.EvidenceSummary, &r.ReviewNotes,
			&r.Branch, &r.CommitHash, &r.TaskID, &r.DecisionID, &r.Status, &r.TestStatus,
			&r.ReviewStatus, &r.FilesJSON, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func commitTasksTableExists(q interface {
	QueryRow(string, ...any) *sql.Row
}) bool {
	var n int
	if err := q.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='commit_tasks'").Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func commitsNeedCanonicalMigration(d *sql.DB, repoRoot string) (bool, error) {
	rows, err := loadCommitMigrationRows(d)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		// Even with no commits, an old database still needs the commit_tasks
		// table created as part of the v13 schema.
		return !commitTasksTableExists(d), nil
	}
	seenHash := map[string]bool{}
	for _, r := range rows {
		norm, ok := normalizeStoredCommitHash(repoRoot, r.CommitHash)
		if !ok {
			continue
		}
		if seenHash[norm] {
			return true, nil
		}
		seenHash[norm] = true
		key, err := CommitRecordKey(d, norm)
		if err != nil {
			return false, err
		}
		if CanonicalCommitID(key) != r.ID {
			return true, nil
		}
	}
	if !commitTasksTableExists(d) {
		return true, nil
	}
	var missing int
	err = d.QueryRow(`SELECT EXISTS(
 SELECT 1 FROM commits c
 WHERE c.task_id IS NOT NULL AND c.task_id <> ''
   AND NOT EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=c.id AND ct.task_id=c.task_id)
)`).Scan(&missing)
	return missing != 0, err
}

func reviewRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "approved":
		return 4
	case "pending":
		return 3
	case "rejected":
		return 2
	case "auto":
		return 1
	default:
		return 0
	}
}

func testRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "passed":
		return 3
	case "failed":
		return 2
	case "auto":
		return 1
	default:
		return 0
	}
}

func strictestReviewStatus(a, b string) string {
	sa, sb := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if (sa == "approved" && sb == "rejected") || (sa == "rejected" && sb == "approved") {
		// Contradictory duplicate rows for the same commit must not silently
		// collapse to "approved" (would bypass the review gate); prefer the
		// safe-fail verdict.
		return "rejected"
	}
	if reviewRank(b) > reviewRank(a) {
		return b
	}
	return a
}

func strictestTestStatus(a, b string) string {
	sa, sb := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if (sa == "passed" && sb == "failed") || (sa == "failed" && sb == "passed") {
		return "failed"
	}
	if testRank(b) > testRank(a) {
		return b
	}
	return a
}

func commitRowIsEmptyFiles(s string) bool {
	t := strings.TrimSpace(s)
	return t == "" || t == "[]" || t == "null"
}

func latestCommitRow(rows []commitMigrationRow, canonicalID string) commitMigrationRow {
	best := rows[0]
	for _, r := range rows[1:] {
		switch {
		case r.UpdatedAt > best.UpdatedAt:
			best = r
		case r.UpdatedAt == best.UpdatedAt && r.ID == canonicalID && best.ID != canonicalID:
			best = r
		case r.UpdatedAt == best.UpdatedAt && r.CreatedAt > best.CreatedAt:
			best = r
		}
	}
	return best
}

func mergeCommitRows(rows []commitMigrationRow, canonicalID, normalizedHash string, taskIDs []string) commitMigrationRow {
	merged := latestCommitRow(rows, canonicalID)
	bestID := merged.ID
	merged.ID = canonicalID
	merged.CommitHash = normalizedHash
	if len(taskIDs) > 0 {
		merged.TaskID = taskIDs[0]
	} else {
		merged.TaskID = ""
	}
	for _, r := range rows {
		if r.ID == bestID {
			continue
		}
		merged.ReviewStatus = strictestReviewStatus(merged.ReviewStatus, r.ReviewStatus)
		merged.TestStatus = strictestTestStatus(merged.TestStatus, r.TestStatus)
		if strings.TrimSpace(merged.Title) == "" {
			merged.Title = r.Title
		}
		if strings.TrimSpace(merged.Summary) == "" {
			merged.Summary = r.Summary
		}
		if strings.TrimSpace(merged.EvidenceSummary) == "" {
			merged.EvidenceSummary = r.EvidenceSummary
		}
		if strings.TrimSpace(merged.ReviewNotes) == "" {
			merged.ReviewNotes = r.ReviewNotes
		}
		if strings.TrimSpace(merged.Branch) == "" {
			merged.Branch = r.Branch
		}
		if strings.TrimSpace(merged.DecisionID) == "" {
			merged.DecisionID = r.DecisionID
		}
		if commitRowIsEmptyFiles(merged.FilesJSON) && !commitRowIsEmptyFiles(r.FilesJSON) {
			merged.FilesJSON = r.FilesJSON
		}
		if merged.CreatedAt == "" || (r.CreatedAt != "" && r.CreatedAt < merged.CreatedAt) {
			merged.CreatedAt = r.CreatedAt
		}
		if r.UpdatedAt > merged.UpdatedAt {
			merged.UpdatedAt = r.UpdatedAt
		}
	}
	return merged
}

// upsertCommitRow uses UPDATE then INSERT (not ON CONFLICT DO UPDATE) because
// the commit-search trigger inserts into a pending queue and SQLite's upsert
// path can otherwise raise a spurious UNIQUE error (same reason sync/applyChange
// uses this pattern).
func upsertCommitRow(tx *sql.Tx, r commitMigrationRow) error {
	set := `title=?, summary=?, evidence_summary=?, review_notes=?, branch=?, commit_hash=?,
 task_id=?, decision_id=?, status=?, test_status=?, review_status=?, files_json=?, created_at=?, updated_at=?`
	args := []any{r.Title, r.Summary, r.EvidenceSummary, r.ReviewNotes, r.Branch, r.CommitHash,
		r.TaskID, r.DecisionID, r.Status, r.TestStatus, r.ReviewStatus, r.FilesJSON, r.CreatedAt, r.UpdatedAt}
	res, err := tx.Exec("UPDATE commits SET "+set+" WHERE id=?", append(args, r.ID)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = tx.Exec(`INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash,
 task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Title, r.Summary, r.EvidenceSummary, r.ReviewNotes, r.Branch, r.CommitHash,
		r.TaskID, r.DecisionID, r.Status, r.TestStatus, r.ReviewStatus, r.FilesJSON, r.CreatedAt, r.UpdatedAt)
	return err
}

func linkSemanticKey(q interface {
	QueryRow(string, ...any) *sql.Row
}, sourceType, sourceID, relation, targetType, targetID string) (string, error) {
	var key string
	err := q.QueryRow(`SELECT json_array(?, ?, ?, ?, ?)`, sourceType, sourceID, relation, targetType, targetID).Scan(&key)
	return key, err
}

type commitLinkChange struct {
	OldKey  string
	NewKey  string
	OldID   string
	NewID   string
	NewJSON string
}

func remapLinksForCommit(tx *sql.Tx, oldID, newID string) ([]commitLinkChange, error) {
	rows, err := tx.Query(`SELECT id, source_type, source_id, relation, target_type, target_id, note, created_at
 FROM links WHERE (source_type='commit' AND source_id=?) OR (target_type='commit' AND target_id=?)`, oldID, oldID)
	if err != nil {
		return nil, err
	}
	type linkRow struct {
		id, st, sid, rel, tt, tid, note, created string
	}
	var links []linkRow
	for rows.Next() {
		var l linkRow
		if err := rows.Scan(&l.id, &l.st, &l.sid, &l.rel, &l.tt, &l.tid, &l.note, &l.created); err != nil {
			rows.Close()
			return nil, err
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var changes []commitLinkChange
	for _, l := range links {
		oldKey, err := linkSemanticKey(tx, l.st, l.sid, l.rel, l.tt, l.tid)
		if err != nil {
			return nil, err
		}
		ns, nsi, nt, nti := l.st, l.sid, l.tt, l.tid
		if ns == "commit" && nsi == oldID {
			nsi = newID
		}
		if nt == "commit" && nti == oldID {
			nti = newID
		}
		newKey, err := linkSemanticKey(tx, ns, nsi, l.rel, nt, nti)
		if err != nil {
			return nil, err
		}
		if oldKey == newKey {
			continue
		}
		var conflictID string
		err = tx.QueryRow(`SELECT id FROM links WHERE source_type=? AND source_id=? AND relation=? AND target_type=? AND target_id=? AND id<>? LIMIT 1`,
			ns, nsi, l.rel, nt, nti, l.id).Scan(&conflictID)
		switch {
		case err == nil:
			// A semantic duplicate already exists. Preserve the existing row,
			// but carry over a non-empty note when the existing one is empty.
			if strings.TrimSpace(l.note) != "" {
				if _, uerr := tx.Exec(`UPDATE links SET note=CASE WHEN trim(note)='' THEN ? ELSE note END WHERE id=?`, l.note, conflictID); uerr != nil {
					return nil, uerr
				}
			}
			if _, derr := tx.Exec("DELETE FROM links WHERE id=?", l.id); derr != nil {
				return nil, derr
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE links SET source_type=?, source_id=?, relation=?, target_type=?, target_id=? WHERE id=?`,
			ns, nsi, l.rel, nt, nti, l.id); err != nil {
			return nil, err
		}
		var payload string
		if err := tx.QueryRow(`SELECT json_object('id', id, 'source_type', source_type, 'source_id', source_id,
 'relation', relation, 'target_type', target_type, 'target_id', target_id, 'note', note, 'created_at', created_at)
 FROM links WHERE id=?`, l.id).Scan(&payload); err != nil {
			return nil, err
		}
		newLinkID := CanonicalLinkID(newKey)
		changes = append(changes, commitLinkChange{OldKey: oldKey, NewKey: newKey, OldID: l.id, NewID: newLinkID, NewJSON: payload})
	}
	return changes, nil
}

func remapGraphCommitRefs(tx *sql.Tx, oldID, newID string) error {
	for _, col := range []struct {
		typCol, idCol, otherID string
	}{
		{"source_type", "source_id", newID},
		{"target_type", "target_id", newID},
	} {
		rows, err := tx.Query(`SELECT id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json
 FROM graph_edges WHERE `+col.typCol+`='commit' AND `+col.idCol+`=?`, oldID)
		if err != nil {
			return err
		}
		type edgeRow struct {
			id, st, sid, et, tt, tid, ev string
			weight                       float64
		}
		var edges []edgeRow
		for rows.Next() {
			var e edgeRow
			if err := rows.Scan(&e.id, &e.st, &e.sid, &e.et, &e.tt, &e.tid, &e.weight, &e.ev); err != nil {
				rows.Close()
				return err
			}
			edges = append(edges, e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, e := range edges {
			ns, nsi, nt, nti := e.st, e.sid, e.tt, e.tid
			if ns == "commit" && nsi == oldID {
				nsi = newID
			}
			if nt == "commit" && nti == oldID {
				nti = newID
			}
			var conflictID string
			err := tx.QueryRow(`SELECT id FROM graph_edges WHERE source_type=? AND source_id=? AND edge_type=? AND target_type=? AND target_id=? AND id<>? LIMIT 1`,
				ns, nsi, e.et, nt, nti, e.id).Scan(&conflictID)
			switch {
			case err == nil:
				// Keep the existing edge; the canonical duplicate already carries
				// the same relationship. Drop the old-id edge.
				if _, derr := tx.Exec("DELETE FROM graph_edges WHERE id=?", e.id); derr != nil {
					return derr
				}
			case errors.Is(err, sql.ErrNoRows):
				var edgeKey string
				if kerr := tx.QueryRow("SELECT json_array(?, ?, ?, ?, ?)", ns, nsi, e.et, nt, nti).Scan(&edgeKey); kerr != nil {
					return kerr
				}
				if _, uerr := tx.Exec(`UPDATE graph_edges SET id=?, source_type=?, source_id=?, target_type=?, target_id=? WHERE id=?`,
					CanonicalGraphEdgeID(edgeKey), ns, nsi, nt, nti, e.id); uerr != nil {
					return uerr
				}
			default:
				return err
			}
		}
	}
	return nil
}

func remapThreadCommitRefs(tx *sql.Tx, oldID, newID string) error {
	rows, err := tx.Query(`SELECT thread_id, note, added_at FROM thread_items WHERE entity_type='commit' AND entity_id=?`, oldID)
	if err != nil {
		return err
	}
	type itemRow struct{ threadID, note, added string }
	var items []itemRow
	for rows.Next() {
		var it itemRow
		if err := rows.Scan(&it.threadID, &it.note, &it.added); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, it := range items {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM thread_items WHERE thread_id=? AND entity_type='commit' AND entity_id=?`, it.threadID, newID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			if _, err := tx.Exec(`DELETE FROM thread_items WHERE thread_id=? AND entity_type='commit' AND entity_id=?`, it.threadID, oldID); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(`UPDATE thread_items SET entity_id=? WHERE thread_id=? AND entity_type='commit' AND entity_id=?`, newID, it.threadID, oldID); err != nil {
			return err
		}
	}
	return nil
}

func remapSessionEntityRefs(tx *sql.Tx, oldID, newID string) error {
	rows, err := tx.Query(`SELECT session_id, entity_refs FROM session_summaries WHERE entity_refs LIKE ?`, "%"+oldID+"%")
	if err != nil {
		return err
	}
	type sessionRow struct{ id, refs string }
	var sessions []sessionRow
	for rows.Next() {
		var s sessionRow
		if err := rows.Scan(&s.id, &s.refs); err != nil {
			rows.Close()
			return err
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, s := range sessions {
		var arr []any
		if err := json.Unmarshal([]byte(s.refs), &arr); err != nil {
			continue
		}
		changed := false
		seen := map[string]bool{}
		out := make([]any, 0, len(arr))
		for _, item := range arr {
			switch v := item.(type) {
			case string:
				if v == oldID {
					v = newID
					changed = true
				}
				if seen[v] {
					changed = true
					continue
				}
				seen[v] = true
				out = append(out, v)
			case map[string]any:
				if id, _ := v["id"].(string); id == oldID {
					typ, _ := v["type"].(string)
					if typ == "" || typ == "commit" {
						v["id"] = newID
						changed = true
					}
				}
				b, _ := json.Marshal(v)
				k := "obj:" + string(b)
				if seen[k] {
					changed = true
					continue
				}
				seen[k] = true
				out = append(out, v)
			default:
				b, _ := json.Marshal(v)
				k := "raw:" + string(b)
				if seen[k] {
					changed = true
					continue
				}
				seen[k] = true
				out = append(out, v)
			}
		}
		if !changed {
			continue
		}
		b, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE session_summaries SET entity_refs=? WHERE session_id=?`, string(b), s.id); err != nil {
			return err
		}
	}
	return nil
}

func remapCommitReferences(tx *sql.Tx, oldID, newID string) ([]commitLinkChange, error) {
	if _, err := tx.Exec(`UPDATE bugs SET commit_id=? WHERE commit_id=?`, newID, oldID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE events SET entity_id=? WHERE entity_type='commit' AND entity_id=?`, newID, oldID); err != nil {
		return nil, err
	}
	linkChanges, err := remapLinksForCommit(tx, oldID, newID)
	if err != nil {
		return nil, err
	}
	if err := remapGraphCommitRefs(tx, oldID, newID); err != nil {
		return nil, err
	}
	if err := remapThreadCommitRefs(tx, oldID, newID); err != nil {
		return nil, err
	}
	if err := remapSessionEntityRefs(tx, oldID, newID); err != nil {
		return nil, err
	}
	return linkChanges, nil
}

func ensureCommitTaskRow(tx *sql.Tx, commitID, taskID, createdAt string) (bool, error) {
	if commitID == "" || taskID == "" {
		return false, nil
	}
	if createdAt == "" {
		createdAt = ""
	}
	res, err := tx.Exec(`INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES (?, ?, ?)
 ON CONFLICT(commit_id, task_id) DO NOTHING`, commitID, taskID, createdAt)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func loadCommitTaskRelations(tx *sql.Tx, commitIDs []string) (map[string]string, error) {
	out := map[string]string{} // task_id -> earliest created_at
	if len(commitIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(commitIDs))
	args := make([]any, len(commitIDs))
	for i, id := range commitIDs {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := tx.Query(`SELECT task_id, MIN(created_at) FROM commit_tasks WHERE commit_id IN (`+strings.Join(ph, ",")+`) GROUP BY task_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tid, ts string
		if err := rows.Scan(&tid, &ts); err != nil {
			return nil, err
		}
		if tid != "" {
			out[tid] = ts
		}
	}
	return out, rows.Err()
}

func sortedTaskIDs(m map[string]string) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if m[ids[i]] != m[ids[j]] {
			return m[ids[i]] < m[ids[j]]
		}
		return ids[i] < ids[j]
	})
	return ids
}

func txTableExists(tx *sql.Tx, name string) (bool, error) {
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func txJSONArray(tx *sql.Tx, vals ...any) (string, error) {
	ph := make([]string, len(vals))
	for i := range vals {
		ph[i] = "?"
	}
	var key string
	err := tx.QueryRow("SELECT json_array("+strings.Join(ph, ",")+")", vals...).Scan(&key)
	return key, err
}

func rewriteJSONObject(payload *string, fn func(map[string]any)) *string {
	if payload == nil || *payload == "" {
		return payload
	}
	var obj map[string]any
	if json.Unmarshal([]byte(*payload), &obj) != nil || obj == nil {
		return payload
	}
	before, _ := json.Marshal(obj)
	fn(obj)
	after, err := json.Marshal(obj)
	if err != nil || string(before) == string(after) {
		return payload
	}
	v := string(after)
	return &v
}

// remapSyncRecord transforms a sync record key/payload after commit ids move
// from legacy random ids to canonical ids. It covers commits, commit_tasks and
// links (whose semantic key includes commit ids).
func remapSyncRecord(tx *sql.Tx, idMap map[string]string, tableName, key string, payload *string) (string, *string, bool, error) {
	switch tableName {
	case "commits":
		var arr []string
		if json.Unmarshal([]byte(key), &arr) != nil || len(arr) != 1 {
			return key, payload, false, nil
		}
		newID, ok := idMap[arr[0]]
		if !ok {
			return key, payload, false, nil
		}
		newKey, err := txJSONArray(tx, newID)
		if err != nil {
			return key, payload, false, err
		}
		newPayload := rewriteJSONObject(payload, func(obj map[string]any) { obj["id"] = newID })
		return newKey, newPayload, true, nil
	case "commit_tasks":
		var arr []string
		if json.Unmarshal([]byte(key), &arr) != nil || len(arr) != 2 {
			return key, payload, false, nil
		}
		newCommit, ok := idMap[arr[0]]
		if !ok {
			return key, payload, false, nil
		}
		newKey, err := txJSONArray(tx, newCommit, arr[1])
		if err != nil {
			return key, payload, false, err
		}
		newPayload := rewriteJSONObject(payload, func(obj map[string]any) { obj["commit_id"] = newCommit })
		return newKey, newPayload, true, nil
	case "links":
		var arr []string
		if json.Unmarshal([]byte(key), &arr) != nil || len(arr) != 5 {
			return key, payload, false, nil
		}
		ns, nsi, rel, nt, nti := arr[0], arr[1], arr[2], arr[3], arr[4]
		changed := false
		if ns == "commit" {
			if v, ok := idMap[nsi]; ok {
				nsi, changed = v, true
			}
		}
		if nt == "commit" {
			if v, ok := idMap[nti]; ok {
				nti, changed = v, true
			}
		}
		if !changed {
			return key, payload, false, nil
		}
		newKey, err := txJSONArray(tx, ns, nsi, rel, nt, nti)
		if err != nil {
			return key, payload, false, err
		}
		newLinkID := CanonicalLinkID(newKey)
		newPayload := rewriteJSONObject(payload, func(obj map[string]any) {
			obj["id"] = newLinkID
			obj["source_type"] = ns
			obj["source_id"] = nsi
			obj["relation"] = rel
			obj["target_type"] = nt
			obj["target_id"] = nti
		})
		return newKey, newPayload, true, nil
	default:
		return key, payload, false, nil
	}
}

// remapCommitSyncState updates local sync bookkeeping after commit ids are
// rewritten. It is intentionally best-effort when the sync tables do not exist
// (minimal test databases) and idempotent because already-migrated keys are
// unchanged.
func remapCommitSyncState(tx *sql.Tx, idMap map[string]string) error {
	if len(idMap) == 0 {
		return nil
	}
	for _, table := range []string{"_aipmc_sync_revisions", "_aipmc_sync_outbox", "_aipmc_sync_shadow", "_aipmc_sync_conflicts"} {
		ok, err := txTableExists(tx, table)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		switch table {
		case "_aipmc_sync_revisions":
			if err := remapSyncRevisions(tx, idMap); err != nil {
				return err
			}
		case "_aipmc_sync_outbox":
			if err := remapSyncOutbox(tx, idMap); err != nil {
				return err
			}
		case "_aipmc_sync_shadow":
			if err := remapSyncShadow(tx, idMap); err != nil {
				return err
			}
		case "_aipmc_sync_conflicts":
			if err := remapSyncConflicts(tx, idMap); err != nil {
				return err
			}
		}
	}
	return nil
}

func remapSyncRevisions(tx *sql.Tx, idMap map[string]string) error {
	rows, err := tx.Query(`SELECT table_name, record_key, version, deleted, base_json FROM _aipmc_sync_revisions
 WHERE table_name IN ('commits','commit_tasks','links')`)
	if err != nil {
		return err
	}
	type rrow struct {
		table, key string
		ver, del   int64
		base       *string
	}
	var list []rrow
	for rows.Next() {
		var r rrow
		var base sql.NullString
		if err := rows.Scan(&r.table, &r.key, &r.ver, &r.del, &base); err != nil {
			rows.Close()
			return err
		}
		if base.Valid {
			v := base.String
			r.base = &v
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range list {
		nk, nb, changed, err := remapSyncRecord(tx, idMap, r.table, r.key, r.base)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if _, err := tx.Exec("DELETE FROM _aipmc_sync_revisions WHERE table_name=? AND record_key=?", r.table, r.key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET version=excluded.version, deleted=excluded.deleted, base_json=excluded.base_json
 WHERE excluded.version >= _aipmc_sync_revisions.version`,
			r.table, nk, r.ver, r.del, nb); err != nil {
			return err
		}
	}
	return nil
}

func remapSyncOutbox(tx *sql.Tx, idMap map[string]string) error {
	rows, err := tx.Query(`SELECT op_id, table_name, record_key, payload_json FROM _aipmc_sync_outbox
 WHERE table_name IN ('commits','commit_tasks','links')`)
	if err != nil {
		return err
	}
	type orow struct {
		opID, table, key string
		payload          *string
	}
	var list []orow
	for rows.Next() {
		var r orow
		var p sql.NullString
		if err := rows.Scan(&r.opID, &r.table, &r.key, &p); err != nil {
			rows.Close()
			return err
		}
		if p.Valid {
			v := p.String
			r.payload = &v
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range list {
		nk, np, changed, err := remapSyncRecord(tx, idMap, r.table, r.key, r.payload)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if _, err := tx.Exec("UPDATE _aipmc_sync_outbox SET record_key=?, payload_json=? WHERE op_id=?", nk, np, r.opID); err != nil {
			return err
		}
	}
	return nil
}

func remapSyncShadow(tx *sql.Tx, idMap map[string]string) error {
	rows, err := tx.Query(`SELECT table_name, record_key, seq, payload_json, deleted FROM _aipmc_sync_shadow
 WHERE table_name IN ('commits','commit_tasks','links')`)
	if err != nil {
		return err
	}
	type srow struct {
		table, key string
		seq, del   int64
		payload    *string
	}
	var list []srow
	for rows.Next() {
		var r srow
		var p sql.NullString
		if err := rows.Scan(&r.table, &r.key, &r.seq, &p, &r.del); err != nil {
			rows.Close()
			return err
		}
		if p.Valid {
			v := p.String
			r.payload = &v
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range list {
		nk, np, changed, err := remapSyncRecord(tx, idMap, r.table, r.key, r.payload)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if _, err := tx.Exec("DELETE FROM _aipmc_sync_shadow WHERE table_name=? AND record_key=?", r.table, r.key); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO _aipmc_sync_shadow (table_name, record_key, seq, payload_json, deleted) VALUES (?, ?, ?, ?, ?)
 ON CONFLICT(table_name, record_key) DO UPDATE SET seq=excluded.seq, payload_json=excluded.payload_json, deleted=excluded.deleted
 WHERE excluded.seq > _aipmc_sync_shadow.seq`,
			r.table, nk, r.seq, np, r.del); err != nil {
			return err
		}
	}
	return nil
}

func remapSyncConflicts(tx *sql.Tx, idMap map[string]string) error {
	rows, err := tx.Query(`SELECT id, table_name, record_key, local_json, remote_json FROM _aipmc_sync_conflicts
 WHERE table_name IN ('commits','commit_tasks','links')`)
	if err != nil {
		return err
	}
	type crow struct {
		id, table, key string
		local, remote  *string
	}
	var list []crow
	for rows.Next() {
		var r crow
		var l, rem sql.NullString
		if err := rows.Scan(&r.id, &r.table, &r.key, &l, &rem); err != nil {
			rows.Close()
			return err
		}
		if l.Valid {
			v := l.String
			r.local = &v
		}
		if rem.Valid {
			v := rem.String
			r.remote = &v
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range list {
		nk, nl, changed, err := remapSyncRecord(tx, idMap, r.table, r.key, r.local)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		_, nr, _, err := remapSyncRecord(tx, idMap, r.table, r.key, r.remote)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE _aipmc_sync_conflicts SET record_key=?, local_json=?, remote_json=? WHERE id=?", nk, nl, nr, r.id); err != nil {
			return err
		}
	}
	return nil
}

// MigrateCommitCanonicalIDs applies M3 scheme A to local commits:
//   - normalize resolvable hashes (full SHA; short prefix via git when available)
//   - collapse same-hash rows into one canonical commit row
//   - migrate commits.task_id and existing commit_tasks rows into commit_tasks
//   - rewrite all known commit-id references (bugs/links/events/graph_edges/
//     thread_items/session_summaries)
//
// It is idempotent with a read-only fast path, suppresses sync capture during
// the rewrite, and leaves rows with empty/invalid/unresolved hashes untouched
// (they are local-only and filtered out of the sync registry).
func MigrateCommitCanonicalIDs(d *sql.DB, repoRoot string) (CommitMigrationStats, error) {
	var stats CommitMigrationStats
	need, err := commitsNeedCanonicalMigration(d, repoRoot)
	if err != nil || !need {
		return stats, err
	}
	tx, err := d.Begin()
	if err != nil {
		return stats, err
	}
	defer tx.Rollback()

	prevRemote := 0
	hadSyncState := false
	err = tx.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&prevRemote)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return stats, err
	}
	if err == nil {
		hadSyncState = true
		if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
			return stats, err
		}
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS commit_tasks (
 commit_id TEXT NOT NULL, task_id TEXT NOT NULL,
 created_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(commit_id, task_id))`); err != nil {
		return stats, err
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_commit_tasks_task ON commit_tasks(task_id)`); err != nil {
		return stats, err
	}
	rows, err := loadCommitMigrationRows(tx)
	if err != nil {
		return stats, err
	}

	type group struct {
		canonicalID string
		hash        string
		rows        []commitMigrationRow
	}
	groups := map[string]*group{}
	var unresolved []commitMigrationRow
	for _, r := range rows {
		norm, ok := normalizeStoredCommitHash(repoRoot, r.CommitHash)
		if !ok {
			stats.Unresolved++
			unresolved = append(unresolved, r)
			continue
		}
		key, kerr := CommitRecordKey(tx, norm)
		if kerr != nil {
			return stats, kerr
		}
		cid := CanonicalCommitID(key)
		g := groups[cid]
		if g == nil {
			g = &group{canonicalID: cid, hash: norm}
			groups[cid] = g
		}
		g.rows = append(g.rows, r)
	}

	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	idMap := map[string]string{}
	for _, cid := range ids {
		g := groups[cid]
		oldIDs := make([]string, 0, len(g.rows))
		for _, r := range g.rows {
			oldIDs = append(oldIDs, r.ID)
		}
		taskMap, terr := loadCommitTaskRelations(tx, oldIDs)
		if terr != nil {
			return stats, terr
		}
		for _, r := range g.rows {
			if r.TaskID != "" {
				if ts, ok := taskMap[r.TaskID]; !ok || (r.CreatedAt != "" && r.CreatedAt < ts) {
					taskMap[r.TaskID] = r.CreatedAt
				}
			}
		}
		taskIDs := sortedTaskIDs(taskMap)
		merged := mergeCommitRows(g.rows, cid, g.hash, taskIDs)
		if err := upsertCommitRow(tx, merged); err != nil {
			return stats, fmt.Errorf("upsert canonical commit %s: %w", cid, err)
		}
		// Move commit_tasks relations onto the canonical id before deleting
		// the legacy rows.
		for _, tid := range taskIDs {
			added, terr := ensureCommitTaskRow(tx, cid, tid, taskMap[tid])
			if terr != nil {
				return stats, terr
			}
			if added {
				stats.Tasks++
			}
		}
		for _, r := range g.rows {
			if r.ID == cid {
				continue
			}
			idMap[r.ID] = cid
			linkChanges, rerr := remapCommitReferences(tx, r.ID, cid)
			if rerr != nil {
				return stats, rerr
			}
			_ = linkChanges // link ids are canonicalized immediately below by MigrateLinkCanonicalIDs
			if _, derr := tx.Exec("DELETE FROM commits WHERE id=?", r.ID); derr != nil {
				return stats, derr
			}
			if _, derr := tx.Exec("DELETE FROM commit_tasks WHERE commit_id=?", r.ID); derr != nil {
				return stats, derr
			}
			stats.Renamed++
		}
		if len(g.rows) > 1 {
			stats.Merged += len(g.rows) - 1
		}
	}
	// Rows whose hash could not be normalized keep their legacy ids, but their
	// legacy task_id still gets a commit_tasks row so the canonical query path
	// works uniformly.
	for _, r := range unresolved {
		added, terr := ensureCommitTaskRow(tx, r.ID, r.TaskID, r.CreatedAt)
		if terr != nil {
			return stats, terr
		}
		if added {
			stats.Tasks++
		}
	}
	if err := remapCommitSyncState(tx, idMap); err != nil {
		return stats, err
	}

	if hadSyncState {
		if _, uerr := tx.Exec("UPDATE _aipmc_sync_state SET remote=? WHERE id=1", prevRemote); uerr != nil {
			return stats, uerr
		}
	}
	if err := tx.Commit(); err != nil {
		return stats, err
	}
	// The commit-search triggers queued the canonicalized rows; flush them now
	// so a migration during EnsureSchema does not leave stale FTS entries.
	_ = SyncPendingCommitSearch(d)
	return stats, nil
}

func syncStateHasRecord(tx *sql.Tx, tableName, recordKey string) (bool, error) {
	for _, table := range []string{"_aipmc_sync_revisions", "_aipmc_sync_outbox", "_aipmc_sync_shadow", "_aipmc_sync_conflicts"} {
		ok, err := txTableExists(tx, table)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE table_name=? AND record_key=?", tableName, recordKey).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

func commitRowJSONByID(tx *sql.Tx, id string) (string, error) {
	var payload string
	err := tx.QueryRow(`SELECT json_object('id', id, 'title', title, 'summary', summary,
 'evidence_summary', evidence_summary, 'review_notes', review_notes, 'branch', branch,
 'commit_hash', commit_hash, 'task_id', task_id, 'decision_id', decision_id,
 'status', status, 'test_status', test_status, 'review_status', review_status,
 'files_json', files_json, 'created_at', created_at, 'updated_at', updated_at)
 FROM commits WHERE id=?`, id).Scan(&payload)
	return payload, err
}

func commitTaskRowJSON(tx *sql.Tx, commitID, taskID string) (string, error) {
	var payload string
	err := tx.QueryRow(`SELECT json_object('commit_id', commit_id, 'task_id', task_id, 'created_at', created_at)
 FROM commit_tasks WHERE commit_id=? AND task_id=?`, commitID, taskID).Scan(&payload)
	return payload, err
}

func enqueueSyncInsert(tx *sql.Tx, tableName, recordKey, payload string) error {
	_, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox
 (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
 VALUES (lower(hex(randomblob(16))), ?, ?, 'insert', 0, ?, '', strftime('%Y-%m-%dT%H:%M:%SZ','now'))`,
		tableName, recordKey, payload)
	return err
}

// RekeyCommitID explicitly rewrites one legacy commit row to the canonical id
// derived from newHash, moving commit_tasks relations, references and local
// sync bookkeeping in one transaction. It is used when a short/unresolved hash
// row is later corrected to a full SHA (e.g. UpdateCommitFor commit_hash).
func RekeyCommitID(d *sql.DB, oldID, newHash string) error {
	if oldID == "" {
		return errors.New("old commit id is required")
	}
	newHash = strings.ToLower(strings.TrimSpace(newHash))
	if !ValidCommitHash(newHash) {
		return fmt.Errorf("invalid commit_hash %q", newHash)
	}
	key, err := CommitRecordKey(d, newHash)
	if err != nil {
		return err
	}
	cid := CanonicalCommitID(key)
	if cid == oldID {
		return nil
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	prevRemote, hadSyncState := 0, false
	captureEnabled := false
	err = tx.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&prevRemote)
	if err == nil {
		hadSyncState = true
		var enabled int
		if eerr := tx.QueryRow("SELECT enabled FROM _aipmc_sync_state WHERE id=1").Scan(&enabled); eerr != nil {
			return eerr
		}
		captureEnabled = enabled == 1
		if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var targetExists int
	if err := tx.QueryRow("SELECT COUNT(*) FROM commits WHERE id=?", cid).Scan(&targetExists); err != nil {
		return err
	}
	if targetExists > 0 {
		return fmt.Errorf("canonical commit %s already exists (cannot rekey %s)", cid, oldID)
	}
	all, err := loadCommitMigrationRows(tx)
	if err != nil {
		return err
	}
	var oldRow *commitMigrationRow
	for i := range all {
		if all[i].ID == oldID {
			r := all[i]
			oldRow = &r
			break
		}
	}
	if oldRow == nil {
		return fmt.Errorf("commit %s not found", oldID)
	}
	taskMap := map[string]string{}
	if oldRow.TaskID != "" {
		taskMap[oldRow.TaskID] = oldRow.CreatedAt
	}
	if rels, lerr := loadCommitTaskRelations(tx, []string{oldID}); lerr == nil {
		for tid, ts := range rels {
			if old, ok := taskMap[tid]; !ok || (ts != "" && ts < old) {
				taskMap[tid] = ts
			}
		}
	} else {
		return lerr
	}
	taskIDs := sortedTaskIDs(taskMap)
	// If this commit/link is already part of sync state, changing its hash
	// would orphan the old server key and cannot be auto-converged safely.
	// Refuse before any writes; the caller can create a fresh commit record.
	// Refuse hash changes for any commit already represented in sync state,
	// regardless of whether capture is currently enabled (e.g. after
	// `sync disable`, where outbox/revisions are preserved). Gating this on
	// enabled==1 let a disabled device rekey K1→K2 locally while the server
	// and peers stayed on K1.
	if hadSyncState {
		if msg, serr := commitSyncStateRefusal(tx, oldID, taskIDs); serr != nil {
			return serr
		} else if msg != "" {
			return errors.New(msg)
		}
	}
	merged := mergeCommitRows([]commitMigrationRow{*oldRow}, cid, newHash, taskIDs)
	if err := upsertCommitRow(tx, merged); err != nil {
		return err
	}
	if _, err := remapCommitReferences(tx, oldID, cid); err != nil {
		return err
	}
	for _, tid := range taskIDs {
		if _, err := ensureCommitTaskRow(tx, cid, tid, taskMap[tid]); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM commit_tasks WHERE commit_id=?", oldID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM commits WHERE id=?", oldID); err != nil {
		return err
	}
	if err := remapCommitSyncState(tx, map[string]string{oldID: cid}); err != nil {
		return err
	}
	// Unsynced local row rekeyed while capture is enabled: explicitly enqueue
	// the new canonical commit/relations at base 0. Capture is suppressed for
	// the rewrite itself, and `INSERT ... ON CONFLICT DO NOTHING` on an existing
	// commit_tasks row would not fire the trigger, so relying on the triggers
	// here would silently lose the sync op.
	// Only full 40/64-char SHAs enter the sync registry. A rekey to a short
	// hash must stay local-only; otherwise the explicit insert below would
	// poison the outbox and be rejected by the server validator.
	if captureEnabled && isFullCommitHash(newHash) {
		newKey, kerr := txJSONArray(tx, cid)
		if kerr != nil {
			return kerr
		}
		payload, perr := commitRowJSONByID(tx, cid)
		if perr != nil {
			return perr
		}
		if err := enqueueSyncInsert(tx, "commits", newKey, payload); err != nil {
			return err
		}
		for _, tid := range taskIDs {
			tkey, kerr := txJSONArray(tx, cid, tid)
			if kerr != nil {
				return kerr
			}
			tp, perr := commitTaskRowJSON(tx, cid, tid)
			if perr != nil {
				return perr
			}
			if err := enqueueSyncInsert(tx, "commit_tasks", tkey, tp); err != nil {
				return err
			}
		}
	}
	if hadSyncState {
		if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=? WHERE id=1", prevRemote); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_ = SyncPendingCommitSearch(d)
	if _, err := MigrateLinkCanonicalIDs(d); err != nil {
		return err
	}
	return nil
}

// commitSyncStateRefusal reports why changing the commit's hash is unsafe
// (commit key, any task relation, or any synced reference from links, bugs,
// graph_edges or thread_items is recorded in sync state). Returns "" when the
// commit is not part of sync state.
func commitSyncStateRefusal(tx *sql.Tx, oldID string, taskIDs []string) (string, error) {
	oldCommitKey, kerr := txJSONArray(tx, oldID)
	if kerr != nil {
		return "", kerr
	}
	if synced, serr := syncStateHasRecord(tx, "commits", oldCommitKey); serr != nil {
		return "", serr
	} else if synced {
		return fmt.Sprintf("commit %s is already part of sync state; changing commit_hash is not supported (create a new commit record instead)", oldID), nil
	}
	for _, tid := range taskIDs {
		oldTKey, kerr := txJSONArray(tx, oldID, tid)
		if kerr != nil {
			return "", kerr
		}
		if synced, serr := syncStateHasRecord(tx, "commit_tasks", oldTKey); serr != nil {
			return "", serr
		} else if synced {
			return fmt.Sprintf("commit %s task relation is already part of sync state; changing commit_hash is not supported", oldID), nil
		}
	}
	if ok, lerr := txTableExists(tx, "links"); lerr != nil {
		return "", lerr
	} else if ok {
		lrows, lqerr := tx.Query(`SELECT source_type, source_id, relation, target_type, target_id FROM links
 WHERE (source_type='commit' AND source_id=?) OR (target_type='commit' AND target_id=?)`, oldID, oldID)
		if lqerr != nil {
			return "", lqerr
		}
		var lkeys []string
		for lrows.Next() {
			var st, sid, rel, tt, tid string
			if err := lrows.Scan(&st, &sid, &rel, &tt, &tid); err != nil {
				lrows.Close()
				return "", err
			}
			k, kerr := linkSemanticKey(tx, st, sid, rel, tt, tid)
			if kerr != nil {
				lrows.Close()
				return "", kerr
			}
			lkeys = append(lkeys, k)
		}
		lrows.Close()
		for _, k := range lkeys {
			if synced, serr := syncStateHasRecord(tx, "links", k); serr != nil {
				return "", serr
			} else if synced {
				return fmt.Sprintf("a link referencing commit %s is already part of sync state; changing commit_hash is not supported", oldID), nil
			}
		}
	}
	// RekeyCommitID also remaps bugs.commit_id, graph_edges commit endpoints
	// and thread_items entity_id. If any such referencing row is already in sync
	// state, mutating it locally would orphan its server key / revisions and
	// diverge peers; refuse before any writes just like links.
	if ok, err := txTableExists(tx, "bugs"); err != nil {
		return "", err
	} else if ok {
		brows, qerr := tx.Query(`SELECT id FROM bugs WHERE commit_id=?`, oldID)
		if qerr != nil {
			return "", qerr
		}
		var bkeys []string
		for brows.Next() {
			var id string
			if err := brows.Scan(&id); err != nil {
				brows.Close()
				return "", err
			}
			k, kerr := txJSONArray(tx, id)
			if kerr != nil {
				brows.Close()
				return "", kerr
			}
			bkeys = append(bkeys, k)
		}
		if err := brows.Err(); err != nil {
			brows.Close()
			return "", err
		}
		brows.Close()
		for _, k := range bkeys {
			if synced, serr := syncStateHasRecord(tx, "bugs", k); serr != nil {
				return "", serr
			} else if synced {
				return fmt.Sprintf("a bug referencing commit %s is already part of sync state; changing commit_hash is not supported", oldID), nil
			}
		}
	}
	if ok, err := txTableExists(tx, "graph_edges"); err != nil {
		return "", err
	} else if ok {
		erows, qerr := tx.Query(`SELECT id FROM graph_edges WHERE (source_type='commit' AND source_id=?) OR (target_type='commit' AND target_id=?)`, oldID, oldID)
		if qerr != nil {
			return "", qerr
		}
		var ekeys []string
		for erows.Next() {
			var id string
			if err := erows.Scan(&id); err != nil {
				erows.Close()
				return "", err
			}
			k, kerr := txJSONArray(tx, id)
			if kerr != nil {
				erows.Close()
				return "", kerr
			}
			ekeys = append(ekeys, k)
		}
		if err := erows.Err(); err != nil {
			erows.Close()
			return "", err
		}
		erows.Close()
		for _, k := range ekeys {
			if synced, serr := syncStateHasRecord(tx, "graph_edges", k); serr != nil {
				return "", serr
			} else if synced {
				return fmt.Sprintf("a graph edge referencing commit %s is already part of sync state; changing commit_hash is not supported", oldID), nil
			}
		}
	}
	if ok, err := txTableExists(tx, "thread_items"); err != nil {
		return "", err
	} else if ok {
		trows, qerr := tx.Query(`SELECT thread_id, entity_type, entity_id FROM thread_items WHERE entity_type='commit' AND entity_id=?`, oldID)
		if qerr != nil {
			return "", qerr
		}
		var tkeys []string
		for trows.Next() {
			var tid, et, eid string
			if err := trows.Scan(&tid, &et, &eid); err != nil {
				trows.Close()
				return "", err
			}
			k, kerr := txJSONArray(tx, tid, et, eid)
			if kerr != nil {
				trows.Close()
				return "", kerr
			}
			tkeys = append(tkeys, k)
		}
		if err := trows.Err(); err != nil {
			trows.Close()
			return "", err
		}
		trows.Close()
		for _, k := range tkeys {
			if synced, serr := syncStateHasRecord(tx, "thread_items", k); serr != nil {
				return "", serr
			} else if synced {
				return fmt.Sprintf("a thread item referencing commit %s is already part of sync state; changing commit_hash is not supported", oldID), nil
			}
		}
	}
	return "", nil
}

// CommitHasSyncState reports whether the commit (or one of its task relations
// or synced references from links/bugs/graph_edges/thread_items) is recorded
// in local sync state — independent of whether capture is currently enabled.
// Used to refuse clearing commit_hash on a synced commit (which would silently
// stop sync capture for the row).
func CommitHasSyncState(d *sql.DB, id string) (bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_state WHERE id=1").Scan(&n); err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	seen := map[string]bool{}
	var taskIDs []string
	rows, qerr := tx.Query(`SELECT task_id FROM commit_tasks WHERE commit_id=?`, id)
	if qerr != nil {
		return false, qerr
	}
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			rows.Close()
			return false, err
		}
		if tid != "" && !seen[tid] {
			seen[tid] = true
			taskIDs = append(taskIDs, tid)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	var legacy sql.NullString
	if err := tx.QueryRow(`SELECT task_id FROM commits WHERE id=?`, id).Scan(&legacy); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	} else if legacy.Valid && legacy.String != "" && !seen[legacy.String] {
		taskIDs = append(taskIDs, legacy.String)
	}
	msg, rerr := commitSyncStateRefusal(tx, id, taskIDs)
	return msg != "", rerr
}
