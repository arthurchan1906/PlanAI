package mcp

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"aipmc/analyze"
	pmdb "aipmc/db"
)

func TestDiscussionCursorContinuesThroughBacklog(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	t.Cleanup(pmdb.ResetSharedForTest)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ids := []string{"disc-anchor", "disc-z", "disc-y", "disc-a", "disc-c", "disc-b"}
	for _, id := range ids {
		_, err := d.Exec(`INSERT INTO discussion_log(id, session_id, role, source, content, created_at)
			VALUES (?, 'session-a', 'user', 'codex-cli', 'test', '2026-11-28T01:00:00')`, id)
		if err != nil {
			t.Fatal(err)
		}
	}
	s := &mcpServer{}
	for name, page := range map[string]func(map[string]interface{}) mcpToolResult{
		"read": s.handleReadDiscussions, "search recent": s.handleSearchDiscussions,
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			cursor := ids[0]
			for i := 0; i < 4; i++ {
				r := page(map[string]interface{}{"session_id": "session-a", "last_n": float64(2), "cursor": cursor})
				if r.IsError {
					t.Fatalf("page %d: %+v", i, r)
				}
				ctx := r.RelatedContext.(map[string]interface{})
				for _, row := range ctx["results"].([]map[string]any) {
					got = append(got, row["id"].(string))
				}
				cursor = ctx["cursor"].(string)
				if !strings.Contains(r.Content[0].Text, "cursor="+cursor) {
					t.Fatalf("missing visible cursor: %s", r.Content[0].Text)
				}
			}
			if !slices.Equal(got, ids[1:]) || cursor != ids[len(ids)-1] {
				t.Fatalf("got pages %v and cursor %q, want %v and final ID", got, cursor, ids[1:])
			}
			expired := page(map[string]interface{}{"last_n": float64(2), "cursor": "disc-missing"})
			context, _ := expired.RelatedContext.(map[string]interface{})
			if !expired.IsError || context["cursor_reset_required"] != true {
				t.Fatalf("expired cursor response: %+v", expired)
			}
		})
	}
	full := s.handleSearchDiscussions(map[string]interface{}{"mode": "full_session", "last_n": float64(1)})
	if full.IsError {
		t.Fatalf("full session preview: %+v", full)
	}
	if _, ok := full.RelatedContext.(map[string]interface{})["cursor"]; ok {
		t.Fatal("expanded sessions should not offer an incremental cursor")
	}
	rejected := s.handleSearchDiscussions(map[string]interface{}{"mode": "full_session", "last_n": float64(1), "cursor": ids[0]})
	if !rejected.IsError || !strings.Contains(rejected.Content[0].Text, "mode=matches") {
		t.Fatalf("expanded session cursor response: %+v", rejected)
	}
}

func TestClassifyMCPErr(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"done-gate reject", "task cannot be marked done without at least one verified approved commit", "business_reject"},
		{"already bound commit", "Commit 已存在且已绑定 task t-1，与传入 c-2 冲突", "idempotent"},
		{"system fault", "更新失败: SQLITE_BUSY", "system_fault"},
		{"empty text", "", "system_fault"},
		{"unrelated text", "some random error", "system_fault"},
	}
	for _, c := range cases {
		if got := classifyMCPErr(c.text); got != c.want {
			t.Errorf("%s: classifyMCPErr(%q) = %q, want %q", c.name, c.text, got, c.want)
		}
	}
}

func TestFormatDecisionText(t *testing.T) {
	cases := []struct {
		name string
		d    map[string]any
		want string
	}{
		{
			name: "scan style keys (decision_text mapped to decision)",
			d: map[string]any{
				"title":      "Agent 行为分析以数据反馈闭环为准绳",
				"status":     "accepted",
				"date":       "2026-08-14",
				"background": "8/14 三方讨论实证",
				"decision":   "每个改动绑定观测指标",
			},
			want: "Decision: Agent 行为分析以数据反馈闭环为准绳\n状态: accepted | 日期: 2026-08-14\n背景: 8/14 三方讨论实证\n决策: 每个改动绑定观测指标",
		},
		{
			name: "missing decision key must not render %!s(<nil>)",
			d: map[string]any{
				"title":      "t",
				"status":     "proposed",
				"date":       "2026-06-24",
				"background": "b",
			},
			want: "Decision: t\n状态: proposed | 日期: 2026-06-24\n背景: b\n决策: ",
		},
		{
			name: "empty map",
			d:    map[string]any{},
			want: "Decision: \n状态:  | 日期: \n背景: \n决策: ",
		},
	}
	for _, c := range cases {
		got := formatDecisionText(c.d)
		if got != c.want {
			t.Errorf("%s: formatDecisionText = %q, want %q", c.name, got, c.want)
		}
		if strings.Contains(got, "%!s") {
			t.Errorf("%s: output contains Go fmt placeholder %q", c.name, got)
		}
	}
}

