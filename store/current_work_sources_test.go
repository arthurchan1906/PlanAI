package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkSourcesResolveExternalRuntimeAndKeepVerifiedBaseline(t *testing.T) {
	project := t.TempDir()
	runtimeDir := t.TempDir()
	t.Setenv("PMAI_HOME", runtimeDir)
	t.Chdir(project)
	subdir := filepath.Join(project, "research")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(project, ".git"), "gitdir: mock-worktree")
	source := filepath.Join(project, "PROJECT_STATE.md")
	card := filepath.Join(runtimeDir, "current-work.json")
	const original = `{"focus":"verified plan","source":"project status","source_path":"PROJECT_STATE.md","confirmed_at":"2026-11-29"}`
	write(source, "confirmed source")
	write(card, original)
	baseline, err := ConfirmCurrentWork("", "verified from the project")
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline.Files) != 1 || len(baseline.Files["PROJECT_STATE.md"]) != 64 {
		t.Fatalf("unexpected baseline %+v", baseline)
	}
	check := func(want string) {
		t.Helper()
		fromHook, gotDir, err := ReadCurrentWork("research")
		if err != nil || gotDir != runtimeDir || fromHook == nil {
			t.Fatalf("read through hook directory: card=%+v dir=%q err=%v", fromHook, gotDir, err)
		}
		fromCLI, _, err := ReadCurrentWork("")
		if err != nil || fromCLI == nil || fromCLI.Briefing() != fromHook.Briefing() {
			t.Fatalf("read through CLI differs: card=%+v err=%v", fromCLI, err)
		}
		if want == "" && len(fromHook.SourceReview) != 0 {
			t.Fatalf("unexpected review: %+v", fromHook.SourceReview)
		}
		if want != "" && (len(fromHook.SourceReview) != 1 || fromHook.SourceReview[0].Status != want) {
			t.Fatalf("review = %+v, want %s", fromHook.SourceReview, want)
		}
	}
	touch := time.Now().Add(-time.Hour)
	if err := os.Chtimes(source, touch, touch); err != nil {
		t.Fatal(err)
	}
	write(card, "\n  "+original+"\n")
	check("")
	baselinePath := filepath.Join(runtimeDir, workBaselineName)
	previous, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	check("missing")
	if _, err := ConfirmCurrentWork("", "missing source"); err == nil {
		t.Fatal("confirmed a missing source")
	}
	after, err := os.ReadFile(baselinePath)
	if err != nil || !bytes.Equal(previous, after) {
		t.Fatalf("failed confirmation changed baseline: %v", err)
	}
	write(source, "confirmed source")
	check("")
	write(card, `{"focus":"different plan","source":"project status","source_path":"PROJECT_STATE.md","confirmed_at":"2026-11-29"}`)
	check("card_changed")
}

func TestWorkSourcesRecognizeLegacyStateAndEnforceTotalBudget(t *testing.T) {
	t.Setenv("PMAI_HOME", "")
	t.Setenv("PLANAI_HOME", "")
	t.Setenv("PROJECT_OS_HOME", "")
	project := t.TempDir()
	runtimeDir := filepath.Join(project, ".pmai")
	if err := os.Mkdir(runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	work := CurrentWork{Focus: "method integration", Source: "PROJECT_STATE.md:42,57", ConfirmedAt: "2026-11-29",
		Next: &WorkAction{TaskID: "task-method", Action: "compare", Reason: "reviewed", WriteBack: "methods.json",
			Evidence: []WorkEvidence{{Path: "DECISIONS.md"}, {Path: "EXAMPLES.md"}}}}
	writeCard := func() {
		data, err := json.Marshal(work)
		if err != nil {
			t.Fatal(err)
		}
		write(".pmai/current-work.json", string(data))
	}
	writeCard()
	for _, path := range []string{"PROJECT_STATE.md", "DECISIONS.md", "EXAMPLES.md"} {
		write(path, "initial content")
	}
	baseline, err := ConfirmCurrentWork(project, "reviewed")
	if err != nil || len(baseline.Files["PROJECT_STATE.md"]) != 64 || baseline.Warning != "" {
		t.Fatalf("legacy source was missed: %+v, err=%v", baseline, err)
	}
	write("PROJECT_STATE.md", "rolled back")
	actual, _, err := ReadCurrentWork(project)
	if err != nil || len(actual.SourceReview) != 1 || actual.SourceReview[0] != (WorkSourceIssue{Path: "PROJECT_STATE.md", Status: "changed"}) {
		t.Fatalf("legacy state rollback was not caught: %+v, err=%v", actual, err)
	}
	for _, path := range []string{"PROJECT_STATE.md", "DECISIONS.md", "EXAMPLES.md"} {
		if err := os.Truncate(filepath.Join(project, path), 1536<<10); err != nil {
			t.Fatal(err)
		}
	}
	actual, _, err = ReadCurrentWork(project)
	if err != nil || len(actual.SourceReview) != 3 || actual.SourceReview[2] != (WorkSourceIssue{Path: "EXAMPLES.md", Status: "budget_exceeded"}) {
		t.Fatalf("aggregate source budget was not enforced: %+v, err=%v", actual, err)
	}
	if _, err := ConfirmCurrentWork(project, "over budget"); err == nil {
		t.Fatal("confirmed files beyond the total read budget")
	}
	work.Source = "project arrangement per prior discussion"
	writeCard()
	baseline, err = ConfirmCurrentWork(project, "check explicitly named evidence")
	if err != nil || baseline.Warning == "" || len(baseline.Files) != 2 {
		t.Fatalf("ambiguous source did not warn: %+v, err=%v", baseline, err)
	}
}

func TestWorkSourcesStopAtNestedGitRoot(t *testing.T) {
	for _, name := range []string{"PMAI_HOME", "PLANAI_HOME", "PROJECT_OS_HOME"} {
		t.Setenv(name, "")
	}
	outer := t.TempDir()
	nested := filepath.Join(outer, "nested")
	for _, dir := range []string{filepath.Join(outer, ".pmai"), nested, filepath.Join(nested, ".git")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	loc, err := workLocationFor(nested)
	if err != nil || loc.root != nested || loc.runtime != filepath.Join(nested, ".pmai") {
		t.Fatalf("nested project inherited outer state: %+v, %v", loc, err)
	}
}
