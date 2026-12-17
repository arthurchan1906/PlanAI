package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestAlphaSearchRoute(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	prev := loadCfg()
	defer storeCfg(prev)
	defer pmdb.SetCredentialStore(pmdb.GetCredentialStore())
	keys := &pmdb.CredentialStore{}
	keys.Set("ds", "test-key")
	pmdb.SetCredentialStore(keys)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/alpha/search" || peekModel(b) != "deepseek-flash" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Cookie") != "" || !strings.Contains(string(b), "example") {
			t.Errorf("bad search request %s %s", r.URL, b)
		}
		w.WriteHeader(429)
		io.WriteString(w, "rate limited")
	}))
	defer srv.Close()
	reg := &pmdb.ModelRegistry{Providers: []pmdb.Provider{{Name: "ds", ResponsesURL: srv.URL}}, Models: []pmdb.VirtualModel{{ID: "flash", Routes: []pmdb.ModelRoute{{Provider: "ds", ModelResponses: "deepseek-flash"}}}}}
	storeCfg(&proxyCfg{router: &ModelRouter{registry: reg}})
	for _, path := range []string{"/alpha/search", "/v1/alpha/search"} {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"flash","input":"example"}`))
		req.Header.Set("Cookie", "client-only")
		req.Header.Set("Authorization", "Bearer local")
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != 429 || rec.Body.String() != "rate limited" {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
}

func TestDeferredToolsAndWeb(t *testing.T) {
	if DeepSeekCodexModel("deepseek-v4-pro")["supports_search_tool"] != false || DeepSeekCodexModel("deepseek-flash")["supports_search_tool"] != true {
		t.Fatal("tool_search must be Flash only")
	}
	b, aliases := prepareCodexTools([]byte(`{"tools":[{"type":"tool_search","execution":"client"},{"type":"namespace","name":"web","tools":[{"type":"function","name":"run"}]}],"input":[{"type":"tool_search_output","call_id":"one","tools":[{"type":"namespace","name":"mcp__aipm","tools":[{"type":"function","name":"aipm_list_tasks"}]}]}]}`))
	if !strings.Contains(string(b), `"execution":"client"`) || !strings.Contains(string(b), `"call_id":"one"`) {
		t.Fatal(string(b))
	}
	for alias, ns := range map[string]string{"web__run": "web", "mcp__aipm__aipm_list_tasks": "mcp__aipm"} {
		if !strings.Contains(string(b), alias) {
			t.Fatal(string(b))
		}
		msg := aliases.restore([]byte(`{"item":{"type":"function_call","name":"` + alias + `"}}`))
		if !strings.Contains(string(msg), `"namespace":"`+ns+`"`) {
			t.Fatal(string(msg))
		}
	}
}
