package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	pmdb "aipmc/db"
)

// TraceResult is the output of a graph trace operation.
type TraceResult struct {
	FromType string       `json:"from_type"`
	FromID   string       `json:"from_id"`
	Edges    []TraceEdge  `json:"edges"`
	Summary  TraceSummary `json:"summary"`
}

// TraceEdge is a single directed edge from the trace origin.
type TraceEdge struct {
	SourceType string  `json:"source_type"`
	SourceID   string  `json:"source_id"`
	EdgeType   string  `json:"edge_type"`
	TargetType string  `json:"target_type"`
	TargetID   string  `json:"target_id"`
	Weight     float64 `json:"weight"`
	Direction  string  `json:"direction"` // "out" or "in"
}

// TraceSummary provides aggregated stats for the trace.
type TraceSummary struct {
	TotalEdges        int            `json:"total_edges"`
	ByEdgeType        map[string]int `json:"by_edge_type"`
	ConnectedEntities map[string]int `json:"connected_entities"`
}

// TraceContext traces graph_edges from a given entity.
// direction: "out" (entity as source), "in" (entity as target), "both" (default).
// minWeight: minimum edge weight (0 = no filter).
// limit: max edges to return (0 = default 200).
func TraceContext(fromType, fromID, direction string, minWeight float64, limit int) (*TraceResult, error) {
	db, err := pmdb.Open()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	if limit <= 0 {
		limit = 200
	}

	var rows *sql.Rows

	switch direction {
	case "in":
		rows, err = db.Query(
			`SELECT source_type, source_id, edge_type, target_type, target_id, weight
			 FROM graph_edges WHERE target_type=? AND target_id=? AND weight>=?
			 ORDER BY weight DESC LIMIT ?`,
			fromType, fromID, minWeight, limit)
	case "out":
		rows, err = db.Query(
			`SELECT source_type, source_id, edge_type, target_type, target_id, weight
			 FROM graph_edges WHERE source_type=? AND source_id=? AND weight>=?
			 ORDER BY weight DESC LIMIT ?`,
			fromType, fromID, minWeight, limit)
	default: // "both"
		rows, err = db.Query(
			`SELECT source_type, source_id, edge_type, target_type, target_id, weight,
			        CASE WHEN source_type=?1 AND source_id=?2 THEN 'out' ELSE 'in' END as dir
			 FROM graph_edges
			 WHERE ((source_type=?1 AND source_id=?2) OR (target_type=?1 AND target_id=?2))
			   AND weight >= ?3
			 ORDER BY weight DESC LIMIT ?4`,
			fromType, fromID, minWeight, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := &TraceResult{
		FromType: fromType,
		FromID:   fromID,
		Summary: TraceSummary{
			ByEdgeType:        map[string]int{},
			ConnectedEntities: map[string]int{},
		},
	}

	for rows.Next() {
		var st, sid, et, tt, tid string
		var w float64

		if direction == "both" {
			var dir string
			if err := rows.Scan(&st, &sid, &et, &tt, &tid, &w, &dir); err != nil {
				continue
			}
			result.Edges = append(result.Edges, TraceEdge{st, sid, et, tt, tid, w, dir})
		} else {
			if err := rows.Scan(&st, &sid, &et, &tt, &tid, &w); err != nil {
				continue
			}
			result.Edges = append(result.Edges, TraceEdge{st, sid, et, tt, tid, w, direction})
		}
	}

	if result.Edges == nil {
		result.Edges = []TraceEdge{}
	}

	// Append FK virtual edges for primary-key relationships
	// (commit->task, task->plan, plan->roadmap).
	// These are not stored in graph_edges but are critical for trace visibility.
	fkEdges := resolveFKEdges(db, fromType, fromID, direction)
	result.Edges = append(result.Edges, fkEdges...)

	// Build summary
	result.Summary.TotalEdges = len(result.Edges)
	for _, e := range result.Edges {
		result.Summary.ByEdgeType[e.EdgeType]++
		if e.Direction == "in" {
			result.Summary.ConnectedEntities[e.SourceType+"(←)"]++
		} else {
			result.Summary.ConnectedEntities[e.TargetType+"(→)"]++
		}
	}

	return result, nil
}

// resolveFKEdges returns virtual edges for FK relationships not stored in graph_edges.
// These include: commit->task (commit_tasks), task->plan (tasks.plan_id),
// and plan->roadmap (plans.roadmap_id).
//
// TODO: Add FK edges for bug->commit (bugs.commit_id) and decision FK chains.
func resolveFKEdges(db *sql.DB, fromType, fromID, direction string) []TraceEdge {
	var edges []TraceEdge

	if direction == "out" || direction == "both" {
		switch fromType {
		case "commit":
			rows, err := db.Query("SELECT task_id FROM commit_tasks WHERE commit_id = ? ORDER BY created_at, task_id", fromID)
			if err == nil {
				for rows.Next() {
					var taskID string
					if rows.Scan(&taskID) == nil && taskID != "" {
						edges = append(edges, TraceEdge{
							SourceType: "commit", SourceID: fromID,
							EdgeType:   "has_task",
							TargetType: "task", TargetID: taskID,
							Weight: 1.0, Direction: "out",
						})
					}
				}
				rows.Close()
			}
			if len(edges) == 0 {
				// Legacy fallback for direct-SQL tests / pre-v13 rows.
				var taskID string
				db.QueryRow("SELECT COALESCE(task_id,'') FROM commits WHERE id = ?", fromID).Scan(&taskID)
				if taskID != "" {
					edges = append(edges, TraceEdge{
						SourceType: "commit", SourceID: fromID,
						EdgeType:   "has_task",
						TargetType: "task", TargetID: taskID,
						Weight: 1.0, Direction: "out",
					})
				}
			}
		case "task":
			var planID string
			db.QueryRow("SELECT plan_id FROM tasks WHERE id = ?", fromID).Scan(&planID)
			if planID != "" {
				edges = append(edges, TraceEdge{
					SourceType: "task", SourceID: fromID,
					EdgeType:   "belongs_to",
					TargetType: "plan", TargetID: planID,
					Weight: 1.0, Direction: "out",
				})
			}
		case "plan":
			var roadmapID string
			db.QueryRow("SELECT roadmap_id FROM plans WHERE id = ?", fromID).Scan(&roadmapID)
			if roadmapID != "" {
				edges = append(edges, TraceEdge{
					SourceType: "plan", SourceID: fromID,
					EdgeType:   "belongs_to",
					TargetType: "roadmap", TargetID: roadmapID,
					Weight: 1.0, Direction: "out",
				})
			}
		}
	}

	if direction == "in" || direction == "both" {
		switch fromType {
		case "task":
			rows, err := db.Query(`SELECT commit_id FROM commit_tasks WHERE task_id = ?
 UNION SELECT c.id FROM commits c WHERE c.task_id = ? AND NOT EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=c.id)`, fromID, fromID)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var cid string
					rows.Scan(&cid)
					edges = append(edges, TraceEdge{
						SourceType: "commit", SourceID: cid,
						EdgeType:   "has_task",
						TargetType: "task", TargetID: fromID,
						Weight: 1.0, Direction: "in",
					})
				}
			}
		case "plan":
			rows, err := db.Query("SELECT id FROM tasks WHERE plan_id = ?", fromID)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var tid string
					rows.Scan(&tid)
					edges = append(edges, TraceEdge{
						SourceType: "task", SourceID: tid,
						EdgeType:   "belongs_to",
						TargetType: "plan", TargetID: fromID,
						Weight: 1.0, Direction: "in",
					})
				}
			}
		case "roadmap":
			rows, err := db.Query("SELECT id FROM plans WHERE roadmap_id = ?", fromID)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var pid string
					rows.Scan(&pid)
					edges = append(edges, TraceEdge{
						SourceType: "plan", SourceID: pid,
						EdgeType:   "belongs_to",
						TargetType: "roadmap", TargetID: fromID,
						Weight: 1.0, Direction: "in",
					})
				}
			}
		}
	}

	if edges == nil {
		edges = []TraceEdge{}
	}
	return edges
}

