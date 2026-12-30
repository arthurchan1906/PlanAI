package sync

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A push conflict whose payload the server omitted (current_payload_omitted)
// must be fetched via /sync/current-chunk before merge/conflict handling.
func TestPushConflictFetchesOmittedPayload(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d-omit','s1','user','claude-code','local','2026-01-01')`)
	remotePayload := `{"id":"d-omit","session_id":"s1","role":"user","source":"claude-code","content":"` +
		strings.Repeat("R", 600*1024) + `","embedding_json":"","metadata":"{}","thread_id":"","created_at":"2026-01-01"}`
	half := len(remotePayload) / 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			var req struct {
				Ops []Op `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			results := make([]OpResult, len(req.Ops))
			for i, op := range req.Ops {
				results[i] = OpResult{OpID: op.OpID, Status: "conflict", Version: 2, PayloadOmitted: true}
			}
			_ = json.NewEncoder(w).Encode(PushResult{Results: results, HeadSeq: 2, BaselineSeq: 1, BaselineEpoch: 1})
		case strings.HasSuffix(r.URL.Path, "/sync/current-chunk"):
			idx := 0
			if r.URL.Query().Get("index") == "1" {
				idx = 1
			}
			part := remotePayload[:half]
			if idx == 1 {
				part = remotePayload[half:]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"index": idx, "total": 2, "data": base64.StdEncoding.EncodeToString([]byte(part))})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: NewClient(srv.URL, "tok"), BaselineEpoch: 1}
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Conflict != 1 {
		t.Fatalf("PushOnce = %+v err=%v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 {
		t.Fatalf("conflicts = %+v err=%v", list, err)
	}
	if list[0].RemoteJSON == nil || *list[0].RemoteJSON != remotePayload {
		t.Fatalf("remote payload not fetched via current-chunk (len=%d)", func() int {
			if list[0].RemoteJSON == nil {
				return -1
			}
			return len(*list[0].RemoteJSON)
		}())
	}
}

// A push with more omitted conflicts than the per-batch budget must defer the
// overflow to later sync cycles (paused conflict keys free up the next push)
// instead of failing the whole batch and wedging sync forever.
func TestOmittedConflictBudgetDefersInsteadOfStalling(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	const total = 17
	for i := 0; i < total; i++ {
		execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES (?, 's1','user','claude-code','local','2026-01-01')`, fmt.Sprintf("d-budget-%d", i))
	}
	var mu sync.Mutex
	var pushSizes [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			var req struct {
				Ops []Op `json:"ops"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			mu.Lock()
			keys := make([]string, len(req.Ops))
			for i, op := range req.Ops {
				keys[i] = op.Key
			}
			pushSizes = append(pushSizes, keys)
			call := len(pushSizes)
			mu.Unlock()
			results := make([]OpResult, len(req.Ops))
			for i, op := range req.Ops {
				if call == 1 {
					results[i] = OpResult{OpID: op.OpID, Status: "conflict", Version: 2, PayloadOmitted: true}
				} else {
					cp := `{"id":"x"}`
					results[i] = OpResult{OpID: op.OpID, Status: "conflict", Version: 2, CurrentPayload: &cp}
				}
			}
			_ = json.NewEncoder(w).Encode(PushResult{Results: results, HeadSeq: 2, BaselineSeq: 1, BaselineEpoch: 1})
		case strings.HasSuffix(r.URL.Path, "/sync/current-chunk"):
			_ = json.NewEncoder(w).Encode(map[string]any{"index": 0, "total": 1, "data": base64.StdEncoding.EncodeToString([]byte(`{"id":"x"}`))})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: NewClient(srv.URL, "tok"), BaselineEpoch: 1}
	sum1, err := eng.PushOnce(context.Background(), 0)
	if err != nil {
		t.Fatalf("push1: %v", err)
	}
	if sum1.Conflict != maxOmittedConflictsPerPush {
		t.Fatalf("push1 conflicts = %d, want %d (17th deferred)", sum1.Conflict, maxOmittedConflictsPerPush)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != maxOmittedConflictsPerPush {
		t.Fatalf("conflicts after push1 = %d err=%v", len(list), err)
	}
	sum2, err := eng.PushOnce(context.Background(), 0)
	if err != nil {
		t.Fatalf("push2 (deferred) failed: %v", err)
	}
	if sum2.Conflict != 1 {
		t.Fatalf("push2 conflicts = %d, want 1", sum2.Conflict)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pushSizes) != 2 {
		t.Fatalf("push calls = %d, want 2", len(pushSizes))
	}
	if len(pushSizes[1]) != 1 {
		t.Fatalf("second push sent %d ops, want only the deferred one", len(pushSizes[1]))
	}
	list, err = ListConflicts(d)
	if err != nil || len(list) != total {
		t.Fatalf("conflicts after push2 = %d err=%v, want %d", len(list), err, total)
	}
}
