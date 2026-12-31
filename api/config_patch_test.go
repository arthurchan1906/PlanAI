package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aipmc/app"
	pmdb "aipmc/db"
)

func setupConfigPatchEnv(t *testing.T) *Server {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PMAI_HOME", filepath.Join(home, "project"))
	for _, d := range []string{filepath.Join(home, "project"), filepath.Join(home, "cwd")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(filepath.Join(home, "cwd"))
	return New(Deps{App: app.New()})
}

// A partial config save must not clear unrelated global settings. The web UI
// saves AI/model fields independently from proxy/extra_env settings.
func TestConfigPatchPreservesUnrelatedGlobalFields(t *testing.T) {
	s := setupConfigPatchEnv(t)
	if err := pmdb.SaveGlobalConfig(pmdb.GlobalConfig{
		ProxyPort:    19531,
		ProxyModel:   "custom-proxy-model",
		ProxyLogDir:  "/tmp/custom-proxy-logs",
		AnthropicURL: "https://anthropic.example",
		ExtraEnv:     map[string]string{"SAFE_FLAG": "1"},
	}); err != nil {
		t.Fatal(err)
	}

	if !postConfig(t, s, `{"default_model":"ds-vl"}`) {
		t.Fatal("partial config save failed")
	}
	body := getConfig(t, s)
	if body["default_model"] != "ds-vl" {
		t.Fatalf("default_model = %v, want ds-vl", body["default_model"])
	}
	if body["proxy_model"] != "custom-proxy-model" {
		t.Fatalf("proxy_model = %v, want preserved", body["proxy_model"])
	}
	if body["proxy_log_dir"] != "/tmp/custom-proxy-logs" {
		t.Fatalf("proxy_log_dir = %v, want preserved", body["proxy_log_dir"])
	}
	if body["anthropic_url"] != "https://anthropic.example" {
		t.Fatalf("anthropic_url = %v, want preserved", body["anthropic_url"])
	}
	extra, ok := body["extra_env"].(map[string]any)
	if !ok || extra["SAFE_FLAG"] != "1" {
		t.Fatalf("extra_env = %#v, want preserved SAFE_FLAG", body["extra_env"])
	}
}

// Model registry edits must round-trip the explicit route/auth contract;
// dropping it silently downgrades local/gateway routes to legacy credentials.
func TestConfigModelRoutesRoundTripRouteAuth(t *testing.T) {
	s := setupConfigPatchEnv(t)
	payload := `{
		"providers":[{"name":"local","openai_url":"http://127.0.0.1:11434/v1"}],
		"models":[{"id":"local-qwen","display_name":"Qwen","routes":[
			{"provider":"local","model_openai":"qwen","route":"local","auth":"none"}
		]}]
	}`
	if !postConfig(t, s, payload) {
		t.Fatal("model config save failed")
	}
	body := getConfig(t, s)
	models, ok := body["models"].([]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want 1 model", body["models"])
	}
	model, _ := models[0].(map[string]any)
	routes, _ := model["routes"].([]any)
	if len(routes) != 1 {
		t.Fatalf("routes = %#v, want 1", model["routes"])
	}
	route, _ := routes[0].(map[string]any)
	if route["route"] != "local" || route["auth"] != "none" {
		t.Fatalf("route/auth lost: %#v", route)
	}
}

// Older/partial callers may omit route/auth while updating other route fields.
// Preserve the existing explicit contract unless the caller explicitly sends an
// empty value.
func TestConfigModelRoutesPreserveExplicitRouteWhenOmitted(t *testing.T) {
	s := setupConfigPatchEnv(t)
	base := `{
		"providers":[{"name":"local","openai_url":"http://127.0.0.1:11434/v1"}],
		"models":[{"id":"local-qwen","display_name":"Qwen","routes":[
			{"provider":"local","model_openai":"qwen","route":"local","auth":"none"}
		]}]
	}`
	if !postConfig(t, s, base) {
		t.Fatal("initial model config save failed")
	}
	update := `{
		"providers":[{"name":"local","openai_url":"http://127.0.0.1:11434/v1"}],
		"models":[{"id":"local-qwen","display_name":"Qwen 2","routes":[
			{"provider":"local","model_openai":"qwen2"}
		]}]
	}`
	if !postConfig(t, s, update) {
		t.Fatal("partial model route update failed")
	}
	body := getConfig(t, s)
	models := body["models"].([]any)
	model := models[0].(map[string]any)
	route := model["routes"].([]any)[0].(map[string]any)
	if route["route"] != "local" || route["auth"] != "none" {
		t.Fatalf("omitted route/auth was not preserved: %#v", route)
	}
	if route["model_openai"] != "qwen2" {
		t.Fatalf("model_openai update lost: %#v", route)
	}
}

// A partial registry save must not overwrite a corrupt models.json with only
// the submitted patch. Corruption must be reported and the original bytes
// preserved so the user can recover them.
func TestConfigPatchRefusesToOverwriteCorruptModelRegistry(t *testing.T) {
	s := setupConfigPatchEnv(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".aipmc"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".aipmc", "models.json")
	corrupt := []byte(`{"version":1,"models":[{"id":"broken","routes":"not-an-array"}]}`)
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/pmai/config", strings.NewReader(`{
		"providers":[{"name":"p","openai_url":"http://127.0.0.1:11434/v1"}],
		"models":[{"id":"new","routes":[{"provider":"p","model_openai":"m"}]}]
	}`))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("corrupt registry was overwritten: %s", rec.Body.String())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(corrupt) {
		t.Fatalf("corrupt models.json mutated:\n got %s\nwant %s", got, corrupt)
	}
}

func getConfig(t *testing.T, s *Server) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/pmai/config", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /pmai/config status = %d, body: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func postConfig(t *testing.T, s *Server, payload string) bool {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/pmai/config", strings.NewReader(payload))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /pmai/config status = %d, body: %s", rec.Code, rec.Body.String())
	}
	return strings.Contains(rec.Body.String(), `"ok":true`)
}
