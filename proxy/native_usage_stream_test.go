package proxy

import (
	"strings"
	"testing"
)

// Long streams exceed the display capture cap, but incremental usage parsing
// must still see the final usage event (Anthropic message_delta / Responses
// response.completed).
func TestSSELineFeedKeepsFinalUsagePastCaptureCap(t *testing.T) {
	feed := newSSELineFeed(true)
	feed.write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":120,\"cache_read_input_tokens\":30,\"cache_creation_input_tokens\":10}}}\n\n"))
	// Push > captureMaxEventsBytes of padding events before the final delta.
	pad := "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"" + strings.Repeat("x", 1024) + "\"}}\n\n"
	for written := 0; written < captureMaxEventsBytes*2; written += len(pad) {
		feed.write([]byte(pad))
	}
	feed.write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":45}}\n\n"))
	got := feed.result()
	if got.PromptTokens != 160 || got.CompletionTokens != 45 {
		t.Fatalf("usage = %+v, want prompt=160 (120+30+10) completion=45", got)
	}
	if !got.CacheReported || got.CacheHitTokens != 30 || got.CacheCreationTokens != 10 {
		t.Fatalf("cache fields = %+v", got)
	}

	// Responses streaming final event: response.usage.
	feedR := newSSELineFeed(false)
	feedR.write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + strings.Repeat("y", 2048) + "\"}\n\n"))
	feedR.write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":200,\"output_tokens\":50}}}\n\n"))
	gotR := feedR.result()
	if gotR.PromptTokens != 200 || gotR.CompletionTokens != 50 {
		t.Fatalf("responses usage = %+v", gotR)
	}
}
