package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aipmc/store"
)

func TestCodexCurrentWorkIsProjectScopedAndDeduplicated(t *testing.T) {
	for _, name := range []string{"PMAI_HOME", "PLANAI_HOME", "PROJECT_OS_HOME"} {
		t.Setenv(name, "")
	}
	root := t.TempDir()
	runtimeDir := filepath.Join(root, ".pmai")
	if err := os.Mkdir(runtimeDir, 0755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(runtimeDir, "current-work.json")
	writeCard := func(focus string) {
		t.Helper()
		data, err := json.Marshal(map[string]string{"focus": focus, "source": "PROJECT_STATE.md", "confirmed_at": "2026-11-28"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	emit := func(project, session string) string {
		t.Helper()
		var out strings.Builder
		if err := emitCodexCurrentWork(project, session, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := emit(root, "first"); got != "" {
		t.Fatalf("unconfigured project produced %q", got)
	}
	writeCard("整合方法")
	if got := emit(t.TempDir(), "first"); got != "" {
		t.Fatalf("another project received %q", got)
	}
	var payload struct {
		Output struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	got := emit(root, "first")
	if err := json.Unmarshal([]byte(got), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Output.Event != "UserPromptSubmit" || !strings.Contains(payload.Output.Context, "整合方法") {
		t.Fatalf("unexpected hook payload %q", got)
	}
	if got := emit(root, "first"); got != "" {
		t.Fatalf("same session received duplicate %q", got)
	}
	if got := emit(root, "second"); got == "" {
		t.Fatal("a new session received no current work")
	}
	writeCard("核对新材料")
	if got := emit(root, "first"); !strings.Contains(got, "核对新材料") {
		t.Fatalf("updated card = %q", got)
	}
}

func TestCodexCurrentWorkRepeatsReviewUntilRecovery(t *testing.T) {
	for _, name := range []string{"PMAI_HOME", "PLANAI_HOME", "PROJECT_OS_HOME"} {
		t.Setenv(name, "")
	}
	project := t.TempDir()
	runtimeDir := filepath.Join(project, ".pmai")
	if err := os.Mkdir(runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	card := filepath.Join(runtimeDir, "current-work.json")
	source := filepath.Join(project, "PROJECT_STATE.md")
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(card, `{"focus":"继续整合","source":"项目安排","source_path":"PROJECT_STATE.md","confirmed_at":"2026-11-29","waiting":[{"task_id":"task-trial","condition":"等首答","resume":"回走查任务"}]}`)
	write(source, "reviewed original")
	if _, err := store.ConfirmCurrentWork(project, "fixture"); err != nil {
		t.Fatal(err)
	}
	emit := func() (string, error) {
		var out strings.Builder
		err := emitCodexCurrentWork(project, "same-session", &out)
		return out.String(), err
	}
	if got, err := emit(); err != nil || !strings.Contains(got, "继续整合") {
		t.Fatalf("initial hook = %q, err = %v", got, err)
	}
	write(source, "rolled back without a Hook event")
	for i := 0; i < 3; i++ {
		got, err := emit()
		if err != nil || !strings.Contains(got, "PROJECT_STATE.md") || !strings.Contains(got, "内容与上次确认不同") || !strings.Contains(got, "等首答") {
			t.Fatalf("review notification round %d = %q, err = %v", i+1, got, err)
		}
	}
	write(source, "reviewed original")
	if got, err := emit(); err != nil || !strings.Contains(got, "继续整合") || strings.Contains(got, "待复核") {
		t.Fatalf("recovered hook = %q, err = %v", got, err)
	}
	if got, err := emit(); err != nil || got != "" {
		t.Fatalf("duplicate after recovery = %q, err = %v", got, err)
	}
	write(card, "{")
	if got, err := emit(); err == nil || !json.Valid([]byte(got)) || !strings.Contains(got, "记录待核对") {
		t.Fatalf("malformed card output = %q, err = %v", got, err)
	}
}
