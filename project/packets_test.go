package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aipmc/analyze"
	pmdb "aipmc/db"
	"aipmc/store"
)

func TestNextActionSkipsInactivePlansAndUnresolvedDependencies(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	roadmap, err := store.CreateRoadmap("阅读研究", "", "", "active", "P0")
	if err != nil {
		t.Fatal(err)
	}
	makePlan := func(title, status string) string {
		t.Helper()
		plan, err := store.CreatePlan(title, title, roadmap["id"].(string), "", "P0", status, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return plan["id"].(string)
	}
	makeTask := func(title, status, priority, planID string) string {
		t.Helper()
		task, err := store.CreateTask("", title, priority, status, "research", planID, nil)
		if err != nil {
			t.Fatal(err)
		}
		return task["id"].(string)
	}
	active := makePlan("整合既有研究", "active")
	draft := makePlan("原型", "draft")
	prototype := makeTask("旧原型", "in_progress", "P0", draft)
	walkthrough := makeTask("试学", "in_progress", "P0", active)
	research := makeTask("核对方法和证据", "todo", "P1", active)
	for _, dependency := range []struct{ relation, target string }{{"depends_on", research}, {"blocked_by", prototype}} {
		if _, err := store.CreateLink("", "task", walkthrough, dependency.relation, "task", dependency.target, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := NextActionPacket()["next_action"].(map[string]any)["id"]; got != research {
		t.Fatalf("next task = %v, want %s", got, research)
	}
}

func TestConfirmedWorkAgreesAcrossStartBriefingAndNext(t *testing.T) {
	projectRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectRoot, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(projectRoot)
	runtimeDir := t.TempDir()
	t.Setenv("PMAI_HOME", runtimeDir)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	roadmap, err := store.CreateRoadmap("阅读研究", "", "", "active", "P0")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.CreatePlan("阅读命题特点", "", roadmap["id"].(string), "", "P0", "active", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(title, priority, status string) string {
		t.Helper()
		task, err := store.CreateTask("", title, priority, status, "research", plan["id"].(string), nil)
		if err != nil {
			t.Fatal(err)
		}
		return task["id"].(string)
	}
	recovery := makeTask("旧恢复审查入口", "P0", "in_progress")
	method := makeTask("方法整合", "P1", "in_progress")
	trial := makeTask("共同走查", "P0", "todo")
	if got := NextActionPacket()["next_action"].(map[string]any)["id"]; got != recovery {
		t.Fatalf("legacy next = %v, want %s", got, recovery)
	}
	work := store.CurrentWork{
		Focus: "整合既有研究", Source: "PROJECT_STATE.md", ConfirmedAt: "2000-01-01T00:00:00",
		Next: &store.WorkAction{TaskID: method, Action: "核对 M02 与 M04 的衔接", Reason: "当前安排", WriteBack: "methods.json",
			Evidence: []store.WorkEvidence{{Source: "DECISIONS.md:46", Path: "DECISIONS.md", Use: "补读停止条件"}}},
		Waiting: []store.WorkWait{{TaskID: trial, Condition: "待收首答与用时", Resume: "回走查记录首次选择"}},
	}
	writeWork := func() {
		t.Helper()
		data, err := json.Marshal(work)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runtimeDir, "current-work.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeWork()
	packet := AgentStartPacket(nil)
	briefing, _ := analyze.BuildBriefingLevel(nil, "", "summary")
	for _, rendered := range []string{packet["handoff"].(string), briefing} {
		for _, expected := range []string{"核对 M02 与 M04", "待收首答与用时", "methods.json"} {
			if !strings.Contains(rendered, expected) {
				t.Fatalf("briefing missing %q: %s", expected, rendered)
			}
		}
	}
	if strings.Contains(packet["briefing"].(string), "待收首答与用时") {
		t.Fatal("start repeated the work card")
	}
	const taskCard = "当前任务 × 文件 × 决策"
	if strings.Contains(packet["briefing"].(string), taskCard) || !strings.Contains(packet["handoff"].(string), taskCard) {
		t.Fatal("start should keep the task evidence card in handoff only")
	}
	action := packet["next_action"].(map[string]any)
	if action["id"] != method || action["write_back"] != "methods.json" {
		t.Fatalf("next action = %v", action)
	}
	if _, err := store.LogDiscussion("side-topic", "assistant", "codex-cli", "edited unrelated file", `{"type":"edit","rel_path":"unrelated.md"}`); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(analyze.BuildAgentBriefing(), "**待核对**") {
		t.Fatal("unrelated edit generated a work-card suggestion")
	}
	logged, err := store.LogDiscussion("unfinished-writeback", "assistant", "codex-cli", "updated method source", `{"type":"edit","rel_paths":["DECISIONS.md"]}`)
	if err != nil {
		t.Fatal(err)
	}
	rendered := analyze.BuildAgentBriefing()
	if !strings.Contains(rendered, "**待核对**") || !strings.Contains(rendered, logged["id"].(string)) || !strings.Contains(rendered, "待收首答") {
		t.Fatalf("missing captured evidence or waiting state: %s", rendered)
	}
	writeSource := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(projectRoot, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeSource("PROJECT_STATE.md", "November 28: integrate the methods")
	writeSource("DECISIONS.md", "stop reading when the evidence answers the question")
	work.SourcePath = "PROJECT_STATE.md"
	writeWork()
	if _, err := store.ConfirmCurrentWork("", "fixture checked"); err != nil {
		t.Fatal(err)
	}
	writeSource("unrelated.md", "changed outside the work card")
	if got := NextActionPacket()["next_action"].(map[string]any)["id"]; got != method {
		t.Fatalf("unrelated file changed next = %v", got)
	}
	writeSource("PROJECT_STATE.md", "November 19: old plan")
	stale := AgentStartPacket(nil)
	action = stale["next_action"].(map[string]any)
	if action["type"] != "needs_review" || action["id"] != method || action["write_back"] != "methods.json" {
		t.Fatalf("outdated source yielded %+v", action)
	}
	briefing, _ = analyze.BuildBriefingLevel(nil, "", "summary")
	for _, rendered := range []string{stale["handoff"].(string), briefing} {
		if !strings.Contains(rendered, "PROJECT_STATE.md：内容与上次确认不同") || !strings.Contains(rendered, "待收首答与用时") ||
			strings.Contains(rendered, "**现在可做**") {
			t.Fatalf("outdated source not reflected correctly: %s", rendered)
		}
	}
	writeSource("PROJECT_STATE.md", "November 29: reviewed and integrated")
	if _, err := store.ConfirmCurrentWork("", "source reviewed again"); err != nil {
		t.Fatal(err)
	}
	action = NextActionPacket()["next_action"].(map[string]any)
	if action["type"] != "task" || action["id"] != method || action["write_back"] != "methods.json" {
		t.Fatalf("reconfirmed next = %+v", action)
	}
	if _, err := store.CreateLink("", "task", method, "depends_on", "task", trial, ""); err != nil {
		t.Fatal(err)
	}
	if got := NextActionPacket()["next_action"].(map[string]any)["type"]; got != "needs_review" {
		t.Fatalf("next with unresolved dependency = %v", got)
	}
	work.Next = nil
	writeWork()
	waitReview := NextActionPacket()["next_action"].(map[string]any)
	if waitReview["type"] != "needs_review" || len(waitReview["waiting"].([]store.WorkWait)) != 1 {
		t.Fatalf("stale waiting card = %+v", waitReview)
	}
	if _, err := store.ConfirmCurrentWork("", "waiting confirmed"); err != nil {
		t.Fatal(err)
	}
	if got := NextActionPacket()["next_action"].(map[string]any)["type"]; got != "waiting" {
		t.Fatalf("next while waiting = %v", got)
	}
	if err := os.Remove(filepath.Join(runtimeDir, "current-work.baseline.json")); err != nil {
		t.Fatal(err)
	}
	work.SourcePath = ""
	work.Waiting = nil
	writeWork()
	if got := NextActionPacket()["next_action"].(map[string]any)["id"]; got != recovery {
		t.Fatalf("focus-only card next = %v, want %s", got, recovery)
	}
}
