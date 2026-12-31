package mcp

import (
	"testing"

	"aipmc/ai"
)

// The MCP stdio process is long-lived. It must resolve the current App AI
// client on each use so unlocking/rotating credentials does not leave a stale
// client captured at process startup.
func TestMCPServerUsesLiveAIProvider(t *testing.T) {
	first := ai.NewClient("http://127.0.0.1:1/v1", "", "m1", "m1", "k1")
	second := ai.NewClient("http://127.0.0.1:2/v1", "", "m2", "m2", "k2")
	current := first
	s := NewServer(
		func() *ai.Client { return current },
		nil, nil, nil, nil, nil,
	)
	if got := s.currentAI(); got != first {
		t.Fatalf("currentAI = %p, want first %p", got, first)
	}
	current = second
	if got := s.currentAI(); got != second {
		t.Fatalf("currentAI = %p, want refreshed second %p", got, second)
	}
}
