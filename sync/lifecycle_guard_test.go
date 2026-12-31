package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// TestEnableAndBindRejectServerSchemaMismatch covers Claude 10:33: Bind used
// to download/install a baseline before discovering a server/client schema
// mismatch. Both lifecycle commands now preflight Status.SchemaVersion.
func TestEnableAndBindRejectServerSchemaMismatch(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	f.schemaVersion = SchemaVersion - 1
	hc := &http.Client{Transport: handlerTransport{h: f}}
	home := t.TempDir()
	t.Setenv("HOME", home)

	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	_, err = EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("server schema v%d", SchemaVersion-1)) {
		t.Fatalf("EnableSync schema mismatch err = %v", err)
	}
	if len(f.snapshots) != 0 {
		t.Fatalf("EnableSync uploaded %d snapshots before schema preflight", len(f.snapshots))
	}
	if st, _ := LocalStateOf(dbA); st.Enabled || st.Cursor != 0 {
		t.Fatalf("EnableSync changed local state on schema mismatch: %+v", st)
	}

	rootB := filepath.Join(home, "projB")
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	f.registered = true
	f.baseline = 1
	_, err = Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_b", HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "before bind") {
		t.Fatalf("Bind schema mismatch err = %v", err)
	}
	if _, statErr := os.Stat(dbPathB); !os.IsNotExist(statErr) {
		t.Fatalf("Bind touched destination DB on schema mismatch: %v", statErr)
	}
}

// TestEnableSyncRejectsForeignBaselineAndResumesOwn covers Claude 16:36 #1/#9a:
// another device with local history running `sync enable` must not InitLocal
// onto someone else's baseline, while the creating device can resume its own
// interrupted enable (pending marker matches baseline snapshot id).
func TestEnableSyncRejectsForeignBaselineAndResumesOwn(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	masterRoot, hc := bootstrapMaster(t, f, home, "projMaster")

	// Device B has its own local history and mistakenly runs `sync enable`.
	rootB, dbPathB := newLocalDevice(t, home, "projB")
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	_, err = EnableSync(ctx, EnableOptions{
		DB: dbB, DBPath: dbPathB, ProjectRoot: rootB,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_b", HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "sync bind") {
		t.Fatalf("EnableSync on foreign baseline err = %v, want sync bind guidance", err)
	}
	if st, _ := LocalStateOf(dbB); st.Enabled || st.Cursor != 0 {
		t.Fatalf("B state changed by rejected enable: %+v", st)
	}
	if cfg, _ := LoadConfig(rootB); cfg.Enabled {
		t.Fatalf("B config enabled by rejected enable: %+v", cfg)
	}

	// Simulate the master crashing after bootstrap and before InitLocal: the
	// pending marker matches the server's baseline snapshot id → resume.
	cfg, err := LoadConfig(masterRoot)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = false
	cfg.BaselineSeq = 0
	cfg.PendingEnable = true
	cfg.PendingSnapshotID = f.baselineSnap
	if err := SaveConfig(masterRoot, cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(masterRoot, ".pmai"))
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	execT(t, dbA, "DELETE FROM _aipmc_sync_revisions")
	execT(t, dbA, "UPDATE _aipmc_sync_state SET enabled=0, cursor=0 WHERE id=1")
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	res, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: masterRoot,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_master", HTTP: hc,
	})
	if err != nil {
		t.Fatalf("resume EnableSync: %v", err)
	}
	if res.AlreadyReady || res.BaselineSeq != 1 {
		t.Fatalf("resume result: %+v", res)
	}
	if st, _ := LocalStateOf(dbA); !st.Enabled || st.Cursor != 1 {
		t.Fatalf("A state after resume: %+v", st)
	}
	if cfg, _ := LoadConfig(masterRoot); !cfg.Enabled || cfg.PendingEnable || cfg.PendingSnapshotID != "" {
		t.Fatalf("A config after resume: %+v", cfg)
	}
}

