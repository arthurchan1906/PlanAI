package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func credentialAPICall(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:8720"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestCredentialsAPIRejectsProfileTraversal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	s := New(Deps{})

	victim := filepath.Join(home, ".aipmc", "victim")
	if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := credentialAPICall(t, s, "POST", "/pmai/credentials", `{"action":"create-profile","profile":"../victim","password":"pw"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create-profile traversal = %d %s", rec.Code, rec.Body.String())
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "keep" {
		t.Fatalf("victim file changed: %q %v", got, err)
	}

	rec = credentialAPICall(t, s, "POST", "/pmai/credentials", `{"action":"delete-profile","profile":"../victim"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete-profile traversal = %d %s", rec.Code, rec.Body.String())
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "keep" {
		t.Fatalf("victim file deleted/changed: %q %v", got, err)
	}

	rec = credentialAPICall(t, s, "POST", "/pmai/credentials", `{"action":"unlock","profile":"../victim","password":"pw"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unlock traversal = %d %s", rec.Code, rec.Body.String())
	}

	rec = credentialAPICall(t, s, "GET", "/pmai/credentials?profile=..%2Fvictim", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("get credentials traversal = %d %s", rec.Code, rec.Body.String())
	}

	// Valid names still work.
	rec = credentialAPICall(t, s, "POST", "/pmai/credentials", `{"action":"create-profile","profile":"work-1","password":"pw"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create-profile valid = %d %s", rec.Code, rec.Body.String())
	}
	rec = credentialAPICall(t, s, "POST", "/pmai/credentials", `{"action":"delete-profile","profile":"work-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-profile valid = %d %s", rec.Code, rec.Body.String())
	}
}
