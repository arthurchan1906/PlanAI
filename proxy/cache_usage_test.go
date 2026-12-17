package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClaudeCacheNested(t *testing.T) {
	body := "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":80,"cache_creation_input_tokens":10,"output_tokens":1}}}` + "\r\n\ndata:" + `{"type":"message_delta","usage":{"output_tokens":25}}`
	v := nativeUsage(body, true)
	in, out, hit, create := v.PromptTokens, v.CompletionTokens, v.CacheHitTokens, v.CacheCreationTokens
	if in != 100 || out != 25 || hit != 80 || create != 10 {
		t.Fatalf("input=%d output=%d hit=%d create=%d", in, out, hit, create)
	}
}

func TestChatUsageDetails(t *testing.T) {
	const usage = `{"prompt_tokens":70,"prompt_tokens_details":{"cached_tokens":56},"completion_tokens":12}`
	var got OpenAIUsage
	if err := json.Unmarshal([]byte(usage), &got); err != nil || got.CacheHitTokens != 56 {
		t.Fatalf("JSON usage %+v", got)
	}
	for event := range parseUpstreamSSE(strings.NewReader("data: {\"usage\":" + usage + "}\n\ndata: [DONE]\n\n")) {
		if event.Type == StreamDone && event.Usage.CacheHitTokens == 56 {
			return
		}
	}
	t.Fatal("missing cached tokens in SSE")
}

func TestCacheReportingPresence(t *testing.T) {
	for _, tc := range []struct {
		data       string
		claude     bool
		input, hit int
		reported   bool
	}{
		{`{"usage":{"input_tokens":80,"cache_read_input_tokens":20}}`, true, 100, 20, true},
		{`{"usage":{"input_tokens":80,"input_tokens_details":{"cached_tokens":0},"cache_read_input_tokens":9}}`, false, 80, 0, true},
		{`{"usage":{"input_tokens":80}}`, false, 80, 0, false},
		{`data: {"message":{"usage":{"input_tokens":100,"cache_read_input_tokens":0}}}
data: {"usage":{"input_tokens":10,"cache_read_input_tokens":90}}`, true, 100, 90, true},
	} {
		got := nativeUsage(tc.data, tc.claude)
		if got.PromptTokens != tc.input || got.CacheHitTokens != tc.hit || got.CacheReported != tc.reported {
			t.Errorf("%s: %+v", tc.data, got)
		}
	}
	for _, test := range []struct {
		data     string
		reported bool
		hit      int
	}{
		{`{"prompt_cache_hit_tokens":0}`, true, 0},
		{`{"prompt_cache_hit_tokens":42}`, true, 42},
		{`{"prompt_tokens":70}`, false, 0},
	} {
		var v OpenAIUsage
		if err := json.Unmarshal([]byte(test.data), &v); err != nil || v.CacheReported != test.reported || v.CacheHitTokens != test.hit {
			t.Errorf("%s: %+v", test.data, v)
		}
	}
}
