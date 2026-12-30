package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

const mixedClaudeTurn = `{"model":"claude-client","system":[{"type":"text","text":"original"}],"messages":[
{"role":"user","content":"previous question"},
{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"read","input":{}}]},
{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"result"},{"type":"text","text":"new question"}]}]}`

func TestClaudeMixedTurn(t *testing.T) {
	var req AnthropicRequest
	if err := json.Unmarshal([]byte(mixedClaudeTurn), &req); err != nil {
		t.Fatal(err)
	}
	m := req.Messages[2]
	got := convertClaudeMessage(m)
	if len(got) != 2 || got[0].Role != "tool" || got[0].ToolCallID != "call_1" || got[1].Role != "user" || got[1].Content != "new question" {
		t.Errorf("unified: %+v", got)
	}
	old := convertAnthropicMessage(m)
	if len(old) != 2 || old[1].Role != "user" || old[1].Content != "new question" {
		t.Errorf("legacy: %+v", old)
	}
	if s := getLastUserText([]byte(mixedClaudeTurn), "claude"); s != "new question" {
		t.Errorf("last user: %q", s)
	}
	onlyTool := strings.Replace(mixedClaudeTurn, `,{"type":"text","text":"new question"}`, "", 1)
	if s := getLastUserText([]byte(onlyTool), "claude"); s != "" {
		t.Errorf("tool continuation replayed %q", s)
	}
}

func TestClaudeNativeTurn(t *testing.T) {
	var req AnthropicRequest
	if err := json.Unmarshal(injectAnthropic([]byte(mixedClaudeTurn), "context"), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 3 || len(req.System.([]any)) != 2 {
		t.Error("context must be in top-level system, not user turns")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PMAI_HOME", t.TempDir())
	dir := filepath.Join(home, ".aipmc")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "current_model"), []byte(`{"claude":"chosen"}`), 0600); err != nil {
		t.Fatal(err)
	}
	defer storeCfg(loadCfg())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" || peekModel(b) != "native" || !strings.Contains(string(b), "new question") {
			t.Errorf("path=%s body=%s", r.URL.Path, b)
		}
		io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`)
	}))
	defer srv.Close()
	reg := &pmdb.ModelRegistry{Providers: []pmdb.Provider{{Name: "ds", AnthropicURL: srv.URL, OpenAIURL: srv.URL}}, Models: []pmdb.VirtualModel{{ID: "chosen", Routes: []pmdb.ModelRoute{{Provider: "ds", ModelAnthropic: "native", ModelOpenAI: "translated"}}}}}
	storeCfg(&proxyCfg{router: &ModelRouter{registry: reg}})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(mixedClaudeTurn)))
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}
