package sync

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestDeletePolicyRegistry(t *testing.T) {
	wantPurge := map[string]bool{
		"discussion_log":           true,
		"task_notes":               true,
		"shared_session_summaries": true,
		"idea_comments":            true,
		"daily_notes":              true,
	}
	for _, spec := range syncedTables {
		if !spec.allowDelete {
			t.Errorf("%s: allowDelete=false, want every shared table deletable", spec.name)
		}
		if spec.purge != wantPurge[spec.name] {
			t.Errorf("%s: purge=%v, want %v", spec.name, spec.purge, wantPurge[spec.name])
		}
	}
}

func TestCanonAndDiscussionDeletesPropagate(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	const canonKey = `[1]`
	const canonPayload = `{"id":1,"updated_at":"t0","product_goal":"goal","engineering_focus":"focus","architecture":"arch"}`
	const discKey = `["d1"]`
	mk := func() *sql.DB {
		d := newTestDB(t)
		execT(t, d, `INSERT INTO canon (id, updated_at, product_goal, engineering_focus, architecture) VALUES (1,'t0','goal','focus','arch')`)
		execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
		if err := InitLocal(d, 1); err != nil {
			t.Fatal(err)
		}
		return d
	}
	dA := mk()
	dB := mk()
	f.seed("canon", canonKey, strp(canonPayload))
	f.seed("discussion_log", discKey, nil)

	execT(t, dA, `DELETE FROM canon WHERE id=1`)
	execT(t, dA, `DELETE FROM discussion_log WHERE id='d1'`)
	engA := newTestEngine(dA, f)
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Accepted != 2 {
		t.Fatalf("A push deletes: %+v %v", sum, err)
	}
	engB := newTestEngine(dB, f)
	if sum, err := engB.PullOnce(ctx, 0); err != nil || sum.Applied != 2 {
		t.Fatalf("B pull deletes: %+v %v", sum, err)
	}
	assertCount(t, dB, "SELECT COUNT(*) FROM canon", 0)
	assertCount(t, dB, "SELECT COUNT(*) FROM discussion_log WHERE id='d1'", 0)
}

func TestPullDeleteCleansDerivedIndexes(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO plans (id, roadmap_id, vision_id, title, goal, status, priority, scope_json, risks_json, assumptions_json, task_ids_json, source, created_at, updated_at)
 VALUES ('p1',NULL,NULL,'Plan','Goal','active','P1','[]','[]','[]','[]','manual','t0','t0')`)
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at)
 VALUES ('d1','s1','user','claude-code','searchable discussion secret','2026-12-28T00:00:00Z')`)
	if err := pmdb.SyncFTS5Entity(d, "plan", "p1", "Plan", "plan secret"); err != nil {
		t.Fatal(err)
	}
	if err := pmdb.SyncFTS5Entity(d, "discussion", "d1", "discussion", "searchable discussion secret"); err != nil {
		t.Fatal(err)
	}
	vdb, err := pmdb.OpenVectors()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vdb.Exec(`INSERT INTO vectors (id, embedding_json) VALUES ('d1','[1]'),('d2','[2]')`); err != nil {
		vdb.Close()
		t.Fatal(err)
	}
	vdb.Close()
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.head = 3
	f.chg = append(f.chg,
		Change{Seq: 2, OpID: "del-plan", Table: "plans", Key: `["p1"]`, Op: "delete"},
		Change{Seq: 3, OpID: "del-disc", Table: "discussion_log", Key: `["d1"]`, Op: "delete"},
	)
	f.mu.Unlock()
	eng := newTestEngine(d, f)
	if sum, err := eng.PullOnce(ctx, 0); err != nil || sum.Applied != 2 {
		t.Fatalf("pull deletes: %+v %v", sum, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM plans WHERE id='p1'", 0)
	assertCount(t, d, "SELECT COUNT(*) FROM discussion_log WHERE id='d1'", 0)
	assertCount(t, d, "SELECT COUNT(*) FROM fts5_index WHERE entity_type='plan' AND entity_id='p1'", 0)
	assertCount(t, d, "SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion' AND entity_id='d1'", 0)
	vdb, err = pmdb.OpenVectors()
	if err != nil {
		t.Fatal(err)
	}
	defer vdb.Close()
	assertCount(t, vdb, "SELECT COUNT(*) FROM vectors WHERE id='d1'", 0)
	assertCount(t, vdb, "SELECT COUNT(*) FROM vectors WHERE id='d2'", 1)
}

func TestPullDeleteTaskNoteRefreshesTaskSearch(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at)
 VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	execT(t, d, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('tn1','t1','SECRETNOTE','append','2026-12-28T00:00:01Z')`)
	if err := pmdb.SyncFTS5Entity(d, "task", "t1", "Task 1", "Task 1 SECRETNOTE"); err != nil {
		t.Fatal(err)
	}
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.head = 2
	f.chg = append(f.chg, Change{Seq: 2, OpID: "del-tn", Table: "task_notes", Key: `["tn1"]`, Op: "delete"})
	f.mu.Unlock()
	eng := newTestEngine(d, f)
	if sum, err := eng.PullOnce(ctx, 0); err != nil || sum.Applied != 1 {
		t.Fatalf("pull note delete: %+v %v", sum, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM task_notes WHERE id='tn1'", 0)
	var content string
	if err := d.QueryRow(`SELECT content FROM fts5_index WHERE entity_type='task' AND entity_id='t1'`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(content, "SECRETNOTE") {
		t.Fatalf("task FTS still contains deleted note text: %q", content)
	}
}
