package db

import (
	"database/sql"
	"strings"
	"sync"
	"testing"
)

func seedLegacyDiscussionFTS(t *testing.T) string {
	t.Helper()
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPath, err := FindPath()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("sqlite", dbPath+projectOptions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at)
		VALUES ('task-legacy','legacytasktitle','todo','P1','general','[]','[]','[]','','2026-12-31T00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Exec(`INSERT INTO fts5_index(content, entity_type, entity_id, title) VALUES
		('legacy discussion secret', 'discussion', 'disc-legacy', 'legacy'),
		('stale task row', 'task', 'task-legacy', 'stale')`); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// CleanupLegacyDiscussionSearch must drop legacy discussion rows from
// fts5_index (entity search never read them and sync pull never refreshed
// them) and rebuild the entity projections fresh.
func TestCleanupLegacyDiscussionFTSRows(t *testing.T) {
	dbPath := seedLegacyDiscussionFTS(t)
	d, err := sql.Open("sqlite", dbPath+projectOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := CleanupLegacyDiscussionSearch(d); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("legacy discussion rows = %d, want 0", n)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE fts5_index MATCH 'legacytasktitle'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("task row not rebuilt by cleanup: n=%d err=%v", n, err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE fts5_index MATCH 'stale'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("fresh rebuild should drop stale task row: n=%d err=%v", n, err)
	}
	// Second call is a cheap no-op.
	if err := CleanupLegacyDiscussionSearch(d); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
}

// Concurrent processes opening the same upgrade database must serialize the
// rebuild: one cleans, the others re-check under BEGIN IMMEDIATE and return
// without error or a busy_timeout wait.
func TestCleanupLegacyDiscussionFTSRowsConcurrent(t *testing.T) {
	dbPath := seedLegacyDiscussionFTS(t)
	const workers = 8
	dbs := make([]*sql.DB, workers)
	for i := range dbs {
		d, err := sql.Open("sqlite", dbPath+projectOptions)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Ping(); err != nil {
			d.Close()
			t.Fatal(err)
		}
		defer d.Close()
		dbs[i] = d
	}
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for _, d := range dbs {
		wg.Add(1)
		go func(d *sql.DB) {
			defer wg.Done()
			<-start
			errs <- CleanupLegacyDiscussionSearch(d)
		}(d)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent cleanup: %v", err)
		}
	}
	var n int
	if err := dbs[0].QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("discussion rows after concurrent cleanup = %d err=%v", n, err)
	}
	if err := dbs[0].QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE fts5_index MATCH 'legacytasktitle'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("task row after concurrent cleanup = %d err=%v", n, err)
	}
}

// RebuildFTS5Index is a general repair operation, not only the one-time
// legacy-discussion cleanup. It must rebuild the existing virtual table in
// place instead of silently replacing its configured definition.
func TestRebuildFTS5IndexKeepsExistingTableDefinition(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPath, err := FindPath()
	if err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", dbPath+projectOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`
		DROP TABLE fts5_index;
		CREATE VIRTUAL TABLE fts5_index USING fts5(
			content, entity_type UNINDEXED, entity_id UNINDEXED, title,
			tokenize='porter'
		);
	`); err != nil {
		t.Fatal(err)
	}
	if err := RebuildFTS5Index(d); err != nil {
		t.Fatal(err)
	}
	var sqlText string
	if err := d.QueryRow(`SELECT sql FROM sqlite_master WHERE name='fts5_index'`).Scan(&sqlText); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(sqlText), "porter") {
		t.Fatalf("rebuild replaced existing FTS definition: %s", sqlText)
	}
}
