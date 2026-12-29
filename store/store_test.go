package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aipmc/db"
	"aipmc/u"
	_ "modernc.org/sqlite"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	d, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open memory db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := d.Exec(`CREATE TABLE commits (id TEXT PRIMARY KEY, commit_hash TEXT, task_id TEXT, status TEXT, review_status TEXT, test_status TEXT, created_at TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := d.Exec(`CREATE TABLE commit_tasks (commit_id TEXT NOT NULL, task_id TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(commit_id, task_id))`); err != nil {
		t.Fatalf("create commit_tasks: %v", err)
	}
	return d
}

func insertCommit(t *testing.T, d *sql.DB, id, hash string) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO commits (id, commit_hash) VALUES (?, ?)`, id, hash); err != nil {
		t.Fatalf("insert commit %s: %v", id, err)
	}
}

func TestAppendedTaskNoteReceiptSurvivesReadFailure(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	t.Setenv("AIPMC_LOG", "off")
	if _, err := db.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO tasks(id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at)
		VALUES ('task-receipt', 'receipt fixture', 'todo', 'P1', '', '[]', '[]', '[]', '', '')`); err != nil {
		d.Close()
		t.Fatal(err)
	}
	d.Close()
	saved, err := AppendTaskNote("", "task-receipt", "fixture noted once")
	if err != nil || saved["note_saved"] != true {
		t.Fatalf("note write = %+v, err=%v", saved, err)
	}
	noteID := saved["note_id"].(string)
	// Simulate the result lookup failing after the successful commit.
	receipt := appendedTaskNoteReceipt(t.TempDir(), "task-receipt", noteID)
	if receipt["note_saved"] != true || receipt["note_id"] != noteID || receipt["detail_status"] != "unavailable" {
		t.Fatalf("failed lookup hid the commit receipt: %+v", receipt)
	}
	notes, err := ListTaskNotes("task-receipt", 10)
	if err != nil || len(notes) != 1 || notes[0]["id"] != noteID {
		t.Fatalf("committed notes = %+v, err=%v", notes, err)
	}
}

// Regression: the dedup pre-check must NOT match empty/NULL commit_hash rows.
// A bare `? LIKE commit_hash || '%'` turns `” || '%'` into `'%'`, matching
// every row and silently merging new hook-recorded commits into old rows.
func TestFindExistingCommitByHashIgnoresEmptyHash(t *testing.T) {
	d := openTestDB(t)
	insertCommit(t, d, "commit-empty-1", "")
	insertCommit(t, d, "commit-null-1", "")

	if got := findExistingCommitByHash(d, "9c533e20a525"); got != "" {
		t.Fatalf("empty-hash rows must not match, got %q", got)
	}
}

func TestFindExistingCommitByHashPrefixMatch(t *testing.T) {
	d := openTestDB(t)
	insertCommit(t, d, "commit-empty-1", "")
	insertCommit(t, d, "commit-short", "76276cf")
	insertCommit(t, d, "commit-other", "deadbeef")

	if got := findExistingCommitByHash(d, "76276cfaabbccdd"); got != "commit-short" {
		t.Fatalf("prefix match on real hash: got %q want commit-short", got)
	}
	if got := findExistingCommitByHash(d, "9c533e20a525"); got != "" {
		t.Fatalf("unknown hash must not match, got %q", got)
	}
}

// Regression: aipm_get_commit 允许按完整/短 git SHA 查（8/28 mcp_error：
// agent 从 git log 拿短 SHA e65ca3c 直接调用却按 id 查不到）。
func TestResolveCommitLookupID(t *testing.T) {
	d := openTestDB(t)
	// 表带 created_at，插入需列齐全；这里直接复用 openTestDB 的最小 schema
	// 不够（resolveCommitLookupID 的 SELECT 只读 commit_hash，不依赖 created_at）。
	if _, err := d.Exec(`INSERT INTO commits (id, commit_hash) VALUES (?, ?)`, "commit-1", "e65ca3c1234abcdef"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO commits (id, commit_hash) VALUES (?, ?)`, "commit-2", "deadbeef000011112222"); err != nil {
		t.Fatal(err)
	}

	// 短 SHA 前缀 → 解析为完整 SHA
	got, err := resolveCommitLookupID(d, "e65ca3c")
	if err != nil || got != "e65ca3c1234abcdef" {
		t.Fatalf("short hash prefix: got %q err=%v want e65ca3c1234abcdef", got, err)
	}
	// 完整 SHA 精确匹配
	got, err = resolveCommitLookupID(d, "deadbeef000011112222")
	if err != nil || got != "deadbeef000011112222" {
		t.Fatalf("full hash: got %q err=%v want deadbeef000011112222", got, err)
	}
	// PM id 原样返回
	if got, err = resolveCommitLookupID(d, "commit-1"); err != nil || got != "commit-1" {
		t.Fatalf("pm id: got %q err=%v want commit-1", got, err)
	}
	// 未知 short hash → 原 id（最终查询 no rows）
	if got, err = resolveCommitLookupID(d, "nope123"); err != nil || got != "nope123" {
		t.Fatalf("unknown: got %q err=%v want nope123", got, err)
	}
	// 空 id 防御：直接返回，不做 LIKE '%' 全表匹配
	if got, err = resolveCommitLookupID(d, ""); err != nil || got != "" {
		t.Fatalf("empty: got %q err=%v want ''", got, err)
	}
}

