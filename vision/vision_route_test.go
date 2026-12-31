package vision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func setupVisionRouteTest(t *testing.T, modelsJSON string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".aipmc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(modelsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVisionLocalNoneRouteNeverAttachesCredential(t *testing.T) {
	setupVisionRouteTest(t, `{
		"version":1,
		"providers":[{"name":"local","openai_url":"http://127.0.0.1:11434/v1"}],
		"models":[{"id":"local-vl","routes":[
			{"provider":"local","model_openai":"qwen-vl","route":"local","auth":"none"}
		],"tags":["vision"]}]
	}`)
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{"local": "must-not-leak"}})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })

	r, err := resolveVisionModel("local-vl")
	if err != nil {
		t.Fatalf("resolveVisionModel: %v", err)
	}
	if r.APIKey != "" {
		t.Fatalf("local/none vision route attached credential %q", r.APIKey)
	}
	if r.BaseURL != "http://127.0.0.1:11434/v1/chat/completions" {
		t.Fatalf("BaseURL = %q", r.BaseURL)
	}
}

func TestVisionGatewayRouteFailsClosed(t *testing.T) {
	setupVisionRouteTest(t, `{
		"version":1,
		"providers":[{"name":"local","openai_url":"http://127.0.0.1:11434/v1"}],
		"models":[{"id":"gateway-vl","routes":[
			{"provider":"local","model_openai":"gateway-vl","route":"gateway","auth":"device_session"}
		],"tags":["vision"]}]
	}`)
	prev := pmdb.GetCredentialStore()
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{
		"local":                   "must-not-be-used",
		pmdb.GatewayCredentialKey: "aipm_dev_tok",
	}})
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	if err := pmdb.SaveGatewayBinding(&pmdb.GatewayBinding{
		ServerURL: "http://127.0.0.1:8787", ProjectID: "prj_a",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := resolveVisionModel("gateway-vl"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "gateway") {
		t.Fatalf("gateway vision route err = %v, want explicit gateway failure", err)
	}
}
