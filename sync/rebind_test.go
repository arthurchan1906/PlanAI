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
	// A master whose enable crashed mid-flight (PendingEnable, epoch not saved
	// yet) must still be treated as rebind when the server has a baseline.
	pending := Config{ProjectID: "p", ServerURL: "http://s", PendingEnable: true}
	if !isRebindScenario(pending, st, "p", "http://s", true) {
		t.Fatal("PendingEnable master should be treated as rebind")
	}
	if isRebindScenario(pending, RemoteStatus{HasBaseline: false}, "p", "http://s", true) {
		t.Fatal("PendingEnable without server baseline is not rebind")
	}
	// A server identity change is a rebind even when the baseline epoch is unchanged.
	pinned := Config{ProjectID: "p", ServerURL: "http://s", BaselineEpoch: 1, ServerID: "srv_a", InstanceGeneration: 1}
	if !isRebindScenario(pinned, RemoteStatus{BaselineEpoch: 1, HasBaseline: true, ServerID: "srv_a", InstanceGeneration: 2}, "p", "http://s", true) {
		t.Fatal("generation change should be treated as rebind")
	}
	if !isRebindScenario(pinned, RemoteStatus{BaselineEpoch: 1, HasBaseline: true, ServerID: "srv_b", InstanceGeneration: 1}, "p", "http://s", true) {
		t.Fatal("server_id change should be treated as rebind")
	}
	if isRebindScenario(pinned, RemoteStatus{BaselineEpoch: 1, HasBaseline: true, ServerID: "srv_a", InstanceGeneration: 1}, "p", "http://s", true) {
		t.Fatal("same identity and epoch is not rebind")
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
		ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_master",
		AllowDiscard: true, HTTP: hc,
	})
	if err != nil {
		t.Fatalf("Bind rebind: %v", err)
	}
	if res.Rebind == nil || res.Rebind.LocalOnlyRows < 1 {
		t.Fatalf("rebind summary: %+v", res.Rebind)
	}
	for _, tbl := range res.Rebind.NonSyncedTables {
		if _, shared := specFor(tbl); shared {
			t.Fatalf("shared table copied wholesale: %s", tbl)
		}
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
		ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_master",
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
		ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_b",
		HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("Bind with mismatched download epoch err = %v, want retry", err)
	}
	if _, statErr := os.Stat(dbPathB); !os.IsNotExist(statErr) {
		t.Fatalf("Bind must not install a mismatched baseline: %v", statErr)
	}
}

// I8: Bind must work in PMAI_HOME=<dir> env mode (no `.pmai` layer; DB at
// <PMAI_HOME>/data/pmai.db). OpenProject hardcoded <root>/.pmai/data/pmai.db
// and broke both first bind (after swap) and rebind.
func TestBindEnvModePMAIHOME(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projMasterEnv")

	envRoot := filepath.Join(home, "envhome")
	t.Setenv("PMAI_HOME", envRoot)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('t-env','env task','todo','P1','p','[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`)
	db.Close()
	dbPath := filepath.Join(envRoot, "data", "pmai.db")
	opts := BindOptions{
		ProjectRoot: envRoot, DBPath: dbPath,
		ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_env",
		AllowDiscard: true, HTTP: hc,
	}
	res, err := Bind(ctx, opts)
	if err != nil {
		t.Fatalf("Bind env-mode: %v", err)
	}
	if res.BaselineSeq != 1 || res.BaselineEpoch != 1 || res.ArchivedTo == "" {
		t.Fatalf("env-mode bind result = %+v", res)
	}
	cfg, err := LoadConfig(envRoot)
	if err != nil || !cfg.Enabled || cfg.ProjectID != "prj_test" {
		t.Fatalf("env-mode config = %+v %v", cfg, err)
	}
	ndb, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := ndb.QueryRow(`SELECT COUNT(*) FROM discussion_log`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("baseline data missing after env-mode bind: %d %v", n, err)
	}
	ndb.Close()

	// Rebind path (line 427 pre-swap upgrade) in the same env layout.
	f.mu.Lock()
	f.epoch = 2
	f.baseline = f.head
	f.mu.Unlock()
	res2, err := Bind(ctx, opts)
	if err != nil {
		t.Fatalf("rebind env-mode: %v", err)
	}
	if res2.Rebind == nil {
		t.Fatalf("expected rebind summary in env mode")
	}
	if cfg2, _ := LoadConfig(envRoot); cfg2.BaselineEpoch != 2 {
		t.Fatalf("env-mode cfg epoch after rebind = %d, want 2", cfg2.BaselineEpoch)
	}
}

// Rebind preservation must copy tables whose physical column order differs
// between the old upgraded DB and the freshly installed baseline.
func TestRebindPreservationHandlesColumnOrderDifference(t *testing.T) {
	main, old, oldPath := newReplayDBs(t)
	execT(t, old, `DROP TABLE agent_profiles`)
	execT(t, old, `CREATE TABLE agent_profiles (updated_at TEXT, id TEXT PRIMARY KEY, name TEXT, role TEXT, capabilities TEXT, status TEXT, created_at TEXT)`)
	execT(t, old, `INSERT INTO agent_profiles VALUES ('2026-01-02','ap-1','helper','coder','["x"]','active','2026-01-01')`)
	if err := InitLocal(main, 5); err != nil {
		t.Fatal(err)
	}
	old.Close()
	sum, err := applyRebindPreservation(main, oldPath, 5)
	if err != nil {
		t.Fatalf("preservation with reordered columns: %v", err)
	}
	if len(sum.NonSyncedTables) == 0 {
		t.Fatal("non-synced tables not copied")
	}
	var name, caps string
	if err := main.QueryRow(`SELECT name, capabilities FROM agent_profiles WHERE id='ap-1'`).Scan(&name, &caps); err != nil || name != "helper" || caps != `["x"]` {
		t.Fatalf("agent_profiles row after reorder copy = %q/%q %v", name, caps, err)
	}
}