func TestHasFixKeyword(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"fix: migrate 建表顺序", true},
		{"修复 #19/#20 决策渲染", true},
		{"resolved: StoreGitCommit 空 hash", true},
		{"closed the issue", true},
		{"feat(metrics): E5 显式率指标", false},
		{"docs(audit): 数据审计", false},
		{"chore: gofmt 收敛", false},
	}
	for _, c := range cases {
		if got := hasFixKeyword(c.in); got != c.want {
			t.Errorf("hasFixKeyword(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestTruncArgRuneSafe(t *testing.T) {
	args := map[string]interface{}{"title": "iOS UI 对齐 Android 策略：视觉差异优先、改动最小"}
	got := truncArg(args, "title", 30)
	if !utf8.ValidString(got) {
		t.Errorf("truncArg output invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("truncArg should append ..., got %q", got)
	}
	// 中文单字 3 字节：回退后长度 ≤ max+3，且不出现替换符
	if len(got) > 33 {
		t.Errorf("truncArg result too long: len=%d %q", len(got), got)
	}
	if strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("truncArg output contains replacement char: %q", got)
	}
}

func TestHandleLinePanicIncludesRequestID(t *testing.T) {
	var buf bytes.Buffer
	s := &mcpServer{
		writer: &buf,
		handlers: map[string]mcpToolHandler{
			"panic_tool": func(args map[string]interface{}) mcpToolResult {
				panic("boom")
			},
		},
	}
	s.handleLine(`{"jsonrpc":"2.0","id":"req-123","method":"tools/call","params":{"name":"panic_tool","arguments":{}}}`)

	out := buf.String()
	if !strings.Contains(out, `"id":"req-123"`) {
		t.Errorf("panic response must echo the request id, got: %s", out)
	}
	if !strings.Contains(out, "Internal error") {
		t.Errorf("panic response must be an error, got: %s", out)
	}
}

// Regression: MCP tool calls used to be logged with a hardcoded source
// "claude-code", so codex/gemini/cursor calls were misattributed. The source
// must come from the initialize clientInfo (normalized by mcpClientName).
func TestMCPSourceAttribution(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "data", "pmai.db"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", home)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	d.Close()

	var buf bytes.Buffer
	s := &mcpServer{
		writer: &buf,
		handlers: map[string]mcpToolHandler{
			"test_tool": func(args map[string]interface{}) mcpToolResult {
				return mcpToolResult{Content: []mcpContent{{Type: "text", Text: "ok"}}}
			},
		},
	}
	s.handleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"codex","version":"1.0"}}}`)
	s.handleLine(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"test_tool","arguments":{}}}`)

	d, err = pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var source string
	if err := d.QueryRow("SELECT source FROM discussion_log WHERE role='assistant' ORDER BY created_at DESC LIMIT 1").Scan(&source); err != nil {
		t.Fatalf("read discussion_log: %v", err)
	}
	if source != "codex-cli" {
		t.Errorf("MCP tool call source = %q, want %q (must not be hardcoded claude-code)", source, "codex-cli")
	}
}

// B3 default window (Claude review 8/17): keyword discussion search must get
// a bounded default so agents don't silently scan full history.
func TestDefaultSearchWindow(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.Local)
	got := defaultSearchWindow(now)
	want := "2026-07-18T12:00:00"
	if got != want {
		t.Errorf("defaultSearchWindow(%v) = %q, want %q", now, got, want)
	}
	if _, err := time.Parse("2006-01-02T15:04:05", got); err != nil {
		t.Errorf("defaultSearchWindow output must be ISO parseable: %v", err)
	}
}

