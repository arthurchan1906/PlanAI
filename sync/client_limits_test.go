package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDownloadSizeHeaderCannotRaiseAbsoluteLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Snapshot-SHA256", strings.Repeat("0", 64))
		w.Header().Set("X-Snapshot-Size", strconv.FormatInt(syncDownloadMaxBytes+1, 10))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	_, _, err := NewClient(srv.URL, "tok").DownloadBaseline(context.Background(), "prj_test", filepath.Join(t.TempDir(), "b.db"))
	if err == nil || !strings.Contains(err.Error(), "exceeds client maximum") {
		t.Fatalf("err = %v, want absolute-limit rejection", err)
	}
}

func TestPushAcceptsLargeConflictPayload(t *testing.T) {
	big := strings.Repeat("x", 5<<20) // larger than the 4 MiB small-response limit
	body := `{"results":[{"op_id":"op1","status":"conflict","current_payload":"` + big + `"}],"head_seq":2,"baseline_seq":1,"baseline_epoch":1}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	out, err := NewClient(srv.URL, "tok").Push(context.Background(), "prj_test", SchemaVersion, 1,
		[]Op{{OpID: "op1", Table: "discussion_log", Key: `["d1"]`, Op: "update", BaseVersion: 0}})
	if err != nil || len(out.Results) != 1 || out.Results[0].Status != "conflict" ||
		out.Results[0].CurrentPayload == nil || len(*out.Results[0].CurrentPayload) < 5<<20 {
		t.Fatalf("push big conflict response = %+v err=%v", out.Results, err)
	}
}

func TestStatusRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat(" ", syncSmallResponseLimit+16)))
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, "tok").Status(context.Background(), "prj_test")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want response size limit error", err)
	}
}

func TestDownloadBaselineEnforcesSizeHeader(t *testing.T) {
	body := []byte("1234567890")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Snapshot-SHA256", strings.Repeat("0", 64))
		w.Header().Set("X-Snapshot-Size", "5") // lies: server sends 10 bytes
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	_, _, err := NewClient(srv.URL, "tok").DownloadBaseline(context.Background(), "prj_test", filepath.Join(t.TempDir(), "b.db"))
	if err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("err = %v, want size mismatch/exceeds error", err)
	}
}

func TestPullChunkCapsChunkCount(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/sync/pull") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"changes":[{"seq":2,"op_id":"op","table":"discussion_log","key":"[\"d1\"]","op":"insert","chunk_total":999999}],"next_seq":2,"has_more":false,"head_seq":2,"baseline_seq":1,"baseline_epoch":1}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	eng := &Engine{DB: d, ProjectID: "prj_test", Client: NewClient(srv.URL, "tok"), BaselineEpoch: 1}
	_, err := eng.PullOnce(context.Background(), 50)
	if err == nil || !strings.Contains(err.Error(), "chunk count") {
		t.Fatalf("err = %v, want chunk count cap error", err)
	}
}
