package session

import (
	"reflect"
	"testing"
)

// countFileEdits must use the structured hook metadata (rel_paths / rel_path /
// file_path) instead of splitting the display text at the first space.
// Background: 12/24 SecurityMailQt replay — 636/655 injected blocks carried a
// bogus "apply_patch=N_edits_no_commit" warning because the multi-file display
// "📝 apply_patch (a, b)" was read as a file named "apply_patch".
func TestCountFileEditsUsesStructuredRelPaths(t *testing.T) {
	msgs := []map[string]any{{
		"content":  "📝 apply_patch (src/a.go, src/b.go)",
		"metadata": `{"type":"edit","rel_path":"src/a.go","rel_paths":["src/a.go","src/b.go"],"source":"patch_heuristic"}`,
	}}
	got := countFileEdits(msgs)
	want := map[string]int{"src/a.go": 1, "src/b.go": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("countFileEdits = %v, want %v", got, want)
	}
}

func TestCountFileEditsParsesApplyPatchListWithoutMetadata(t *testing.T) {
	msgs := []map[string]any{{"content": "📝 apply_patch (src/a.go, src/b.go)"}}
	got := countFileEdits(msgs)
	want := map[string]int{"src/a.go": 1, "src/b.go": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("countFileEdits = %v, want %v", got, want)
	}
}

func TestCountFileEditsSkipsToolNamePlaceholder(t *testing.T) {
	msgs := []map[string]any{
		{"content": "📝 apply_patch"},
		{"content": "📝 write_file"},
		{"content": "🆕 write"},
	}
	if got := countFileEdits(msgs); len(got) != 0 {
		t.Fatalf("countFileEdits = %v, want empty (tool names are not files)", got)
	}
}

func TestCountFileEditsKeepsPathsWithSpacesFromMetadata(t *testing.T) {
	msgs := []map[string]any{{
		"content":  "📝 C:\\My Projects\\a b.go",
		"metadata": `{"rel_path":"src/a b.go"}`,
	}}
	got := countFileEdits(msgs)
	want := map[string]int{"src/a b.go": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("countFileEdits = %v, want %v", got, want)
	}
}

func TestCountFileEditsSkipsUnparseableDisplayText(t *testing.T) {
	// Without metadata a path with whitespace cannot be recovered reliably;
	// the old parser counted the first whitespace-delimited word as a file.
	msgs := []map[string]any{{"content": "📝 C:\\My Projects\\a b.go"}}
	if got := countFileEdits(msgs); len(got) != 0 {
		t.Fatalf("countFileEdits = %v, want empty (ambiguous display path)", got)
	}
}

func TestCountFileEditsDedupesWithinOneMessage(t *testing.T) {
	msgs := []map[string]any{{"content": "📝 apply_patch (src/a.go, src/a.go)"}}
	got := countFileEdits(msgs)
	want := map[string]int{"src/a.go": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("countFileEdits = %v, want %v", got, want)
	}
}

func TestCountFileEditsPrefersMetadataWhenDisplayIsCommand(t *testing.T) {
	// Real 12/24 row: the display text was a shell command, but metadata
	// carries the structured file path.
	msgs := []map[string]any{{
		"content":  "📝 set QTDIR=D:\\software\\Qt && set PATH=%PATH%;D:\\software\\Qt\\bin",
		"metadata": `{"file_path":"src/app/main_window.cpp","rel_path":"src/app/main_window.cpp"}`,
	}}
	got := countFileEdits(msgs)
	want := map[string]int{"src/app/main_window.cpp": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("countFileEdits = %v, want %v", got, want)
	}
}