// 8/17 补录：read/search 日志需包含 cursor/last_n/since，供去重方案
// 观测真实重复率（Claude 讨论共识第一步）。
func TestMCPLogSummaryDiscussionFields(t *testing.T) {
	// read: 未传 cursor → cursor=-；last_n 生效值由 handler 写回 args。
	readArgs := map[string]interface{}{"source": "claude-code", "last_n": 15, "since": ""}
	got := mcpLogSummary("aipm_read_discussions", readArgs)
	for _, want := range []string{"src=claude-code", "last_n=15", "cursor=-"} {
		if !strings.Contains(got, want) {
			t.Errorf("read summary %q must contain %q", got, want)
		}
	}
	// read: 传 cursor → 显示截断后的 cursor。
	got2 := mcpLogSummary("aipm_read_discussions", map[string]interface{}{"cursor": "disc-20260817-130000-abcdef"})
	if !strings.Contains(got2, "cursor=disc-2026081...") {
		t.Errorf("cursor must be shown truncated, got %q", got2)
	}
	// search: 默认窗口由 handler 写回 args → since 显示生效值。
	searchArgs := map[string]interface{}{"query": "行为分析", "since": "2026-07-18T12:00:00"}
	got3 := mcpLogSummary("aipm_search_discussions", searchArgs)
	if !strings.Contains(got3, "since=2026-07-18T12:00:00") {
		t.Errorf("search summary must show effective since, got %q", got3)
	}
	// search: query 模式显示 limit，last_n 模式显示 last_n（Claude review 8/17）。
	if !strings.Contains(got3, "limit=10") {
		t.Errorf("query-mode search summary must show limit, got %q", got3)
	}
	got4 := mcpLogSummary("aipm_search_discussions", map[string]interface{}{"last_n": 5})
	if !strings.Contains(got4, "last_n=5") {
		t.Errorf("last_n-mode search summary must show last_n, got %q", got4)
	}
}

func TestFormatAnalyzeDetail(t *testing.T) {
	r := analyze.AnalyzeReport{
		Summary: "Found 2 scope drifts, 1 duplicates, 1 conflict",
		Duplicates: []analyze.DuplicateResult{
			{EntityType: "task", ID1: "task-a", Title1: "重复任务A", ID2: "task-b", Title2: "重复任务B", Similarity: 0.87},
		},
		Conflicts: []analyze.ConflictResult{
			{TaskID1: "task-x", Title1: "任务X", TaskID2: "task-y", Title2: "任务Y", PlanID: "plan-1", Reason: "同一文件集"},
		},
		Drifts: []analyze.DriftResult{
			{CommitID: "c1", CommitTitle: "c1", OutOfScope: []string{"file_b.go"}},
		},
	}
	got := formatAnalyzeDetail(r)
	for _, want := range []string{"task-a", "task-b", "87%", "task-x", "task-y", "同一文件集", "file_b.go", "c1"} {
		if !strings.Contains(got, want) {
			t.Errorf("formatAnalyzeDetail 缺少 %q，got:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "related_context") {
		t.Error("应提示 related_context 下钻")
	}
}

// 反馈 #41：list_verifications 此前只把明细挂在 RelatedContext，Content 仅
// 一行计数；agent 侧只呈现 Content，于是「验证证据链」读不到。
func TestFormatVerificationLogs(t *testing.T) {
	if got := formatVerificationLogs(nil); got != "共 0 条验证日志" {
		t.Errorf("empty: got %q", got)
	}

	one := []map[string]any{{
		"result":     "pass",
		"scene":      "接收目录加密文档：连续 4 次 打开→编辑→保存",
		"device":     "iPhone 真机（用户实测）",
		"ksn":        "B45D542B0E61450C",
		"task_id":    "task-1",
		"created_at": "2026-09-14T10:00:00+08:00",
	}}
	out := formatVerificationLogs(one)
	for _, want := range []string{"共 1 条", "pass", "接收目录加密文档", "iPhone 真机", "B45D542B0E61450C", "task-1", "2026-09-14T10:00:00"} {
		if !strings.Contains(out, want) {
			t.Errorf("single row missing %q in:\n%s", want, out)
		}
	}

	// 字段缺失不得 panic，也不得渲染出空的 " | " 分隔符。
	bare := formatVerificationLogs([]map[string]any{{"result": "fail", "scene": "s"}})
	if strings.Contains(bare, " | ") {
		t.Errorf("missing fields must not emit separators: %q", bare)
	}
	formatVerificationLogs([]map[string]any{{}}) // 全空 map 不 panic

	var many []map[string]any
	for i := 0; i < maxVerificationRows+3; i++ {
		many = append(many, map[string]any{"result": "pass", "scene": "s"})
	}
	trunc := formatVerificationLogs(many)
	if !strings.Contains(trunc, "共 23 条") || !strings.Contains(trunc, "余 3 条") {
		t.Errorf("truncation summary wrong:\n%s", trunc)
	}
	if strings.Count(trunc, "\n") > maxVerificationRows+2 {
		t.Errorf("truncation did not cap rows: %d newlines", strings.Count(trunc, "\n"))
	}
}
