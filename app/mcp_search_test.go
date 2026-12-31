package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	pmdb "aipmc/db"
	"aipmc/search"
	"aipmc/store"
)

func TestTaskNotesSurviveUnavailableSearchIndex(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	t.Setenv("AIPMC_LOG", "off")
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	roadmap, err := store.CreateRoadmap("Research", "", "", "active", "P1")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.CreatePlan("Review", "", roadmap["id"].(string), "", "active", "P1", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask("", "Retain notes", "P1", "todo", "general", plan["id"].(string), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := task["id"].(string)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// A v7 database with an unusable index must still open and accept writes.
	if _, err := d.Exec(`
		DROP TRIGGER search_tasks_update;
		DROP TABLE fts5_index;
		CREATE TABLE fts5_index (broken TEXT);
		CREATE TRIGGER search_tasks_update AFTER UPDATE OF last_note ON tasks
		BEGIN DELETE FROM fts5_index WHERE entity_id = old.id; END;
		PRAGMA user_version = 7;
	`); err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{"preservedfirst", "preservedsecond"} {
		receipt, err := store.AppendTaskNote("", id, note)
		if err != nil {
			t.Fatal(err)
		}
		if receipt["note_saved"] != true || receipt["note_id"] == "" {
			t.Fatalf("missing durable note receipt: %+v", receipt)
		}
	}
	if err := pmdb.SyncPendingTaskSearch(d); err == nil {
		t.Fatal("an unusable index was reported healthy")
	}
	var count int
	if err := d.QueryRow("SELECT count(*) FROM task_search_pending WHERE task_id = ?", id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending task count = %d, err = %v", count, err)
	}
	if result := search.ProjectContext("preservedsecond", 10); result["search_status"] != "degraded" ||
		result["count"] != 1 {
		t.Fatalf("degraded search is not visible: %+v", result)
	}
	if err := pmdb.CheckSearchIndex(d); err == nil {
		t.Fatal("doctor probe accepted the broken virtual table")
	}
	// Simulate the missing index left by a failed initialization. The v8
	// database must recover on search without schema migration or operator DDL.
	if _, err := d.Exec("DROP TABLE fts5_index"); err != nil {
		t.Fatal(err)
	}
	for _, term := range []string{"preservedfirst", "preservedsecond"} {
		hits := search.FTS5WithDB(d, term, 10)
		if len(hits) != 1 || hits[0].ID != id {
			t.Fatalf("recovered search %q = %+v", term, hits)
		}
	}
	if result := search.ProjectContext("Review", 10); result["search_status"] != "indexed" ||
		result["count"] != 1 || result["results"].([]search.Hit)[0].Type != "plan" {
		t.Fatalf("non-task index did not recover: %+v", result)
	}
	if err := store.DeleteTask(id); err != nil {
		t.Fatal(err)
	}
	if hits := search.FTS5WithDB(d, "preservedsecond", 10); len(hits) != 0 {
		t.Fatalf("deleted task retained in search: %+v", hits)
	}
}

func TestMCPContextSearch(t *testing.T) {
	// Run the production stdio server in a child so its streams are isolated.
	if os.Getenv("AIPM_TEST_MCP_CONTEXT_SEARCH") == "1" {
		if err := New().RunMCP(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	fixtureDir := t.TempDir()
	t.Setenv("PMAI_HOME", fixtureDir)
	t.Setenv("AIPMC_LOG", "off")
	t.Cleanup(pmdb.ResetSharedForTest)
	dbPath := filepath.Join(fixtureDir, "data", "pmai.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, nil, 0644); err != nil {
		t.Fatal(err)
	}
	roadmap, err := store.CreateRoadmap("课程研究", "", "", "active", "P1")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.CreatePlan("试学计划", "", roadmap["id"].(string), "", "active", "P1", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask("", "准备试学材料", "P1", "todo", "general", plan["id"].(string), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Older versions mirrored discussion rows into fts5_index; they must be
	// cleaned by entity search and never take slots in entity results.
	database, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	err = pmdb.SyncFTS5Entity(database, "discussion", "disc-search-test", "试学讨论", "试学 unmatchedtestkeyword")
	database.Close()
	if err != nil {
		t.Fatal(err)
	}

	requests := strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aipm_search_context","arguments":{"query":"试学"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"aipm_get_task","arguments":{"task_id":%q}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"aipm_search_context","arguments":{"query":"unmatchedtestkeyword"}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"aipm_append_task_note","arguments":{"task_id":%q,"content":"noteindexregression4c9b"}}}
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"aipm_search_context","arguments":{"query":"noteindexregression4c9b"}}}
`, task["id"], task["id"]))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMCPContextSearch$")
	cmd.Env = append(os.Environ(), "AIPM_TEST_MCP_CONTEXT_SEARCH=1")
	cmd.Stdin = requests
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("MCP server: %v\n%s", err, &stderr)
	}

	type response struct {
		ID     int             `json:"id"`
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Context struct {
				Total int      `json:"total_results"`
				IDs   []string `json:"related_ids"`
				ID    string   `json:"id"`
			} `json:"related_context"`
		} `json:"result"`
	}
	responses := make([]response, 5)
	decoder := json.NewDecoder(bytes.NewReader(out))
	for i := range responses {
		r := &responses[i]
		if err := decoder.Decode(r); err != nil {
			t.Fatalf("decode MCP response %d: %v\n%s", i+1, err, out)
		}
		if r.ID != i+1 || r.Error != nil || r.Result.IsError || len(r.Result.Content) != 1 {
			t.Fatalf("unexpected MCP response %d: %+v\n%s", i+1, *r, out)
		}
	}

	search := responses[0].Result
	searchText := search.Content[0].Text
	if search.Context.Total != 2 || len(search.Context.IDs) != 2 || strings.Count(searchText, "\n- ") != 2 ||
		!strings.Contains(searchText, "找到 2 个结果") {
		t.Fatalf("expected two search hits with details: %s", out)
	}
	for kind, entity := range map[string]map[string]any{"plan": plan, "task": task} {
		id := entity["id"].(string)
		want := fmt.Sprintf("- [%s] %s (%s)", kind, entity["title"], id)
		if !strings.Contains(searchText, want) {
			t.Errorf("missing search row %q in %q", want, searchText)
		}
		if !slices.Contains(search.Context.IDs, id) {
			t.Errorf("missing related ID %q in %v", id, search.Context.IDs)
		}
	}
	if got := responses[1].Result.Context.ID; got != task["id"] {
		t.Errorf("aipm_get_task returned ID %q, want %q", got, task["id"])
	}
	empty := responses[2].Result
	if empty.Context.Total != 0 || len(empty.Context.IDs) != 0 || !strings.Contains(empty.Content[0].Text, "找到 0 个结果") {
		t.Errorf("expected zero search hits, got %+v", empty)
	}
	noteSearch := responses[4].Result
	if noteSearch.Context.Total != 1 || !slices.Equal(noteSearch.Context.IDs, []string{task["id"].(string)}) {
		t.Errorf("appended note should resolve to its task, got %+v", noteSearch)
	}
}
