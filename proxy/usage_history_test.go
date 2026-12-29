package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func isolateUsage(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	prev := usageHome
	usageHome = func() (string, error) { return home, nil }
	t.Cleanup(func() { usageHome = prev })
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("AIPMC_PROXY_TOKEN", "test-secret")
	t.Setenv("AIPMC_INJECT", "0")
}

func TestHourlyRetentionAndConcurrency(t *testing.T) {
	isolateUsage(t)
	now := time.Date(2026, 12, 31, 19, 30, 0, 0, time.Local)
	rec := TokenUsageRecord{Agent: "claude", Model: "A", PromptTokens: 100, CompletionTokens: 20, CacheReported: true, CacheHitTokens: 60, CacheCreationTokens: 10}
	for _, offset := range []int{-30, -29, -7, -6, -1, 0} {
		if err := saveUsage(now.AddDate(0, 0, offset), rec); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := saveUsage(now, rec); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for days, n := range map[int]int{1: 1, 7: 3, 30: 5} {
		rows, err := usageHistory(context.Background(), now, days)
		if err != nil || len(rows) != n {
			t.Fatalf("%dd: %+v %v", days, rows, err)
		}
		b := rows[n-1]
		if b.Calls != 9 || b.Input != 900 || b.Output != 180 || b.Hit != 540 || b.ReportedInput != 900 || b.Created != 90 || b.Measured != 9 {
			t.Fatalf("%+v", b)
		}
	}
}

func TestProxyUsageEndToEnd(t *testing.T) {
	isolateUsage(t)
	defer storeCfg(loadCfg())
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream        bool
			StreamOptions struct {
				Include bool `json:"include_usage"`
			} `json:"stream_options"`
			Model string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Stream {
			if !body.StreamOptions.Include {
				t.Error("missing stream_options.include_usage")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"usage":{"prompt_tokens":8,"completion_tokens":2}}`)
			fmt.Fprintln(w, `data: {"usage":{"prompt_tokens":20,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":8}}}`)
			fmt.Fprintln(w, "data: [DONE]")
		} else if body.Model == "unknown" {
			io.WriteString(w, "{}")
		} else {
			io.WriteString(w, `{"usage":{"prompt_tokens":10,"completion_tokens":3}}`)
		}
	}))
	defer upstream.Close()
	opts := Options{UpstreamURL: upstream.URL}
	h := NewHandler(opts)
	for _, body := range []string{`{"model":"chat","messages":[{"role":"user","content":"secret-prompt"}]}`, `{"model":"chat","stream":true}`, `{"model":"unknown"}`} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	// A fresh handler has access to the same persisted rollups.
	h = NewHandler(opts)
	for _, tc := range []struct {
		path string
		auth bool
		code int
	}{{"/proxy-usage", false, 200}, {"/__proxy/usage", false, 401}, {"/__proxy/usage?days=2", true, 400}, {"/__proxy/usage?days=7", true, 200}} {
		req := httptest.NewRequest("GET", tc.path, nil)
		if tc.auth {
			req.Header.Set("Authorization", "Bearer "+LocalToken())
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Fatalf("%s status %d", tc.path, w.Code)
		}
		for _, s := range []string{"secret-prompt", "test-secret"} {
			if strings.Contains(w.Body.String(), s) {
				t.Fatal("unexpected private data")
			}
		}
		if tc.code == 200 && tc.auth {
			var resp struct{ Rows []usageBucket }
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			var total usageBucket
			for _, b := range resp.Rows {
				total.Calls += b.Calls
				total.Measured += b.Measured
				total.Input += b.Input
				total.Output += b.Output
				total.Hit += b.Hit
				total.ReportedInput += b.ReportedInput
			}
			if total.Calls != 3 || total.Measured != 2 || total.Input != 30 || total.Output != 7 || total.Hit != 8 || total.ReportedInput != 20 {
				t.Fatalf("incorrect counters: %+v", resp)
			}
		}
	}
}

func TestIncludeUsageOptOut(t *testing.T) {
	for _, s := range []string{`{"stream":true,"stream_options":{"include_usage":false}}`, `{"stream":false}`} {
		if string(withStreamUsage([]byte(s))) != s {
			t.Fatalf("modified %s", s)
		}
	}
}

func TestStreamUsageUnsupportedFallback(t *testing.T) {
	isolateUsage(t)
	defer storeCfg(loadCfg())
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		requests = append(requests, string(b))
		if strings.Contains(string(b), "include_usage") {
			http.Error(w, "unsupported stream_options", 422)
			return
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	h := NewHandler(Options{UpstreamURL: srv.URL})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"stream":true,"model":"test","stream_options":{"other":true}}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") || len(requests) != 2 || !strings.Contains(requests[1], `"other":true`) {
		t.Fatalf("responses %d requests %v", w.Code, requests)
	}
	rows, err := usageHistory(context.Background(), time.Now(), 7)
	if err != nil || len(rows) != 1 || rows[0].Calls != 1 || rows[0].Measured != 0 {
		t.Fatalf("expected one unmetered call: %+v %v", rows, err)
	}
}
