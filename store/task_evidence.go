package store

import (
	"database/sql"
	"errors"
	"slices"
	"strings"

	pmdb "aipmc/db"
	"aipmc/u"
)

type CurrentDecision struct {
	ID, Title, Date, Text string
}

// CurrentTaskDecisions returns accepted decisions explicitly applied to this task or plan.
func CurrentTaskDecisions(taskID, planID string, limit int) ([]CurrentDecision, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`WITH RECURSIVE scoped(id) AS (
			SELECT source_id FROM links WHERE source_type = 'decision' AND relation = 'applies_to'
			AND ((target_type = 'task' AND target_id = ?) OR (target_type = 'plan' AND target_id = ?))
			UNION SELECT l.source_id FROM scoped s JOIN links l ON l.target_id = s.id
			JOIN decisions newer ON newer.id = l.source_id AND newer.status = 'accepted'
			WHERE l.source_type = 'decision' AND l.target_type = 'decision' AND l.relation = 'supersedes'
		)
		SELECT d.id, d.title, d.date, d.decision_text FROM scoped s JOIN decisions d ON d.id = s.id
		WHERE d.status = 'accepted' AND NOT EXISTS (
			SELECT 1 FROM links l JOIN decisions newer ON newer.id = l.source_id AND newer.status = 'accepted'
			WHERE l.source_type = 'decision' AND l.target_type = 'decision' AND l.target_id = d.id AND l.relation = 'supersedes'
		) ORDER BY d.date DESC, d.id DESC LIMIT ?`, taskID, planID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var decisions []CurrentDecision
	for rows.Next() {
		var d CurrentDecision
		if err := rows.Scan(&d.ID, &d.Title, &d.Date, &d.Text); err != nil {
			return nil, err
		}
		decisions = append(decisions, d)
	}
	return decisions, rows.Err()
}

func HasUnresolvedTaskDependencies(taskID string) (bool, error) {
	db, err := pmdb.Open()
	if err != nil {
		return false, err
	}
	defer db.Close()
	var blocked bool
	err = db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM links l
		WHERE l.source_type = 'task' AND l.source_id = ? AND l.relation IN ('depends_on', 'blocked_by')
		AND NOT COALESCE(CASE l.target_type
			WHEN 'task' THEN (SELECT status IN ('done', 'completed') FROM tasks WHERE id = l.target_id)
			WHEN 'plan' THEN (SELECT status IN ('done', 'completed') FROM plans WHERE id = l.target_id)
			WHEN 'bug' THEN (SELECT status IN ('resolved', 'closed') FROM bugs WHERE id = l.target_id)
			WHEN 'decision' THEN (SELECT status = 'accepted' FROM decisions WHERE id = l.target_id)
			WHEN 'commit' THEN (SELECT status IN ('committed', 'merged') FROM commits WHERE id = l.target_id)
		END, 0)
	)`, taskID).Scan(&blocked)
	return blocked, err
}

// LatestTaskWorkNote returns the latest substantive note, skipping status history.
func LatestTaskWorkNote(taskID string) (string, error) {
	db, err := pmdb.Open()
	if err != nil {
		return "", err
	}
	defer db.Close()
	var note string
	err = db.QueryRow(`SELECT content FROM task_notes
		WHERE task_id = ? AND mode <> 'system' AND trim(content) <> ''
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, taskID).Scan(&note)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return note, err
}

// HasRecentTaskEvidence checks work that can be recorded outside a Git commit.
func HasRecentTaskEvidence(taskID, since string) (bool, error) {
	db, err := pmdb.Open()
	if err != nil {
		return false, err
	}
	defer db.Close()
	var found bool
	err = db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM task_notes WHERE task_id = ? AND created_at >= ? AND mode <> 'system' AND trim(content) <> ''
		UNION ALL SELECT 1 FROM verification_log WHERE task_id = ? AND created_at >= ?
		UNION ALL SELECT 1 FROM links WHERE source_type = 'task' AND source_id = ?
			AND target_type = 'doc' AND relation = 'relates_to' AND created_at >= ?
	)`, taskID, since, taskID, since, taskID, since).Scan(&found)
	return found, err
}

func TaskArtifactPaths(task Task) ([]string, error) {
	var paths []string
	for _, doc := range task.RelatedDocs {
		if path := strings.TrimSpace(u.Str(doc)); path != "" {
			paths = append(paths, path)
		}
	}
	links, err := ListLinks(task.ID, "", "relates_to")
	for _, link := range links {
		if link["source_type"] == "task" && link["target_type"] == "doc" {
			paths = append(paths, u.Str(link["target_id"]))
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), err
}
