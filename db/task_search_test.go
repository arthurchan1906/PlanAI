package db

import "testing"

func TestTaskSearchMigrationBackfillsHistoricalNotes(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := Bootstrap(); err != nil {
		t.Fatal(err)
	}
	d, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`
		DROP TRIGGER search_tasks_insert;
		DROP TRIGGER search_tasks_update;
		DROP TRIGGER search_tasks_delete;
		PRAGMA user_version = 6;
		INSERT INTO tasks(id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at)
			VALUES ('task-a', 'legacytask', 'in_progress', 'P0', 'general', '[]', '[]', '[]', 'legacycurrent', '2026-11-28');
		INSERT INTO task_notes(id, task_id, content, mode, created_at)
			VALUES ('note-a', 'task-a', 'legacyhistory', 'append', '2026-11-27T01:00:00');
		INSERT INTO fts5_index(content, entity_type, entity_id, title)
			VALUES ('stale', 'task', 'task-a', 'legacytask'), ('stale', 'task', 'task-a', 'legacytask'),
			('discussionstillhere', 'discussion', 'disc-a', 'discussionstillhere');
	`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatal(err)
	}
	// Migration now also drops legacy discussion rows from fts5_index: entity
	// search never reads them and sync pull never refreshed them.
	for query, want := range map[string]int{"legacyhistory": 1, "legacycurrent": 1, "legacytask": 1, "discussionstillhere": 0, "stale": 0} {
		var count int
		if err := d.QueryRow("SELECT count(*) FROM fts5_index WHERE fts5_index MATCH ?", query).Scan(&count); err != nil || count != want {
			t.Errorf("search %q: got %d, err=%v, want %d", query, count, err, want)
		}
	}
}
