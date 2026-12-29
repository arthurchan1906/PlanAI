package db

import "testing"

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
