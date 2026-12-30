package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	syncpkg "aipmc/sync"
)

func TestWebRebaselineSendsPinnedInstanceHeaders(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	var mu sync.Mutex
	var gotServer, gotGen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotServer = r.Header.Get("X-Aipmc-Expected-Server-Id")
		gotGen = r.Header.Get("X-Aipmc-Expected-Instance-Generation")
		mu.Unlock()
		if r.URL.Path != "/api/v1/projects/prj-1/sync/rebaseline" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if !strings.Contains(string(body), `"confirm":true`) {
			t.Errorf("rebaseline body = %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"baseline_seq":2,"baseline_epoch":3,"changes_cleared":1}`)
	}))
	defer srv.Close()

	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ServerURL: srv.URL, ProjectID: "prj-1",
		ServerID: "srv_abc", InstanceGeneration: 7,
	}); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8720/pmai/sync/rebaseline",
		strings.NewReader(`{"confirm":true,"token":"dev-token"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rebaseline = %d: %s", rec.Code, rec.Body.String())
	}
	if gotServer != "srv_abc" || gotGen != "7" {
		t.Fatalf("pinned headers = (%q, %q), want (srv_abc, 7)", gotServer, gotGen)
	}
}

func TestWebRebaselineReturnsClearInstanceMismatch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Aipmc-Expected-Server-Id"); got != "srv_abc" {
			t.Errorf("expected server header = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"instance_mismatch","server_id":"srv_other","instance_generation":9}`)
	}))
	defer srv.Close()

	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ServerURL: srv.URL, ProjectID: "prj-1",
		ServerID: "srv_abc", InstanceGeneration: 7,
	}); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8720/pmai/sync/rebaseline",
		strings.NewReader(`{"confirm":true,"token":"dev-token"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("mismatch status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"server instance changed", "srv_abc", "srv_other", "aipmc sync bind"} {
		if !strings.Contains(body, want) {
			t.Fatalf("mismatch body missing %q: %s", want, body)
		}
	}
}
