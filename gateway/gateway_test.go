package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pmdb "aipmc/db"
	"aipmc/web"
)

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_LOG", "off")
	return home
}

func mustMkdir(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestListProjectsMarksCurrentAndRunning: 列表来自 projects.json，current 由
// selfPath 判定，running 由健康探测返回的 path 是否匹配判定。
func TestListProjectsMarksCurrentAndRunning(t *testing.T) {
	isolateHome(t)
	home := t.TempDir()
	projA := filepath.Join(home, "projA")
	projB := filepath.Join(home, "projB")
	mustMkdir(t, projA, projB)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: projA, Name: "projA", WebPort: 9001, LastOpenedAt: "2026-12-15T02:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: projB, Name: "projB", WebPort: 9002, LastOpenedAt: "2026-12-15T01:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	health := func(port int) string {
		if port == 9002 {
			return projB
		}
		return ""
	}
	list := ListProjects(projA, health)
	if len(list) != 2 {
		t.Fatalf("got %d projects, want 2", len(list))
	}
	var gotA, gotB ProjectInfo
	for _, p := range list {
		switch p.Path {
		case projA:
			gotA = p
		case projB:
			gotB = p
		}
	}
	if !gotA.Current || !gotA.Running {
		t.Fatalf("projA current/running = %v/%v, want true/true", gotA.Current, gotA.Running)
	}
	if gotB.Current || !gotB.Running {
		t.Fatalf("projB current/running = %v/%v, want false/true", gotB.Current, gotB.Running)
	}
	if list[0].Path != projA {
		t.Fatalf("current project should sort first, got %s", list[0].Path)
	}
}

// TestListProjectsIncludesUnregisteredSelf: 即使当前项目尚未写入注册表，
// 列表也必须包含当前上下文，避免 Web 下拉框为空。
func TestListProjectsIncludesUnregisteredSelf(t *testing.T) {
	isolateHome(t)
	self := filepath.Join(t.TempDir(), "self")
	mustMkdir(t, self)
	list := ListProjects(self, func(int) string { return "" })
	if len(list) != 1 || list[0].Path != self || !list[0].Current || !list[0].Running {
		t.Fatalf("list = %+v, want single current+running self entry", list)
	}
}

// TestHandlerRoutesLocalProxyAndRejectsUnregistered 锁定请求路由：
// 无 header / header=自身 → 本地；header=其他已注册项目 → 代理到该项目的 worker；
// header=未注册路径 → 403，绝不落到本地或任意地址。
func TestHandlerRoutesLocalProxyAndRejectsUnregistered(t *testing.T) {
	home := isolateHome(t)
	selfDir := filepath.Join(home, "self")
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, selfDir, otherDir)

	var workerHits atomic.Int32
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"worker":           true,
			"gotProjectHeader": r.Header.Get("X-AIPM-Project"),
			"path":             r.URL.Path,
			"query":            r.URL.RawQuery,
		})
	}))
	defer worker.Close()
	workerPort := serverPort(t, worker.URL)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: workerPort, LastOpenedAt: "2026-12-15T01:00:00Z"}); err != nil {
		t.Fatal(err)
	}

	var localHits atomic.Int32
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"local": true, "path": r.URL.Path})
	})
	cfg := ManagerConfig{
		SelfPath: selfDir,
		Health: func(port int) string {
			if port == workerPort {
				return otherDir
			}
			return ""
		},
		PortFree:  func(int) bool { return false },
		Spawn:     func(string, int) (io.Closer, error) { return nil, fmt.Errorf("must not spawn") },
		WaitReady: 200 * time.Millisecond,
	}
	m := NewManager(cfg)
	defer m.Close()
	h := NewHandler(selfDir, local, m)

	// 无 header → 本地
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/pmai/web/tasks", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"local":true`) {
		t.Fatalf("no-header route: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// header = 自身 → 本地
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/pmai/web/tasks", nil)
	req.Header.Set("X-AIPM-Project", selfDir)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"local":true`) {
		t.Fatalf("self-header route: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if localHits.Load() != 2 {
		t.Fatalf("local hits = %d, want 2", localHits.Load())
	}

	// header = 其他项目 → 代理
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/pmai/web/tasks?status=todo", nil)
	req.Header.Set("X-AIPM-Project", otherDir)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"worker":true`) {
		t.Fatalf("other-header route: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"path":"/pmai/web/tasks"`) || !strings.Contains(rec.Body.String(), `"query":"status=todo"`) {
		t.Fatalf("proxy lost path/query: %s", rec.Body.String())
	}
	if workerHits.Load() != 1 {
		t.Fatalf("worker hits = %d, want 1", workerHits.Load())
	}

	// header = 未注册项目 → 403
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/pmai/web/tasks", nil)
	req.Header.Set("X-AIPM-Project", filepath.Join(home, "evil"))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unregistered project code = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// /pmai/projects 由网关自己返回，不转发
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/pmai/projects", nil)
	req.Header.Set("X-AIPM-Project", otherDir)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/pmai/projects code = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Current  string        `json:"current"`
		Projects []ProjectInfo `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode projects: %v (%s)", err, rec.Body.String())
	}
	if payload.Current != selfDir {
		t.Fatalf("current = %q, want %q", payload.Current, selfDir)
	}
	if len(payload.Projects) != 2 {
		t.Fatalf("projects = %+v, want self + other", payload.Projects)
	}
	if workerHits.Load() != 1 {
		t.Fatalf("/pmai/projects must not be proxied, worker hits=%d", workerHits.Load())
	}
}

// TestHandlerRewritesHostForWorkerPolicy reproduces the multi-project serve
// path: the browser reaches the gateway on one port, while the worker rejects
// a Host header whose port differs from its own listen port. The reverse proxy
// must target the worker's own authority so the worker's Host policy accepts it.
func TestHandlerRewritesHostForWorkerPolicy(t *testing.T) {
	home := isolateHome(t)
	selfDir := filepath.Join(home, "self")
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, selfDir, otherDir)

	worker := httptest.NewUnstartedServer(nil)
	workerPort := worker.Listener.Addr().(*net.TCPAddr).Port
	policy := web.LocalHostPolicy{BindHost: "127.0.0.1", BindPort: workerPort}
	worker.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !policy.AllowsRequest(r) {
			http.Error(w, "forbidden: host or origin not allowed", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok")
	})
	worker.Start()
	defer worker.Close()

	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: workerPort}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{
		SelfPath: selfDir,
		Health: func(port int) string {
			if port == workerPort {
				return otherDir
			}
			return ""
		},
		PortFree:  func(int) bool { return false },
		Spawn:     func(string, int) (io.Closer, error) { return nil, fmt.Errorf("must not spawn") },
		WaitReady: 100 * time.Millisecond,
	})
	defer m.Close()
	h := NewHandler(selfDir, http.NotFoundHandler(), m)
	gatewayServer := httptest.NewServer(h)
	defer gatewayServer.Close()

	req, err := http.NewRequest(http.MethodGet, gatewayServer.URL+"/pmai/web/tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(ProjectHeader, otherDir)
	resp, err := gatewayServer.Client().Do(req)
	if err != nil {
		t.Fatalf("gateway request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("worker rejected proxied request: status=%d body=%s", resp.StatusCode, body)
	}
}

// TestManagerEnsureReusesRunningServe: 已手动启动的 serve 注册在 projects.json 中时，
// 直接复用其端口，不重复拉起 worker。
func TestManagerEnsureReusesRunningServe(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	port := freePort(t)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: port}); err != nil {
		t.Fatal(err)
	}
	var spawned atomic.Int32
	m := NewManager(ManagerConfig{
		SelfPath: filepath.Join(home, "self"),
		Health: func(p int) string {
			if p == port {
				return otherDir
			}
			return ""
		},
		PortFree: func(int) bool { return true },
		Spawn: func(string, int) (io.Closer, error) {
			spawned.Add(1)
			return closerFunc(func() error { return nil }), nil
		},
		WaitReady: 200 * time.Millisecond,
	})
	defer m.Close()
	got, err := m.Ensure(otherDir)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got != port {
		t.Fatalf("Ensure port = %d, want %d", got, port)
	}
	if spawned.Load() != 0 {
		t.Fatalf("reused serve should not spawn, spawned=%d", spawned.Load())
	}
}

// TestManagerEnsureSpawnsWorkerOnceAndWaitsHealth: 未运行时自动拉起 worker，
// 等待其 /health 上报同一项目路径；重复 Ensure 不重复拉起。
func TestManagerEnsureSpawnsWorkerOnceAndWaitsHealth(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	wantPort := freePort(t)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: wantPort}); err != nil {
		t.Fatal(err)
	}
	var spawnCalls atomic.Int32
	var spawnedPath string
	var spawnPort int
	var mu sync.Mutex
	m := NewManager(ManagerConfig{
		SelfPath: filepath.Join(home, "self"),
		Health:   ProbeHealth,
		PortFree: PortFree,
		Spawn: func(path string, port int) (io.Closer, error) {
			spawnCalls.Add(1)
			mu.Lock()
			spawnedPath, spawnPort = path, port
			mu.Unlock()
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				return nil, err
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Delay health slightly to exercise wait loop.
				time.Sleep(40 * time.Millisecond)
				json.NewEncoder(w).Encode(map[string]any{"status": "ok", "project": "other", "path": path})
			})}
			go srv.Serve(ln)
			return closerFunc(func() error { return srv.Close() }), nil
		},
		WaitReady: 2 * time.Second,
	})
	defer m.Close()
	got, err := m.Ensure(otherDir)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got != wantPort {
		t.Fatalf("Ensure port = %d, want %d", got, wantPort)
	}
	mu.Lock()
	if spawnedPath != otherDir || spawnPort != wantPort {
		t.Fatalf("spawn args = (%s,%d), want (%s,%d)", spawnedPath, spawnPort, otherDir, wantPort)
	}
	mu.Unlock()
	if spawnCalls.Load() != 1 {
		t.Fatalf("spawn calls = %d, want 1", spawnCalls.Load())
	}
	// 再次 Ensure 应复用正在运行的健康 worker。
	got2, err := m.Ensure(otherDir)
	if err != nil || got2 != wantPort {
		t.Fatalf("second Ensure = (%d,%v), want (%d,nil)", got2, err, wantPort)
	}
	if spawnCalls.Load() != 1 {
		t.Fatalf("spawn calls after second Ensure = %d, want 1", spawnCalls.Load())
	}
}

// TestManagerEnsureRejectsUnregisteredAndSpawnFailure: 未注册项目不能触发拉起；
// spawn 失败或 worker 起不来时返回错误且不留下假状态。
func TestManagerEnsureRejectsUnregisteredAndSpawnFailure(t *testing.T) {
	home := isolateHome(t)
	isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	m := NewManager(ManagerConfig{
		SelfPath:  filepath.Join(home, "self"),
		Health:    func(int) string { return "" },
		PortFree:  func(int) bool { return true },
		Spawn:     func(string, int) (io.Closer, error) { return nil, fmt.Errorf("boom") },
		WaitReady: 100 * time.Millisecond,
	})
	defer m.Close()
	if _, err := m.Ensure(otherDir); err == nil {
		t.Fatal("Ensure(unregistered) should error")
	}
	// 注册后 spawn 失败也要报错
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: freePort(t)}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(otherDir); err == nil {
		t.Fatal("Ensure(spawn failure) should error")
	}
	// worker 起不来（health 永不匹配）应在 WaitReady 后报错
	m2 := NewManager(ManagerConfig{
		SelfPath:  filepath.Join(home, "self"),
		Health:    func(int) string { return "" },
		PortFree:  func(int) bool { return true },
		Spawn:     func(string, int) (io.Closer, error) { return closerFunc(func() error { return nil }), nil },
		WaitReady: 120 * time.Millisecond,
	})
	defer m2.Close()
	if _, err := m2.Ensure(otherDir); err == nil {
		t.Fatal("Ensure(worker never healthy) should error")
	}
}

// TestHandlerStreamsSSEImmediately 锁定 FlushInterval=-1：Chat 流式响应不能被
// ReverseProxy 缓冲到请求结束才吐出。
func TestHandlerStreamsSSEImmediately(t *testing.T) {
	home := isolateHome(t)
	selfDir := filepath.Join(home, "self")
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, selfDir, otherDir)

	release := make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: token\ndata: {\"content\":\"he\"}\n\n")
		if fl != nil {
			fl.Flush()
		}
		<-release
		fmt.Fprint(w, "event: done\ndata: {}\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer func() {
		close(release)
		worker.Close()
	}()
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: serverPort(t, worker.URL)}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{
		SelfPath:  selfDir,
		Health:    func(int) string { return "" },
		PortFree:  func(int) bool { return false },
		Spawn:     func(string, int) (io.Closer, error) { return nil, fmt.Errorf("no") },
		WaitReady: 100 * time.Millisecond,
	})
	// health 需匹配 otherDir 才复用；这里直接用 handler 的 Health 配置。
	m.cfg.Health = func(port int) string { return otherDir }
	h := NewHandler(selfDir, http.NotFoundHandler(), m)

	ts := httptest.NewServer(h)
	defer ts.Close()
	req, _ := http.NewRequest("GET", ts.URL+"/pmai/chat/send/stream", nil)
	req.Header.Set("X-AIPM-Project", otherDir)
	req.Header.Set("Accept", "text/event-stream")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()
	lineCh := make(chan string, 1)
	go func() {
		br := bufio.NewReader(resp.Body)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(line, "event:") {
				lineCh <- strings.TrimSpace(line)
				return
			}
		}
	}()
	select {
	case line := <-lineCh:
		if line != "event: token" {
			t.Fatalf("first SSE event = %q, want event: token", line)
		}
	case <-time.After(800 * time.Millisecond):
		t.Fatal("first SSE event was buffered until response completion")
	}
}

func serverPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestManagerEnsureSkipsOccupiedRegisteredPort: 注册表里的端口被其他进程占用时，
// 自动顺延到下一个空闲端口并回写注册表。
func TestManagerEnsureSkipsOccupiedRegisteredPort(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	occupied := freePort(t)
	blocker, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", occupied))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: occupied}); err != nil {
		t.Fatal(err)
	}
	var spawnedPort int
	m := NewManager(ManagerConfig{
		SelfPath:  filepath.Join(home, "self"),
		Health:    ProbeHealth,
		PortFree:  func(port int) bool { return port != occupied },
		WaitReady: 2 * time.Second,
		Spawn: func(path string, port int) (io.Closer, error) {
			spawnedPort = port
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				return nil, err
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{"status": "ok", "path": path})
			})}
			go srv.Serve(ln)
			return closerFunc(func() error { return srv.Close() }), nil
		},
	})
	defer m.Close()
	got, err := m.Ensure(otherDir)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got != occupied+1 || spawnedPort != occupied+1 {
		t.Fatalf("chosen port = %d (spawned %d), want %d", got, spawnedPort, occupied+1)
	}
	entry, ok := pmdb.LoadProjects()[otherDir]
	if !ok || entry.WebPort != got {
		t.Fatalf("registry entry = %+v (ok=%v), want web_port=%d", entry, ok, got)
	}
}

func TestWorkerEnvDropsProjectHomeOverrides(t *testing.T) {
	env := workerEnv([]string{
		"PATH=/bin",
		"PMAI_HOME=/proj/.pmai",
		"HOME=/h",
		"AIPMC_MASTER_PASSWORD=secret",
		"AIPMC_MASTER_PASSWORD_FD=3",
		"AIPMC_SYNC_TOKEN=sync-secret",
		"AI_API_KEY=ai-secret",
		"ANTHROPIC_API_KEY=prov-secret",
	})
	joined := strings.Join(env, "\n")
	for _, dropped := range []string{
		"PMAI_HOME=",
		"AIPMC_MASTER_PASSWORD=", "AIPMC_MASTER_PASSWORD_FD=", "AIPMC_SYNC_TOKEN=", "AI_API_KEY=", "ANTHROPIC_API_KEY=",
	} {
		if strings.Contains(joined, dropped) {
			t.Fatalf("%s should be dropped from worker env: %v", dropped, env)
		}
	}
	for _, kept := range []string{"PATH=/bin", "HOME=/h"} {
		if !strings.Contains(joined, kept) {
			t.Fatalf("%s should be inherited by worker env: %v", kept, env)
		}
	}
}

// TestSpawnServePassesMasterPasswordViaFD verifies the full SpawnServe wiring:
// the fake worker receives the password on fd 3 (AIPMC_MASTER_PASSWORD_FD=3)
// while the env contains no plaintext master password.
func TestSpawnServePassesMasterPasswordViaFD(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake worker is Unix-only")
	}
	home := isolateHome(t)
	projectDir := filepath.Join(home, "proj")
	mustMkdir(t, projectDir)
	probe := filepath.Join(home, "worker-probe.txt")
	t.Setenv("WORKER_PROBE_OUT", probe)

	script := filepath.Join(home, "fake-worker.sh")
	body := "#!/bin/sh\n" +
		"pw=$(cat <&3 2>/dev/null || true)\n" +
		"{\n" +
		"  printf 'fd=%s\\n' \"$AIPMC_MASTER_PASSWORD_FD\"\n" +
		"  printf 'env_pw=%s\\n' \"$AIPMC_MASTER_PASSWORD\"\n" +
		"  printf 'pw=%s\\n' \"$pw\"\n" +
		"} > \"$WORKER_PROBE_OUT\"\n" +
		"exit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	prevExec := workerExecutable
	workerExecutable = func() (string, error) { return script, nil }
	t.Cleanup(func() { workerExecutable = prevExec })
	prevStore := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })
	cs := &pmdb.CredentialStore{Keys: map[string]string{"k": "v"}}
	cs.UnlockSession([]byte("master-pw"))
	pmdb.SetCredentialStore(cs)

	closer, err := SpawnServe(projectDir, freePort(t))
	if err != nil {
		t.Fatalf("SpawnServe: %v", err)
	}
	defer closer.Close()
	// Shell startup under parallel package tests can take a couple of seconds;
	// keep generous headroom so this wiring test does not flake.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake worker did not write probe")
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{"fd=3", "env_pw=\n", "pw=master-pw"} {
		if !strings.Contains(got, want) {
			t.Fatalf("worker probe = %q, want %q", got, want)
		}
	}
}

// TestPrepareWorkerCredentialsPassesPasswordViaFD: gateway workers inherit
// sensitive env stripped, so the parent's unlocked master password must be
// forwarded over the pipe fd that main.go's worker startup reads.
func TestPrepareWorkerCredentialsPassesPasswordViaFD(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ExtraFiles is not supported on Windows; fallback is env-based")
	}
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	cs := &pmdb.CredentialStore{Keys: map[string]string{"k": "v"}, Profile: "work"}
	cs.UnlockSession([]byte("master-pw"))
	pmdb.SetCredentialStore(cs)

	env, files, cleanup := prepareWorkerCredentials([]string{"PATH=/bin"})
	defer cleanup()
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "AIPMC_MASTER_PASSWORD_FD=3") {
		t.Fatalf("worker env missing AIPMC_MASTER_PASSWORD_FD=3: %v", env)
	}
	if !strings.Contains(joined, "AIPMC_CREDENTIALS_PROFILE=work") {
		t.Fatalf("worker env missing unlocked profile: %v", env)
	}
	if strings.Contains(joined, "AIPMC_MASTER_PASSWORD=") || strings.Contains(joined, "master-pw") {
		t.Fatalf("master password leaked into worker env: %v", env)
	}
	if len(files) != 1 {
		t.Fatalf("extra files = %d, want 1 fd-3 pipe", len(files))
	}
	got, err := io.ReadAll(files[0])
	if err != nil {
		t.Fatalf("read password pipe: %v", err)
	}
	if string(got) != "master-pw" {
		t.Fatalf("password pipe = %q, want master-pw", got)
	}

	// No unlocked credential store -> nothing to forward, no extra fd.
	pmdb.SetCredentialStore(nil)
	env, files, cleanup = prepareWorkerCredentials([]string{"PATH=/bin"})
	defer cleanup()
	if len(files) != 0 || strings.Contains(strings.Join(env, "\n"), "AIPMC_MASTER_PASSWORD") {
		t.Fatalf("locked client should not forward credentials: env=%v files=%d", env, len(files))
	}
}

type trackingCloser struct {
	closes atomic.Int32
}

func (c *trackingCloser) Close() error {
	c.closes.Add(1)
	return nil
}

type exitingCloser struct {
	done   chan struct{}
	closes atomic.Int32
}

func (c *exitingCloser) Close() error {
	c.closes.Add(1)
	return nil
}

func (c *exitingCloser) Done() <-chan struct{} {
	return c.done
}

// TestHandlerDecodesEncodedProjectHeader: 非 ASCII 路径不能直接进 HTTP header
// （浏览器 Headers 仅接受 ByteString），前端用 enc:+encodeURIComponent 编码，
// 网关解码后再按注册表校验路由。
func TestHandlerDecodesEncodedProjectHeader(t *testing.T) {
	home := isolateHome(t)
	selfDir := filepath.Join(home, "主项目")
	otherDir := filepath.Join(home, "加密软件", "项目")
	mustMkdir(t, selfDir, otherDir)

	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"worker": true})
	}))
	defer worker.Close()
	workerPort := serverPort(t, worker.URL)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "项目", WebPort: workerPort}); err != nil {
		t.Fatal(err)
	}
	var localHits atomic.Int32
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"local": true})
	})
	m := NewManager(ManagerConfig{
		SelfPath: selfDir,
		Health: func(port int) string {
			if port == workerPort {
				return otherDir
			}
			return ""
		},
		PortFree:  func(int) bool { return false },
		Spawn:     func(string, int) (io.Closer, error) { return nil, fmt.Errorf("no spawn") },
		WaitReady: 100 * time.Millisecond,
	})
	defer m.Close()
	h := NewHandler(selfDir, local, m)

	// 编码后的非 ASCII 其他项目 → 代理
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/pmai/web/ideas", nil)
	req.Header.Set(ProjectHeader, "enc:"+url.PathEscape(otherDir))
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"worker":true`) {
		t.Fatalf("encoded other header: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 编码后的非 ASCII 自身项目 → 本地
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/pmai/web/ideas", nil)
	req.Header.Set(ProjectHeader, "enc:"+url.PathEscape(selfDir))
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"local":true`) {
		t.Fatalf("encoded self header: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if localHits.Load() != 1 {
		t.Fatalf("local hits = %d, want 1", localHits.Load())
	}
	// 非法 enc: 编码不能命中注册项目 → 403
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/pmai/web/ideas", nil)
	req.Header.Set(ProjectHeader, "enc:%ZZ")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("malformed encoded header code=%d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}

// TestManagerEnsureRetriesTransientHealthFailure: worker 健康检查偶发失败不应
// 立即判死并强杀，重试后恢复正常时继续复用同一 worker。
func TestManagerEnsureRetriesTransientHealthFailure(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	wantPort := freePort(t)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: wantPort}); err != nil {
		t.Fatal(err)
	}
	var failNext atomic.Int32
	var ready atomic.Bool
	health := func(port int) string {
		if port != wantPort || !ready.Load() {
			return ""
		}
		if failNext.Load() > 0 {
			failNext.Add(-1)
			return ""
		}
		return otherDir
	}
	var spawnCalls atomic.Int32
	closer := &trackingCloser{}
	m := NewManager(ManagerConfig{
		SelfPath: filepath.Join(home, "self"),
		Health:   health,
		PortFree: func(port int) bool { return port == wantPort },
		Spawn: func(string, int) (io.Closer, error) {
			spawnCalls.Add(1)
			ready.Store(true)
			return closer, nil
		},
		WaitReady: 500 * time.Millisecond,
	})
	defer m.Close()
	if port, err := m.Ensure(otherDir); err != nil || port != wantPort {
		t.Fatalf("initial Ensure = (%d,%v), want (%d,nil)", port, err, wantPort)
	}
	failNext.Store(1) // 一次短暂失败
	if port, err := m.Ensure(otherDir); err != nil || port != wantPort {
		t.Fatalf("Ensure after transient failure = (%d,%v), want (%d,nil)", port, err, wantPort)
	}
	if spawnCalls.Load() != 1 {
		t.Fatalf("transient failure must not respawn, spawn calls=%d", spawnCalls.Load())
	}
	if closer.closes.Load() != 0 {
		t.Fatalf("transient failure must not close worker, closes=%d", closer.closes.Load())
	}
}

// TestManagerEnsureReclaimsUnhealthyWorkerAndReleasesPort: 连续失败后回收 worker，
// 同时释放预留端口，使同一端口可被新 worker 重新分配。
func TestManagerEnsureReclaimsUnhealthyWorkerAndReleasesPort(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	wantPort := freePort(t)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: wantPort}); err != nil {
		t.Fatal(err)
	}
	var failNext atomic.Int32
	var ready atomic.Bool
	health := func(port int) string {
		if port != wantPort || !ready.Load() {
			return ""
		}
		if failNext.Load() > 0 {
			failNext.Add(-1)
			return ""
		}
		return otherDir
	}
	var spawnCalls atomic.Int32
	first := &trackingCloser{}
	second := &trackingCloser{}
	m := NewManager(ManagerConfig{
		SelfPath: filepath.Join(home, "self"),
		Health:   health,
		PortFree: func(port int) bool { return port == wantPort },
		Spawn: func(string, int) (io.Closer, error) {
			n := spawnCalls.Add(1)
			if n == 1 {
				ready.Store(true)
				return first, nil
			}
			failNext.Store(0) // 新 worker 就绪
			return second, nil
		},
		WaitReady: 500 * time.Millisecond,
	})
	defer m.Close()
	if port, err := m.Ensure(otherDir); err != nil || port != wantPort {
		t.Fatalf("initial Ensure = (%d,%v), want (%d,nil)", port, err, wantPort)
	}
	failNext.Store(1000) // 持续健康检查失败
	port, err := m.Ensure(otherDir)
	if err != nil || port != wantPort {
		t.Fatalf("Ensure after persistent failure = (%d,%v), want (%d,nil)", port, err, wantPort)
	}
	if spawnCalls.Load() != 2 {
		t.Fatalf("spawn calls = %d, want 2", spawnCalls.Load())
	}
	if first.closes.Load() != 1 {
		t.Fatalf("unhealthy worker closes = %d, want 1", first.closes.Load())
	}
}

// TestManagerEnsureReclaimsExitedWorkerImmediately: 进程已退出（Done 关闭）时
// 不等健康检查重试，直接回收并重启。
func TestManagerEnsureReclaimsExitedWorkerImmediately(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	wantPort := freePort(t)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: wantPort}); err != nil {
		t.Fatal(err)
	}
	var healthy atomic.Bool
	health := func(port int) string {
		if port == wantPort && healthy.Load() {
			return otherDir
		}
		return ""
	}
	var spawnCalls atomic.Int32
	first := &exitingCloser{done: make(chan struct{})}
	second := &exitingCloser{done: make(chan struct{})}
	m := NewManager(ManagerConfig{
		SelfPath: filepath.Join(home, "self"),
		Health:   health,
		PortFree: func(port int) bool { return port == wantPort },
		Spawn: func(string, int) (io.Closer, error) {
			healthy.Store(true)
			if spawnCalls.Add(1) == 1 {
				return first, nil
			}
			return second, nil
		},
		WaitReady: 500 * time.Millisecond,
	})
	defer m.Close()
	if _, err := m.Ensure(otherDir); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}
	healthy.Store(false)
	close(first.done) // 模拟 worker 进程退出
	port, err := m.Ensure(otherDir)
	if err != nil || port != wantPort {
		t.Fatalf("Ensure after worker exit = (%d,%v), want (%d,nil)", port, err, wantPort)
	}
	if spawnCalls.Load() != 2 {
		t.Fatalf("spawn calls = %d, want 2", spawnCalls.Load())
	}
	if first.closes.Load() != 1 {
		t.Fatalf("exited worker closes = %d, want 1", first.closes.Load())
	}
}

// TestManagerEnsureSpawnFailureLeavesRegistryUnchanged: 启动 worker 失败时
// projects.json 里的既有端口不能被提前改掉。
func TestManagerEnsureSpawnFailureLeavesRegistryUnchanged(t *testing.T) {
	home := isolateHome(t)
	otherDir := filepath.Join(home, "other")
	mustMkdir(t, otherDir)
	occupied := freePort(t)
	if err := pmdb.SaveProject(pmdb.ProjectEntry{Path: otherDir, Name: "other", WebPort: occupied}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{
		SelfPath:  filepath.Join(home, "self"),
		Health:    func(int) string { return "" },
		PortFree:  func(port int) bool { return port != occupied },
		Spawn:     func(string, int) (io.Closer, error) { return nil, fmt.Errorf("spawn failed") },
		WaitReady: 100 * time.Millisecond,
	})
	defer m.Close()
	if _, err := m.Ensure(otherDir); err == nil {
		t.Fatal("Ensure should fail when spawn fails")
	}
	entry, ok := pmdb.LoadProjects()[otherDir]
	if !ok || entry.WebPort != occupied {
		t.Fatalf("registry web_port = %d (ok=%v), want original %d", entry.WebPort, ok, occupied)
	}
}
