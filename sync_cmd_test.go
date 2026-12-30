package main

import (
	"strings"
	"testing"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

func TestResolveBindFlags(t *testing.T) {
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)
	t.Setenv("HOME", t.TempDir())
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	pmdb.SetCredentialStore(nil)

	cfg := syncpkg.Config{ServerURL: "http://cfg", ProjectID: "prj_cfg", Token: "tok_cfg"}
	// 全空 → server/project 用 cfg；legacy 明文 token 被忽略（不再用于认证）
	s, tok, p := resolveBindFlags(cfg, "", "", "")
	if s != "http://cfg" || tok != "" || p != "prj_cfg" {
		t.Fatalf("got %q %q %q (legacy plaintext token must be ignored)", s, tok, p)
	}
	// 显式 flag 优先
	s, tok, p = resolveBindFlags(cfg, "http://flag", "tok_flag", "prj_flag")
	if s != "http://flag" || tok != "tok_flag" || p != "prj_flag" {
		t.Fatalf("got %q %q %q", s, tok, p)
	}
	// 环境变量 token 不再支持（存在也不生效）
	t.Setenv("AIPMC_SYNC_TOKEN", "tok_env")
	_, tok, _ = resolveBindFlags(cfg, "", "", "")
	if tok != "" {
		t.Fatalf("token = %q, env token must be ignored", tok)
	}
	// 凭据库（已解锁）生效
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{syncpkg.SyncTokenKey: "cred-tok"}})
	_, tok, _ = resolveBindFlags(cfg, "", "", "")
	if tok != "cred-tok" {
		t.Fatalf("token = %q, want cred-tok", tok)
	}
}

// 仅剩 legacy 明文 token / 完全无 token 时，sync bind 必须给出可操作错误。
func TestBindTokenMissingMessage(t *testing.T) {
	msg := bindTokenMissingMessage(syncpkg.Config{Token: "legacy-plaintext"})
	if !strings.Contains(msg, "明文") || !strings.Contains(msg, "sync token set") {
		t.Fatalf("legacy message = %q", msg)
	}
	msg = bindTokenMissingMessage(syncpkg.Config{})
	if !strings.Contains(msg, "--token is required") {
		t.Fatalf("missing message = %q", msg)
	}
}
