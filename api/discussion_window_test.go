package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"aipmc/app"
	pmdb "aipmc/db"
)

func TestDiscussionSearchSince(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		since, days string
		want        string
		wantErr     bool
	}{
		{"", "", "2026-12-01T12:00:00", false},
		{"", "7", "2026-12-24T12:00:00", false},
		{"2026-01-01T00:00:00", "", "2026-01-01T00:00:00", false},
		{"all", "", "", false},
		{"", "all", "", false},
		{"all", "7", "", false},
		{"", "0", "", true},
		{"", "-3", "", true},
		{"", "abc", "", true},
	}
	for _, c := range cases {
		got, err := discussionSearchSince(c.since, c.days, now)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("discussionSearchSince(%q,%q) = %q, %v; want %q, err=%v", c.since, c.days, got, err, c.want, c.wantErr)
		}
	}
}

func TestDiscussionsRouteTimeWindow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PMAI_HOME", home)
	t.Setenv("AIPMC_LOG", "off")
	t.Cleanup(pmdb.ResetSharedForTest)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPath, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	recent := time.Now().AddDate(0, 0, -1).Format("2006-01-02T15:04:05")
	old := time.Now().AddDate(0, 0, -100).Format("2006-01-02T15:04:05")
	for _, row := range []struct{ id, created string }{{"disc-recent", recent}, {"disc-old", old}} {
		if _, err := d.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, metadata, created_at) VALUES (?, 's1', 'user', 'codex-cli', ?, '{}', ?)`,
			row.id, "windowkeyword "+row.id, row.created); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	s := New(Deps{App: app.New()})
	getTotal := func(query string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest("GET", "/pmai/discussions?"+query, nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", query, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		total, _ := out["total"].(float64)
		return int(total), out
	}

	if total, _ := getTotal("q=windowkeyword"); total != 1 {
		t.Fatalf("default 30d window total=%d, want 1 (recent only)", total)
	}
	if total, _ := getTotal("q=windowkeyword&days=7"); total != 1 {
		t.Fatalf("days=7 total=%d, want 1", total)
	}
	if total, _ := getTotal("q=windowkeyword&days=200"); total != 2 {
		t.Fatalf("days=200 total=%d, want 2", total)
	}
	if total, out := getTotal("q=windowkeyword&since=all"); total != 2 || out["since"] != "" {
		t.Fatalf("since=all total=%d since=%v, want 2 / empty", total, out["since"])
	}
	since := time.Now().AddDate(0, 0, -50).Format("2006-01-02T15:04:05")
	if total, out := getTotal("q=windowkeyword&since=" + url.QueryEscape(since)); total != 1 || out["since"] != since {
		t.Fatalf("explicit since total=%d since=%v, want 1 / %s", total, out["since"], since)
	}

	req := httptest.NewRequest("GET", "/pmai/discussions?days=abc", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid days status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
}
