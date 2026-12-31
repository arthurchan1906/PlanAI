package sync

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

func syncPayloadForTest(t *testing.T, db *sql.DB, table string, values map[string]any) string {
	t.Helper()
	rows, err := db.Query("PRAGMA table_info(" + quoteIdent(table) + ")")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	obj := map[string]any{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if v, ok := values[name]; ok {
			obj[name] = v
			continue
		}
		if notnull == 1 {
			if strings.Contains(strings.ToUpper(ctype), "INT") {
				obj[name] = 0
			} else {
				obj[name] = ""
			}
		} else {
			obj[name] = nil
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertFTSToken(t *testing.T, db *sql.DB, entity, id, token string, want bool) {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE fts5_index MATCH ? AND entity_type=? AND entity_id=?`,
		`"`+token+`"`, entity, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if (n > 0) != want {
		t.Fatalf("fts token %q entity=%s id=%s count=%d, want %v", token, entity, id, n, want)
	}
}

func TestPullRefreshesDerivedFTSSearch(t *testing.T) {
	db := newTestDB(t)
	if err := InitLocal(db, 1); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer()
	engine := newTestEngine(db, f)

	type entityChange struct {
		table  string
		entity string
		id     string
		title  string
		values map[string]any
	}
	entities := []entityChange{
		{table: "tasks", entity: "task", id: "t1", title: "zztaskiota", values: map[string]any{
			"id": "t1", "title": "zztaskiota", "status": "todo", "priority": "P1", "phase": "p",
			"acceptance_json": "[]", "related_docs_json": "[]", "related_decisions_json": "[]",
			"last_note": "", "updated_at": "2026-01-01", "created_at": "2026-01-01",
		}},
		{table: "plans", entity: "plan", id: "p1", title: "zzplanalph", values: map[string]any{
			"id": "p1", "title": "zzplanalph", "goal": "goal", "status": "draft", "priority": "P1",
			"scope_json": "[]", "risks_json": "[]", "assumptions_json": "[]", "task_ids_json": "[]",
			"source": "manual", "created_at": "2026-01-01", "updated_at": "2026-01-01",
		}},
		{table: "bugs", entity: "bug", id: "b1", title: "zzbugbeta", values: map[string]any{
			"id": "b1", "title": "zzbugbeta", "description": "desc", "severity": "minor", "status": "open",
			"error": "", "files": "", "root_cause": "", "fix": "", "tags": "",
			"created_at": "2026-01-01", "updated_at": "2026-01-01",
		}},
		{table: "decisions", entity: "decision", id: "dec1", title: "zzdecisiongamma", values: map[string]any{
			"id": "dec1", "title": "zzdecisiongamma", "date": "2026-01-01", "status": "accepted",
			"background": "background", "decision_text": "decision", "impact_json": "[]",
			"alternatives_json": "[]", "related_tasks_json": "[]",
		}},
		{table: "ideas", entity: "idea", id: "i1", title: "zzideadelta", values: map[string]any{
			"id": "i1", "title": "zzideadelta", "summary": "summary", "impact": "", "source": "manual",
			"status": "active", "created_at": "2026-01-01",
		}},
		{table: "threads", entity: "thread", id: "th1", title: "zzthreadepsilon", values: map[string]any{
			"id": "th1", "title": "zzthreadepsilon", "summary": "summary", "status": "active",
			"source": "manual", "created_at": "2026-01-01", "updated_at": "2026-01-01",
		}},
		{table: "principles", entity: "principle", id: "pr1", title: "zzprinciplezeta", values: map[string]any{
			"id": "pr1", "title": "zzprinciplezeta", "summary": "summary", "kind": "kind",
			"status": "active", "created_at": "2026-01-01", "updated_at": "2026-01-01",
		}},
		{table: "visions", entity: "vision", id: "v1", title: "zzvisioneta", values: map[string]any{
			"id": "v1", "title": "zzvisioneta", "summary": "summary", "status": "active",
			"horizon": "long_term", "created_at": "2026-01-01", "updated_at": "2026-01-01",
		}},
		{table: "roadmap", entity: "roadmap", id: "r1", title: "zzroadmaptheta", values: map[string]any{
			"id": "r1", "title": "zzroadmaptheta", "target_date": "2026-01-01", "status": "planned",
			"priority": "P1", "created_at": "2026-01-01", "updated_at": "2026-01-01",
		}},
		{table: "task_notes", entity: "task", id: "t1", title: "zztaskiota", values: map[string]any{
			"id": "n1", "task_id": "t1", "content": "zznotekappa", "mode": "append", "created_at": "2026-01-01",
		}},
	}
	seq := int64(2)
	for _, e := range entities {
		payload := syncPayloadForTest(t, db, e.table, e.values)
		key := `["` + e.id + `"]`
		if e.table == "task_notes" {
			key = `["n1"]`
		}
		f.chg = append(f.chg, Change{Seq: seq, Table: e.table, Key: key, Op: "insert", Payload: &payload})
		seq++
	}
	f.head = seq - 1

	if _, err := engine.PullOnce(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	for _, e := range entities {
		assertFTSToken(t, db, e.entity, e.id, e.title, true)
	}
	assertFTSToken(t, db, "task", "t1", "zznotekappa", true)

	// A later remote update refreshes the same entity and a remote delete
	// removes it from the index.
	updatedPlan := syncPayloadForTest(t, db, "plans", map[string]any{
		"id": "p1", "title": "zzplanupdated", "goal": "goal", "status": "draft", "priority": "P1",
		"scope_json": "[]", "risks_json": "[]", "assumptions_json": "[]", "task_ids_json": "[]",
		"source": "manual", "created_at": "2026-01-01", "updated_at": "2026-01-01",
	})
	f.chg = append(f.chg,
		Change{Seq: seq, Table: "plans", Key: `["p1"]`, Op: "update", Payload: &updatedPlan},
		Change{Seq: seq + 1, Table: "bugs", Key: `["b1"]`, Op: "delete"},
	)
	f.head = seq + 1
	if _, err := engine.PullOnce(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	assertFTSToken(t, db, "plan", "p1", "zzplanalph", false)
	assertFTSToken(t, db, "plan", "p1", "zzplanupdated", true)
	assertFTSToken(t, db, "bug", "b1", "zzbugbeta", false)
}

// Deleting a remote task note must refresh its parent task by ID. Querying
// the note after deletion loses task_id and enqueues '', which rebuilds every
// task in the FTS index.
func TestApplyDeleteTaskNoteQueuesParentTask(t *testing.T) {
	db := newTestDB(t)
	execT(t, db, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at)
		VALUES ('t1','Parent task','todo','P1','p','[]','[]','[]','','2026-01-01','2026-01-01')`)
	execT(t, db, `INSERT INTO task_notes (id, task_id, content, mode, created_at)
		VALUES ('n1','t1','note body','append','2026-01-01')`)
	execT(t, db, `DELETE FROM task_search_pending`)

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	spec, ok := specFor("task_notes")
	if !ok {
		t.Fatal("task_notes sync spec missing")
	}
	if err := applyChange(tx, spec, Change{Table: "task_notes", Key: `["n1"]`, Op: "delete"}); err != nil {
		t.Fatalf("applyChange: %v", err)
	}
	rows, err := tx.Query(`SELECT task_id FROM task_search_pending ORDER BY task_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var queued []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		queued = append(queued, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 || queued[0] != "t1" {
		t.Fatalf("queued task ids = %#v, want [t1]", queued)
	}
}
