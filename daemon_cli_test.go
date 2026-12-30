package main

import (
	"os"
	"testing"

	pmdb "aipmc/db"

	"golang.org/x/term"
)

func TestUnlockDaemonCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_MASTER_PASSWORD", "")
	t.Setenv("AIPMC_MASTER_PASSWORD_FD", "")
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)

	if pmdb.CredentialsExist() {
		t.Fatal("fresh HOME should have no credentials")
	}
	if err := unlockDaemonCredentials("default"); err != nil {
		t.Fatalf("no credentials should be a no-op: %v", err)
	}

	if err := pmdb.CreateProfile("default", "master-pw"); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	pmdb.Lock()
	if pmdb.IsUnlocked() {
		t.Fatal("store should start locked")
	}

	// Without a password source or terminal, fail fast with guidance. A
	// leftover environment token must not bypass this (env tokens unsupported).
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		t.Setenv("AIPMC_SYNC_TOKEN", "env-token")
		if err := unlockDaemonCredentials("default"); err == nil {
			t.Fatal("locked credential store without password must fail fast even with env token set")
		}
		t.Setenv("AIPMC_SYNC_TOKEN", "")
	}

	t.Setenv("AIPMC_MASTER_PASSWORD", "master-pw")
	if err := unlockDaemonCredentials("default"); err != nil {
		t.Fatalf("unlock with env password: %v", err)
	}
	if !pmdb.IsUnlocked() || pmdb.GetCredentialStore() == nil {
		t.Fatal("credential store not unlocked")
	}
}
