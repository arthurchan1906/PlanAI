package sync

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestAuditReadOnlyAndDrift(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFreshFakeServer()
	root, _ := bootstrapMaster(t, f, home, "master")
	d, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Fatalf("audit sent %s", r.Method)
		}
		f.ServeHTTP(w, r)
	})}}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	execT(t, d, "INSERT INTO session_summaries(session_id,summary,created_at) VALUES('s1','private-text','2026-12-30')")
	rep, err := Audit(t.Context(), d, c, cfg)
	if err != nil || !rep.Match || len(rep.Tables) != len(syncedTables) || rep.Sessions.SummaryRows != 1 || rep.Sessions.DiscussionSessions != 1 || rep.Sessions.WithSummary != 1 {
		t.Fatalf("clean: %+v %v", rep, err)
	}
	execT(t, d, "UPDATE discussion_log SET content='local-secret' WHERE id='d1'")
	execT(t, d, "INSERT INTO session_summaries(session_id,summary,review_json,created_at) VALUES('orphan','other private','raw-secret','2026-12-30')")
	insertTaskRow(t, d, "new", "pending-secret", "todo")
	before, err := LocalStateOf(d)
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Audit(t.Context(), d, c, cfg)
	if err != nil || rep.Match || rep.Tables["discussion_log"].Different != 1 || rep.Tables["tasks"].LocalOnly != 1 || rep.Pending != 1 || rep.Sessions.Unmatched != 1 || rep.Sessions.RawReviews != 1 {
		t.Fatalf("drift: %+v %v", rep, err)
	}
	b, _ := json.Marshal(rep)
	for _, s := range []string{"private-text", "local-secret", "pending-secret", "hello", "raw-secret", "orphan"} {
		if strings.Contains(string(b), s) {
			t.Fatalf("report exposed content")
		}
	}
	if after, err := LocalStateOf(d); err != nil || after != before {
		t.Fatalf("audit modified local state: %+v %v", after, err)
	}
	f.downloadEpochOverride = 3
	if _, err := Audit(t.Context(), d, c, cfg); err == nil {
		t.Fatal("accepted changed epoch")
	}
}

func TestAuditRejectsIncompleteHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	f := newFreshFakeServer()
	root, hc := bootstrapMaster(t, f, home, "master")
	d, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = hc
	f.head = 3
	f.chg = []Change{{Seq: 3, Table: "tasks", Key: `["gap"]`, Op: "delete"}}
	if rep, err := Audit(t.Context(), d, c, cfg); err == nil || rep.Match {
		t.Fatal("accepted a gap in history")
	}
	f.head = 1
	f.chg = nil
	c.HTTP = &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.ServeHTTP(w, r)
		if strings.HasSuffix(r.URL.Path, "/baseline") {
			f.head++
		}
	})}}
	if rep, err := Audit(t.Context(), d, c, cfg); err == nil || rep.Match {
		t.Fatal("accepted head change during audit")
	}
}

func TestAuditDigestNormalizesOrderAndPreservesIntegers(t *testing.T) {
	a, err := auditDigest(`{"title":"a&b","n":9007199254740992}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := auditDigest(`{"n":9007199254740992,"title":"a\u0026b"}`)
	if err != nil || a != b {
		t.Fatal("equivalent rows differ", err)
	}
	c, err := auditDigest(`{"n":9007199254740993,"title":"a&b"}`)
	if err != nil || a == c {
		t.Fatal("lost integer precision", err)
	}
	// REAL columns: SQLite encodes 1.0 while a Go-re-marshaled payload encodes 1;
	// the digest must treat them as equal without weakening integer precision.
	realA, err := auditDigest(`{"weight":1.0}`)
	if err != nil {
		t.Fatal(err)
	}
	realB, err := auditDigest(`{"weight":1}`)
	if err != nil || realA != realB {
		t.Fatal("equivalent REAL/integer encodings differ", err)
	}
}