// TestEnableSyncRefusesOutboxBeforeNetwork covers Claude 16:36 #2: a non-empty
// outbox must fail before any server write (previously the baseline was
// created first and InitLocal rejected it afterwards).
func TestEnableSyncRefusesOutboxBeforeNetwork(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dbPath, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	// Enable capture locally and make one edit so the outbox is non-empty.
	if err := InitLocal(db, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','pending','2026-12-28T00:00:00Z')`)
	hc := &http.Client{Transport: handlerTransport{h: f}}
	_, err = EnableSync(ctx, EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc,
	})
	if err == nil || !strings.Contains(err.Error(), "outbox") {
		t.Fatalf("EnableSync err = %v, want outbox error", err)
	}
	f.mu.Lock()
	registered := f.registered
	f.mu.Unlock()
	if registered {
		t.Fatal("EnableSync contacted the server despite a non-empty outbox")
	}
}

// TestBindCountsAllBusinessTables covers Claude 16:36 #3: local data outside
// the four preview tables (here decisions) must still require confirmation.
func TestBindCountsAllBusinessTables(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projMaster")

	rootC := filepath.Join(home, "projDecisions")
	t.Setenv("PMAI_HOME", filepath.Join(rootC, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathC, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbC, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbC, `INSERT INTO decisions (id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json, updates_canon) VALUES ('dec-1','t','2026-12-28','accepted','b','d','[]','[]','[]',0)`)
	_ = dbC.Close()

	opts := BindOptions{
		ProjectRoot: rootC, DBPath: dbPathC,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_c", HTTP: hc,
	}
	_, err = Bind(ctx, opts)
	var ce *ConfirmError
	if !errors.As(err, &ce) {
		t.Fatalf("Bind err = %v, want *ConfirmError for non-preview table data", err)
	}
	if ce.LocalTotal != 1 || ce.Local["decisions"] != 1 {
		t.Fatalf("confirm counts: total=%d map=%v", ce.LocalTotal, ce.Local)
	}
	opts.AllowDiscard = true
	res, err := Bind(ctx, opts)
	if err != nil {
		t.Fatalf("Bind after confirm: %v", err)
	}
	if res.ArchivedTo == "" {
		t.Fatal("local DB was not archived")
	}
}

// TestEnableSyncDoesNotPersistToken covers Claude 16:36 #5: a token passed to
// EnableSync must not be written to .pmai/sync.json.
func TestEnableSyncDoesNotPersistToken(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dbPath, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	hc := &http.Client{Transport: handlerTransport{h: f}}
	if _, err := EnableSync(ctx, EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "explicit-secret",
		ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc,
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "" {
		t.Fatalf("token persisted to sync.json: %q", cfg.Token)
	}
}

// TestResolveTokenCredentialStore verifies that only the encrypted credential
// store ("aipmc-sync") supplies the token, environment overrides are ignored,
// and a legacy plaintext token in Config is never used.
func TestResolveTokenCredentialStore(t *testing.T) {
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{"aipmc-sync": "cred-tok"}})

	if got := ResolveToken(Config{}); got != "cred-tok" {
		t.Fatalf("ResolveToken(empty) = %q, want cred-tok", got)
	}
	// Legacy plaintext token in Config is ignored: credential store wins.
	if got := ResolveToken(Config{Token: "cfg-tok"}); got != "cred-tok" {
		t.Fatalf("ResolveToken(legacy cfg token) = %q, want cred-tok (plaintext ignored)", got)
	}
	// Environment token overrides are intentionally not supported.
	t.Setenv("AIPMC_SYNC_TOKEN", "env-tok")
	if got := ResolveToken(Config{Token: "cfg-tok"}); got != "cred-tok" {
		t.Fatalf("ResolveToken with env set = %q, want cred-tok (env ignored)", got)
	}
	ts := InspectTokenSource(Config{})
	if ts.Credential != true || ts.Effective != "credential" {
		t.Fatalf("InspectTokenSource = %+v", ts)
	}
}
