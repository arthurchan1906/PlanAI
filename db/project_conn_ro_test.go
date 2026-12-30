package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func createPlainDB(t *testing.T, path string) {
	t.Helper()
	d, err := sql.Open("sqlite", path+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO kv (k, v) VALUES ('a', 'b')`); err != nil {
		t.Fatal(err)
	}
}

func TestOpenProjectSQLReadOnlyHonorsMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pmai.db")
	createPlainDB(t, path)

	d, err := OpenProjectSQL(path, "?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer d.Close()
	var v string
	if err := d.QueryRow(`SELECT v FROM kv WHERE k='a'`).Scan(&v); err != nil || v != "b" {
		t.Fatalf("read: %q %v", v, err)
	}
	if _, err := d.Exec(`INSERT INTO kv (k, v) VALUES ('c', 'd')`); err == nil {
		t.Fatal("write succeeded on read-only connection")
	}

	// Missing database must fail instead of creating an empty file.
	missing := filepath.Join(dir, "missing.db")
	if _, err := OpenProjectSQL(missing, "?mode=ro"); err == nil {
		t.Fatal("read-only open of missing db succeeded")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("read-only open created missing db: %v", err)
	}
}

func TestOpenProjectSQLReadOnlyWorksInReadOnlyDir(t *testing.T) {
	base := t.TempDir()
	roDir := filepath.Join(base, "ro")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(roDir, "pmai.db")
	createPlainDB(t, path)
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	d, err := OpenProjectSQL(path, "?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open read-only in read-only dir: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM kv`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("query = %d %v", n, err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(MaintenanceLockPath(path)); !os.IsNotExist(err) {
		t.Fatalf("read-only open created maintenance lock file: %v", err)
	}
}
