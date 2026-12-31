package search

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"aipmc/ai"
	pmdb "aipmc/db"
	"aipmc/store"
	"aipmc/u"
)

// Hit is a single search result across PMAI entities.
type Hit struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Status  string `json:"status"`
	Score   int    `json:"score"`
	Command string `json:"command,omitempty"`
}

// SearchText returns text used for semantic embedding comparison.
func (h Hit) SearchText() string { return h.Title }

// ToMap converts a Hit to the generic map form used by MCP handlers.
func (h Hit) ToMap() map[string]interface{} {
	return map[string]interface{}{
		"type": h.Type, "id": h.ID, "title": h.Title,
		"status": h.Status, "score": h.Score, "command": h.Command,
	}
}

// HitsToMaps converts hits for MCP JSON responses.
func HitsToMaps(hits []Hit) []map[string]interface{} {
	out := make([]map[string]interface{}, len(hits))
	for i, h := range hits {
		out[i] = h.ToMap()
	}
	return out
}

// HitsFromMaps parses MCP-style hit maps back into Hits.
func HitsFromMaps(maps []map[string]interface{}) []Hit {
	out := make([]Hit, len(maps))
	for i, m := range maps {
		out[i] = Hit{
			Type:    strVal(m["type"]),
			ID:      strVal(m["id"]),
			Title:   strVal(m["title"]),
			Status:  strVal(m["status"]),
			Score:   intVal(m["score"]),
			Command: strVal(m["command"]),
		}
	}
	return out
}

func strVal(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func intVal(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	default:
		return 0
	}
}

type legacyCleanupState struct {
	mu   sync.Mutex
	done bool
}

// legacyCleanupStates avoids re-running the full-index legacy probe on every
// FTS5 search in long-lived processes. A failed cleanup leaves done=false so
// the next search retries it.
var legacyCleanupStates sync.Map // database path -> *legacyCleanupState

func cleanupLegacyDiscussionOnce(dbPath string, db *sql.DB) {
	v, _ := legacyCleanupStates.LoadOrStore(dbPath, &legacyCleanupState{})
	st := v.(*legacyCleanupState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.done {
		return
	}
	if err := pmdb.CleanupLegacyDiscussionSearch(db); err != nil {
		u.LogShared("FTS5", "legacy discussion cleanup err=%v", err)
		return
	}
	st.done = true
}

// databaseFilePath returns the main database file for a DB handle. PRAGMA
// database_list is cheap and lets direct FTS5WithDB callers share the same
// path-keyed cleanup cache as FTS5. In-memory databases have no file and fall
// back to the uncached path.
func databaseFilePath(db *sql.DB) string {
	rows, err := db.Query(`PRAGMA database_list`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			continue
		}
		if name == "main" {
			return file
		}
	}
	return ""
}

func cleanupLegacyDiscussionForDB(db *sql.DB) {
	if dbPath := databaseFilePath(db); dbPath != "" {
		cleanupLegacyDiscussionOnce(dbPath, db)
		return
	}
	if err := pmdb.CleanupLegacyDiscussionSearch(db); err != nil {
		u.LogShared("FTS5", "legacy discussion cleanup err=%v", err)
	}
}

// FTS5WithDB searches project entities in the shared FTS5 index.
func FTS5WithDB(db *sql.DB, query string, limit int) []Hit {
	queryTerms := terms(query)
	if len(queryTerms) == 0 {
		return []Hit{}
	}
	cleanupLegacyDiscussionForDB(db)
	return fts5WithDB(db, queryTerms, query, limit)
}

