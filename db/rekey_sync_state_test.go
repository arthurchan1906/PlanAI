package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// I5: RekeyCommitID must refuse hash changes once the commit is recorded in
// sync state, even when capture is currently disabled (`sync disable` keeps
// outbox/revisions). The refusal used to be gated on enabled==1.
func TestRekeyCommitIDRefusesWhenSyncDisabled(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	hash1 := strings.Repeat("a", 40)
	hash2 := strings.Repeat("b", 40)
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-old','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, hash1)
	mustExecT(t, d, `INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES ('commits', '["commit-old"]', 1, 0, NULL)`)
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1`)

	if err := RekeyCommitID(d, "commit-old", hash2); err == nil || !strings.Contains(err.Error(), "already part of sync state") {
		t.Fatalf("RekeyCommitID with sync disabled err = %v, want refusal", err)
	}
	var id string
	if err := d.QueryRow(`SELECT id FROM commits`).Scan(&id); err != nil || id != "commit-old" {
		t.Fatalf("commit id after refused rekey = %q %v, want commit-old", id, err)
	}
	if synced, err := CommitHasSyncState(d, "commit-old"); err != nil || !synced {
		t.Fatalf("CommitHasSyncState(commit-old) = %v %v, want true", synced, err)
	}
	// A commit with no sync-state records is not considered synced.
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('commit-free','c','main',?,'committed','auto','auto','[]','2026-01-01','2026-01-01')`, strings.Repeat("c", 40))
	if synced, err := CommitHasSyncState(d, "commit-free"); err != nil || synced {
		t.Fatalf("CommitHasSyncState(commit-free) = %v %v, want false", synced, err)
	}
}

// ensureSchema (and Bootstrap, which calls it directly) must refuse a database
// stamped by a newer binary instead of downgrading user_version.
func TestEnsureSchemaRefusesNewerSchema(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	newer := SCHEMA_VERSION + 1
	mustExecT(t, d, fmt.Sprintf(`PRAGMA user_version = %d`, newer))
	err := EnsureSchema(d)
	var tooNew *SchemaTooNewError
	if !errors.As(err, &tooNew) || tooNew.DBVersion != newer || tooNew.BinaryVersion != SCHEMA_VERSION {
		t.Fatalf("EnsureSchema on newer DB err = %v, want SchemaTooNewError", err)
	}
	var v int
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != newer {
		t.Fatalf("user_version after refused EnsureSchema = %d %v, want %d", v, err, newer)
	}
}

// A DB that has all sync tables but lost a capture trigger must be detected by
// syncSchemaNeedsRepair and repaired by EnsureSchemaIfNeeded.
func TestSyncSchemaNeedsRepairDetectsMissingTrigger(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	if repair, err := syncSchemaNeedsRepair(d); err != nil || repair {
		t.Fatalf("fresh schema repair = %v %v, want false/nil", repair, err)
	}
	mustExecT(t, d, `DROP TRIGGER sync_tasks_insert`)
	if repair, err := syncSchemaNeedsRepair(d); err != nil || !repair {
		t.Fatalf("missing trigger repair = %v %v, want true/nil", repair, err)
	}
	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("EnsureSchemaIfNeeded repair: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name='sync_tasks_insert'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("trigger not repaired: %d %v", n, err)
	}
}
