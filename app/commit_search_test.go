package app

import (
	"testing"

	pmdb "aipmc/db"
	"aipmc/search"
	"aipmc/store"
)

func TestCommitSearchLifecycle(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := pmdb.Bootstrap()
	check(err)
	d, err := pmdb.Open()
	check(err)
	defer d.Close()
	hit := func(term, id string) {
		t.Helper()
		hits := search.FTS5WithDB(d, term, 10)
		if id == "" && len(hits) == 0 {
			return
		}
		if len(hits) != 1 || hits[0].ID != id || hits[0].Type != "commit" {
			t.Errorf("%s: got %+v, want %q", term, hits, id)
		}
	}
	c, err := store.StoreGitCommit("", "oldtoken", "abcdef1234", "2026-12-15", nil)
	check(err)
	id := c["id"].(string)
	check(pmdb.CheckSearchIndex(d))
	hit("oldtoken", id)
	hit("abcdef1234", id)
	_, err = store.StoreGitCommit("", "oldtoken", "abcdef1234", "2026-12-15", []string{"newfiletoken.go"})
	check(err)
	hit("newfiletoken", id)
	_, err = store.UpdateCommitFor("", id, map[string]any{"title": "newtoken"})
	check(err)
	hit("oldtoken", "")
	hit("newtoken", id)
	c, err = store.StoreGitCommit("", "", "fedcba1234", "2026-12-15", nil)
	check(err)
	second := c["id"].(string)
	_, err = store.BackfillCommitTask("", second, "", "filledtoken", nil)
	check(err)
	hit("filledtoken", second)
	_, err = d.Exec("DELETE FROM fts5_index WHERE entity_type='commit'; PRAGMA user_version=8")
	check(err)
	if pmdb.CheckSearchIndex(d) == nil {
		t.Error("doctor missed absent commits")
	}
	check(pmdb.EnsureSchemaIfNeeded(d))
	check(pmdb.CheckSearchIndex(d))
	hit("newtoken", id)
	hit("filledtoken", second)
	_, err = d.Exec("DELETE FROM commits WHERE id=?", second)
	check(err)
	hit("filledtoken", "")

	// Batch indexing must not open a second writer inside the active transaction.
	_, err = d.Exec(`INSERT INTO tasks(id,title,status,priority,phase,acceptance_json,related_docs_json,related_decisions_json,last_note,updated_at)
 VALUES('sample','review','todo','P1','general','[]','[]','[]','','2026-12-16')`)
	check(err)
	batch, err := store.BatchCreateCommits("", "sample", "main", "committed", "auto", "auto", []store.BatchCommitItem{{Title: "batchtoken", CommitHash: "bcdef123456"}})
	check(err)
	if batch.Success != 1 {
		t.Fatalf("batch failed: %+v", batch)
	}
	check(pmdb.CheckSearchIndex(d))
	hit("batchtoken", batch.Details[0].ID)

	// A missing index cannot prevent source writes. Search rebuilds from canonical rows.
	_, err = d.Exec("DROP TABLE fts5_index")
	check(err)
	recovered, err := store.StoreGitCommit("", "recoveredtoken", "1234abcde", "2026-12-15", nil)
	check(err)
	hit("recoveredtoken", recovered["id"].(string))
	check(pmdb.CheckSearchIndex(d))
	hit("newtoken", id)
}
