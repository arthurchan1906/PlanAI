package api

import (
	syncpkg "aipmc/sync"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func syncAPICall(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func decodeSyncBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	return m
}

// 远程同步控制面板 API 的基础契约：状态/冲突/预览/参数校验。
func TestSyncControlPanelAPI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PMAI_HOME", home)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{})

	// 1. status：未启用状态 + 空冲突列表
	rec := syncAPICall(t, s, "GET", "/pmai/sync/status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeSyncBody(t, rec)
	if body["ok"] != true {
		t.Fatalf("status ok = %v", body["ok"])
	}
	cfg, _ := body["config"].(map[string]any)
	if cfg == nil || cfg["enabled"] != false {
		t.Fatalf("status config = %v", body["config"])
	}
	if list, ok := body["conflicts"].([]any); !ok || len(list) != 0 {
		t.Fatalf("status conflicts = %v", body["conflicts"])
	}

	// 2. conflicts 独立端点
	rec = syncAPICall(t, s, "GET", "/pmai/sync/conflicts", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("conflicts = %d: %s", rec.Code, rec.Body.String())
	}
	if b := decodeSyncBody(t, rec); b["ok"] != true {
		t.Fatalf("conflicts body = %v", b)
	}

	// 3. enable 参数校验：缺 server_url / token
	rec = syncAPICall(t, s, "POST", "/pmai/sync/enable", `{}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "server_url") {
		t.Fatalf("enable without server_url = %d: %s", rec.Code, rec.Body.String())
	}
	rec = syncAPICall(t, s, "POST", "/pmai/sync/enable", `{"server_url":"http://127.0.0.1:8787"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "token") {
		t.Fatalf("enable without token = %d: %s", rec.Code, rec.Body.String())
	}

	// 4. enable 预览（无 yes）：返回预览计数并要求确认
	rec = syncAPICall(t, s, "POST", "/pmai/sync/enable", `{"server_url":"http://127.0.0.1:8787","token":"t"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable preview = %d: %s", rec.Code, rec.Body.String())
	}
	pb := decodeSyncBody(t, rec)
	if pb["requires_confirm"] != true {
		t.Fatalf("enable preview body = %v", pb)
	}
	if pv, ok := pb["preview"].(map[string]any); !ok || pv["counts"] == nil {
		t.Fatalf("enable preview missing counts: %v", pb)
	}

	// 5. bind 参数校验
	rec = syncAPICall(t, s, "POST", "/pmai/sync/bind", `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bind without args = %d: %s", rec.Code, rec.Body.String())
	}

	// 6. resolve 参数校验
	rec = syncAPICall(t, s, "POST", "/pmai/sync/resolve", `{}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "id") {
		t.Fatalf("resolve without id = %d: %s", rec.Code, rec.Body.String())
	}

	// 7. disable：未启用时也可安全调用
	rec = syncAPICall(t, s, "POST", "/pmai/sync/disable", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d: %s", rec.Code, rec.Body.String())
	}

	// 8. now / rebaseline 未配置时明确报错（不是 500）
	rec = syncAPICall(t, s, "POST", "/pmai/sync/now", `{}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not enabled") {
		t.Fatalf("now when disabled = %d: %s", rec.Code, rec.Body.String())
	}
	rec = syncAPICall(t, s, "POST", "/pmai/sync/rebaseline", `{"confirm":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not configured") {
		t.Fatalf("rebaseline when disabled = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSyncNowHonorsDaemonLock(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	prevStore := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{syncpkg.SyncTokenKey: "test"}})
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{})
	_, root, err := s.syncDBInfo()
	if err != nil {
		t.Fatal(err)
	}
	if err := syncpkg.SaveConfig(root, syncpkg.Config{Enabled: true, ProjectID: "p", ServerURL: "http://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	lock, err := pmdb.AcquireProcessLock(filepath.Join(root, ".pmai", "sync", "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	rec := syncAPICall(t, s, "POST", "/pmai/sync/now", "{}")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "owns project sync") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
