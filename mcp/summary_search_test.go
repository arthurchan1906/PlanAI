package mcp

import (
	"strings"
	"testing"

	pmdb "aipmc/db"
	"aipmc/search"
	"aipmc/store"
)

func TestSearchShowsMatchingSummaryEvidence(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	err := store.UpsertSessionSummary(store.SessionSummary{SessionID: "sample-session", Summary: `{"goal":"文件命名","corrections":["磁盘名优先","其他无关纠正"],"root_causes":["路径冲突"],"fixes":["保留后缀"],"patterns":["避免重名"]}`})
	if err != nil {
		t.Fatal(err)
	}
	server := mcpServer{searchContext: search.ProjectContext}
	for _, q := range []string{"磁盘名优先", "路径冲突", "保留后缀", "避免重名"} {
		result := server.handleSearch(map[string]any{"query": q})
		text := result.Content[0].Text
		if !strings.Contains(text, q+"\n") || strings.Contains(text, "其他无关纠正") || strings.Contains(result.Reflection, "无结果") {
			t.Errorf("missing evidence for %q: %+v", q, result)
		}
	}
}
