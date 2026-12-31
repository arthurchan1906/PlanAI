package session

import (
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
	"aipmc/store"
)

func TestRunWithoutSummarizerPreservesExistingSummary(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at)
		VALUES ('d1', 's1', 'user', 'codex-cli', 'please keep the summary', '', '2026-12-31T00:00:00')`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	if err := store.UpsertSessionSummaryFor(root, store.SessionSummary{
		SessionID:  "s1",
		Source:     "codex-cli",
		Summary:    `{"goal":"keep me"}`,
		ReviewJSON: `{"intent":"keep"}`,
		Intent:     "keep",
		EntityRefs: `[]`,
		CreatedAt:  "2026-01-01T00:00:00",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := Run(RunOpts{ProjectPath: root, Since: "2000-01-01T00:00:00", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reviewed < 1 {
		t.Fatalf("reviewed=%d, want at least one session", res.Reviewed)
	}
	row, err := store.GetSessionSummaryFor(root, "s1")
	if err != nil || row == nil {
		t.Fatalf("GetSessionSummaryFor: row=%#v err=%v", row, err)
	}
	if row.Summary != `{"goal":"keep me"}` {
		t.Fatalf("summary = %q, want preserved", row.Summary)
	}
	if row.CreatedAt != "2026-01-01T00:00:00" {
		t.Fatalf("created_at = %q, want preserved", row.CreatedAt)
	}
}
