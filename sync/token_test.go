package sync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"

	pmdb "aipmc/db"
)

func TestSetAndClearCredentialToken(t *testing.T) {
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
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

// 长驻 worker 用 NewDynamicClient：凭据库里的 token 轮换后，下一次请求立即用
// 新 token，无需重启 worker。
func TestDynamicClientUsesRotatedToken(t *testing.T) {
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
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
	if err := SaveConfig(proj, Config{ServerURL: srv.URL, ProjectID: "prj_x"}); err != nil {
		t.Fatal(err)
	}
	// Store the initial token encrypted in the credential store.
	if err := SetCredentialToken(proj, "default", "master-pw", "old-token"); err != nil {
		t.Fatal(err)
	}
	c := NewDynamicClient(srv.URL, proj)
	if _, err := c.Status(context.Background(), "prj_x"); err != nil {
		t.Fatalf("status with old token: %v", err)
	}
	// Rotate the stored token (same credential profile).
	if err := SetCredentialToken(proj, "default", "master-pw", "new-token"); err != nil {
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

// sync.json 永远不会写入明文 token（SaveConfig 强制剥离）。
func TestSaveConfigNeverPersistsToken(t *testing.T) {
	proj := t.TempDir()
	if err := SaveConfig(proj, Config{ServerURL: "http://s", ProjectID: "p", Token: "secret-token"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(ConfigPath(proj))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-token") {
		t.Fatalf("plaintext token leaked to sync.json: %s", raw)
	}
	cfg, err := LoadConfig(proj)
	if err != nil || cfg.Token != "" {
		t.Fatalf("loaded token = %q (%v), want empty", cfg.Token, err)
	}
}

// 旧的明文 token（历史 sync.json）不再用于认证；凭据库解锁后可自动迁移。
func TestLegacyPlaintextTokenIgnoredAndAdopted(t *testing.T) {
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_SYNC_TOKEN", "")
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".pmai"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"server_url":"http://s","project_id":"p","enabled":true,"token":"legacy-tok"}`
	if err := os.WriteFile(ConfigPath(proj), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := LoadConfig(proj)
	if got := ResolveToken(cfg); got != "" {
		t.Fatalf("legacy plaintext token must be ignored, got %q", got)
	}
	ts := InspectTokenSource(cfg)
	if !ts.LegacyPlaintext || ts.Effective != "none" {
		t.Fatalf("InspectTokenSource = %+v", ts)
	}
	// Locked credential store → adopt is a no-op.
	pmdb.Lock()
	if AdoptLegacyPlaintextToken(proj) {
		t.Fatal("adopted without an unlocked credential store")
	}
	// Unlocked store → adopt moves token into the encrypted store and clears sync.json.
	if err := pmdb.CreateProfile("default", "pw"); err != nil {
		t.Fatal(err)
	}
	st, err := pmdb.LoadCredentialsProfile([]byte("pw"), "default")
	if err != nil || st == nil {
		t.Fatalf("load profile: %v", err)
	}
	st.UnlockSession([]byte("pw"))
	pmdb.SetCredentialStore(st)
	if !AdoptLegacyPlaintextToken(proj) {
		t.Fatal("adopt with unlocked store failed")
	}
	cfg2, _ := LoadConfig(proj)
	if cfg2.Token != "" {
		t.Fatalf("plaintext token still in sync.json: %q", cfg2.Token)
	}
	if got := ResolveToken(cfg2); got != "legacy-tok" {
		t.Fatalf("ResolveToken after adopt = %q, want legacy-tok", got)
	}
}
