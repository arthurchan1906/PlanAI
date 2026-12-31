package proxy

import (
	"os"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

func TestResolveModelForProjectRejectsUnboundAndServerMismatch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: "https://one.invalid", ProjectID: "p", ServerID: "one", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	prev := pmdb.GetCredentialStore()
	defer pmdb.SetCredentialStore(prev)
	pmdb.SetCredentialStore(&pmdb.CredentialStore{
		Keys: map[string]string{pmdb.GatewayCredentialKey: "synthetic"}, Profile: "default",
	})
	root := t.TempDir()

	if route, err := ResolveModelForProject(gatewayTestRegistry(), "e2e-mock", "openai", root); err == nil || route != nil {
		t.Fatalf("unbound project resolved = %+v err=%v, want fail closed", route, err)
	}
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ProjectID: "p", ServerURL: "https://two.invalid",
		ServerID: "two", InstanceGeneration: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if route, err := ResolveModelForProject(gatewayTestRegistry(), "e2e-mock", "openai", root); err == nil || route != nil {
		t.Fatalf("different server identity resolved = %+v err=%v, want fail closed", route, err)
	}
	if err := syncpkg.SaveConfig(root, syncpkg.Config{
		Enabled: true, ProjectID: "p", ServerURL: "https://one.invalid",
		ServerID: "one", InstanceGeneration: 2,
	}); err != nil {
		t.Fatal(err)
	}
	route, err := ResolveModelForProject(gatewayTestRegistry(), "e2e-mock", "openai", root)
	if err != nil || route == nil || route.GatewayProject != "p" {
		t.Fatalf("matching gateway identity route=%+v err=%v", route, err)
	}
}

func TestMalformedModelsRegistryFailsClosedAndKeepsSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".aipmc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".aipmc", "models.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &ModelRouter{registry: gatewayTestRegistry()}
	if err := r.Reload(); err == nil {
		t.Fatal("Reload accepted malformed models.json")
	}
	if !r.IsActive() {
		t.Fatal("failed Reload deactivated the last good registry")
	}
	fresh := NewModelRouter()
	if !fresh.IsActive() {
		t.Fatal("malformed models.json silently deactivated cold-start routing")
	}
	if _, err := fresh.ResolveStrict("e2e-mock", "openai"); err == nil {
		t.Fatal("malformed cold-start registry did not fail closed")
	}
}
