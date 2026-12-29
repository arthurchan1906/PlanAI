package sync

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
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
	if st.RebindRequired || st.Remote == nil || st.RemoteCheck != RemoteCheckOK {
		t.Fatalf("fresh status should be remote-checked ok without rebind: %+v", st)
	}

	f.mu.Lock()
	f.epoch = 2
	f.mu.Unlock()
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if !st.RebindRequired || st.RemoteCheck != RemoteCheckRebindRequired ||
		!strings.Contains(st.RebindReason, "baseline_epoch") ||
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
	if st.RebindRequired || st.RemoteCheck != RemoteCheckOK {
		t.Fatalf("status after epoch restored: %+v", st)
	}
}

// Status 必须区分四种远端状态：未查询 / 查询失败 / 需重绑 / 已确认。
// 尤其：token 不可用时 rebind_required=false 不能被当成已追平。
func TestStatusRemoteCheckStates(t *testing.T) {
	ctx := context.Background()
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_SYNC_TOKEN", "")
	f := newFreshFakeServer()
	root, _ := bootstrapMaster(t, f, home, "projCheck")
	// bootstrapMaster 为后续 Status 设了 env token；这里清掉以覆盖各 token 来源。
	t.Setenv("AIPMC_SYNC_TOKEN", "")
	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// (a) 无 token、无凭据库 → not_checked/token_missing（而非"已确认不需重绑"）
	st, err := Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RemoteCheck != RemoteCheckNotChecked || st.RemoteCheckReason != "token_missing" ||
		st.RebindRequired || st.Remote != nil {
		t.Fatalf("no-token status = %+v", st)
	}

	// (b) sync.json 里的旧明文 token 被忽略 → not_checked/legacy_plaintext_ignored
	raw, err := os.ReadFile(ConfigPath(root))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["token"] = "legacy-plaintext-token"
	out, _ := json.Marshal(m)
	if err := os.WriteFile(ConfigPath(root), out, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RemoteCheck != RemoteCheckNotChecked || st.RemoteCheckReason != "legacy_plaintext_ignored" || st.RebindRequired {
		t.Fatalf("legacy-token status = %+v", st)
	}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Token = ""
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}

	// (c) 凭据 profile 存在但当前进程未解锁 → not_checked/credential_locked
	if err := pmdb.CreateProfile("default", "master-pw"); err != nil {
		t.Fatal(err)
	}
	pmdb.Lock()
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RemoteCheck != RemoteCheckNotChecked || st.RemoteCheckReason != "credential_locked" {
		t.Fatalf("locked-credential status = %+v", st)
	}

	// (d) 有 token 但远端不可达 → error
	tsDead := httptest.NewServer(f)
	deadURL := tsDead.URL
	tsDead.Close()
	cfg, _ = LoadConfig(root)
	cfg.ServerURL = deadURL
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AIPMC_SYNC_TOKEN", "tok")
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RemoteCheck != RemoteCheckError || st.Err == "" || st.RebindRequired {
		t.Fatalf("unreachable status = %+v", st)
	}

	// (e) 远端可达且 epoch 一致 → ok
	ts := httptest.NewServer(f)
	defer ts.Close()
	cfg, _ = LoadConfig(root)
	cfg.ServerURL = ts.URL
	if err := SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RemoteCheck != RemoteCheckOK || st.Remote == nil || st.RebindRequired || st.RemoteCheckReason != "" {
		t.Fatalf("ok status = %+v", st)
	}

	// (f) epoch 变化 → rebind_required
	f.mu.Lock()
	f.epoch = 3
	f.mu.Unlock()
	st, err = Status(ctx, db, root)
	if err != nil {
		t.Fatal(err)
	}
	if st.RemoteCheck != RemoteCheckRebindRequired || !st.RebindRequired {
		t.Fatalf("rebind status = %+v", st)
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
