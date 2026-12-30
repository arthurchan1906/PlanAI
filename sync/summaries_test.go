package sync

import (
	pmdb "aipmc/db"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSummaryPublication(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, path := newLocalDevice(t, home, "summary")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	execT(t, d, `INSERT INTO session_summaries(session_id,source,summary,review_json,intent,entity_refs,created_at) VALUES ('s1','codex','first','PRIVATE_REVIEW','PRIVATE_INTENT','PRIVATE_REFS','2026'), ('unknown','agent','bad','','','','2026'), ('s2','agent','  ','','','','2026')`)
	assertCount(t, d, "SELECT COUNT(*) FROM shared_session_summaries", 0)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	if n, err := PublishSummaries(d, "", false); err != nil || n != 1 {
		t.Fatalf("preview %d %v", n, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM shared_session_summaries", 0)
	if n, err := PublishSummaries(d, "", true); err != nil || n != 1 {
		t.Fatalf("publish %d %v", n, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='shared_session_summaries' AND op='insert'", 1)
	execT(t, d, "UPDATE session_summaries SET summary='second' WHERE session_id='s1'")
	if n, err := PublishSummaries(d, "", true); err != nil || n != 0 {
		t.Fatalf("bulk must skip existing %d %v", n, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM shared_session_summaries WHERE summary='first'", 1)
	if n, err := PublishSummaries(d, "s1", true); err != nil || n != 1 {
		t.Fatalf("update %d %v", n, err)
	}
	if n, err := PublishSummaries(d, "s1", true); err != nil || n != 0 {
		t.Fatalf("repeated %d %v", n, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='shared_session_summaries' AND op='update'", 1)
	snap := filepath.Join(t.TempDir(), "snap.db")
	if _, err := CreateSnapshot(path, snap, "prj_shared", "dev_a"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(snap)
	if err != nil || strings.Contains(string(b), "PRIVATE_") {
		t.Fatal("private fields leaked", err)
	}
	if err := WithdrawSummary(d, "s1"); err != nil {
		t.Fatal(err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='shared_session_summaries' AND op='delete'", 1)
	assertCount(t, d, "SELECT COUNT(*) FROM session_summaries WHERE session_id='s1'", 1)
}

func TestSummaryMigration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, path := newLocalDevice(t, home, "v14")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	execT(t, d, "INSERT INTO session_summaries(session_id,summary,created_at) VALUES ('old','private','2026')")
	execT(t, d, "DROP TABLE shared_session_summaries")
	execT(t, d, "PRAGMA user_version=14")
	if err := pmdb.EnsureSchemaIfNeeded(d); err != nil {
		t.Fatal(err)
	}
	assertCount(t, d, "SELECT count(*) FROM shared_session_summaries", 0)
	assertCount(t, d, "SELECT count(*) FROM session_summaries WHERE summary='private'", 1)
	if _, err := PublishSummaries(d, "old", true); err == nil {
		t.Fatal("published while disabled")
	}
	for _, name := range []string{"sync_shared_session_summaries_update", "sync_ideas_delete"} {
		execT(t, d, "DROP TRIGGER "+name)
		if err := pmdb.EnsureSchemaIfNeeded(d); err != nil {
			t.Fatal(err)
		}
		assertCount(t, d, "SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'sync_%'", 68)
	}
}

func TestSummarySnapshotRejectsExtraColumns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, path := newLocalDevice(t, home, "extra")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	execT(t, d, "ALTER TABLE shared_session_summaries ADD COLUMN review_json TEXT")
	execT(t, d, "INSERT INTO shared_session_summaries VALUES ('s1','agent','approved','2026','private')")
	if _, err := CreateSnapshot(path, filepath.Join(home, "snap.db"), "prj_shared", "dev_a"); err == nil || !strings.Contains(err.Error(), "shared_session_summaries") {
		t.Fatalf("unexpected snapshot result %v", err)
	}
}
