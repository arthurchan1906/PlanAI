package sync

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
)

func holdSyncOwnerLock(t *testing.T, root string) *pmdb.ProcessLock {
	t.Helper()
	lock, err := pmdb.AcquireProcessLock(filepath.Join(root, ".pmai", "sync", "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Release)
	return lock
}

func TestEnableSyncRequiresProjectOwnerLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, dbPath := newLocalDevice(t, home, "enable-owner")
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	holdSyncOwnerLock(t, root)

	f := newFreshFakeServer()
	_, err = EnableSync(context.Background(), EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_a",
		HTTP: &http.Client{Transport: handlerTransport{h: f}},
	})
	if !errors.Is(err, pmdb.ErrLockHeld) {
		t.Fatalf("EnableSync with sync owner lock err = %v, want ErrLockHeld", err)
	}
}

func TestDisableSyncRequiresProjectOwnerLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, dbPath := newLocalDevice(t, home, "disable-owner")
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	holdSyncOwnerLock(t, root)

	if err := DisableSync(db, root); !errors.Is(err, pmdb.ErrLockHeld) {
		t.Fatalf("DisableSync with sync owner lock err = %v, want ErrLockHeld", err)
	}
}

func TestAbortPendingEnableRequiresProjectOwnerLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, dbPath := newLocalDevice(t, home, "abort-owner")
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := SaveConfig(root, Config{PendingEnable: true, PendingSnapshotID: "snap", PendingSnapshotSHA: "sha"}); err != nil {
		t.Fatal(err)
	}
	holdSyncOwnerLock(t, root)

	if err := AbortPendingEnable(db, root); !errors.Is(err, pmdb.ErrLockHeld) {
		t.Fatalf("AbortPendingEnable with sync owner lock err = %v, want ErrLockHeld", err)
	}
}
