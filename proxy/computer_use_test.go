package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// Codex exposes local MCP tools as functions. Keep the image in the tool
// result structured so a multimodal Responses backend can see it.
func TestResponsesComputerUseImageRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	prev := loadCfg()
	defer storeCfg(prev)

	const body = `{
		"model":"desktop-test",
		"tools":[{"type":"function","name":"mcp__computer_use__get_app_state","parameters":{"type":"object"}}],
		"input":[
			{"type":"function_call","call_id":"cu1","name":"mcp__computer_use__get_app_state","arguments":"{}"},
			{"type":"function_call_output","call_id":"cu1","output":[
				{"type":"input_text","text":"test window"},
				{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}
			]}
		]
	}`
	var want map[string]any
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatal(err)
	}
	want["model"] = "deepseek-flash"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("tool call or image changed during forwarding: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"resp_cu","object":"response","status":"completed","output":[]}`)
	}))
	defer upstream.Close()
	reg := &pmdb.ModelRegistry{
		Version:   1,
		Providers: []pmdb.Provider{{Name: "deepseek", OpenAIURL: upstream.URL, ResponsesURL: upstream.URL}},
		Models:    []pmdb.VirtualModel{{ID: "desktop-test", Routes: []pmdb.ModelRoute{{Provider: "deepseek", ModelResponses: "deepseek-flash"}}}},
	}
	storeCfg(&proxyCfg{router: &ModelRouter{registry: reg}})
	rec := httptest.NewRecorder()
	handleResponsesPassthrough(rec, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body)), "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "resp_cu") {
		t.Fatalf("proxy response %d: %s", rec.Code, rec.Body.String())
	}
}

func TestComputerUseNamespace(t *testing.T) {
	const request = `{"tools":[{"type":"namespace","name":"mcp__computer_use","tools":[{"name":"mock_window","type":"function","parameters":{"type":"object"}}]}],"input":[{"type":"function_call","name":"mock_window","namespace":"mcp__computer_use","arguments":"{}"}]}`
	flat, names := prepareCodexTools([]byte(request))
	if strings.Count(string(flat), `"name":"mcp__computer_use__mock_window"`) != 2 || strings.Contains(string(flat), `"namespace"`) {
		t.Fatal(string(flat))
	}
	const item = `{"type":"function_call","name":"mcp__computer_use__mock_window","arguments":"{}"}`
	for _, msg := range []string{`{"item":` + item + `}`, `{"output":[` + item + `]}`, `{"response":{"output":[` + item + `]}}`} {
		got := string(names.restore([]byte(msg)))
		if !strings.Contains(got, `"namespace":"mcp__computer_use"`) || !strings.Contains(got, `"name":"mock_window"`) {
			t.Fatal(got)
		}
	}
	for _, msg := range []string{`{"item":{"type":"function_call","name":"mcp__computer_use__click"}}`, `{"delta":"mcp__computer_use__mock_window"}`} {
		if string(names.restore([]byte(msg))) != msg {
			t.Fatal("unexpected rewrite")
		}
	}
}

func TestComputerUseRepeatedToolSearchOutput(t *testing.T) {
	const request = `{"tools":[{"type":"function","name":"exec_command"},{"type":"namespace","name":"web","tools":[{"type":"function","name":"run"}]},{"type":"tool_search"}],"input":[{"type":"tool_search_output","call_id":"one","tools":[{"type":"namespace","name":"mcp__aipm","tools":[{"type":"function","name":"aipm_record_verification"},{"type":"function","name":"aipm_get_plan"}]},{"type":"namespace","name":"goals","tools":[{"type":"function","name":"get_goal"}]}]},{"type":"tool_search_output","call_id":"two","tools":[{"type":"namespace","name":"mcp__aipm","tools":[{"type":"function","name":"aipm_record_verification"},{"type":"function","name":"aipm_create_plan"}]},{"type":"namespace","name":"goals","tools":[{"type":"function","name":"get_goal"}]}]}]}`
	flat, names := prepareCodexTools([]byte(request))
	if flat == nil {
		t.Fatal("request was left unflattened")
	}
	var out map[string]any
	if err := json.Unmarshal(flat, &out); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	add := func(name string) {
		if name != "" {
			counts[name]++
		}
	}
	for _, raw := range out["tools"].([]any) {
		name, _ := raw.(map[string]any)["name"].(string)
		add(name)
	}
	seenGoals := 0
	for _, raw := range out["input"].([]any) {
		item := raw.(map[string]any)
		for _, tr := range item["tools"].([]any) {
			tool := tr.(map[string]any)
			if tool["type"] == "namespace" {
				seenGoals++
				for _, c := range tool["tools"].([]any) {
					add(tool["name"].(string) + "__" + c.(map[string]any)["name"].(string))
				}
				continue
			}
			add(tool["name"].(string))
		}
	}
	for name, n := range counts {
		if n != 1 {
			t.Fatalf("duplicate tool %q x%d in %s", name, n, flat)
		}
	}
	if seenGoals != 1 || counts["goals__get_goal"] != 1 {
		t.Fatalf("goals namespace not merged: %s", flat)
	}
	for _, want := range []string{"mcp__aipm__aipm_record_verification", "mcp__aipm__aipm_create_plan", "web__run"} {
		if counts[want] != 1 {
			t.Fatalf("missing %q in %s", want, flat)
		}
	}
	if got := string(names.restore([]byte(`{"item":{"type":"function_call","name":"mcp__aipm__aipm_create_plan","arguments":"{}"}}`))); !strings.Contains(got, `"namespace":"mcp__aipm"`) || !strings.Contains(got, `"name":"aipm_create_plan"`) {
		t.Fatal(got)
	}
}

func TestDesktopCaptureBody(t *testing.T) {
	body := []byte(`{"input":[{"type":"function_call","namespace":"mcp__computer_use"},{"type":"function_call_output","output":"sensitive"}]}`)
	if strings.Contains(string(desktopCaptureBody(body)), "sensitive") || !strings.Contains(string(body), "sensitive") {
		t.Fatal("capture must omit tool data without changing the request")
	}
	other := `{"input":[{"type":"function_call_output","output":"ordinary"}]}`
	if string(desktopCaptureBody([]byte(other))) != other {
		t.Fatal("unrelated capture changed")
	}
}