// TraceContextJSON wraps TraceContext for MCP output.
func TraceContextJSON(fromType, fromID, direction string, minWeight float64, limit int) (string, error) {
	r, err := TraceContext(fromType, fromID, direction, minWeight, limit)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// FileCommitRef is one commit (with its linked task) that touched a repo-relative path.
// It closes the 反馈 #29 loop: file path → commit → task (代码↔任务索引).
type FileCommitRef struct {
	CommitID     string `json:"commit_id"`
	CommitHash   string `json:"commit_hash,omitempty"`
	Title        string `json:"title,omitempty"`
	Status       string `json:"status,omitempty"`
	ReviewStatus string `json:"review_status,omitempty"`
	TestStatus   string `json:"test_status,omitempty"`
	CreatedAt    string `json:"created_at,omitempty"`
	TaskID       string `json:"task_id,omitempty"`
	TaskTitle    string `json:"task_title,omitempty"`
	TaskStatus   string `json:"task_status,omitempty"`
}

// FileTraceResult is the output of a "who recently changed this file" query.
type FileTraceResult struct {
	Path         string          `json:"path"`
	Commits      []FileCommitRef `json:"commits"`
	TotalCommits int             `json:"total_commits"`
}

// traceFileContext queries commits whose files_json contains the exact
// repo-relative path (json_each — no prefix/substring false positives),
// LEFT JOINed to tasks to expose the task linkage (code ↔ task index).
func traceFileContext(db *sql.DB, relPath, since string, limit int) ([]FileCommitRef, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.Query(`
		SELECT commits.id, commits.commit_hash, commits.title, commits.status, commits.review_status, commits.test_status, commits.created_at,
		       COALESCE((SELECT ct.task_id FROM commit_tasks ct WHERE ct.commit_id=commits.id ORDER BY ct.created_at, ct.task_id LIMIT 1), commits.task_id, ''),
		       COALESCE(t.title,''), COALESCE(t.status,'')
		FROM commits
		LEFT JOIN tasks t ON t.id = COALESCE(
			(SELECT ct.task_id FROM commit_tasks ct WHERE ct.commit_id=commits.id ORDER BY ct.created_at, ct.task_id LIMIT 1),
			commits.task_id)
		WHERE json_valid(commits.files_json)
		  AND `+commitFileMatches+`
		  AND commits.created_at >= ?
		ORDER BY commits.created_at DESC, commits.id DESC
		LIMIT ?`, relPath, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []FileCommitRef{}
	for rows.Next() {
		var ref FileCommitRef
		if err := rows.Scan(&ref.CommitID, &ref.CommitHash, &ref.Title, &ref.Status,
			&ref.ReviewStatus, &ref.TestStatus, &ref.CreatedAt,
			&ref.TaskID, &ref.TaskTitle, &ref.TaskStatus); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// traceFileTotal returns the true count of commits touching relPath within the
// since window — independent of the paginated slice (truncation-aware total).
func traceFileTotal(db *sql.DB, relPath, since string) (int, error) {
	var n int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM commits
		WHERE json_valid(commits.files_json)
		  AND `+commitFileMatches+`
		  AND commits.created_at >= ?`, relPath, since).Scan(&n)
	return n, err
}

// normalizeRelPath cleans a user-supplied repo-relative path for exact
// json_each matching: trims leading "./" and resolves "."/".." segments.
// Returns "" when the result is empty/root (e.g. "./" or ".").
func normalizeRelPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	p = path.Clean(p)
	if p == "." || p == "/" {
		return ""
	}
	return p
}

// TraceFileContext resolves to the cwd project when projectPath is empty.
func TraceFileContext(projectPath, relPath, since string, limit int) (*FileTraceResult, error) {
	relPath = normalizeRelPath(relPath)
	if relPath == "" {
		return nil, fmt.Errorf("file path is required")
	}
	if limit <= 0 {
		limit = 50
	}
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	commits, err := traceFileContext(db, relPath, since, limit)
	if err != nil {
		return nil, err
	}
	total, err := traceFileTotal(db, relPath, since)
	if err != nil {
		total = len(commits)
	}
	return &FileTraceResult{Path: relPath, Commits: commits, TotalCommits: total}, nil
}

// FileTraceContextJSON wraps TraceFileContext for MCP output.
func FileTraceContextJSON(projectPath, relPath, since string, limit int) (string, error) {
	r, err := TraceFileContext(projectPath, relPath, since, limit)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ListSessionsWithEdges returns distinct session IDs that have graph edges.
func ListSessionsWithEdges(limit int) ([]string, error) {
	return ListSessionsWithEdgesFor("", limit)
}

// ListSessionsWithEdgesFor reads session IDs from a specific project's
// database; empty projectPath resolves to the cwd project.
func ListSessionsWithEdgesFor(projectPath string, limit int) ([]string, error) {
	db, err := pmdb.OpenProject(projectPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.Query(
		`SELECT DISTINCT source_id FROM graph_edges WHERE source_type='session'
		 UNION
		 SELECT DISTINCT target_id FROM graph_edges WHERE target_type='session'
		 ORDER BY 1 LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}
