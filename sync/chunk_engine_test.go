package sync

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestEnginePushChunkedOp(t *testing.T) {
	d := newTestDB(t)
	execT(t, d, `UPDATE _aipmc_sync_state SET enabled=1, remote=0, cursor=1 WHERE id=1`)
	payload := `{"id":"d-big","session_id":"s1","role":"user","source":"claude-code","content":"` + strings.Repeat("B", 600*1024) + `","metadata":"{}","created_at":"2026-12-28T00:00:02Z"}`
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES ('op-big','discussion_log','["d-big"]','insert',0,?,'','2026-01-01')`, payload)

	var mu sync.Mutex
	chunks := map[int]bool{}
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects/prj_test/sync/chunk" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req struct {
			ChunkID string `json:"chunk_id"`
			Index   int    `json:"index"`
			Total   int    `json:"total"`
			Data    string `json:"data"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		posts++
		chunks[req.Index] = true
		complete := len(chunks) == req.Total
		mu.Unlock()
		if !complete {
			json.NewEncoder(w).Encode(PushResult{Results: []OpResult{{OpID: req.ChunkID, Status: "chunk_pending"}}, BaselineSeq: 1, HeadSeq: 1, BaselineEpoch: 1})
			return
		}
		json.NewEncoder(w).Encode(PushResult{Results: []OpResult{{OpID: req.ChunkID, Status: "accepted", Seq: 2, Version: 2}}, BaselineSeq: 1, HeadSeq: 2, BaselineEpoch: 1})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok")
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: c, BaselineEpoch: 1}
	st, err := eng.PushOnce(context.Background(), 100)
	if err != nil {
		t.Fatalf("PushOnce: %v", err)
	}
	if st.Accepted != 1 || st.Sent != 1 {
		t.Fatalf("push summary = %+v", st)
	}
	if posts != 3 {
		t.Fatalf("chunk posts = %d, want 3", posts)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM _aipmc_sync_outbox`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox rows = %d %v", n, err)
	}
}

func TestEnginePullChunkedChange(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatalf("InitLocal: %v", err)
	}
	payload := `{"id":"d-remote","session_id":"s1","role":"user","source":"claude-code","content":"` + strings.Repeat("C", 600*1024) + `","embedding_json":"","metadata":"{}","thread_id":"","created_at":"2026-12-28T00:00:02Z"}`
	half := len(payload) / 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/projects/prj_test/sync/pull":
			json.NewEncoder(w).Encode(PullResult{
				Changes: []Change{{Seq: 2, OpID: "op-big", Table: "discussion_log", Key: `["d-remote"]`, Op: "insert", ChunkTotal: 2}},
				NextSeq: 2, HasMore: false, HeadSeq: 2, BaselineSeq: 1, BaselineEpoch: 1,
			})
		case r.URL.Path == "/api/v1/projects/prj_test/sync/chunk":
			idxStr := r.URL.Query().Get("index")
			idx, _ := strconv.Atoi(idxStr)
			part := payload[:half]
			if idx == 1 {
				part = payload[half:]
			}
			json.NewEncoder(w).Encode(map[string]any{"index": idx, "total": 2, "data": base64.StdEncoding.EncodeToString([]byte(part))})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok")
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: c, BaselineEpoch: 1}
	ps, err := eng.PullOnce(context.Background(), 50)
	if err != nil {
		t.Fatalf("PullOnce: %v", err)
	}
	if ps.Applied != 1 || ps.Fetched != 1 {
		t.Fatalf("pull summary = %+v", ps)
	}
	var content string
	if err := d.QueryRow(`SELECT content FROM discussion_log WHERE id='d-remote'`).Scan(&content); err != nil || len(content) != 600*1024 {
		t.Fatalf("reassembled row content len=%d err=%v", len(content), err)
	}
}
