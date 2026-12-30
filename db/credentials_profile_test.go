package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateProfileName(t *testing.T) {
	for _, ok := range []string{"default", "work", "work-1_x.y", "A0"} {
		if err := ValidateProfileName(ok); err != nil {
			t.Fatalf("ValidateProfileName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{
		"", ".", "..", "../evil", "a/b", `a\b`, "a b", "a\x00b",
		strings.Repeat("x", maxProfileNameLen+1),
	} {
		if err := ValidateProfileName(bad); err == nil {
			t.Fatalf("ValidateProfileName(%q) = nil, want error", bad)
		}
	}
}

func TestCredentialProfilePathTraversalRejected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	Lock()
	t.Cleanup(Lock)

	// A file the traversal would overwrite/delete.
	outside := filepath.Join(home, "victim")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := CreateProfile("../victim", "pw"); err == nil {
		t.Fatal("CreateProfile accepted traversal name")
	}
	if err := SaveCredentialsToProfile(&CredentialStore{Keys: map[string]string{}, Profile: "../victim"}, []byte("pw"), "../victim"); err == nil {
		t.Fatal("SaveCredentialsToProfile accepted traversal profile")
	}
	if err := DeleteProfile("../victim"); err == nil {
		t.Fatal("DeleteProfile accepted traversal name")
	}
	if _, err := LoadCredentialsProfile([]byte("pw"), "../victim"); err == nil {
		t.Fatal("LoadCredentialsProfile accepted traversal profile")
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "keep" {
		t.Fatalf("outside file changed: %q %v", got, err)
	}
	if got := CredentialsPathForProfile("../victim"); got != "" {
		t.Fatalf("CredentialsPathForProfile = %q, want empty", got)
	}
	if CredentialsExistForProfile("../victim") {
		t.Fatal("CredentialsExistForProfile accepted traversal profile")
	}

	// Valid profiles still work end-to-end.
	if err := CreateProfile("work-1", "pw"); err != nil {
		t.Fatalf("CreateProfile(valid): %v", err)
	}
	if !CredentialsExistForProfile("work-1") {
		t.Fatal("valid profile missing")
	}
	st, err := LoadCredentialsProfile([]byte("pw"), "work-1")
	if err != nil || st == nil {
		t.Fatalf("LoadCredentialsProfile(valid) = %v, %v", st, err)
	}
	if err := DeleteProfile("work-1"); err != nil {
		t.Fatalf("DeleteProfile(valid): %v", err)
	}
}

func TestCredentialProfileSymlinkRejected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	Lock()
	t.Cleanup(Lock)

	outside := filepath.Join(home, "outside-target")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".aipmc", "credentials.d")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "evil")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if err := SaveCredentialsToProfile(&CredentialStore{Keys: map[string]string{}, Profile: "evil"}, []byte("pw"), "evil"); err == nil {
		t.Fatal("SaveCredentialsToProfile wrote through symlink")
	}
	if _, err := LoadCredentialsProfile([]byte("pw"), "evil"); err == nil {
		t.Fatal("LoadCredentialsProfile read through symlink")
	}
	if err := DeleteProfile("evil"); err == nil {
		t.Fatal("DeleteProfile removed symlink profile")
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "original" {
		t.Fatalf("outside target changed: %q %v", got, err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink vanished: %v %v", fi, err)
	}
}
