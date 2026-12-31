package store

import (
	"os"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
)

func TestUpsertSessionSummaryPreservesDerivedFieldsOnPartialUpdate(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(root, ".pmai", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".pmai", "data", "pmai.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}

	if err := UpsertSessionSummaryFor(root, SessionSummary{
		SessionID:    "s1",
		Source:       "codex-cli",
		ReviewJSON:   `{"intent":"keep"}`,
		Summary:      `{"goal":"keep me"}`,
		Intent:       "keep",
		EntityRefs:   `[]`,
		QualityScore: 7,
		CreatedAt:    "2026-01-01T00:00:00",
	}); err != nil {
		t.Fatal(err)
	}
	// Mirrors eval/feedback_backfill: only entity refs are supplied.
	if err := UpsertSessionSummaryFor(root, SessionSummary{
		SessionID:  "s1",
		Source:     "codex-cli",
		EntityRefs: `["task-1"]`,
		CreatedAt:  "2026-12-31T00:00:00",
	}); err != nil {
		t.Fatal(err)
	}
	row, err := GetSessionSummaryFor(root, "s1")
	if err != nil || row == nil {
		t.Fatalf("GetSessionSummaryFor: row=%#v err=%v", row, err)
	}
	if row.Summary != `{"goal":"keep me"}` || row.ReviewJSON != `{"intent":"keep"}` || row.Intent != "keep" {
		t.Fatalf("partial upsert cleared derived fields: %+v", row)
	}
	if row.EntityRefs != `["task-1"]` {
		t.Fatalf("entity_refs = %q, want updated", row.EntityRefs)
	}
	if row.CreatedAt != "2026-01-01T00:00:00" {
		t.Fatalf("created_at = %q, want original insert time", row.CreatedAt)
	}
}
