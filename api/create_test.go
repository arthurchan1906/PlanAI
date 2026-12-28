package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// Regression: POST canon/update used to swallow UpdateCanon errors
// (c, _ := ...) and reply 200 with a null body; failures must surface as 500.
func TestCanonUpdatePropagatesError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PMAI_HOME", home) // no pmai.db → UpdateCanon must fail

	s := New(Deps{})
	req := httptest.NewRequest("POST", "/pmai/canon/update", strings.NewReader(`{"add_scope":["a"]}`))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (error must propagate), body: %s", rec.Code, rec.Body.String())
	}
}

func TestMissingWriteTarget(t *testing.T) {
	t.Setenv("PMAI_HOME", t.TempDir())
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path, body, kind string }{
		{"POST", "threads/missing/items", `{"entity_type":"task","entity_id":"t"}`, "thread"},
		{"PATCH", "tasks/missing", `{"status":"todo"}`, "task"},
		{"PATCH", "ideas/missing", `{"status":"approved","note":"test"}`, "idea"},
	} {
		rec := httptest.NewRecorder()
		New(Deps{}).ServeHTTP(rec, httptest.NewRequest(c.method, "/pmai/"+c.path, strings.NewReader(c.body)))
		msg := rec.Body.String()
		if rec.Code != 404 || !strings.Contains(msg, c.kind) || !strings.Contains(msg, "missing") || strings.Contains(msg, "sql:") {
			t.Errorf("%s: %d %s", c.path, rec.Code, msg)
		}
	}
}
