package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

// setDaemonTestToken installs the sync token in the in-memory credential store
// (environment token overrides are not supported).
func setDaemonTestToken(t *testing.T, tok string) {
	t.Helper()
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{syncpkg.SyncTokenKey: tok}})
}

type reportCapture struct {
	mu      sync.Mutex
	reports []syncpkg.DeviceReport
	auth    []string
}

func (c *reportCapture) add(auth string, rep syncpkg.DeviceReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth = append(c.auth, auth)
	c.reports = append(c.reports, rep)
}

func newDaemonTestServer(t *testing.T, cap *reportCapture) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/device/v1/identity" {
			json.NewEncoder(w).Encode(map[string]any{
				"protocol_version": 1, "server_id": "srv_test", "instance_generation": 7,
			})
			return
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer tok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/report"):
			var rep syncpkg.DeviceReport
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &rep); err != nil {
				http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
				return
			}
			cap.add(auth, rep)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "received_at": "2026-12-29T15:00:00Z"})
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			io.Copy(io.Discard, r.Body)
			json.NewEncoder(w).Encode(map[string]any{
				"results": []any{}, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1,
			})
		case strings.HasSuffix(r.URL.Path, "/sync/pull"):
			json.NewEncoder(w).Encode(map[string]any{
				"changes": []any{}, "next_seq": 1, "has_more": false,
				"head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func setupDaemonProject(t *testing.T, home, serverURL string) string {
	t.Helper()
	root := filepath.Join(home, "proj")
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE _aipmc_sync_state SET enabled=1, remote=0, cursor=1, txn_id='' WHERE id=1`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		ServerURL: serverURL, ProjectID: "prj_test", DeviceID: "dev_daemon",
		BaselineSeq: 1, BaselineEpoch: 1, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: root, Name: "proj", ProjectID: "prj_test"}); err != nil {
		t.Fatal(err)
	}
	return root
}

func setupDaemonProjectAt(t *testing.T, root, projectID, serverURL string) Project {
	t.Helper()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE _aipmc_sync_state SET enabled=1, remote=0, cursor=1, txn_id='' WHERE id=1`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		ServerURL: serverURL, ProjectID: projectID, DeviceID: "dev_" + projectID,
		BaselineSeq: 1, BaselineEpoch: 1, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	return Project{
		Root: root, ProjectID: projectID, ServerURL: serverURL,
		DeviceID: "dev_" + projectID, BaselineEpoch: 1,
	}
}

func daemonPathProjectID(path string) string {
	const prefix = "/api/v1/projects/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	return rest
}

func TestDaemonOnceStaticTokenSkipsReportWithNotice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "static-admin-token")
	var reportHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/device/v1/identity" {
			json.NewEncoder(w).Encode(map[string]any{
				"protocol_version": 1, "server_id": "srv_test", "instance_generation": 7,
			})
			return
		}
		if r.Header.Get("Authorization") != "Bearer static-admin-token" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/report"):
			reportHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"device credential required"}`))
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			io.Copy(io.Discard, r.Body)
			json.NewEncoder(w).Encode(map[string]any{
				"results": []any{}, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1,
			})
		case strings.HasSuffix(r.URL.Path, "/sync/pull"):
			json.NewEncoder(w).Encode(map[string]any{
				"changes": []any{}, "next_seq": 1, "has_more": false,
				"head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupDaemonProject(t, home, srv.URL)

	var logMu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	if err := Run(context.Background(), Options{Once: true, Version: "test", Logf: logf}); err != nil {
		t.Fatalf("Run once with static token should not fail on advisory report: %v", err)
	}
	if reportHits.Load() == 0 {
		t.Fatal("expected a report attempt")
	}
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "report skipped") || !strings.Contains(joined, "device credential") {
		t.Fatalf("missing explicit static-token report notice in logs:\n%s", joined)
	}
}

func TestDaemonOnceSyncsAndReports(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")
	cap := &reportCapture{}
	srv := newDaemonTestServer(t, cap)
	defer srv.Close()
	root := setupDaemonProject(t, home, srv.URL)

	projects := DiscoverProjects()
	if len(projects) != 1 || projects[0].Root != root || projects[0].ProjectID != "prj_test" {
		t.Fatalf("DiscoverProjects = %+v", projects)
	}
	if err := Run(context.Background(), Options{Once: true, Version: "test-ver", Logf: t.Logf}); err != nil {
		t.Fatalf("Run once: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(cap.reports))
	}
	rep := cap.reports[0]
	if cap.auth[0] != "Bearer tok" {
		t.Fatalf("report auth = %q", cap.auth[0])
	}
	if rep.InstanceGeneration != 7 || rep.BaselineEpoch != 1 || rep.Cursor != 1 ||
		rep.OutboxCount != 0 || rep.ConflictCount != 0 || rep.ErrorClass != "" ||
		rep.ClientVersion != "test-ver" || rep.LastSuccessAt == "" {
		t.Fatalf("report payload = %+v", rep)
	}
	if _, err := time.Parse(time.RFC3339, rep.LastSuccessAt); err != nil {
		t.Fatalf("last_success_at not RFC3339: %q", rep.LastSuccessAt)
	}
}

func TestDaemonSkipsProjectWhenOwnerLockHeld(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")
	cap := &reportCapture{}
	srv := newDaemonTestServer(t, cap)
	defer srv.Close()
	root := setupDaemonProject(t, home, srv.URL)

	lock, err := pmdb.AcquireProcessLock(projectLockPath(root))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	err = Run(context.Background(), Options{Once: true, Logf: t.Logf})
	if err == nil || !strings.Contains(err.Error(), "lock") && !strings.Contains(err.Error(), "in use") {
		t.Fatalf("Run once with held project lock = %v, want lock error", err)
	}
	if len(cap.reports) != 0 {
		t.Fatalf("reports sent despite held lock: %+v", cap.reports)
	}
}

func TestDaemonContinuousReportsAndStops(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")
	cap := &reportCapture{}
	srv := newDaemonTestServer(t, cap)
	defer srv.Close()
	root := setupDaemonProject(t, home, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			ScanInterval:   20 * time.Millisecond,
			ReportInterval: 40 * time.Millisecond,
			ReviewInterval: -1, // disable session pipeline in this test
			Version:        "cont-ver",
			Logf:           t.Logf,
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		cap.mu.Lock()
		n := len(cap.reports)
		cap.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("no report received in continuous mode")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run continuous returned: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after cancel")
	}
	// Locks are released on stop so a new owner can take over.
	plock, err := pmdb.AcquireProcessLock(projectLockPath(root))
	if err != nil {
		t.Fatalf("project lock still held after stop: %v", err)
	}
	plock.Release()
	glock, err := pmdb.AcquireProcessLock(filepath.Join(home, ".aipmc", "daemon.lock"))
	if err != nil {
		t.Fatalf("global daemon lock still held after stop: %v", err)
	}
	glock.Release()
}

// A daemon stop must cancel an in-flight heartbeat instead of waiting for the
// report HTTP timeout. A stalled server must not hold shutdown for seconds.
func TestDaemonStopCancelsInFlightReport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")

	reportStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseServer()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/device/v1/identity" {
			json.NewEncoder(w).Encode(map[string]any{
				"protocol_version": 1, "server_id": "srv_test", "instance_generation": 7,
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/sync/report") {
			select {
			case reportStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				return
			case <-release:
				return
			case <-time.After(3 * time.Second):
				return
			}
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			io.Copy(io.Discard, r.Body)
			json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1})
		case strings.HasSuffix(r.URL.Path, "/sync/pull"):
			json.NewEncoder(w).Encode(map[string]any{"changes": []any{}, "next_seq": 1, "has_more": false, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupDaemonProject(t, home, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			ScanInterval:   20 * time.Millisecond,
			ReportInterval: time.Hour,
			ReviewInterval: -1,
			Version:        "stop-ver",
			Logf:           t.Logf,
		})
	}()
	select {
	case <-reportStarted:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("daemon did not start a report")
	}
	cancel()
	select {
	case err := <-done:
		releaseServer()
		if err != nil {
			t.Fatalf("Run after cancel: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		releaseServer()
		<-done
		t.Fatal("daemon stop waited for the in-flight heartbeat")
	}
}

// A long-lived daemon must run independent sync/report loops for every
// discovered project without mixing heartbeats or project ownership.
func TestDaemonContinuousMultipleProjectsReportIndependently(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")

	var mu sync.Mutex
	reports := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/device/v1/identity" {
			json.NewEncoder(w).Encode(map[string]any{
				"protocol_version": 1, "server_id": "srv_test", "instance_generation": 7,
			})
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		projectID := daemonPathProjectID(r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/report"):
			io.Copy(io.Discard, r.Body)
			mu.Lock()
			reports[projectID]++
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "received_at": "2026-12-29T15:00:00Z"})
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			io.Copy(io.Discard, r.Body)
			json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1})
		case strings.HasSuffix(r.URL.Path, "/sync/pull"):
			json.NewEncoder(w).Encode(map[string]any{"changes": []any{}, "next_seq": 1, "has_more": false, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pA := setupDaemonProjectAt(t, filepath.Join(home, "projA"), "prj_a", srv.URL)
	pB := setupDaemonProjectAt(t, filepath.Join(home, "projB"), "prj_b", srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			Discover:       func() []Project { return []Project{pA, pB} },
			ScanInterval:   20 * time.Millisecond,
			ReportInterval: 30 * time.Millisecond,
			ReviewInterval: -1,
			Version:        "multi-ver",
			Logf:           t.Logf,
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		a, b := reports["prj_a"], reports["prj_b"]
		mu.Unlock()
		if a >= 2 && b >= 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("multi-project reports = a:%d b:%d, want >=2 each", a, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run multi-project after cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("multi-project daemon did not stop")
	}
	for _, p := range []Project{pA, pB} {
		lock, err := pmdb.AcquireProcessLock(projectLockPath(p.Root))
		if err != nil {
			t.Fatalf("project lock %s still held: %v", p.Root, err)
		}
		lock.Release()
	}
}

// A long-lived runner must pick up a rebind/config epoch change and refresh
// the server instance generation instead of reporting stale values forever.
func TestDaemonRefreshesConfigAndInstanceGeneration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")

	var generation atomic.Int64
	generation.Store(7)
	var mu sync.Mutex
	latest := map[string]syncpkg.DeviceReport{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/device/v1/identity" {
			json.NewEncoder(w).Encode(map[string]any{
				"protocol_version": 1, "server_id": "srv_test", "instance_generation": generation.Load(),
			})
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/report"):
			var rep syncpkg.DeviceReport
			if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			latest[daemonPathProjectID(r.URL.Path)] = rep
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "received_at": "2026-12-31T15:00:00Z"})
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			io.Copy(io.Discard, r.Body)
			json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 2})
		case strings.HasSuffix(r.URL.Path, "/sync/pull"):
			json.NewEncoder(w).Encode(map[string]any{"changes": []any{}, "next_seq": 1, "has_more": false, "head_seq": 1, "baseline_seq": 1, "baseline_epoch": 2})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	root := setupDaemonProject(t, home, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			ScanInterval:   20 * time.Millisecond,
			ReportInterval: 20 * time.Millisecond,
			ReviewInterval: -1,
			Version:        "refresh-ver",
			Logf:           t.Logf,
		})
	}()

	waitReport := func(epoch int64, gen int64) bool {
		deadline := time.Now().Add(3 * time.Second)
		for {
			mu.Lock()
			rep, ok := latest["prj_test"]
			mu.Unlock()
			if ok && rep.BaselineEpoch == epoch && rep.InstanceGeneration == gen {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !waitReport(1, 7) {
		cancel()
		<-done
		t.Fatal("initial report did not contain epoch=1 generation=7")
	}

	cfg, err := syncpkg.LoadConfig(root)
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	cfg.BaselineEpoch = 2
	if err := syncpkg.SaveConfig(root, cfg); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	generation.Store(8)
	if !waitReport(2, 8) {
		cancel()
		<-done
		mu.Lock()
		rep := latest["prj_test"]
		mu.Unlock()
		t.Fatalf("runner did not refresh config/generation, last report=%+v", rep)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop")
	}
}

func TestDaemonGlobalSingletonLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setDaemonTestToken(t, "tok")
	cap := &reportCapture{}
	srv := newDaemonTestServer(t, cap)
	defer srv.Close()
	setupDaemonProject(t, home, srv.URL)

	// Hold the global daemon lock directly.
	lock, err := pmdb.AcquireProcessLock(filepath.Join(home, ".aipmc", "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	err = Run(context.Background(), Options{Once: true, Logf: t.Logf})
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("Run with held global lock = %v, want already running", err)
	}
}

var _ = sql.ErrNoRows
var _ = os.ErrNotExist
