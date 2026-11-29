package analyze

import (
	"strings"
	"testing"

	pmdb "aipmc/db"
	"aipmc/store"
)

// newIsolatedBriefDBAgent creates an isolated in-memory PM DB for agent_briefing tests.
func newIsolatedBriefDBAgent(t *testing.T) {
	t.Helper()
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
}

func TestBuildAgentBriefingResearchHandoff(t *testing.T) {
	newIsolatedBriefDBAgent(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, err = d.Exec(`
		INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at)
		VALUES ('task-research', '阅读研究交接', 'in_progress', 'P0', 'research', '[]', '[]', '[]', '', '2026-11-28'),
		       ('task-empty', '无活动任务', 'in_progress', 'P1', 'general', '[]', '[]', '[]', '', '2026-11-28');
		INSERT INTO verification_log (id, scene, device, result, task_id, created_at, updated_at)
		VALUES ('vf-failed', '教学可靠性', 'model', 'fail', 'task-research', '2026-11-24T17:00:00', '2026-11-24T17:00:00'),
		       ('vf-passed', '浏览器排版', 'chromium', 'pass', 'task-research', '2026-11-24T18:00:00', '2026-11-24T18:00:00');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendTaskNote("", "task-research", "已修订 M02，下一步比较选项是否回答题干"); err != nil {
		t.Fatal(err)
	}
	old, err := store.CreateDecision("", "优先试学", "原计划", "开始试学。", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.CreateDecision("", "整合既有研究，试学顺延", "用户调整", "先复用已有研究。", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	oldID, currentID := old["id"].(string), current["id"].(string)
	for _, link := range [][5]string{
		{"decision", oldID, "applies_to", "task", "task-research"},
		{"decision", currentID, "supersedes", "decision", oldID},
		{"decision", currentID, "relates_to", "discussion", "disc-source"},
		{"task", "task-research", "relates_to", "doc", "research/methods.json"},
	} {
		if _, err := store.CreateLink("", link[0], link[1], link[2], link[3], link[4], ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateLink("", "decision", oldID, "supersedes", "decision", currentID, ""); err == nil {
		t.Fatal("decision cycle should be rejected")
	}
	card := BuildAgentBriefing()
	for _, want := range []string{"整合既有研究，试学顺延", "替代: " + oldID, "disc-source", "research/methods.json",
		"已修订 M02", "教学可靠性/model → fail", "浏览器排版/chromium → pass"} {
		if !strings.Contains(card, want) {
			t.Errorf("missing %q in %s", want, card)
		}
	}
	if strings.Contains(card, "生效决定: 优先试学") {
		t.Errorf("superseded decision shown as active: %s", card)
	}
	orphans := AnalyzeOrphanTasks()
	if len(orphans) != 1 || orphans[0].TaskID != "task-empty" {
		t.Errorf("unexpected orphan tasks: %+v", orphans)
	}
}

// P0 ④a：agent_briefing 上下文卡必须携带当前进行中任务的确定性关联——
// task×file（graph_edges file_touch→commit→task）与 task×decision
// （related_decisions_json）。零语义，全确定性。
func TestBuildAgentBriefingDeterministicAssoc(t *testing.T) {
	newIsolatedBriefDBAgent(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// task-1 in_progress，关联两个决策（一个存在、一个缺失）
	if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('task-1', '修 proxy 段注入', 'in_progress', 'P0', 'agent', '[]', '[]', '["decision-1","decision-2"]', '', '2026-01-01', '', 'plan-1', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO decisions (id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json, updates_canon) VALUES ('decision-1', '确定性关联优先', '2026-01-01', 'accepted', 'b', 'txt', '[]', '[]', '["task-1"]', 0)`); err != nil {
		t.Fatal(err)
	}
	// commit 关联 task-1，file_touch 边指向该 commit 的 intersect 文件
	if _, err := d.Exec(`INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-1', 'c', '', '', '', 'main', 'h1', 'task-1', '', 'committed', 'passed', 'approved', '[]', '2026-01-01', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES ('gedge-1', 'session', 'sess-1', 'file_touch', 'commit', 'commit-1', 1.0, '{"intersect":["mcp/mcp.go","store/store.go"]}', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}

	card1 := BuildAgentBriefing()
	if card1 == "" {
		t.Fatal("应返回非空上下文卡")
	}
	// task×file：确定性关联（graph_edges→commit→task）
	for _, want := range []string{"task-1", "mcp/mcp.go", "store/store.go", "修 proxy 段注入", "P0", "in_progress"} {
		if !strings.Contains(card1, want) {
			t.Fatalf("上下文卡缺少 %q，card=%q", want, card1)
		}
	}
	// task×decision：存在决策显示 accepted+title，不存在显示 unknown 而非丢弃
	if !strings.Contains(card1, "decision-1 (accepted) 《确定性关联优先》") {
		t.Fatalf("上下文卡未含决策链，card=%q", card1)
	}
	if !strings.Contains(card1, "decision-2 (unknown)") {
		t.Fatalf("上下文卡未能呈现缺失决策为 unknown（不应丢弃），card=%q", card1)
	}

	// 确定性：两次调用输出一致（排序稳定）
	if card2 := BuildAgentBriefing(); card2 != card1 {
		t.Fatalf("上下文卡非确定性：card1=%q card2=%q", card1, card2)
	}
}

// 无进行中任务时上下文卡应为空（调用方跳过，不占注入预算）。
func TestBuildAgentBriefingNoInProgress(t *testing.T) {
	newIsolatedBriefDBAgent(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('task-2', 'done task', 'done', 'P1', 'general', '[]', '[]', '[]', '', '2026-01-01', '', '', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if got := BuildAgentBriefing(); got != "" {
		t.Fatalf("无进行中任务应返回空，got %q", got)
	}
}

// 无文件关联的进行中任务：card 应明确标注「无文件关联」，而非静默缺省
// （P0 ④a 复核建议，Claude 8/31）。
func TestBuildAgentBriefingNoFileAssocLabel(t *testing.T) {
	newIsolatedBriefDBAgent(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('task-3', '无文件关联任务', 'in_progress', 'P1', 'general', '[]', '[]', '[]', '', '2026-01-01', '', 'plan-1', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	card := BuildAgentBriefing()
	if card == "" {
		t.Fatal("应返回非空上下文卡")
	}
	if !strings.Contains(card, "无文件关联") {
		t.Fatalf("card 应标注无文件关联，card=%q", card)
	}
}

// P0④b：上下文卡必须能携带 bug.task_id 直连（不再两跳）+ verification_log 台账。
// 确定性：两次调用输出一致。
func TestBuildAgentBriefingBugAndVerificationSections(t *testing.T) {
	newIsolatedBriefDBAgent(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	if _, err := d.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('task-4', '验证台账接线', 'in_progress', 'P1', 'agent', '[]', '[]', '[]', '', '2026-01-01', '', 'plan-1', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	// bug 通过 task_id 直连 task-4
	if _, err := d.Exec(`INSERT INTO bugs (id, title, description, severity, status, commit_id, task_id, error, files, root_cause, fix, tags, created_at, updated_at) VALUES ('bug-4', 'task_id 直连 bug', 'desc', 'major', 'open', '', 'task-4', 'err', '', 'rc', 'fx', '', '2026-01-01', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	// verification_log 关联 task-4
	if _, err := d.Exec(`INSERT INTO verification_log (id, scene, device, ksn, result, detail, session_id, project, task_id, created_at, updated_at) VALUES ('vf-4', '扫码配网', 'iPhone 15', 'KSN-4', 'pass', 'ok', 'sess-1', '', 'task-4', '2026-01-01', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}

	card := BuildAgentBriefing()
	if card == "" {
		t.Fatal("应返回非空上下文卡")
	}
	if !strings.Contains(card, "🐞 Bug: bug-4 (major, open) 《task_id 直连 bug》") {
		t.Fatalf("上下文卡未含 task_id 直连 bug，card=%q", card)
	}
	if !strings.Contains(card, "✅ 验证: 扫码配网/iPhone 15/KSN-4 → pass") {
		t.Fatalf("上下文卡未含验证台账，card=%q", card)
	}
	if card2 := BuildAgentBriefing(); card2 != card {
		t.Fatalf("上下文卡非确定性：card1=%q card2=%q", card, card2)
	}
}