// Regression: aipm_get_decision 允许按缺 6 位后缀的前缀 id（decision-YYYYMMDD-HHMMSS）
// 或短后缀（334e73）查询（8/28 mcp_error：agent 传 decision-20260828-154653 却
// 按 id 精确查不到，实际 id 为 decision-20260828-154653-334e73）。
func TestResolveDecisionLookupID(t *testing.T) {
	d := openTestDB(t)
	// resolve 只读 id/date，最小表即可（对齐 openTestDB 只建 commits 的做法）。
	if _, err := d.Exec(`CREATE TABLE decisions (id TEXT PRIMARY KEY, date TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO decisions (id, date) VALUES (?, ?)`,
		"decision-20260828-154653-334e73", "2026-08-28"); err != nil {
		t.Fatal(err)
	}

	// 缺后缀前缀 → 归一化为完整 id
	got, err := resolveDecisionLookupID(d, "decision-20260828-154653")
	if err != nil || got != "decision-20260828-154653-334e73" {
		t.Fatalf("prefix: got %q err=%v want decision-20260828-154653-334e73", got, err)
	}
	// 短后缀 → 归一化为完整 id
	got, err = resolveDecisionLookupID(d, "334e73")
	if err != nil || got != "decision-20260828-154653-334e73" {
		t.Fatalf("suffix: got %q err=%v want decision-20260828-154653-334e73", got, err)
	}
	// 未知前缀 → 原样返回（最终查询 no rows）
	if got, err = resolveDecisionLookupID(d, "decision-19990101-000000"); err != nil || got != "decision-19990101-000000" {
		t.Fatalf("unknown: got %q err=%v want same", got, err)
	}
	// 空 id 防御
	if got, err = resolveDecisionLookupID(d, ""); err != nil || got != "" {
		t.Fatalf("empty: got %q err=%v want ''", got, err)
	}
}

// Regression: aipm_get_task 允许按缺 6 位后缀的前缀 id（task-YYYYMMDD-HHMMSS）
// 或短后缀（6 位）查询（8/31 排查剩余 MCP-ERR：get_task 报 sql: no rows）。
func TestResolveTaskLookupID(t *testing.T) {
	d := openTestDB(t)
	// resolve 只读 id/updated_at，最小表即可（对齐 openTestDB 只建 commits）。
	if _, err := d.Exec(`CREATE TABLE tasks (id TEXT PRIMARY KEY, updated_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO tasks (id, updated_at) VALUES (?, ?)`,
		"task-20260828-171119-e3c9d3", "2026-08-28"); err != nil {
		t.Fatal(err)
	}

	// 缺后缀前缀 → 归一化为完整 id
	if got, err := resolveTaskLookupID(d, "task-20260828-171119"); err != nil || got != "task-20260828-171119-e3c9d3" {
		t.Fatalf("prefix: got %q err=%v want task-...-e3c9d3", got, err)
	}
	// 短后缀 → 归一化
	if got, err := resolveTaskLookupID(d, "e3c9d3"); err != nil || got != "task-20260828-171119-e3c9d3" {
		t.Fatalf("suffix: got %q err=%v want task-...-e3c9d3", got, err)
	}
	// 未知前缀 → 原样返回（最终 no rows）
	if got, err := resolveTaskLookupID(d, "task-19990101-000000"); err != nil || got != "task-19990101-000000" {
		t.Fatalf("unknown: got %q err=%v want same", got, err)
	}
	// 空 id 防御
	if got, err := resolveTaskLookupID(d, ""); err != nil || got != "" {
		t.Fatalf("empty: got %q err=%v want ''", got, err)
	}
}

