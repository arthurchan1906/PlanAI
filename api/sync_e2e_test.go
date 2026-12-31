package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

// fakeSyncServer implements the subset of the aipmc-server sync protocol the
// client uses (register / upload / bootstrap / baseline / push / pull /
// rebaseline) for API success-path tests.
type fakeSyncServer struct {
	mu          stdsync.Mutex
	tmpDir      string
	hasBase     bool
	baseline    []byte
	snapID      string
	seq         int64
	epoch       int64
	uploads     int
	pulls       int
	rebaselined int
}

func (f *fakeSyncServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/api/v1/projects" && r.Method == http.MethodPost {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "snapshots" && r.Method == http.MethodPost {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var meta syncpkg.SnapshotMeta
		if err := json.Unmarshal([]byte(r.FormValue("meta")), &meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		file.Close()
		f.snapID = meta.SnapshotID
		f.baseline = data
		f.uploads++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"snapshot_id": meta.SnapshotID})
		return
	}
	if len(parts) != 3 || parts[1] != "sync" {
		http.NotFound(w, r)
		return
	}
	switch parts[2] {
	case "status":
		_ = json.NewEncoder(w).Encode(syncpkg.RemoteStatus{
			BaselineSeq: f.seq, HeadSeq: f.seq, BaselineEpoch: f.epoch,
			SchemaVersion: syncpkg.SchemaVersion, HasBaseline: f.hasBase,
			BaselineSnapshotID: f.snapID,
		})
	case "bootstrap":
		tmp := filepath.Join(f.tmpDir, fmt.Sprintf("fake-base-%d.db", time.Now().UnixNano()))
		if err := os.WriteFile(tmp, f.baseline, 0o600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		db, err := sql.Open("sqlite", tmp)
		if err == nil {
			_, err = db.Exec("UPDATE _aipmc_sync_state SET cursor=1 WHERE id=1")
			if err == nil {
				_, err = db.Exec("UPDATE _aipmc_snapshot_meta SET value='1' WHERE key='cursor_seq'")
			}
			db.Close()
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data, rerr := os.ReadFile(tmp)
		_ = os.Remove(tmp)
		if rerr != nil {
			http.Error(w, rerr.Error(), http.StatusInternalServerError)
			return
		}
		f.baseline = data
		f.hasBase = true
		f.seq, f.epoch = 1, 1
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"baseline_seq": 1, "baseline_epoch": 1})
	case "baseline":
		sum := sha256.Sum256(f.baseline)
		w.Header().Set("X-Snapshot-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-Baseline-Epoch", fmt.Sprintf("%d", f.epoch))
		w.Header().Set("X-Baseline-Seq", fmt.Sprintf("%d", f.seq))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(f.baseline)
	case "push":
		var req struct {
			Ops []syncpkg.Op `json:"ops"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := syncpkg.PushResult{BaselineSeq: f.seq, BaselineEpoch: f.epoch}
		for _, op := range req.Ops {
			f.seq++
			res.Results = append(res.Results, syncpkg.OpResult{OpID: op.OpID, Status: "accepted", Seq: f.seq})
		}
		res.HeadSeq = f.seq
		_ = json.NewEncoder(w).Encode(res)
	case "pull":
		f.pulls++
		_ = json.NewEncoder(w).Encode(syncpkg.PullResult{
			NextSeq: f.seq, HeadSeq: f.seq, BaselineSeq: f.seq, BaselineEpoch: f.epoch,
		})
	case "rebaseline":
		f.rebaselined++
		f.epoch++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"baseline_seq": f.seq, "head_seq": f.seq, "baseline_epoch": f.epoch,
			"changes_cleared": 0, "sha256": "abc", "size_bytes": 1,
		})
	default:
		http.NotFound(w, r)
	}
}

func newSyncProjectEnv(t *testing.T) (home, dbPath string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("PMAI_HOME", home)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	return home, filepath.Join(home, "data", "pmai.db")
}

// 成功路径 E2E：status → enable(预览→确认) → now → token → rebaseline → disable
// → 第二设备 bind（无本地数据直接绑定 / 有本地数据需确认）。
func TestSyncPanelSuccessPaths(t *testing.T) {
	homeRoot := t.TempDir()
	t.Setenv("HOME", homeRoot)
	t.Setenv("USERPROFILE", homeRoot)
	fake := &fakeSyncServer{tmpDir: t.TempDir()}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	home, dbPath := newSyncProjectEnv(t)
	_ = home
	stopCalls, startCalls := 0, 0
	s := New(Deps{
		SyncStop:  func() { stopCalls++ },
		SyncStart: func() { startCalls++ },
	})

	// 1. enable：先预览，再确认
	rec := syncAPICall(t, s, "POST", "/pmai/sync/enable",
		fmt.Sprintf(`{"server_url":%q,"token":"tok-e2e","name":"p1"}`, srv.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("enable preview = %d: %s", rec.Code, rec.Body.String())
	}
	pb := decodeSyncBody(t, rec)
	if pb["requires_confirm"] != true {
		t.Fatalf("enable preview body = %v", pb)
	}
	rec = syncAPICall(t, s, "POST", "/pmai/sync/enable",
		fmt.Sprintf(`{"server_url":%q,"token":"tok-e2e","name":"p1","yes":true,"master_password":"master-pw"}`, srv.URL))
	if rec.Code != http.StatusOK {
		t.Fatalf("enable = %d: %s", rec.Code, rec.Body.String())
	}
	eb := decodeSyncBody(t, rec)
	pid, _ := eb["project_id"].(string)
	if eb["ok"] != true || pid == "" {
		t.Fatalf("enable body = %v", eb)
	}
	if fake.uploads != 1 {
		t.Fatalf("snapshot uploads = %d, want 1", fake.uploads)
	}
	if stopCalls == 0 {
		t.Fatal("enable did not stop the local sync worker before acquiring the project owner lock")
	}
	if startCalls == 0 {
		t.Fatal("enable did not start the sync worker")
	}

	// 2. status 反映已启用 + remote 字段
	rec = syncAPICall(t, s, "GET", "/pmai/sync/status", "")
	st := decodeSyncBody(t, rec)
	if cfg, _ := st["config"].(map[string]any); cfg == nil || cfg["enabled"] != true || cfg["project_id"] != pid {
		t.Fatalf("status config = %v", st["config"])
	}
	if st["remote"] == nil {
		t.Fatalf("status missing remote: %v", st)
	}

	// 3. now（立即同步一次）
	rec = syncAPICall(t, s, "POST", "/pmai/sync/now", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("now = %d: %s", rec.Code, rec.Body.String())
	}
	if nb := decodeSyncBody(t, rec); nb["ok"] != true {
		t.Fatalf("now body = %v", nb)
	}
	if fake.pulls == 0 {
		t.Fatal("now did not hit /sync/pull")
	}

	// 4. token 更新：不允许明文落盘 → 必须加密存入凭据库（这里带 master_password）
	rec = syncAPICall(t, s, "POST", "/pmai/sync/token", `{"token":"tok-rotated","master_password":"master-pw"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("token = %d: %s", rec.Code, rec.Body.String())
	}
	if tb := decodeSyncBody(t, rec); tb["ok"] != true || tb["storage"] != "credential" {
		t.Fatalf("token body = %v", tb)
	}
	cfgAfter := filepath.Dir(filepath.Dir(dbPath))
	if cfg, _ := syncpkg.LoadConfig(cfgAfter); cfg.Token != "" {
		t.Fatalf("plaintext token leaked to sync.json: %q", cfg.Token)
	}
	if cfg, _ := syncpkg.LoadConfig(cfgAfter); syncpkg.ResolveToken(cfg) != "tok-rotated" {
		t.Fatalf("rotated token not resolvable from credential store: %+v", cfg)
	}

	// 5. rebaseline（服务端 rebaseline 端点被调用，epoch+1）
	rec = syncAPICall(t, s, "POST", "/pmai/sync/rebaseline", `{"confirm":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rebaseline = %d: %s", rec.Code, rec.Body.String())
	}
	if fake.rebaselined != 1 {
		t.Fatalf("rebaselined = %d, want 1", fake.rebaselined)
	}
	if rb := decodeSyncBody(t, rec); rb["baseline_epoch"].(float64) != 2 {
		t.Fatalf("rebaseline body = %v", rb)
	}

	// 6. disable（成功时不再重启 worker）
	rec = syncAPICall(t, s, "POST", "/pmai/sync/disable", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d: %s", rec.Code, rec.Body.String())
	}
	if cfg, _ := syncpkg.LoadConfig(filepath.Dir(filepath.Dir(dbPath))); cfg.Enabled {
		t.Fatalf("config still enabled after disable: %+v", cfg)
	}

	// 7. 第二设备：无本地数据 → 直接 bind（即使 yes=false）
	other, err := pmdb.Shared()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pmdb.ResetSharedForTest)
	_, joinPath := newSyncProjectEnv(t)
	s2 := New(Deps{SyncStop: func() {}})
	live, err := pmdb.OpenPath(joinPath)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	rec = syncAPICall(t, s2, "POST", "/pmai/sync/bind", fmt.Sprintf(`{"server_url":%q,"project_id":%q,"token":"tok-rotated"}`, srv.URL, pid))
	if err := other.Ping(); err != nil {
		t.Errorf("bind closed unrelated project: %v", err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("bind with live connection = %d: %s", rec.Code, rec.Body.String())
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	rec = syncAPICall(t, s2, "POST", "/pmai/sync/bind",
		fmt.Sprintf(`{"server_url":%q,"project_id":%q,"token":"tok-rotated"}`, srv.URL, pid))
	if rec.Code != http.StatusOK {
		t.Fatalf("bind(empty) = %d: %s", rec.Code, rec.Body.String())
	}
	if bb := decodeSyncBody(t, rec); bb["ok"] != true || bb["requires_confirm"] == true {
		t.Fatalf("bind(empty) body = %v", bb)
	}
	rec = syncAPICall(t, s2, "GET", "/pmai/sync/status", "")
	if c2, _ := decodeSyncBody(t, rec)["config"].(map[string]any); c2 == nil || c2["enabled"] != true {
		t.Fatalf("joiner not enabled after bind: %v", rec.Body.String())
	}

	// 8. 第三设备：有本地数据 → bind 先返回 requires_confirm，再 yes 才执行
	cHome, _ := newSyncProjectEnv(t)
	cDB := filepath.Join(cHome, "data", "pmai.db")
	cdb, err := sql.Open("sqlite", cDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cdb.Exec(`INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, plan_id, created_at) VALUES ('t-local','local task','todo','P1','p', '[]','[]','[]','','2026-01-01','plan-1','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	cdb.Close()
	s3 := New(Deps{})
	rec = syncAPICall(t, s3, "POST", "/pmai/sync/bind",
		fmt.Sprintf(`{"server_url":%q,"project_id":%q,"token":"tok-rotated"}`, srv.URL, pid))
	if rec.Code != http.StatusOK {
		t.Fatalf("bind(confirm) = %d: %s", rec.Code, rec.Body.String())
	}
	cb := decodeSyncBody(t, rec)
	if cb["requires_confirm"] != true {
		t.Fatalf("bind with local data must require confirm: %v", cb)
	}
	confirm, _ := cb["confirm"].(map[string]any)
	if confirm == nil || confirm["local_total"].(float64) < 1 {
		t.Fatalf("confirm payload = %v", cb)
	}
	rec = syncAPICall(t, s3, "POST", "/pmai/sync/bind",
		fmt.Sprintf(`{"server_url":%q,"project_id":%q,"token":"tok-rotated","yes":true}`, srv.URL, pid))
	if rec.Code != http.StatusOK {
		t.Fatalf("bind(yes) = %d: %s", rec.Code, rec.Body.String())
	}
	if bb := decodeSyncBody(t, rec); bb["ok"] != true || bb["requires_confirm"] == true {
		t.Fatalf("bind(yes) body = %v", bb)
	}

	// 末尾：锁定凭据库后，无主密码的 token 更新必须被拒绝（不允许明文保存）。
	pmdb.Lock()
	rec = syncAPICall(t, s3, "POST", "/pmai/sync/token", `{"token":"tok-rotated-2"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "明文") {
		t.Fatalf("token without master password = %d: %s", rec.Code, rec.Body.String())
	}
}

// 冲突解决成功路径：keep_local 把 outbox 重定基、discard_local 清整组。
func TestSyncPanelResolveSuccessPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PMAI_HOME", home)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, "data", "pmai.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	// keep_local 需要一个待推 outbox 行 + 冲突行（remote_version > 0）。
	exec(`INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-keep','tasks','["t1"]','update',1,'{"id":"t1","title":"L"}','','2026-01-01')`)
	exec(`INSERT INTO _aipmc_sync_conflicts (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at) VALUES ('conf-keep','tasks','["t1"]','op-keep',1,'{"id":"t1","title":"L"}','{"id":"t1","title":"R"}',2,'["title"]','2026-01-01')`)
	// discard_local 毒丸（err- 前缀）。
	exec(`INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-err','tasks','["t2"]','update',1,'{"id":"t2"}','','2026-01-01')`)
	exec(`INSERT INTO _aipmc_sync_conflicts (id, table_name, record_key, op_id, base_version, local_json, remote_json, remote_version, fields_json, created_at) VALUES ('err-op-err','tasks','["t2"]','op-err',1,'{"id":"t2"}',NULL,0,'poison','2026-01-01')`)

	s := New(Deps{})
	rec := syncAPICall(t, s, "POST", "/pmai/sync/resolve", `{"id":"conf-keep","mode":"keep_local"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve keep_local = %d: %s", rec.Code, rec.Body.String())
	}
	var base int64
	if err := db.QueryRow(`SELECT base_version FROM _aipmc_sync_outbox WHERE op_id='op-keep'`).Scan(&base); err != nil || base != 2 {
		t.Fatalf("outbox base after keep_local = %d %v, want 2", base, err)
	}
	rec = syncAPICall(t, s, "POST", "/pmai/sync/resolve", `{"id":"err-op-err","mode":"discard_local"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve discard_local = %d: %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE record_key='["t2"]'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("poison outbox rows = %d %v, want 0", n, err)
	}
	// 冲突列表清空
	rec = syncAPICall(t, s, "GET", "/pmai/sync/conflicts", "")
	if cb := decodeSyncBody(t, rec); len(cb["conflicts"].([]any)) != 0 {
		t.Fatalf("conflicts after resolve = %v", cb["conflicts"])
	}
}

// A failed bind must not overwrite the existing encrypted sync token: the
// token is persisted only after the remote bind succeeds.
func TestSyncBindFailureKeepsExistingCredential(t *testing.T) {
	homeRoot := t.TempDir()
	t.Setenv("HOME", homeRoot)
	t.Setenv("USERPROFILE", homeRoot)
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)
	if err := pmdb.CreateProfile("default", "master-pw"); err != nil {
		t.Fatal(err)
	}
	st, err := pmdb.LoadCredentialsProfile([]byte("master-pw"), "default")
	if err != nil || st == nil {
		t.Fatalf("load profile: %v", err)
	}
	st.Set(syncpkg.SyncTokenKey, "old-token")
	st.UnlockSession([]byte("master-pw"))
	if err := st.SaveToFile(); err != nil {
		t.Fatal(err)
	}
	pmdb.SetCredentialStore(st)

	bad := httptest.NewServer(http.NotFoundHandler())
	defer bad.Close()
	_, _ = newSyncProjectEnv(t)
	s := New(Deps{SyncStart: func() { t.Error("SyncStart must not run on failed bind") }})
	rec := syncAPICall(t, s, "POST", "/pmai/sync/bind",
		fmt.Sprintf(`{"server_url":%q,"project_id":"prj_missing","token":"new-token","master_password":"master-pw","yes":true}`, bad.URL))
	if rec.Code == http.StatusOK {
		t.Fatalf("bind against 404 server unexpectedly succeeded: %s", rec.Body.String())
	}
	if got := pmdb.GetCredentialStore().Get(syncpkg.SyncTokenKey); got != "old-token" {
		t.Fatalf("credential token after failed bind = %q, want old-token", got)
	}
}

// If enable cannot acquire the project owner lock (e.g. another daemon owns
// it), a serve-local worker stopped for the operation must be restarted so
// sync does not silently stay dead.
func TestSyncEnableOwnerConflictRestartsWorker(t *testing.T) {
	homeRoot := t.TempDir()
	t.Setenv("HOME", homeRoot)
	t.Setenv("USERPROFILE", homeRoot)
	fake := &fakeSyncServer{tmpDir: t.TempDir()}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	home, _ := newSyncProjectEnv(t)

	lock, err := pmdb.AcquireProcessLock(filepath.Join(home, ".pmai", "sync", "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	stopCalls, startCalls := 0, 0
	s := New(Deps{
		SyncStop:  func() { stopCalls++ },
		SyncStart: func() { startCalls++ },
	})
	rec := syncAPICall(t, s, "POST", "/pmai/sync/enable",
		fmt.Sprintf(`{"server_url":%q,"token":"tok","name":"p1","yes":true,"master_password":"master-pw"}`, srv.URL))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("enable with owner conflict = %d: %s", rec.Code, rec.Body.String())
	}
	if stopCalls != 1 || startCalls != 1 {
		t.Fatalf("worker stop/start calls = %d/%d, want 1/1", stopCalls, startCalls)
	}
}

// If EnableSync succeeds but persisting the token fails, the worker that was
// stopped before the operation must still be restarted. Otherwise sync is
// silently dead until the next process restart.
func TestSyncEnableTokenSaveFailureRestartsWorker(t *testing.T) {
	homeRoot := t.TempDir()
	t.Setenv("HOME", homeRoot)
	t.Setenv("USERPROFILE", homeRoot)
	fake := &fakeSyncServer{tmpDir: t.TempDir()}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	home, _ := newSyncProjectEnv(t)

	credDir := filepath.Join(homeRoot, ".aipmc", "credentials.d")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(credDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(credDir, 0o700) })

	stopCalls, startCalls := 0, 0
	s := New(Deps{
		SyncStop:  func() { stopCalls++ },
		SyncStart: func() { startCalls++ },
	})
	rec := syncAPICall(t, s, "POST", "/pmai/sync/enable",
		fmt.Sprintf(`{"server_url":%q,"token":"tok","name":"p1","yes":true,"master_password":"master-pw"}`, srv.URL))
	if rec.Code == http.StatusOK {
		t.Fatalf("enable unexpectedly succeeded despite token save failure: %s", rec.Body.String())
	}
	cfg, err := syncpkg.LoadConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled {
		t.Fatal("EnableSync did not persist the enabled sync config before token save failed")
	}
	if stopCalls != 1 || startCalls != 1 {
		t.Fatalf("worker stop/start calls = %d/%d, want 1/1", stopCalls, startCalls)
	}
}
