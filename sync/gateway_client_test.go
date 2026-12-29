package sync

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientInvokeModelHeaders(t *testing.T) {
	var gotProject, gotReqID, gotAgent, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/device/v1/models/m1/invoke" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotProject = r.Header.Get("X-Aipmc-Project-Id")
		gotReqID = r.Header.Get("X-Request-Id")
		gotAgent = r.Header.Get("X-Aipmc-Agent")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "devtok")
	resp, err := c.InvokeModel(context.Background(), "prj_a", "m1", []byte(`{"messages":[]}`), "req-1", "claude-code")
	if err != nil {
		t.Fatalf("InvokeModel: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || gotAuth != "Bearer devtok" || gotProject != "prj_a" || gotReqID != "req-1" || gotAgent != "claude-code" {
		t.Fatalf("headers status=%d auth=%q project=%q req=%q agent=%q", resp.StatusCode, gotAuth, gotProject, gotReqID, gotAgent)
	}
}