// Regression: done-gate must reject commits with empty/NULL commit_hash and
// short/non-hex hashes — they can't be traced to a real git object, and
// short hashes never sync (M3 filter), so accepting them would propagate
// status=done to peers without commit evidence.
func TestCountVerifiedCommitsRejectsEmptyHash(t *testing.T) {
	d := openTestDB(t)
	seed := "INSERT INTO commits (id, task_id, status, review_status, test_status, commit_hash) VALUES (?, ?, 'committed', 'approved', 'passed', ?)"
	for _, row := range [][3]string{
		{"commit-empty", "task-x", ""},
		{"commit-null", "task-x", ""},
		{"commit-short", "task-x", "deadbeef1234"},
		{"commit-upper", "task-x", "9C533E20A5259860069385B066B9A1C24566AF12"},
		{"commit-good", "task-x", "9c533e20a5259860069385b066b9a1c24566af12"},
	} {
		if _, err := d.Exec(seed, row[0], row[1], row[2]); err != nil {
			t.Fatalf("seed %s: %v", row[0], err)
		}
		if _, err := d.Exec(`INSERT INTO commit_tasks (commit_id, task_id) VALUES (?, ?)`, row[0], row[1]); err != nil {
			t.Fatalf("seed relation %s: %v", row[0], err)
		}
	}

	if got := countVerifiedCommits(d, "task-x"); got != 1 {
		t.Fatalf("empty/short/non-syncable-hash commits must not count, got %d want 1", got)
	}
	if got := countVerifiedCommits(d, "task-none"); got != 0 {
		t.Fatalf("unknown task must have 0 verified commits, got %d", got)
	}
}

// Regression: the faucet — commit records must always carry a real git hash
// (ED: 538/547 empty-hash rows were MCP-recorded without commit_hash).
func TestCreateCommitRequiresHash(t *testing.T) {
	_, err := CreateCommit("/tmp/nowhere", "t", "", "", "", "", "", "task-x", "", "committed", "not_run", "pending", nil)
	if err == nil || !strings.Contains(err.Error(), "commit_hash") {
		t.Fatalf("empty commit_hash must be rejected, got %v", err)
	}
}

