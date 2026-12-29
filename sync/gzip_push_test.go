package sync

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPushGzipsLargeBodies(t *testing.T) {
	var gotEncoding string
	var gotOps int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		body := io.Reader(r.Body)
		if gotEncoding == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer zr.Close()
			body = zr
		}
		var req struct {
			Ops []Op `json:"ops"`
		}
		if err := json.NewDecoder(body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotOps = len(req.Ops)
		json.NewEncoder(w).Encode(PushResult{Results: []OpResult{{OpID: "op1", Status: "accepted", Seq: 2}}, HeadSeq: 2, BaselineSeq: 1, BaselineEpoch: 1})
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok")
	big := strings.Repeat("x", 100*1024)
	res, err := c.Push(context.Background(), "prj", SchemaVersion, 1, []Op{{
		OpID: "op1", Table: "discussion_log", Key: `["d1"]`, Op: "insert", BaseVersion: 1,
		Payload: &big,
	}})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if gotEncoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip for large body", gotEncoding)
	}
	if gotOps != 1 || res.HeadSeq != 2 || len(res.Results) != 1 {
		t.Fatalf("server saw ops=%d res=%+v", gotOps, res)
	}

	// Small bodies stay uncompressed.
	small := "{}"
	_, err = c.Push(context.Background(), "prj", SchemaVersion, 1, []Op{{
		OpID: "op2", Table: "discussion_log", Key: `["d2"]`, Op: "insert", BaseVersion: 1, Payload: &small,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if gotEncoding != "" {
		t.Fatalf("small body Content-Encoding = %q, want empty", gotEncoding)
	}
}
