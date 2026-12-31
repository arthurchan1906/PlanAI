package main

import (
	"testing"

	pmdb "aipmc/db"
)

// Design §13: the local/no-key route must work without the credential store
// being unlocked, so `aipmc proxy` must not exit when a credentials profile
// exists but no master password source/terminal is available. Credential
// backed routes fail closed on their own.
func TestUnlockCredentialsForProxyStaysLockedWithoutPasswordSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_LOG", "off")
	t.Setenv("AIPMC_MASTER_PASSWORD", "")
	t.Setenv("AIPMC_MASTER_PASSWORD_FD", "")
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)

	if err := pmdb.CreateProfile("default", "pw"); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	if pmdb.IsUnlocked() {
		t.Fatal("store should start locked")
	}
	// Non-interactive (go test stdin is not a terminal): must return without
	// exiting and leave the store locked.
	unlockCredentialsForProxy("default")
	if pmdb.IsUnlocked() {
		t.Fatal("store should remain locked without a password source")
	}

	// An explicit password source still unlocks (and a wrong password exits,
	// covered by the shared loadCredentialsOnStartup behavior).
	t.Setenv("AIPMC_MASTER_PASSWORD", "pw")
	unlockCredentialsForProxy("default")
	if !pmdb.IsUnlocked() {
		t.Fatal("store should unlock from AIPMC_MASTER_PASSWORD")
	}
}

func TestUnlockCredentialsForProxyNoProfileIsNoop(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_LOG", "off")
	t.Setenv("AIPMC_MASTER_PASSWORD", "")
	t.Setenv("AIPMC_MASTER_PASSWORD_FD", "")
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)

	unlockCredentialsForProxy("default") // no profile file: no prompt, no exit
	if pmdb.IsUnlocked() {
		t.Fatal("store should stay locked when no profile exists")
	}
}