func fts5WithDB(db *sql.DB, terms []string, query string, limit int) []Hit {
	// Build FTS5 query with OR semantics for multi-term searches.
	// Single term: "term*" (prefix match).
	// Multiple terms: "term1* OR term2* OR ..." so any term can match,
	// avoiding the implicit AND between bare terms that treats the query
	// as an indivisible whole.
	var ftsQuery string
	if len(terms) == 1 {
		ftsQuery = `"` + terms[0] + `"*`
	} else {
		var parts []string
		for _, t := range terms {
			parts = append(parts, `"`+t+`"*`)
		}
		ftsQuery = strings.Join(parts, " OR ")
	}
	results, err := indexedHits(db, ftsQuery, limit)
	if err != nil {
		if repairErr := pmdb.RebuildFTS5Index(db); repairErr != nil {
			u.LogShared("FTS5", "indexed search unavailable err=%v repair_err=%v", err, repairErr)
			return nil
		}
		results, err = indexedHits(db, ftsQuery, limit)
		if err != nil {
			u.LogIgnore("FTS5", err)
			return nil
		}
	}
	// CJK supplement: unicode61 keeps a full CJK run as one token, so
	// mid-string substring queries (e.g. "行为分析" vs "行为测量分析") miss
	// FTS5 entirely. Scan all rows with CJK-aware 2-gram scoring and merge.
	if hasCJK(query) {
		start := time.Now()
		merged := cjkSupplement(db, terms, results, limit)
		u.LogShared("SRCH", "search query=%q mode=fts5+cjk fts=%d total=%d took=%s",
			query, len(results), len(merged), time.Since(start).Round(time.Millisecond))
		return merged
	}
	return results
}

