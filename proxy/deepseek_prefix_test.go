package proxy

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestDeepSeekPrefix(t *testing.T) {
	body := []byte(`{"instructions":"stable","input":[{"role":"user","content":"old"},{"role":"assistant","content":"answer"},{"role":"user","content":"new"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"ok"}],"tools":[{"type":"function","name":"z"},{"type":"function","name":"a"}]}`)
	a := deepSeekPrefix(body, "first")
	b := deepSeekPrefix(bytes.Replace(body, []byte(`{"type":"function","name":"z"},{"type":"function","name":"a"}`), []byte(`{"type":"function","name":"a"},{"type":"function","name":"z"}`), 1), "second")
	var req struct {
		Instructions string
		Input        []map[string]any
		Tools        []map[string]any
	}
	if json.Unmarshal(b, &req) != nil || req.Instructions != "stable" || len(req.Input) != 6 || req.Input[2]["role"] != "system" || req.Input[2]["content"] != "second" || req.Input[3]["content"] != "new" || req.Input[5]["output"] != "ok" || req.Tools[0]["name"] != "a" {
		t.Fatalf("%s", b)
	}
	if !bytes.Equal(bytes.Replace(a, []byte("first"), []byte("second"), 1), b) {
		t.Fatalf("%s vs %s", a, b)
	}
}
func TestDeepSeekPrefixFallback(t *testing.T) {
	for _, input := range []string{`"prompt"`, `[{"type":"function_call_output","output":"ok"}]`} {
		body := []byte(`{"instructions":"base","input":` + input + `}`)
		if got := deepSeekPrefix(body, "extra"); !bytes.Equal(got, injectCodex(body, "extra")) {
			t.Fatalf("%s", got)
		}
	}
	for _, body := range []string{`{"tools":[{"name":"z","cache_control":{}},{"name":"a"}]}`, `{"tools":[{"name":"z"},{"type":"web_search"},{"name":"a"}]}`, mixedClaudeTurn} {
		if got := deepSeekPrefix([]byte(body), ""); string(got) != body {
			t.Fatalf("%s", got)
		}
	}
}

func TestDeepSeekNextTurnPreservesEarlierHistory(t *testing.T) {
	const history = `{"role":"user","content":"first"},{"role":"assistant","content":"answer"}`
	const second = `,{"role":"user","content":"second"}`
	const third = `,{"role":"assistant","content":"reply"},{"role":"user","content":"third"}`
	turns := func(tail, block string) []json.RawMessage {
		body := []byte(`{"input":[` + history + second + tail + `],"instructions":"stable"}`)
		var req struct{ Input []json.RawMessage }
		if err := json.Unmarshal(deepSeekPrefix(body, block), &req); err != nil {
			t.Fatal(err)
		}
		return req.Input
	}
	a, b := turns("", "old context"), turns(third, "fresh context")
	if len(a) != 4 || len(b) != 6 || !bytes.Equal(a[0], b[0]) || !bytes.Equal(a[1], b[1]) || !bytes.Equal(a[3], b[2]) || !bytes.Contains(b[4], []byte("fresh context")) || !bytes.Contains(b[5], []byte("third")) {
		t.Fatal("history or latest turn changed")
	}
}