func TestBatchCreateCommitsRejectsEmptyHash(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".pmai", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", filepath.Join(dir, ".pmai", "data", "pmai.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := db.EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	now := u.NowISO()
	if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at) VALUES ('task-x', 't', 'todo', 'P1', 'general', '[]', '[]', '[]', '', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}

	result, err := BatchCreateCommits(dir, "task-x", "main", "committed", "not_run", "pending", []BatchCommitItem{
		{Title: "no-hash", CommitHash: ""},
		{Title: "with-hash", CommitHash: "deadbeef1234"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Success != 1 || result.Failed != 1 {
		t.Fatalf("want 1 success/1 failed, got %d/%d", result.Success, result.Failed)
	}
	if !strings.Contains(result.Details[0].Error, "commit_hash") {
		t.Fatalf("failed item must mention commit_hash, got %q", result.Details[0].Error)
	}
}

// Regression: a hook-recorded commit (task_id=”) must be bindable when the
// agent later calls record_commit with the same hash — previously the dedup
// branch returned "already exists" and the orphan could never be linked.
func TestBackfillCommitTask(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".pmai", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", filepath.Join(dir, ".pmai", "data", "pmai.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := db.EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	now := u.NowISO()
	// Simulate the git post-commit hook: no task context, full hash, files known.
	hookRow := "INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-hook-1', 'hook title', '', '', '', 'main', 'aa65155a4225d891e21d844eb391cc5adcaf4748', '', '', 'committed', 'auto', 'auto', '[]', ?, ?)"
	if _, err := d.Exec(hookRow, now, now); err != nil {
		t.Fatal(err)
	}

	// The same ID in a different default project must stay untouched.
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := db.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", dir} {
		if _, err := CreateEventFor(project, "commit_orphan", "commit", "commit-hook-1", "missing task"); err != nil {
			t.Fatal(err)
		}
	}
	// Agent calls record_commit for the same hash — must bind the orphan.
	outcome, err := BackfillCommitTask(dir, "commit-hook-1", "task-x", "hook title", []string{"a.go", "b.go"})
	if err != nil {
		t.Fatal(err)
	}
	if outcome != BackfillBound {
		t.Fatalf("first backfill must bind (BackfillBound), got %d", outcome)
	}
	for project, want := range map[string]int{"": 0, dir: 1} {
		conn, err := db.OpenProject(project)
		if err != nil {
			t.Fatal(err)
		}
		var processed int
		err = conn.QueryRow("SELECT processed_by_agent FROM events WHERE entity_id='commit-hook-1'").Scan(&processed)
		conn.Close()
		if err != nil || processed != want {
			t.Errorf("project %q processed=%d, want %d, err=%v", project, processed, want, err)
		}
	}
	var taskID, filesJSON string
	if err := d.QueryRow("SELECT task_id, files_json FROM commits WHERE id = 'commit-hook-1'").Scan(&taskID, &filesJSON); err != nil {
		t.Fatal(err)
	}
	if taskID != "task-x" {
		t.Fatalf("task_id must be backfilled, got %q", taskID)
	}
	if filesJSON != `["a.go","b.go"]` {
		t.Fatalf("files must be backfilled, got %q", filesJSON)
	}

	// Second call with the same task is a no-op.
	outcome, err = BackfillCommitTask(dir, "commit-hook-1", "task-x", "hook title", nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != BackfillNoop {
		t.Fatalf("repeat backfill must be no-op, got %d", outcome)
	}

	// Rebinding to a different task is rejected.
	if _, err := BackfillCommitTask(dir, "commit-hook-1", "task-other", "hook title", nil); err != ErrCommitTaskConflict {
		t.Fatalf("conflicting task must return ErrCommitTaskConflict, got %v", err)
	}
}

// #24: ListBugs pagination — limit/offset 翻页必须生效（大结果集不再一次性全量）。
func TestListBugsPagination(t *testing.T) {
	setupDailyDB(t)
	if _, err := ListBugs("", "", "", 5, 0); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	for i := 0; i < 3; i++ {
		title := fmt.Sprintf("分页测试 bug %d", i)
		if _, err := CreateBug("", title, "desc", "major", "open", "", "", "", "", "", "", ""); err != nil {
			t.Fatalf("create bug %d: %v", i, err)
		}
	}
	page1, err := ListBugs("", "", "", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 {
		t.Fatalf("page1 len = %d, want 2", len(page1))
	}
	page2, err := ListBugs("", "", "", 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 {
		t.Fatalf("page2 len = %d, want 1", len(page2))
	}
	if page1[1]["id"] == page2[0]["id"] {
		t.Error("offset page must not overlap page1")
	}
}

// #P0④b 数据地基：verification_log 创建——result 归一化为小写 + 必填/取值校验。
func TestCreateVerificationLog(t *testing.T) {
	setupDailyDB(t)
	log, err := CreateVerificationLog("", "扫码配网", "iPhone 15", "KSN-001", "PASS", "tls 握手成功", "sess-1", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if log["scene"] != "扫码配网" {
		t.Errorf("scene = %v, want 扫码配网", log["scene"])
	}
	if log["result"] != "pass" {
		t.Errorf("result = %v, want lowercase pass", log["result"])
	}
	if log["device"] != "iPhone 15" {
		t.Errorf("device = %v, want iPhone 15", log["device"])
	}
	if log["ksn"] != "KSN-001" {
		t.Errorf("ksn = %v, want KSN-001", log["ksn"])
	}
	if log["session_id"] != "sess-1" {
		t.Errorf("session_id = %v, want sess-1", log["session_id"])
	}

	// result 取值非法必须报错
	if _, err := CreateVerificationLog("", "s", "", "", "weird", "", "", ""); err == nil {
		t.Fatal("invalid result must error")
	}
	// scene 必填
	if _, err := CreateVerificationLog("", "", "", "", "pass", "", "", ""); err == nil {
		t.Fatal("missing scene must error")
	}
}

// #P0④b 数据地基：关联到不存在的 task 必须报错（FK 语义前置校验）。
func TestCreateVerificationLogRejectsBadTask(t *testing.T) {
	setupDailyDB(t)
	if _, err := CreateVerificationLog("", "s", "", "", "pass", "", "", "task-NA"); err == nil {
		t.Fatal("linking nonexistent task must error")
	}
}

// #P0④b 数据地基：ListVerifications 按 project/task_id 过滤 + limit 生效。
func TestListVerifications(t *testing.T) {
	setupDailyDB(t)
	if _, err := CreateVerificationLog("", "装柜", "d1", "", "pass", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateVerificationLog("", "解柜", "d1", "", "fail", "", "", ""); err != nil {
		t.Fatal(err)
	}
	all, err := ListVerificationLogs("", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("len(all) = %d, want 2", len(all))
	}
	// 注：同秒创建时 id 带随机后缀，created_at DESC, id DESC 不保证秒内新者在先，
	// 故不断言秒内顺序（P0④b 只校验 数量 + limit）。
	limited, err := ListVerificationLogs("", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 {
		t.Fatalf("len(limited) = %d, want 1", len(limited))
	}
}

func TestExplicitProjectTaskReceiptAndEvent(t *testing.T) {
	project := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(project, ".pmai"))
	if _, err := db.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	roadmap, err := CreateRoadmap("Design", "", "", "active", "P1")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan("Review", "", roadmap["id"].(string), "", "active", "P1", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err = db.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	task, err := CreateTask(project, "Only in target", "P1", "todo", "general", plan["id"].(string), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := task["id"].(string)
	if !HasEventFor(project, "task_created", "task", id) || HasEvent("task_created", "task", id) {
		t.Fatal("wrong task event project")
	}
	updated, err := UpdateTask(project, id, "done", "", true, false)
	if err != nil || updated["status"] != "done" {
		t.Fatalf("wrong status receipt: %+v %v", updated, err)
	}
}
