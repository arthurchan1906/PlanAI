package search

import (
	"os"
	"path/filepath"
	"testing"

	"aipmc/ai"
	pmdb "aipmc/db"
)

// Regression: RerankWithAI must re-rank the candidates the caller already
// fetched — it previously re-ran FTS5 inside the callback, ignoring the
// candidates argument and doubling the search work.
func TestRerankWithAIUsesProvidedCandidates(t *testing.T) {
	candidates := []Hit{
		{Type: "task", ID: "t1", Title: "候选一"},
		{Type: "task", ID: "t2", Title: "候选二"},
		{Type: "commit", ID: "c1", Title: "候选三"},
	}
	// Unconfigured client → Embed errors, HybridSearch falls back to the
	// recall candidates. The point is those candidates must be the ones the
	// caller provided (no re-run of FTS5 against the DB).
	got := RerankWithAI(&ai.Client{}, "anything", 2, candidates)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2 (candidates capped by limit)", len(got))
	}
	for i, h := range got {
		if h.ID != candidates[i].ID {
			t.Errorf("got[%d].ID = %q, want %q — candidates were ignored", i, h.ID, candidates[i].ID)
		}
	}
}

// CJK-aware matchScore: exact contiguous substring ranks above 2-gram-only
// recall, and ASCII terms keep their previous semantics.
func TestMatchScoreCJK(t *testing.T) {
	hay := "agent 行为测量分析工具体系"
	if s := matchScore(hay, []string{"行为测量分析"}); s <= 0 {
		t.Errorf("exact CJK substring must score > 0, got %d", s)
	}
	// "行为分析" is not contiguous in 行为测量分析, but 2 of its 2-grams are.
	if s := matchScore(hay, []string{"行为分析"}); s <= 0 {
		t.Errorf("CJK 2-gram overlap must score > 0, got %d", s)
	}
	if s := matchScore(hay, []string{"行为测量分析"}); s <= matchScore(hay, []string{"行为分析"}) {
		t.Errorf("exact match must outrank 2-gram-only: exact=%d gram=%d", s, matchScore(hay, []string{"行为分析"}))
	}
	// ASCII: unrelated terms stay 0, exact stays > 0.
	if s := matchScore("search behavior", []string{"behavior"}); s <= 0 {
		t.Errorf("ASCII exact must score > 0, got %d", s)
	}
	if s := matchScore("search behavior", []string{"encrypt"}); s != 0 {
		t.Errorf("ASCII non-match must score 0, got %d", s)
	}
}

// Entity search must recall CJK mid-string substring rows that FTS5 unicode61
// misses (the original Friday failure scenario), with exact hits first.
func TestEntitySearchCJKRecall(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, ".pmai", "data", "pmai.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	db, err := pmdb.OpenProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rows := [][]any{
		{"task", "t1", "Agent 行为测量分析工具体系", "讨论 agent 行为测量分析"},
		{"task", "t2", "行为分析方案收敛", "行为分析方案"},
		{"decision", "d1", "ED L2 摘要凭据库", "与中文无关内容"},
	}
	for _, r := range rows {
		if err := pmdb.SyncFTS5Entity(db, r[0].(string), r[1].(string), r[2].(string), r[3].(string)); err != nil {
			t.Fatal(err)
		}
	}

	// CJK mid-string substring query: FTS5 alone recalls only t2 (token
	// prefix), the supplement must add t1 via 2-gram overlap and rank t2 first.
	hits := FTS5WithDB(db, "行为分析", 10)
	got := map[string]Hit{}
	for _, h := range hits {
		got[h.ID] = h
	}
	if len(hits) == 0 || hits[0].ID != "t2" {
		t.Errorf("exact CJK row t2 must rank first, got %+v", hits)
	}
	if _, ok := got["t1"]; !ok {
		t.Errorf("2-gram recall: t1 (行为测量分析) must be present for query 行为分析, got %+v", hits)
	}
	if _, ok := got["d1"]; ok {
		t.Errorf("unrelated row d1 must not be recalled, got %+v", hits)
	}

	// ASCII query must keep working unchanged.
	ascii := FTS5WithDB(db, "L2 摘要", 10)
	seen := map[string]bool{}
	for _, h := range ascii {
		seen[h.ID] = true
	}
	if !seen["d1"] {
		t.Errorf("ASCII/L2 row d1 must be recalled, got %+v", ascii)
	}
	if seen["t1"] || seen["t2"] {
		t.Errorf("ASCII query must not leak CJK-only rows, got %+v", ascii)
	}
}

