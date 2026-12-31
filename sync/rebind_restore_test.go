package sync

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// A restored backup is detached from sync, but when the user explicitly binds
// the same project/server again, the restored database must be treated as a
// rebind (preserve device-local and capture-off data), not as a first-time
// bind that discards it.
func TestBindAfterBackupRestorePreservesRestoredData(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root, hc := bootstrapMaster(t, f, home, "projRestore")
	dbPath := filepath.Join(root, ".pmai", "data", "pmai.db")

	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO agent_status (session_id, source, status, updated_at, explicit)
		VALUES ('sess-restore','codex-cli','restored local status','2026-12-31T00:00:00Z',1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteRestoreMarker(root, cfg); err != nil {
		t.Fatal(err)
	}
	markerPath := RestoreMarkerPath(root)
	if err := os.Rename(ConfigPath(root), ConfigPath(root)+".before-restore-test"); err != nil {
		t.Fatal(err)
	}

	d, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE _aipmc_sync_state SET enabled=0, remote=0, cursor=0, txn_id='' WHERE id=1`); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := Bind(ctx, BindOptions{
		ProjectRoot: root, DBPath: dbPath,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_restore",
		AllowDiscard: true, HTTP: hc,
	})
	if err != nil {
		t.Fatalf("Bind after restore: %v", err)
	}
	if res.Rebind == nil {
		t.Fatalf("restore bind was treated as first-time; preserved=%+v", res.Rebind)
	}
	ndb, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ndb.Close()
	var status string
	if err := ndb.QueryRow(`SELECT status FROM agent_status WHERE session_id='sess-restore'`).Scan(&status); err != nil {
		t.Fatalf("restored device-local row lost: %v", err)
	}
	if status != "restored local status" {
		t.Fatalf("restored status = %q", status)
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("restore marker not cleared after successful bind: %v", err)
	}
}

func TestRestoreMarkerMatchAndCorruptionSemantics(t *testing.T) {
	root := t.TempDir()
	if err := WriteRestoreMarker(root, Config{
		ProjectID: "prj_a", ServerURL: "https://aipmc.test/",
		ServerID: "srv_a", InstanceGeneration: 1, DeviceID: "dev_old",
	}); err != nil {
		t.Fatal(err)
	}
	m, err := loadRestoreMarker(root)
	if err != nil || m == nil {
		t.Fatalf("load marker: %+v %v", m, err)
	}
	if !m.matches("prj_a", "https://aipmc.test") {
		t.Fatal("marker should match same project/server even when device/identity changed")
	}
	if m.matches("prj_b", "https://aipmc.test") || m.matches("prj_a", "https://other.test") {
		t.Fatal("marker matched a different project or server")
	}

	if err := os.WriteFile(RestoreMarkerPath(root), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRestoreMarker(root); err == nil ||
		!strings.Contains(err.Error(), "restore marker") ||
		!strings.Contains(err.Error(), "remove") {
		t.Fatalf("corrupt marker error = %v, want actionable marker guidance", err)
	}
}

func TestBindRejectsIncompleteRestoreDetach(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root, hc := bootstrapMaster(t, f, home, "projIncompleteDetach")
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after writing the restore marker but before archiving
	// sync.json. Binding must stop with an actionable error rather than
	// guessing first-time vs restore-rebind.
	if err := WriteRestoreMarker(root, cfg); err != nil {
		t.Fatal(err)
	}
	_, err = Bind(ctx, BindOptions{
		ProjectRoot: root, DBPath: filepath.Join(root, ".pmai", "data", "pmai.db"),
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_restore",
		AllowDiscard: true, HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "incomplete backup restore detach") {
		t.Fatalf("Bind error = %v, want incomplete restore detach", err)
	}
}
