package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestModelsJSON(t *testing.T, body string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".aipmc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".aipmc", "models.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A malformed new-format routes field must be reported as corruption. Falling
// back to the legacy DTO would silently drop routes and let a later partial
// save overwrite the user's registry.
func TestLoadModelRegistryStrictRejectsMalformedRoutesField(t *testing.T) {
	for name, body := range map[string]string{
		"routes not array": `{"version":1,"models":[{"id":"m","routes":"bad"}]}`,
		"route not object": `{"version":1,"models":[{"id":"m","routes":["bad"]}]}`,
		"provider wrong type": `{"version":1,"providers":"bad","models":[{"id":"m","routes":[]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			writeTestModelsJSON(t, body)
			if reg, err := LoadModelRegistryStrict(); err == nil {
				t.Fatalf("LoadModelRegistryStrict accepted malformed new-format registry: %+v", reg)
			} else if !strings.Contains(err.Error(), "models.json") {
				t.Fatalf("error = %v, want models.json context", err)
			}
		})
	}
}

func TestLoadModelRegistryStrictStillMigratesLegacyFormat(t *testing.T) {
	writeTestModelsJSON(t, `{
		"version": 1,
		"providers": [{"name":"p","openai_url":"https://api.example.com/v1"}],
		"models": [{"id":"m","provider":"p","openai":"real","display_name":"M"}]
	}`)
	reg, err := LoadModelRegistryStrict()
	if err != nil {
		t.Fatalf("legacy registry rejected: %v", err)
	}
	if len(reg.Models) != 1 || len(reg.Models[0].Routes) != 1 {
		t.Fatalf("legacy migration = %+v", reg)
	}
	rt := reg.Models[0].Routes[0]
	if rt.Provider != "p" || rt.ModelOpenAI != "real" {
		t.Fatalf("legacy route = %+v", rt)
	}
}
