package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func writeFixture(t *testing.T, d *sql.DB, q string) {
	t.Helper()
	if _, err := d.Exec(q); err != nil {
		t.Fatal(err)
	}
}
func expectValue(t *testing.T, d *sql.DB, q, want string) {
	t.Helper()
	var got string
	if err := d.QueryRow(q).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s: got %q want %q", q, got, want)
	}
}
func fixturePlan(t *testing.T) string {
	t.Helper()
	r, e := CreateRoadmap("test", "", "", "active", "P1")
	if e != nil {
		t.Fatal(e)
	}
	p, e := CreatePlan("test", "g", r["id"].(string), "", "P1", "active", nil, nil, nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	return p["id"].(string)
}

func TestTaskCreationAtomic(t *testing.T) {
	for _, fault := range []string{"INSERT ON events", "UPDATE OF task_ids_json ON plans", "invalid plan JSON"} {
		t.Run(fault, func(t *testing.T) {
			d := newIsolatedTestDB(t)
			p := fixturePlan(t)
			if fault == "invalid plan JSON" {
				writeFixture(t, d, "UPDATE plans SET task_ids_json='broken'")
			} else {
				writeFixture(t, d, "CREATE TRIGGER fail BEFORE "+fault+" BEGIN SELECT RAISE(ABORT,'injected'); END")
			}
			before := "null"
			if fault == "invalid plan JSON" {
				before = "broken"
			}
			_, err := CreateTask("", "task", "P1", "todo", "general", p, nil)
			if err == nil {
				t.Error("expected error")
			}
			for _, table := range []string{"tasks", "events WHERE type='task_created'", "task_search_pending"} {
				expectValue(t, d, "SELECT count(*) FROM "+table, "0")
			}
			expectValue(t, d, "SELECT task_ids_json FROM plans", before)
		})
	}
}

func TestTaskUpdateAtomic(t *testing.T) {
	d := newIsolatedTestDB(t)
	p := fixturePlan(t)
	task, err := CreateTask("", "task", "P1", "todo", "general", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := task["id"].(string)
	expectValue(t, d, "SELECT json_extract(task_ids_json,'$[0]') FROM plans", id)
	expectValue(t, d, "SELECT entity_id FROM events WHERE type='task_created'", id)
	if _, err = UpdateTask("", id, "done", "note", false, false); err == nil {
		t.Fatal("missing done gate")
	}
	expectValue(t, d, "SELECT count(*) FROM task_notes", "0")
	if err := pmdb.SyncPendingTaskSearch(d); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateEvent("task_stale_file", "task", id, "stale"); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, d, "CREATE TRIGGER fail BEFORE INSERT ON task_notes WHEN NEW.mode='replace' BEGIN SELECT RAISE(ABORT,'injected'); END")
	if _, err = UpdateTask("", id, "done", "note", true, false); err == nil {
		t.Fatal("expected failure")
	}
	expectValue(t, d, "SELECT processed_by_agent FROM events WHERE type='task_stale_file'", "0")
	expectValue(t, d, "SELECT count(*) FROM task_search_pending", "0")
	expectValue(t, d, "SELECT status FROM tasks", "todo")
	expectValue(t, d, "SELECT count(*) FROM task_notes", "0")
}

func TestRelatedWritesAtomic(t *testing.T) {
	d := newIsolatedTestDB(t)
	writeFixture(t, d, `INSERT INTO threads(id,title,created_at,updated_at) VALUES('th','topic','now','now');
 INSERT INTO thread_items VALUES('th','task','t','now','old');
 CREATE TRIGGER fail_edit BEFORE UPDATE ON threads BEGIN SELECT RAISE(ABORT,'injected'); END;
 CREATE TRIGGER fail_delete BEFORE DELETE ON threads BEGIN SELECT RAISE(ABORT,'injected'); END;
 CREATE TRIGGER fail_comment BEFORE INSERT ON idea_comments BEGIN SELECT RAISE(ABORT,'injected'); END;`)
	if _, err := AddToThread("th", "task", "t", "new"); err == nil {
		t.Error("lost update failure")
	}
	expectValue(t, d, "SELECT note FROM thread_items", "old")
	if err := DeleteThread("th"); err == nil {
		t.Error("lost delete failure")
	}
	expectValue(t, d, "SELECT count(*) FROM thread_items", "1")
	idea, err := CreateIdea("test", "", "", "", false, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	id := idea["id"].(string)
	if _, err = ReviewIdea(id, "approved", "note"); err == nil {
		t.Error("lost review failure")
	}
	expectValue(t, d, "SELECT status FROM ideas", idea["status"].(string))
	if _, err = CreateIdeaComment(id, "note", "review", "human", "author"); err == nil {
		t.Error("lost comment failure")
	}
}

func TestStoreReturnsInjectedWriteErrors(t *testing.T) {
	d := newIsolatedTestDB(t)
	task, err := CreateTask("", "task", "P1", "todo", "general", fixturePlan(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := task["id"].(string)
	if _, err := PlanTask(id, []string{"first"}); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := d.QueryRow("SELECT acceptance_json FROM tasks").Scan(&original); err != nil {
		t.Fatal(err)
	}
	insertTestDecision(t, d)
	writeFixture(t, d, `CREATE TRIGGER fail_tasks BEFORE UPDATE OF acceptance_json ON tasks BEGIN SELECT RAISE(ABORT,'injected'); END;
 CREATE TRIGGER fail_decisions BEFORE UPDATE ON decisions BEGIN SELECT RAISE(ABORT,'injected'); END;
 CREATE TRIGGER fail_visions BEFORE INSERT ON visions BEGIN SELECT RAISE(ABORT,'injected'); END;`)
	assertInjected := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "injected") {
			t.Errorf("expected injected error, got %v", err)
		}
	}
	_, err = PlanTask(id, []string{"replacement"})
	assertInjected(err)
	expectValue(t, d, "SELECT acceptance_json FROM tasks", original)
	_, err = UpdateTaskCheckpoint(id, 0, true)
	assertInjected(err)
	expectValue(t, d, "SELECT acceptance_json FROM tasks", original)
	_, err = UpdateDecisionStatus(testDecisionID, "rejected")
	assertInjected(err)
	_, err = CreateVision("v", "summary", "active", "year")
	assertInjected(err)
	expectValue(t, d, "SELECT count(*) FROM fts5_index WHERE entity_type='vision'", "0")
}

func TestCanonAtomicAndUpsert(t *testing.T) {
	d := newIsolatedTestDB(t)
	save := func(value string) error {
		_, err := UpdateCanon("", value, "focus", "arch", []string{value + "1", value + "2"}, []string{value + "3"})
		return err
	}
	if err := save("old"); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, d, `INSERT INTO canon_items VALUES('scope',0,'legacy');
 CREATE TABLE ops(kind TEXT);
 CREATE TRIGGER canon_u AFTER UPDATE ON canon BEGIN INSERT INTO ops VALUES('header');END;
 CREATE TRIGGER item_u AFTER UPDATE ON canon_items BEGIN INSERT INTO ops VALUES('item');END;
 CREATE TRIGGER fail BEFORE INSERT ON canon_items WHEN NEW.position=1 BEGIN SELECT RAISE(ABORT,'injected');END;`)
	if err := save("new"); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("unexpected error: %v", err)
	}
	expectValue(t, d, "SELECT product_goal FROM canon", "old")
	expectValue(t, d, "SELECT value FROM canon_items WHERE item_type='scope'", "legacy")
	expectValue(t, d, "SELECT value FROM canon_items WHERE item_type='version_scope' AND position=0", "old1")
	expectValue(t, d, "SELECT count(*) FROM ops", "0")
	writeFixture(t, d, "DROP TRIGGER fail")
	if err := save("new"); err != nil {
		t.Fatal(err)
	}
	expectValue(t, d, "SELECT count(*) FROM ops WHERE kind='header'", "1")
	expectValue(t, d, "SELECT count(*) FROM ops WHERE kind='item'", "3")
	expectValue(t, d, "SELECT count(*) FROM canon_items WHERE item_type='scope'", "0")
}
func TestDailyUpsertUsesUpdate(t *testing.T) {
	d := newIsolatedTestDB(t)
	writeFixture(t, d, `CREATE TABLE updates(n); CREATE TRIGGER daily_u AFTER UPDATE ON daily_notes BEGIN INSERT INTO updates VALUES(1); END;`)
	for _, v := range []string{"a", "b"} {
		if _, err := AppendDailyNote("2026-12-28", map[string][]string{"completed": {v}}); err != nil {
			t.Fatal(err)
		}
	}
	expectValue(t, d, "SELECT count(*) FROM updates", "1")
	expectValue(t, d, "SELECT completed_json FROM daily_notes", `["a","b"]`)
}
func TestWriteTxRetriesStaleSnapshot(t *testing.T) {
	d := newIsolatedTestDB(t)
	other, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	writeFixture(t, d, "CREATE TABLE counter(n INTEGER);INSERT INTO counter VALUES(0)")
	attempts := 0
	err = writeTx(d, func(tx *sql.Tx) error {
		attempts++
		var n int
		if err := tx.QueryRow("SELECT n FROM counter").Scan(&n); err != nil {
			return err
		}
		if attempts == 1 {
			writeFixture(t, other, "UPDATE counter SET n=n+1")
		}
		_, err := tx.Exec("UPDATE counter SET n=?", n+1)
		if err != nil {
			var coded interface{ Code() int }
			if !errors.As(err, &coded) || coded.Code() != 517 {
				t.Fatalf("expected SQLITE_BUSY_SNAPSHOT, got %v", err)
			}
			return fmt.Errorf("increment: %w", err)
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("attempts %d: %v", attempts, err)
	}
	expectValue(t, d, "SELECT n FROM counter", "2")
}
