//go:build windows

package sync

import (
	"database/sql"
	"testing"
)

// assertRow mirrors the helper in e2e_real_test.go (//go:build !windows) so
// the non-tagged lifecycle tests compile on Windows as well.
func assertRow(t *testing.T, db *sql.DB, query, want string) {
	t.Helper()
	var got string
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != want {
		t.Fatalf("%s = %q, want %q", query, got, want)
	}
}
