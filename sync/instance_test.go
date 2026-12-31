package sync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pmdb "aipmc/db"
)

func TestClientSendsPinnedInstanceHeaders(t *testing.T) {
	var gotServer, gotGen string
	hc := &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotServer = r.Header.Get("X-Aipmc-Expected-Server-Id")
		gotGen = r.Header.Get("X-Aipmc-Expected-Instance-Generation")
		writeJSONTest(w, RemoteStatus{SchemaVersion: SchemaVersion})
	})}}

	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = hc
	c.SetExpectedInstance("srv_abc", 7)
	if _, err := c.Status(t.Context(), "prj"); err != nil {
		t.Fatal(err)
	}
	if gotServer != "srv_abc" || gotGen != "7" {
		t.Fatalf("headers = %q / %q", gotServer, gotGen)
	}

	// Dynamic clients re-read the pin from sync.json on each request.
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, _ := newLocalDevice(t, home, "dyn")
	if err := SaveConfig(root, Config{ServerURL: "https://aipmc.test", ProjectID: "prj", ServerID: "srv_dyn", InstanceGeneration: 3, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	dyn := NewDynamicClient("https://aipmc.test", root)
	dyn.Token = "tok"
	dyn.HTTP = hc
	if _, err := dyn.Status(t.Context(), "prj"); err != nil {
		t.Fatal(err)
	}
	if gotServer != "srv_dyn" || gotGen != "3" {
		t.Fatalf("dynamic headers = %q / %q", gotServer, gotGen)
	}

	// Large gzip pushes and gateway invokes must carry the same pin (they
	// build requests manually and previously bypassed the server check).
	big := `{"v":"` + strings.Repeat("x", gzipRequestThreshold+1024) + `"}`
	resp, err := c.postJSON(t.Context(), "/push", []byte(big))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotServer != "srv_abc" || gotGen != "7" {
		t.Fatalf("gzip push headers = %q / %q", gotServer, gotGen)
	}
	resp, err = c.InvokeModel(t.Context(), "prj", "m", []byte(`{}`), "req-1", "codex")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotServer != "srv_abc" || gotGen != "7" {
		t.Fatalf("invoke headers = %q / %q", gotServer, gotGen)
	}
}

func TestWrapInstanceErrorFrom409(t *testing.T) {
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		writeJSONTest(w, map[string]any{"error": "instance_mismatch", "server_id": "srv_new", "instance_generation": 9})
	})}}
	_, err := c.Status(t.Context(), "prj")
	if err == nil {
		t.Fatal("expected 409")
	}
	cfg := Config{ServerID: "srv_old", InstanceGeneration: 2}
	wrapped := wrapInstanceError(cfg, err)
	var im *InstanceMismatchError
	if !errors.As(wrapped, &im) {
		t.Fatalf("wrapped = %v", wrapped)
	}
	if im.ExpectedServerID != "srv_old" || im.ExpectedGen != 2 || im.ActualServerID != "srv_new" || im.ActualGen != 9 {
		t.Fatalf("mismatch details = %+v", im)
	}
	if !errors.Is(wrapped, ErrRebindRequired) {
		t.Fatalf("instance mismatch must unwrap to ErrRebindRequired: %v", wrapped)
	}
	c.SetExpectedInstance("srv_old", 2)
	if viaClient := wrapInstanceAPIError(c, err); !errors.As(viaClient, &im) || im.ExpectedServerID != "srv_old" || im.ActualGen != 9 {
		t.Fatalf("wrapInstanceAPIError = %v", viaClient)
	}
}

func TestStatusInstanceMismatchSetsRebindFields(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFreshFakeServer()
	f.serverID = "srv_status"
	f.instanceGen = 1
	root, _ := bootstrapMaster(t, f, home, "statusinst")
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
	d, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	st, err := Status(context.Background(), d, root)
	if err != nil || st.RebindRequired || st.RemoteCheck != RemoteCheckOK {
		t.Fatalf("clean status: %+v %v", st, err)
	}
	f.mu.Lock()
	f.instanceGen = 2
	f.mu.Unlock()
	st, err = Status(context.Background(), d, root)
	if err != nil {
		t.Fatal(err)
	}
	if !st.RebindRequired || st.RemoteCheck != RemoteCheckRebindRequired ||
		!strings.Contains(st.RebindReason, "server instance changed") ||
		!strings.Contains(st.RebindHint, "aipmc sync bind --project-id prj_test --yes") {
		t.Fatalf("instance mismatch status: %+v", st)
	}
}