func indexedHits(db *sql.DB, ftsQuery string, limit int) ([]Hit, error) {
	if err := pmdb.SyncPendingCommitSearch(db); err != nil {
		return nil, err
	}
	if err := pmdb.SyncPendingTaskSearch(db); err != nil {
		return nil, err
	}
	rows, err := db.Query(`
		SELECT entity_type, entity_id, title, rank
		FROM fts5_index
		WHERE fts5_index MATCH ? AND entity_type <> 'discussion'
		ORDER BY rank
		LIMIT ?`, ftsQuery, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := []Hit{}
	for rows.Next() {
		var entityType, entityID, title string
		var rank float64
		if err := rows.Scan(&entityType, &entityID, &title, &rank); err != nil {
			return nil, err
		}
		results = append(results, Hit{
			Type: entityType, ID: entityID, Title: title,
			Score:   int(rank * 100),
			Command: fmt.Sprintf("aipmc %s show --id %s", entityType, entityID),
		})
	}
	return results, rows.Err()
}

// cjkSupplement scans fts5_index rows with the CJK-aware matchScore and merges
// them with the FTS5 hits: deduped by (type, id), ranked by score desc.
func cjkSupplement(db *sql.DB, terms []string, base []Hit, limit int) []Hit {
	type cand struct {
		typ, id, title string
		score          int
	}
	byKey := map[string]cand{}
	key := func(typ, id string) string { return typ + "\x00" + id }
	// Base FTS5 hits stay in the pool even when naive scoring gives 0
	// (FTS5 tokenizer semantics can match where contains does not).
	for _, h := range base {
		if _, ok := byKey[key(h.Type, h.ID)]; !ok {
			byKey[key(h.Type, h.ID)] = cand{h.Type, h.ID, h.Title, 1}
		}
	}
	rows, err := db.Query(`SELECT entity_type, entity_id, title, content FROM fts5_index WHERE entity_type <> 'discussion'`)
	if err != nil {
		return base
	}
	defer rows.Close()
	for rows.Next() {
		var typ, id, title, content string
		if err := rows.Scan(&typ, &id, &title, &content); err != nil {
			continue
		}
		score := matchScore(strings.ToLower(title+" "+content), terms)
		if score <= 0 {
			continue
		}
		k := key(typ, id)
		if c, ok := byKey[k]; !ok || score > c.score {
			byKey[k] = cand{typ, id, title, score}
		}
	}
	out := make([]Hit, 0, len(byKey))
	for _, c := range byKey {
		out = append(out, Hit{Type: c.typ, ID: c.id, Title: c.title, Score: c.score,
			Command: fmt.Sprintf("aipmc %s show --id %s", c.typ, c.id)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Title < out[j].Title
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// FTS5 queries the FTS5 index with BM25 ranking for the current project DB.
func FTS5(query string, limit int) []Hit {
	queryTerms := terms(query)
	if len(queryTerms) == 0 {
		return []Hit{}
	}
	db, err := pmdb.Open()
	if err != nil {
		return nil
	}
	defer db.Close()
	// Lazy maintenance: older versions mirrored discussion rows into
	// fts5_index; clean once per database path instead of on every search.
	// Hook processes never search, so they pay nothing.
	cleanupLegacyDiscussionForDB(db)
	return fts5WithDB(db, queryTerms, query, limit)
}

// ProjectContext searches across all entity types.
func ProjectContext(query string, limit int) map[string]any {
	terms := terms(query)
	if len(terms) == 0 {
		return map[string]any{"query": query, "count": 0, "results": []any{}}
	}
	results := FTS5(query, limit*3)
	searchStatus := "indexed"
	if results == nil {
		searchStatus = "degraded"
		results = Linear(query)
		sort.Slice(results, func(i, j int) bool {
			if results[i].Score != results[j].Score {
				return results[i].Score > results[j].Score
			}
			if results[i].Type != results[j].Type {
				return results[i].Type < results[j].Type
			}
			return results[i].Title < results[j].Title
		})
	}
	if limit <= 0 {
		limit = 8
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return map[string]any{
		"query":         query,
		"count":         len(results),
		"results":       results,
		"search_status": searchStatus,
	}
}

// Linear performs a linear scan across entity tables (FTS5 fallback).
func Linear(query string) []Hit {
	terms := terms(query)
	if len(terms) == 0 {
		return []Hit{}
	}
	var results []Hit
	for _, t := range mustListTasks() {
		haystack := strings.ToLower(t.Title + " " + t.Status + " " + t.Phase + " " + t.LastNote)
		if score := matchScore(haystack, terms); score > 0 {
			results = append(results, Hit{Type: "task", ID: t.ID, Title: t.Title, Status: t.Status, Score: score,
				Command: fmt.Sprintf("aipmc task show --id %s", t.ID)})
		}
	}
	appendEntityHits(&results, terms, "plan", func() ([]map[string]any, error) {
		return store.ListPlans("", "")
	}, func(p map[string]any) (string, string, string) {
		return u.Str(p["id"]), u.Str(p["title"]), u.Str(p["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc plan show --id %s", id) },
		func(p map[string]any) string {
			return u.Str(p["title"]) + " " + u.Str(p["goal"]) + " " + u.Str(p["status"])
		})
	appendEntityHits(&results, terms, "commit", listCommits(), func(c map[string]any) (string, string, string) {
		return u.Str(c["id"]), u.Str(c["title"]), u.Str(c["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc commit show --id %s", id) },
		func(c map[string]any) string {
			return u.Str(c["title"]) + " " + u.Str(c["summary"]) + " " + u.Str(c["commit_hash"])
		})
	appendEntityHits(&results, terms, "bug", listBugs(), func(b map[string]any) (string, string, string) {
		return u.Str(b["id"]), u.Str(b["title"]), u.Str(b["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc bug show --id %s", id) },
		func(b map[string]any) string {
			return u.Str(b["title"]) + " " + u.Str(b["description"]) + " " + u.Str(b["error"])
		})
	appendEntityHits(&results, terms, "decision", listDecisions(), func(d map[string]any) (string, string, string) {
		return u.Str(d["id"]), u.Str(d["title"]), u.Str(d["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc decision show --id %s", id) },
		func(d map[string]any) string {
			return u.Str(d["title"]) + " " + u.Str(d["status"]) + " " + u.Str(d["background"])
		})
	appendEntityHits(&results, terms, "idea", listIdeas(), func(i map[string]any) (string, string, string) {
		return u.Str(i["id"]), u.Str(i["title"]), u.Str(i["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc idea show --id %s", id) },
		func(i map[string]any) string {
			return u.Str(i["title"]) + " " + u.Str(i["summary"]) + " " + u.Str(i["current_summary"])
		})
	appendEntityHits(&results, terms, "roadmap", listRoadmaps(), func(r map[string]any) (string, string, string) {
		return u.Str(r["id"]), u.Str(r["title"]), u.Str(r["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc roadmap show --id %s", id) },
		func(r map[string]any) string {
			return u.Str(r["title"]) + " " + u.Str(r["status"]) + " " + u.Str(r["priority"])
		})
	appendEntityHits(&results, terms, "thread", listThreads(), func(t map[string]any) (string, string, string) {
		return u.Str(t["id"]), u.Str(t["title"]), u.Str(t["status"])
	}, func(id string) string { return fmt.Sprintf("aipmc thread show --id %s", id) },
		func(t map[string]any) string {
			return u.Str(t["title"]) + " " + u.Str(t["summary"])
		})
	if prs, err := store.ListPrinciples("", ""); err == nil {
		for _, p := range prs {
			haystack := strings.ToLower(u.Str(p["title"]) + " " + u.Str(p["summary"]))
			if score := matchScore(haystack, terms); score > 0 {
				results = append(results, Hit{Type: "principle", ID: u.Str(p["id"]), Title: u.Str(p["title"]), Status: u.Str(p["status"]), Score: score})
			}
		}
	}
	return results
}

type listFn func() ([]map[string]any, error)

func listCommits() listFn {
	return func() ([]map[string]any, error) { return store.ListCommits("", "", "", "", 0) }
}
func listBugs() listFn {
	return func() ([]map[string]any, error) { return store.ListBugs("", "", "", 0, 0) }
}
func listDecisions() listFn {
	return func() ([]map[string]any, error) { return store.ListDecisions() }
}
func listIdeas() listFn {
	return func() ([]map[string]any, error) { return store.ListIdeas("") }
}
func listRoadmaps() listFn {
	return func() ([]map[string]any, error) { return store.ListRoadmaps("") }
}
func listThreads() listFn {
	return func() ([]map[string]any, error) { return store.ListThreads("") }
}

func appendEntityHits(results *[]Hit, terms []string, typ string, fetch listFn,
	idTitleStatus func(map[string]any) (string, string, string),
	command func(string) string, haystackFn func(map[string]any) string) {
	items, err := fetch()
	if err != nil {
		return
	}
	for _, item := range items {
		id, title, status := idTitleStatus(item)
		if score := matchScore(strings.ToLower(haystackFn(item)), terms); score > 0 {
			*results = append(*results, Hit{Type: typ, ID: id, Title: title, Status: status, Score: score, Command: command(id)})
		}
	}
}

// RerankWithAI re-ranks candidates using hybrid FTS + embedding search.
func RerankWithAI(client *ai.Client, query string, limit int, candidates []Hit) []Hit {
	providers := make([]ai.SearchResultProvider, len(candidates))
	for i := range candidates {
		providers[i] = candidates[i]
	}
	// Re-rank the provided candidates instead of re-running FTS5: the caller
	// already fetched them (FTS5 or Linear). Re-querying here doubled the
	// search work and silently ignored the candidates argument.
	reranked := ai.HybridSearch(query, limit, client, func(q string, l int) []ai.SearchResultProvider {
		if len(providers) > l {
			return providers[:l]
		}
		return providers
	})
	result := make([]Hit, len(reranked))
	for i, p := range reranked {
		if h, ok := p.(Hit); ok {
			result[i] = h
		}
	}
	return result
}

func terms(query string) []string {
	var out []string
	for _, t := range strings.Fields(strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(query, "_", " "), "-", " "))) {
		t = strings.TrimSpace(t)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func matchScore(haystack string, terms []string) int {
	score := 0
	for _, t := range terms {
		if t == "" {
			continue
		}
		if strings.Contains(haystack, t) {
			// Exact contiguous match ranks far above 2-gram-only hits.
			score += 10 + len([]rune(t))
			continue
		}
		if hasCJK(t) {
			// CJK recall: >=2 overlapping 2-grams of the term must co-occur
			// in the haystack (mirrors B6's CJK branch).
			grams := cjkBigrams(t)
			if len(grams) >= 2 {
				hit := 0
				for _, g := range grams {
					if strings.Contains(haystack, g) {
						hit++
					}
				}
				if hit >= 2 {
					score += hit
				}
			}
		}
	}
	return score
}

func hasCJK(s string) bool {
	for _, r := range s {
		if isCJK(r) {
			return true
		}
	}
	return false
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF)
}

func cjkBigrams(s string) []string {
	runes := []rune(s)
	var grams []string
	i := 0
	for i < len(runes) {
		if isCJK(runes[i]) {
			j := i
			for j < len(runes) && isCJK(runes[j]) {
				j++
			}
			for k := i; k+1 < j; k++ {
				grams = append(grams, string(runes[k:k+2]))
			}
			i = j
		} else {
			i++
		}
	}
	return grams
}

func mustListTasks() []store.Task {
	tasks, err := store.ListTasks("", "")
	u.LogIgnore("SEARCH", err)
	return tasks
}
