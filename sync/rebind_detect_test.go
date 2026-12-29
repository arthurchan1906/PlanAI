package sync

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestSyncStatusRebindRequired(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, _ := bootstrapMaster(t, f, home, "projStatus")
	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 用真实 TCP 的 httptest server 承载 fakeServer，Status 走生产 NewClient。
	ts := httptest.NewServer(f)
	defer ts.Close()
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ServerURL = ts.URL
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}

	st, err := Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RebindRequired || st.Remote == nil {
		t.Fatalf("fresh status should not require rebind: %+v", st)
	}

	f.mu.Lock()
	f.epoch = 2
	f.mu.Unlock()
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if !st.RebindRequired || !strings.Contains(st.RebindReason, "baseline_epoch") ||
		!strings.Contains(st.RebindHint, "aipmc sync bind --project-id prj_test --yes") {
		t.Fatalf("status after epoch bump: %+v", st)
	}

	f.mu.Lock()
	f.epoch = 1
	f.mu.Unlock()
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RebindRequired {
		t.Fatalf("status after epoch restored: %+v", st)
	}
}

func TestEnableRejectsEpochMismatch(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, hc := bootstrapMaster(t, f, home, "projEpoch")
	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dbPath := filepath.Join(root, ".pmai", "data", "pmai.db")

	// 同 seq（head==baseline==1）但 epoch 变了：不能静默 AlreadyReady。
	f.mu.Lock()
	f.epoch = 2
	f.mu.Unlock()
	_, err = EnableSync(ctx, EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "http://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_master", ProjectName: "AIPMC",
		HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "sync bind") {
		t.Fatalf("EnableSync with stale epoch err = %v, want sync bind hint", err)
	}
}
