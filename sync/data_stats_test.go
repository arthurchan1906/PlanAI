package sync

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestDataStatsStructureOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, "proj")
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('t1','SECRET-TITLE-1','todo','P1','p','[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`)
	exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','SECRET-CONTENT-ONE','2026-01-01T00:00:00Z')`)
	exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d2','s1','assistant','claude-code','SECRET-CONTENT-TWO-LONGER','2026-01-01T00:00:01Z')`)
	exec(`INSERT INTO bugs (id, title, description, severity, status, created_at, updated_at) VALUES ('b1','SECRET-BUG','d','major','open','2026-01-01','2026-01-01')`)

	rep, err := DataStats(db)
	if err != nil {
		t.Fatalf("DataStats: %v", err)
	}
	byName := map[string]TableStat{}
	for _, ts := range rep.Tables {
		byName[ts.Table] = ts
	}
	ds, ok := byName["discussion_log"]
	if !ok || ds.Rows != 2 || ds.Bytes <= 0 || ds.MaxRowBytes < ds.P95RowBytes {
		t.Fatalf("discussion_log stat = %+v (ok=%v)", ds, ok)
	}
	if ts := byName["tasks"]; ts.Rows != 1 || ts.Bytes <= 0 {
		t.Fatalf("tasks stat = %+v", ts)
	}
	if ts := byName["bugs"]; ts.Rows != 1 {
		t.Fatalf("bugs stat = %+v", ts)
	}
	// Aggregation by source/role without content.
	found := false
	for _, d := range rep.DiscussionBySource {
		if d.Source == "claude-code" && d.Role == "user" && d.Rows == 1 && d.Bytes > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("discussion_by_source = %+v", rep.DiscussionBySource)
	}
	// The report must never leak row contents.
	raw, _ := json.Marshal(rep)
	for _, marker := range []string{"SECRET-TITLE-1", "SECRET-CONTENT-ONE", "SECRET-CONTENT-TWO-LONGER", "SECRET-BUG"} {
		if strings.Contains(string(raw), marker) {
			t.Fatalf("stats report leaked row content %q", marker)
		}
	}
}
