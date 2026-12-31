package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestSyncClientRejectsHTTPRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"baseline_seq":1,"head_seq":1,"baseline_epoch":1}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()

	client := NewClient(redirector.URL, "tok")
	_, err := client.Status(context.Background(), "prj_test")
	if err == nil {
		t.Fatal("Status followed a redirect, want error")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was reached %d times", targetHits.Load())
	}
}
