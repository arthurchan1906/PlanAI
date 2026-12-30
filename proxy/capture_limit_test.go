package proxy

import (
	"strings"
	"testing"
	"time"
)

func TestCaptureBodiesAreBounded(t *testing.T) {
	oldLog := captureLog
	captureLog = nil
	t.Cleanup(func() { captureLog = oldLog })

	hugeReq := []byte(strings.Repeat("R", captureMaxBodyBytes*3))
	id := startCapture("claude", "POST", "/v1/messages", "m", hugeReq, nil, nil, dedupStats{})
	finishCapture(id, 200, time.Millisecond, nil,
		strings.Repeat("B", captureMaxBodyBytes*4),
		strings.Repeat("E", captureMaxEventsBytes*3))

	captureMu.Lock()
	if len(captureLog) != 1 {
		captureMu.Unlock()
		t.Fatalf("capture entries = %d", len(captureLog))
	}
	e := captureLog[0]
	captureMu.Unlock()

	if e.ReqSize != len(hugeReq) {
		t.Fatalf("ReqSize = %d, want original %d", e.ReqSize, len(hugeReq))
	}
	if len(e.ReqBody) > captureMaxBodyBytes+64 || !strings.Contains(e.ReqBody, "truncated") {
		t.Fatalf("ReqBody not truncated: len=%d", len(e.ReqBody))
	}
	if len(e.RespBody) > captureMaxBodyBytes+64 || !strings.Contains(e.RespBody, "truncated") {
		t.Fatalf("RespBody not truncated: len=%d", len(e.RespBody))
	}
	if len(e.RespEvents) > captureMaxEventsBytes+64 || !strings.Contains(e.RespEvents, "truncated") {
		t.Fatalf("RespEvents not truncated: len=%d", len(e.RespEvents))
	}
}

func TestCappedBufferLimitsAndReportsFullWrite(t *testing.T) {
	var c cappedBuffer
	c.limit = 4
	n, err := c.Write([]byte("abcdefgh"))
	if err != nil || n != 8 {
		t.Fatalf("Write = %d %v, want 8 nil", n, err)
	}
	s := c.String()
	if !strings.HasPrefix(s, "abcd") || !strings.Contains(s, "truncated 4 bytes") {
		t.Fatalf("String = %q", s)
	}
}
