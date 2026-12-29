package sync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	stdsync "sync"
	"testing"
)

func TestSetAndClearCredentialToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AIPMC_SYNC_TOKEN", "")
	proj := t.TempDir()
	if err := SaveConfig(proj, Config{Token: "plain-token", ServerURL: "http://s", ProjectID: "p"}); err != nil {
		t.Fatal(err)
	}
	if err := SetCredentialToken(proj, "default", "master-pw", "enc-token"); err != nil {
		t.Fatalf("SetCredentialToken: %v", err)
	}
	cfg, err := LoadConfig(proj)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "" {
		t.Fatalf("plaintext token in sync.json not cleared: %q", cfg.Token)
	}
	if got := ResolveToken(cfg); got != "enc-token" {
		t.Fatalf("ResolveToken = %q, want enc-token (credential store)", got)
	}
	ts := InspectTokenSource(cfg)
	if !ts.Credential || ts.Effective != "credential" {
		t.Fatalf("InspectTokenSource = %+v", ts)
	}
	if err := ClearCredentialToken(proj, "default", "master-pw"); err != nil {
		t.Fatalf("ClearCredentialToken: %v", err)
	}
	cfg, _ = LoadConfig(proj)
	if got := ResolveToken(cfg); got != "" {
		t.Fatalf("ResolveToken after clear = %q, want empty", got)
	}
	if ts := InspectTokenSource(cfg); ts.Credential || ts.Effective != "none" {
		t.Fatalf("InspectTokenSource after clear = %+v", ts)
	}
}

// 长驻 worker 用 NewDynamicClient：磁盘上的 token 轮换后，下一次请求立即用新
// token，无需重启 worker。
func TestDynamicClientUsesRotatedToken(t *testing.T) {
	t.Setenv("AIPMC_SYNC_TOKEN", "")
	var mu stdsync.Mutex
	current := "old-token"
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		want, auth := current, r.Header.Get("Authorization")
		seen = append(seen, auth)
		mu.Unlock()
		if auth != "Bearer "+want {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(RemoteStatus{SchemaVersion: SchemaVersion})
	}))
	defer srv.Close()

	proj := t.TempDir()
	if err := SaveConfig(proj, Config{ServerURL: srv.URL, ProjectID: "prj_x", Token: "old-token"}); err != nil {
		t.Fatal(err)
	}
	c := NewDynamicClient(srv.URL, proj)
	if _, err := c.Status(context.Background(), "prj_x"); err != nil {
		t.Fatalf("status with old token: %v", err)
	}
	cfg, _ := LoadConfig(proj)
	cfg.Token = "new-token"
	if err := SaveConfig(proj, cfg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	current = "new-token"
	mu.Unlock()
	if _, err := c.Status(context.Background(), "prj_x"); err != nil {
		t.Fatalf("status with rotated token: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer old-token" || seen[1] != "Bearer new-token" {
		t.Fatalf("auth headers = %v", seen)
	}
}
