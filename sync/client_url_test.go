package sync

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type failingRoundTripper struct{ called bool }

func (f *failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	f.called = true
	return nil, errors.New("transport must not be called")
}

func TestSavedRemoteHTTPRejectedBeforeTransportAndCredential(t *testing.T) {
	root := t.TempDir()
	if err := SaveConfig(root, Config{
		Enabled: true, ProjectID: "p", ServerURL: "http://example.invalid",
	}); err != nil {
		t.Fatal(err)
	}
	c := NewDynamicClient("http://example.invalid", root)
	tokenCalls := 0
	c.TokenFn = func() string {
		tokenCalls++
		return "synthetic"
	}
	rt := &failingRoundTripper{}
	c.HTTP = &http.Client{Transport: rt}
	if _, err := c.Status(context.Background(), "p"); err == nil {
		t.Fatal("remote HTTP URL was accepted")
	}
	if rt.called {
		t.Fatal("remote HTTP URL reached the transport")
	}
	if tokenCalls != 0 {
		t.Fatalf("credential resolved %d times before URL validation, want 0", tokenCalls)
	}
}