// Entity search lazily drops legacy discussion rows from fts5_index (older
// versions mirrored them; sync pull never refreshed them) and never returns
// them as hits.
func TestFTS5WithDBDropsLegacyDiscussionRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, ".pmai", "data", "pmai.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	db, err := pmdb.OpenProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at)
		VALUES ('t1','行为分析 task','todo','P1','general','[]','[]','[]','','2026-12-31T00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if err := pmdb.SyncFTS5Entity(db, "discussion", "d-legacy", "legacy", "行为分析 legacy discussion secret"); err != nil {
		t.Fatal(err)
	}
	hits := FTS5WithDB(db, "行为分析", 10)
	for _, h := range hits {
		if h.Type == "discussion" || h.ID == "d-legacy" {
			t.Fatalf("legacy discussion row returned as hit: %+v", h)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("legacy discussion rows after search = %d err=%v, want 0", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='task' AND entity_id='t1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("task row lost during cleanup: n=%d err=%v", n, err)
	}
}

// The lazy legacy cleanup must run at most once per database path in a
// long-lived process. A second FTS5 search must not re-enter the expensive
// full-index cleanup probe.
func TestFTS5LegacyCleanupRunsOncePerDatabase(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	t.Setenv("AIPMC_LOG", "off")
	t.Cleanup(pmdb.ResetSharedForTest)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}

	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := pmdb.SyncFTS5Entity(db, "discussion", "disc-legacy-first", "legacy", "legacy-cleanup-sentinel"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	// First search must clean the legacy row.
	_ = FTS5("legacy", 10)
	db, err = pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil || n != 0 {
		db.Close()
		t.Fatalf("legacy discussion rows after first search = %d err=%v, want 0", n, err)
	}
	// Insert a sentinel after cleanup; a second search must not run cleanup
	// again, otherwise the sentinel is removed by the rebuild.
	if err := pmdb.SyncFTS5Entity(db, "discussion", "disc-legacy-second", "legacy", "legacy-cleanup-sentinel-2"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	_ = FTS5("legacy", 10)
	db, err = pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("second search reran legacy cleanup: discussion rows=%d err=%v, want 1 sentinel", n, err)
	}
}

// FTS5WithDB is also used by direct DB callers; it must use the same
// once-per-database cleanup guard as the project-level FTS5 entry point.
func TestFTS5WithDBLegacyCleanupRunsOncePerDatabase(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	t.Setenv("AIPMC_LOG", "off")
	t.Cleanup(pmdb.ResetSharedForTest)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := pmdb.SyncFTS5Entity(db, "discussion", "disc-legacy-first", "legacy", "legacy-cleanup-sentinel"); err != nil {
		t.Fatal(err)
	}
	_ = FTS5WithDB(db, "legacy", 10)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("legacy discussion rows after first search = %d err=%v, want 0", n, err)
	}
	if err := pmdb.SyncFTS5Entity(db, "discussion", "disc-legacy-second", "legacy", "legacy-cleanup-sentinel-2"); err != nil {
		t.Fatal(err)
	}
	_ = FTS5WithDB(db, "legacy", 10)
	if err := db.QueryRow(`SELECT COUNT(*) FROM fts5_index WHERE entity_type='discussion'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("second direct search reran legacy cleanup: discussion rows=%d err=%v, want 1 sentinel", n, err)
	}
}