func TestWorkerStopsOnInstanceMismatch(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	hc := &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		writeJSONTest(w, map[string]any{"error": "instance_mismatch", "server_id": "srv_new", "instance_generation": 9})
	})}}
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = hc
	c.SetExpectedInstance("srv_old", 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 4)
	done := make(chan error, 1)
	go func() {
		done <- RunWorker(ctx, WorkerOptions{
			DB: d, ProjectID: "prj_test", Client: c,
			Interval: 5 * time.Millisecond, Pause: time.Millisecond,
			OnError: func(err error) { errCh <- err },
		})
	}()
	select {
	case err := <-errCh:
		var im *InstanceMismatchError
		if !errors.As(err, &im) || !errors.Is(err, ErrRebindRequired) {
			t.Fatalf("worker error = %T %v, want InstanceMismatchError/ErrRebindRequired", err, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not report instance mismatch")
	}
	// The worker must stop retrying until the user rebinds.
	select {
	case err := <-errCh:
		t.Fatalf("worker retried after instance mismatch: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunWorker returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop after cancel")
	}
}

func TestEnableSyncPinsAndVerifiesServerIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, path := newLocalDevice(t, home, "inst")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f := newFreshFakeServer()
	f.serverID = "srv_test"
	f.instanceGen = 1
	hc := &http.Client{Transport: handlerTransport{h: f}}
	opts := EnableOptions{DB: d, DBPath: path, ProjectRoot: root, ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc}
	if _, err := EnableSync(t.Context(), opts); err != nil {
		t.Fatalf("enable: %v", err)
	}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerID != "srv_test" || cfg.InstanceGeneration != 1 {
		t.Fatalf("identity not pinned: %+v", cfg)
	}
	// Re-running against the same instance is a no-op.
	res, err := EnableSync(t.Context(), opts)
	if err != nil || !res.AlreadyReady {
		t.Fatalf("re-enable same instance: %+v %v", res, err)
	}
	// A binding created before identity pinning (no server_id) adopts and
	// persists the identity on the next idempotent enable.
	legacyCfg := cfg
	legacyCfg.ServerID = ""
	legacyCfg.InstanceGeneration = 0
	if err := SaveConfig(root, legacyCfg); err != nil {
		t.Fatal(err)
	}
	if res, err := EnableSync(t.Context(), opts); err != nil || !res.AlreadyReady {
		t.Fatalf("legacy pin adoption: %+v %v", res, err)
	}
	if pinned, err := LoadConfig(root); err != nil || pinned.ServerID != "srv_test" || pinned.InstanceGeneration != 1 {
		t.Fatalf("legacy binding not re-pinned: %+v %v", pinned, err)
	}
	// Same URL now reports a different server_id -> must refuse.
	f.mu.Lock()
	f.serverID = "srv_other"
	f.mu.Unlock()
	if _, err := EnableSync(t.Context(), opts); !errors.As(err, new(*InstanceMismatchError)) {
		t.Fatalf("server_id change = %v, want InstanceMismatchError", err)
	}
	// Same server_id but a new instance_generation (restored/rotated) -> refuse.
	f.mu.Lock()
	f.serverID = "srv_test"
	f.instanceGen = 2
	f.mu.Unlock()
	if _, err := EnableSync(t.Context(), opts); !errors.As(err, new(*InstanceMismatchError)) {
		t.Fatalf("generation change = %v, want InstanceMismatchError", err)
	}
}

func TestEnableSyncRejectsOldBindingWhenServerHasNoBaseline(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, path := newLocalDevice(t, home, "oldbind")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	execT(t, d, "UPDATE _aipmc_sync_state SET cursor=5 WHERE id=1")
	f := newFreshFakeServer()
	hc := &http.Client{Transport: handlerTransport{h: f}}
	_, err = EnableSync(t.Context(), EnableOptions{DB: d, DBPath: path, ProjectRoot: root, ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc})
	if err == nil || !strings.Contains(err.Error(), "sync bind") {
		t.Fatalf("old binding enable = %v, want sync bind guidance", err)
	}
	if len(f.snapshots) != 0 {
		t.Fatalf("uploaded snapshot before precondition check: %d", len(f.snapshots))
	}
	cfg, _ := LoadConfig(root)
	if cfg.PendingEnable {
		t.Fatalf("pending enable left behind: %+v", cfg)
	}
}

