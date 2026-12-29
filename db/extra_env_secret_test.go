package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSensitiveExtraEnvStoredInCredentialStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	Lock()
	t.Cleanup(Lock)

	// Locked credential store: saving a plaintext secret must be refused.
	locked := GlobalConfig{
		ProxyPort: 19530,
		Claude:    ClaudeProfile{ExtraEnv: map[string]string{"ANTHROPIC_API_KEY": "sk-claude-secret", "SAFE_FLAG": "1"}},
	}
	if err := SaveGlobalConfig(locked); err == nil || !strings.Contains(err.Error(), "凭据库") {
		t.Fatalf("SaveGlobalConfig with locked store err = %v, want credential-store guidance", err)
	}
	if _, err := os.Stat(globalConfigPath()); err == nil {
		t.Fatal("config.json should not have been written on failure")
	}

	// Unlocked: the secret is stored encrypted and the file keeps only a ref.
	store := &CredentialStore{Keys: map[string]string{}, Profile: "default"}
	store.UnlockSession([]byte("master-pw"))
	SetCredentialStore(store)
	cfg := GlobalConfig{
		ProxyPort: 19530,
		Claude:    ClaudeProfile{ExtraEnv: map[string]string{"ANTHROPIC_API_KEY": "sk-claude-secret", "SAFE_FLAG": "1"}},
		ExtraEnv:  map[string]string{"MY_TOKEN": "tok-global-secret"},
	}
	if err := SaveGlobalConfig(cfg); err != nil {
		t.Fatalf("SaveGlobalConfig: %v", err)
	}
	raw, err := os.ReadFile(globalConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-claude-secret") || strings.Contains(string(raw), "tok-global-secret") {
		t.Fatalf("secret persisted plaintext: %s", raw)
	}
	if !strings.Contains(string(raw), "cred://env:claude:ANTHROPIC_API_KEY") || !strings.Contains(string(raw), "cred://env:global:MY_TOKEN") {
		t.Fatalf("expected credential refs in config.json: %s", raw)
	}
	if !strings.Contains(string(raw), "SAFE_FLAG") {
		t.Fatalf("non-sensitive extra_env should stay plaintext: %s", raw)
	}
	if got := ResolveEnvValue("cred://env:claude:ANTHROPIC_API_KEY"); got != "sk-claude-secret" {
		t.Fatalf("ResolveEnvValue = %q", got)
	}
	if got := ResolveEnvValue("plain-value"); got != "plain-value" {
		t.Fatalf("plain value = %q", got)
	}
	// The secret is in the encrypted profile file, not plaintext on disk.
	credRaw, err := os.ReadFile(CredentialsPathForProfile("default"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(credRaw), "sk-claude-secret") {
		t.Fatalf("credential file contains plaintext secret")
	}
	// Locked store → refs resolve to empty rather than leaking plaintext.
	second := &CredentialStore{Keys: map[string]string{}}
	SetCredentialStore(second)
	second.Lock()
	if got := ResolveEnvValue("cred://env:claude:ANTHROPIC_API_KEY"); got != "" {
		t.Fatalf("locked ResolveEnvValue = %q", got)
	}
}

func TestMigrateSensitiveExtraEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	Lock()
	t.Cleanup(Lock)
	if err := os.MkdirAll(filepath.Dir(globalConfigPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"proxy_port":19530,"codex":{"extra_env":{"OPENAI_API_KEY":"sk-legacy-secret","FOO":"bar"}}}`
	if err := os.WriteFile(globalConfigPath(), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	store := &CredentialStore{Keys: map[string]string{}, Profile: "default"}
	store.UnlockSession([]byte("pw"))
	SetCredentialStore(store)
	if !MigrateSensitiveExtraEnv() {
		t.Fatal("MigrateSensitiveExtraEnv returned false")
	}
	raw, err := os.ReadFile(globalConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-legacy-secret") {
		t.Fatalf("plaintext secret still in config.json: %s", raw)
	}
	if !strings.Contains(string(raw), "cred://env:codex:OPENAI_API_KEY") {
		t.Fatalf("missing ref: %s", raw)
	}
	if got := ResolveEnvValue("cred://env:codex:OPENAI_API_KEY"); got != "sk-legacy-secret" {
		t.Fatalf("resolved = %q", got)
	}
	if MigrateSensitiveExtraEnv() {
		t.Fatal("second migrate should be a no-op")
	}
}
