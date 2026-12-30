package proxy

import (
	"bufio"
	"strings"
	"testing"
)

func TestReadBoundedLine(t *testing.T) {
	br := bufio.NewReader(strings.NewReader("data: ok\nrest"))
	line, err := readBoundedLine(br, 32)
	if err != nil || string(line) != "data: ok\n" {
		t.Fatalf("line=%q err=%v", line, err)
	}
	br2 := bufio.NewReader(strings.NewReader(strings.Repeat("a", 100) + "\n"))
	if _, err := readBoundedLine(br2, 32); err != errLineTooLong {
		t.Fatalf("overlong line err = %v, want errLineTooLong", err)
	}
}

func TestParseUpstreamSSEEmitsErrorOnOverlongLine(t *testing.T) {
	big := "data: " + strings.Repeat("x", 3<<20) + "\n"
	sawError := false
	for ev := range parseUpstreamSSE(strings.NewReader(big)) {
		if ev.Type == StreamError {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("overlong SSE line must surface a StreamError (not a silent stop)")
	}
}

func TestParseUpstreamSSEEmitsErrorOnMissingTerminator(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	sawError, sawDone := false, false
	for ev := range parseUpstreamSSE(strings.NewReader(stream)) {
		if ev.Type == StreamError {
			sawError = true
		}
		if ev.Type == StreamDone {
			sawDone = true
		}
	}
	if !sawError || sawDone {
		t.Fatalf("sawError=%v sawDone=%v; truncated stream must not look like a normal Done", sawError, sawDone)
	}
}

func TestResponsesSSETerminal(t *testing.T) {
	cases := []struct {
		data string
		want bool
	}{
		{`{"type":"response.completed"}`, true},
		{`{"type":"response.failed"}`, true},
		{`{"type":"response.incomplete"}`, true},
		{`[DONE]`, true},
		{`{"type":"response.output_text.delta","delta":"response.completed"}`, false},
		{`{"type":"response.created"}`, false},
		{`not json`, false},
	}
	for _, c := range cases {
		if got := responsesSSETerminal([]byte(c.data)); got != c.want {
			t.Errorf("responsesSSETerminal(%q) = %v, want %v", c.data, got, c.want)
		}
	}
}