func TestAbortPendingEnableAndOrphanCopyCleanup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, path := newLocalDevice(t, home, "abort")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	orphanID := "snap_0123456789abcdef"
	keepID := "snap_fedcba9876543210"
	orphanPath, err := enableCopyPath(root, orphanID)
	if err != nil {
		t.Fatal(err)
	}
	keepPath, err := enableCopyPath(root, keepID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{orphanPath, keepPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveConfig(root, Config{ServerURL: "https://aipmc.test", ProjectID: "prj_test", PendingEnable: true, PendingSnapshotID: keepID, PendingSnapshotSHA: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	// Normal disable is refused while a pending enable exists.
	if err := DisableSync(d, root); err == nil {
		t.Fatal("DisableSync accepted pending enable")
	}
	if err := AbortPendingEnable(d, root); err != nil {
		t.Fatalf("abort: %v", err)
	}
	cfg, _ := LoadConfig(root)
	if cfg.PendingEnable || cfg.PendingSnapshotID != "" || cfg.PendingSnapshotSHA != "" || cfg.Enabled {
		t.Fatalf("pending state not cleared: %+v", cfg)
	}
	if st, err := LocalStateOf(d); err != nil || st.Enabled {
		t.Fatalf("local capture not disabled: %+v %v", st, err)
	}
	for _, p := range []string{orphanPath, keepPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("pending snapshot copy not cleaned: %s (%v)", p, err)
		}
	}
	// Aborting again reports there is nothing to abort.
	if err := AbortPendingEnable(d, root); err == nil {
		t.Fatal("second abort should fail")
	}
}

func TestAbortLegacyPendingWithoutSHA(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, path := newLocalDevice(t, home, "abortlegacy")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := SaveConfig(root, Config{ServerURL: "https://aipmc.test", ProjectID: "prj_test", PendingEnable: true, PendingSnapshotID: "snap_legacy"}); err != nil {
		t.Fatal(err)
	}
	if err := DisableSync(d, root); err == nil {
		t.Fatal("DisableSync must refuse a pending enable (even legacy) and point to --abort-pending")
	}
	if err := AbortPendingEnable(d, root); err != nil {
		t.Fatalf("legacy abort: %v", err)
	}
	cfg, _ := LoadConfig(root)
	if cfg.PendingEnable || cfg.PendingSnapshotID != "" || cfg.PendingSnapshotSHA != "" || cfg.Enabled {
		t.Fatalf("legacy pending state not cleared: %+v", cfg)
	}
	if st, err := LocalStateOf(d); err != nil || st.Enabled {
		t.Fatalf("local capture not disabled: %+v %v", st, err)
	}
}

func TestAuditReportsLocalEnabledAndInstanceMismatch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFreshFakeServer()
	f.serverID = "srv_a"
	f.instanceGen = 1
	root, hc := bootstrapMaster(t, f, home, "auditinst")
	d, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = hc
	rep, err := Audit(t.Context(), d, c, cfg)
	if err != nil || !rep.Match || !rep.LocalEnabled {
		t.Fatalf("clean audit: %+v %v", rep, err)
	}
	// Disabled capture must not report match=true even if rows agree.
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1")
	rep, err = Audit(t.Context(), d, c, cfg)
	if err != nil || rep.Match || rep.LocalEnabled {
		t.Fatalf("disabled audit: %+v %v", rep, err)
	}
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1")
	// A pinned binding that now talks to another server instance must fail.
	cfg.ServerID = "srv_other"
	cfg.InstanceGeneration = 1
	if _, err := Audit(t.Context(), d, c, cfg); !errors.As(err, new(*InstanceMismatchError)) {
		t.Fatalf("instance mismatch audit = %v, want InstanceMismatchError", err)
	}
}
