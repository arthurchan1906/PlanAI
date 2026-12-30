//go:build !windows

package main

import (
	"os"
	"strconv"
	"syscall"
	"testing"

	pmdb "aipmc/db"
)

func TestReadPasswordFromFD(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	go func() {
		_, _ = w.WriteString("s3cret-pass\n")
		_ = w.Close()
	}()
	// readPasswordFromFD takes ownership of (and closes) the fd it reads, so
	// pass a dup of the pipe read end; r stays owned by this test.
	dupFD, err := syscall.Dup(int(r.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := readPasswordFromFD(strconv.Itoa(dupFD))
	if err != nil || got != "s3cret-pass" {
		t.Fatalf("readPasswordFromFD = %q, %v", got, err)
	}
}

// TestLoadCredentialsOnStartupFromFD verifies the gateway-worker path end to
// end: a master password delivered over the inherited pipe fd unlocks the
// encrypted credential store at serve/worker startup.
func TestLoadCredentialsOnStartupFromFD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_LOG", "off")
	t.Setenv("AIPMC_MASTER_PASSWORD", "")
	t.Setenv("AIPMC_MASTER_PASSWORD_FD", "")
	pmdb.Lock()
	t.Cleanup(pmdb.Lock)

	if err := pmdb.CreateProfile("default", "fd-pw"); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}
	if pmdb.IsUnlocked() {
		t.Fatal("store should start locked")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := w.WriteString("fd-pw\n"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	dupFD, err := syscall.Dup(int(r.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AIPMC_MASTER_PASSWORD_FD", strconv.Itoa(dupFD))

	loadCredentialsOnStartup("default")
	if !pmdb.IsUnlocked() || pmdb.GetCredentialStore() == nil {
		t.Fatal("credential store not unlocked from inherited fd")
	}
	// The one-shot fd env var is consumed so child processes cannot reuse it.
	if os.Getenv("AIPMC_MASTER_PASSWORD_FD") != "" {
		t.Fatalf("AIPMC_MASTER_PASSWORD_FD should be unset after read, got %q", os.Getenv("AIPMC_MASTER_PASSWORD_FD"))
	}
}
