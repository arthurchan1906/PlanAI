package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
	"aipmc/store"
)

func setupUpdateTaskDB(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "data", "pmai.db"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", home)
}

func seedTask(t *testing.T) string {
	t.Helper()
	rm, err := store.CreateRoadmap("反馈47 roadmap", "", "", "active", "P1")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.CreatePlan("反馈47 plan", "goal", rm["id"].(string), "", "P1", "active", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask("", "原标题", "P1", "todo", "general", plan["id"].(string), nil)
	if err != nil {
		t.Fatal(err)
	}
	return task["id"].(string)
}

// 反馈 #47：aipm_update_task 传 title/priority 后必须真正落库，而不是回 ✅ 但没改。
func TestHandleUpdateTaskAppliesTitlePriorityPhase(t *testing.T) {
	setupUpdateTaskDB(t)
	id := seedTask(t)
	s := &mcpServer{}

	res := s.handleUpdateTask(map[string]interface{}{
		"task_id": id, "title": "改后的标题", "priority": "P0", "phase": "measurement",
	})
	if res.IsError {
		t.Fatalf("handleUpdateTask error: %s", res.Content[0].Text)
	}
	got, err := store.GetTaskSimple(id)
	if err != nil {
		t.Fatal(err)
	}
	if got["title"] != "改后的标题" {
		t.Errorf("title = %v, want 改后的标题", got["title"])
	}
	if got["priority"] != "P0" {
		t.Errorf("priority = %v, want P0", got["priority"])
	}
	if got["phase"] != "measurement" {
		t.Errorf("phase = %v, want measurement", got["phase"])
	}
	if got["status"] != "todo" {
		t.Errorf("status = %v, want todo (untouched)", got["status"])
	}
}

// 一个字段都没传时必须报错，不能回 ✅ 静默 no-op（反馈面：调用成功但没改）。
func TestHandleUpdateTaskRejectsEmptyFieldSet(t *testing.T) {
	setupUpdateTaskDB(t)
	id := seedTask(t)
	s := &mcpServer{}

	res := s.handleUpdateTask(map[string]interface{}{"task_id": id})
	if !res.IsError {
		t.Errorf("empty field set must be an error, got %q", res.Content[0].Text)
	}
}

// status 走原路径（含 done-gate 旁路与状态变更备注），与 title/priority 并存。
func TestHandleUpdateTaskStatusStillWorksWithFields(t *testing.T) {
	setupUpdateTaskDB(t)
	id := seedTask(t)
	s := &mcpServer{}

	res := s.handleUpdateTask(map[string]interface{}{
		"task_id": id, "status": "in_progress", "title": "标题 v2",
	})
	if res.IsError {
		t.Fatalf("handleUpdateTask error: %s", res.Content[0].Text)
	}
	got, err := store.GetTaskSimple(id)
	if err != nil {
		t.Fatal(err)
	}
	if got["status"] != "in_progress" {
		t.Errorf("status = %v, want in_progress", got["status"])
	}
	if got["title"] != "标题 v2" {
		t.Errorf("title = %v, want 标题 v2", got["title"])
	}
}

func TestCombinedTaskUpdateRollsBack(t *testing.T) {
	setupUpdateTaskDB(t)
	id := seedTask(t)
	d, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err = d.Exec("CREATE TRIGGER reject_title BEFORE UPDATE OF title ON tasks BEGIN SELECT RAISE(ABORT,'injected');END"); err != nil {
		t.Fatal(err)
	}
	res := (&mcpServer{}).handleUpdateTask(map[string]interface{}{"task_id": id, "status": "in_progress", "title": "edited", "note": "change"})
	if !res.IsError {
		t.Fatal("expected failure")
	}
	got, err := store.GetTaskSimple(id)
	if err != nil {
		t.Fatal(err)
	}
	if got["status"] != "todo" || got["last_note"] != "" || got["title"] != "原标题" {
		t.Errorf("partial update: %v", got)
	}
	var n int
	if err := d.QueryRow("select count(*) from task_notes where task_id=?", id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("notes %d, err %v", n, err)
	}
}

// status=done on aipm_update_task must use the same done-gate as the dedicated
// update_task_status tool; only in_progress/blocked/todo can bypass it.
func TestHandleUpdateTaskEnforcesDoneGate(t *testing.T) {
	setupUpdateTaskDB(t)
	id := seedTask(t)
	res := (&mcpServer{}).handleUpdateTask(map[string]interface{}{
		"task_id": id, "status": "done",
	})
	if !res.IsError {
		t.Fatal("aipm_update_task marked done without verified commit")
	}
	if !strings.Contains(res.Content[0].Text, "verified approved commit") {
		t.Fatalf("error = %q, want done-gate explanation", res.Content[0].Text)
	}
	got, err := store.GetTaskSimple(id)
	if err != nil {
		t.Fatal(err)
	}
	if got["status"] != "todo" {
		t.Fatalf("status after rejected update = %v, want todo", got["status"])
	}
}

// aipm_update_task must honor project_path instead of silently writing the
// process-cwd/PMAI_HOME database.
func TestHandleUpdateTaskUsesExplicitProjectPath(t *testing.T) {
	homeA := t.TempDir()
	homeB := t.TempDir()

	t.Setenv("PMAI_HOME", homeB)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	taskB := seedTask(t)

	t.Setenv("PMAI_HOME", homeA)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	taskA := seedTask(t)

	res := (&mcpServer{}).handleUpdateTask(map[string]interface{}{
		"task_id": taskB, "project_path": homeB, "title": "B updated",
	})
	if res.IsError {
		t.Fatalf("update B via project_path failed: %s", res.Content[0].Text)
	}

	dbB, err := pmdb.OpenProject(homeB)
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	var title string
	if err := dbB.QueryRow("SELECT title FROM tasks WHERE id=?", taskB).Scan(&title); err != nil || title != "B updated" {
		t.Fatalf("project B title=%q err=%v, want B updated", title, err)
	}
	var titleA string
	if err := dbB.QueryRow("SELECT title FROM tasks WHERE id=?", taskA).Scan(&titleA); err == nil {
		t.Fatalf("project A task leaked into B row: %q", titleA)
	}
}
