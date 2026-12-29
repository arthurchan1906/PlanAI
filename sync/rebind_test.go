package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestIsRebindScenario(t *testing.T) {
	cfg := Config{ProjectID: "p", ServerURL: "http://s", BaselineEpoch: 1}
	st := RemoteStatus{BaselineEpoch: 2, HasBaseline: true}
	if !isRebindScenario(cfg, st, "p", "http://s", true) {
		t.Fatal("want rebind")
	}
	if isRebindScenario(cfg, RemoteStatus{BaselineEpoch: 1}, "p", "http://s", true) {
		t.Fatal("same epoch")
	}
	if isRebindScenario(cfg, st, "p", "http://s", false) {
		t.Fatal("no local db")
	}
	if isRebindScenario(Config{ProjectID: "other", ServerURL: "http://s", BaselineEpoch: 1}, st, "p", "http://s", true) {
		t.Fatal("other project")
	}
	if isRebindScenario(Config{ProjectID: "p", ServerURL: "http://s", BaselineEpoch: 0}, st, "p", "http://s", true) {
		t.Fatal("never synced")
	}
	if isRebindScenario(Config{ProjectID: "p", ServerURL: "http://other", BaselineEpoch: 1}, st, "p", "http://s", true) {
		t.Fatal("other server")
	}
}

func TestBindRebindPreservesNonSyncedAndLocalOnly(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, hc := bootstrapMaster(t, f, home, "projRebind")

	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO bugs (id, title, description, severity, status, created_at, updated_at) VALUES ('b1','local bug','desc','major','open','2026-12-29','2026-12-29')`)
	execT(t, db, `INSERT INTO decisions (id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json) VALUES ('dec1','local decision','2026-12-29','accepted','bg','text','[]','[]','[]')`)
	execT(t, db, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('local-c','short hash','main','abc123','committed','auto','auto','[]','2026-12-29','2026-12-29')`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 模拟服务端 rebaseline：epoch 1 → 2（baseline_seq 不变）。
	f.mu.Lock()
	f.epoch = 2
	f.baseline = f.head
	f.mu.Unlock()

	res, err := Bind(ctx, BindOptions{
		ProjectRoot: root, DBPath: filepath.Join(root, ".pmai", "data", "pmai.db"),
		ServerURL: "http://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_master",
		AllowDiscard: true, HTTP: hc,
	})
	if err != nil {
		t.Fatalf("Bind rebind: %v", err)
	}
	if res.Rebind == nil || res.Rebind.LocalOnlyRows < 1 {
		t.Fatalf("rebind summary: %+v", res.Rebind)
	}
	hasBugs := false
	for _, tbl := range res.Rebind.NonSyncedTables {
		if tbl == "bugs" {
			hasBugs = true
		}
	}
	if !hasBugs {
		t.Fatalf("NonSyncedTables = %v", res.Rebind.NonSyncedTables)
	}
	if res.ArchivedTo == "" {
		t.Fatal("old DB should be archived")
	}
	if _, err := os.Stat(res.ArchivedTo); err != nil {
		t.Fatalf("archived DB missing: %v", err)
	}
	cfg, err := LoadConfig(root)
	if err != nil || cfg.BaselineEpoch != 2 || !cfg.Enabled {
		t.Fatalf("config after rebind: %+v %v", cfg, err)
	}
	// 新库：非同步表与 local-only 行保留，baseline 数据仍在。
	ndb, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ndb.Close()
	var title string
	if err := ndb.QueryRow(`SELECT title FROM bugs WHERE id='b1'`).Scan(&title); err != nil || title != "local bug" {
		t.Fatalf("bugs preserved = %q %v", title, err)
	}
	if err := ndb.QueryRow(`SELECT title FROM decisions WHERE id='dec1'`).Scan(&title); err != nil || title != "local decision" {
		t.Fatalf("decisions preserved = %q %v", title, err)
	}
	var hash string
	if err := ndb.QueryRow(`SELECT commit_hash FROM commits WHERE id='local-c'`).Scan(&hash); err != nil || hash != "abc123" {
		t.Fatalf("local-only commit = %q %v", hash, err)
	}
	var content string
	if err := ndb.QueryRow(`SELECT content FROM discussion_log WHERE id='d1'`).Scan(&content); err != nil || content != "hello" {
		t.Fatalf("baseline row = %q %v", content, err)
	}
}

// --discard-local（HardDiscard）显式硬删：必须跳过保留/重放（rebind summary 为空），
// 本地非同步表与 local-only 行不再出现在新库。
func TestBindRebindHardDiscardSkipsPreservation(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, hc := bootstrapMaster(t, f, home, "projHard")

	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO bugs (id, title, description, severity, status, created_at, updated_at) VALUES ('b1','local bug','desc','major','open','2026-12-29','2026-12-29')`)
	execT(t, db, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('local-c','short hash','main','abc123','committed','auto','auto','[]','2026-12-29','2026-12-29')`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 模拟服务端 rebaseline：epoch 1 → 2。
	f.mu.Lock()
	f.epoch = 2
	f.baseline = f.head
	f.mu.Unlock()

	res, err := Bind(ctx, BindOptions{
		ProjectRoot: root, DBPath: filepath.Join(root, ".pmai", "data", "pmai.db"),
		ServerURL: "http://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_master",
		AllowDiscard: true, HardDiscard: true, HTTP: hc,
	})
	if err != nil {
		t.Fatalf("Bind --discard-local rebind: %v", err)
	}
	if res.Rebind != nil {
		t.Fatalf("--discard-local must skip preservation, got %+v", res.Rebind)
	}
	if res.ArchivedTo != "" {
		t.Fatalf("--discard-local must not archive, got %q", res.ArchivedTo)
	}

	ndb, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ndb.Close()
	var n int
	if err := ndb.QueryRow(`SELECT COUNT(*) FROM bugs WHERE id='b1'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("bugs after hard discard = %d %v, want 0", n, err)
	}
	if err := ndb.QueryRow(`SELECT COUNT(*) FROM commits WHERE id='local-c'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("local-only commits after hard discard = %d %v, want 0", n, err)
	}
}

func TestBindRejectsBaselineEpochMismatch(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projEpochDL")
	f.mu.Lock()
	f.downloadEpochOverride = 99
	f.mu.Unlock()

	rootB := filepath.Join(home, "projEpochBind")
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	_, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: "http://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_b",
		HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("Bind with mismatched download epoch err = %v, want retry", err)
	}
	if _, statErr := os.Stat(dbPathB); !os.IsNotExist(statErr) {
		t.Fatalf("Bind must not install a mismatched baseline: %v", statErr)
	}
}
