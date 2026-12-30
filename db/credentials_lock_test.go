package db

import (
	"testing"
	"time"
)

// The credential session timeout must apply to every GetCredentialStore()
// consumer (proxy routing, sync, agent launch, API handlers), not just the
// Web UI's IsUnlocked check.
func TestCredentialSessionExpiresForAllConsumers(t *testing.T) {
	oldTimeout := sessionTimeout
	sessionTimeout = 20 * time.Millisecond
	t.Cleanup(func() {
		sessionTimeout = oldTimeout
		Lock()
	})
	cs := &CredentialStore{Keys: map[string]string{"anthropic": "sk-secret"}, Profile: "default"}
	SetCredentialStore(cs)
	if !IsUnlocked() || GetCredentialStore() == nil {
		t.Fatal("fresh session should be unlocked")
	}
	time.Sleep(50 * time.Millisecond)
	if IsUnlocked() {
		t.Fatal("session should have expired")
	}
	if GetCredentialStore() != nil {
		t.Fatal("expired session must return nil from GetCredentialStore")
	}
	if got := cs.Get("anthropic"); got != "" {
		t.Fatalf("expired store handle still returns %q", got)
	}
}

// Lock() must make old *CredentialStore handles unusable, not just clear the
// global pointer.
func TestLockClearsKeysAndInvalidatesOldHandles(t *testing.T) {
	old := &CredentialStore{Keys: map[string]string{"anthropic": "sk-secret", "short": "abc"}}
	SetCredentialStore(old)
	t.Cleanup(Lock)

	if got := old.Get("anthropic"); got != "sk-secret" {
		t.Fatalf("Get before lock = %q", got)
	}
	if !old.Remove("short") {
		t.Fatal("Remove before lock failed")
	}
	Lock()
	if got := old.Get("anthropic"); got != "" {
		t.Fatalf("old handle still returns %q after Lock", got)
	}
	if old.List() != nil {
		t.Fatalf("List after Lock = %v", old.List())
	}
	if old.Remove("anthropic") {
		t.Fatal("Remove after Lock should be a no-op")
	}
	old.Set("new", "value")
	if old.Get("new") != "" {
		t.Fatal("Set after Lock must not resurrect keys")
	}
	if pw := old.SessionPassword(); len(pw) != 0 {
		t.Fatal("SessionPassword after Lock must be empty")
	}
	if err := old.SaveToFile(); err == nil {
		t.Fatal("SaveToFile after Lock should fail")
	}
	if GetCredentialStore() != nil {
		t.Fatal("global credential store should be nil after Lock")
	}
}
