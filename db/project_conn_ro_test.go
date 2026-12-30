package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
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

func TestOpenProjectSQLRelativePathWithSpaces(t *testing.T) {
	base := t.TempDir()
	relPath := filepath.Join("rel dir", "pmai db.sqlite")
	absPath := filepath.Join(base, relPath)
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatal(err)
	}
	createPlainDB(t, absPath)
	t.Chdir(base)

	// Read-only open must resolve the relative path to an absolute file: URI
	// instead of file:///rel%20dir/... (which points at the filesystem root).
	ro, err := OpenProjectSQL(relPath, "?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("read-only relative open: %v", err)
	}
	var v string
	if err := ro.QueryRow(`SELECT v FROM kv WHERE k='a'`).Scan(&v); err != nil || v != "b" {
		ro.Close()
		t.Fatalf("read={%q,%v}, want {b,nil}", v, err)
	}
	if _, err := ro.Exec(`INSERT INTO kv (k, v) VALUES ('ro', 'no')`); err == nil {
		ro.Close()
		t.Fatal("write succeeded on relative read-only connection")
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	// Read-write open must also use an escaped absolute file: URI so spaces
	// and URI metacharacters in the path are not parsed as query syntax.
	rw, err := OpenProjectSQL(relPath, "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("read-write relative open: %v", err)
	}
	if _, err := rw.Exec(`INSERT INTO kv (k, v) VALUES ('c', 'd')`); err != nil {
		rw.Close()
		t.Fatalf("write on relative read-write connection: %v", err)
	}
	if err := rw.QueryRow(`SELECT v FROM kv WHERE k='c'`).Scan(&v); err != nil || v != "d" {
		rw.Close()
		t.Fatalf("read after write={%q,%v}, want {d,nil}", v, err)
	}
	if err := rw.Close(); err != nil {
		t.Fatal(err)
	}

	// ReadOnlySQLiteDSN resolves relative paths and escapes URI characters.
	dsn := ReadOnlySQLiteDSN(relPath, "?_pragma=busy_timeout(5000)")
	if !strings.HasPrefix(dsn, "file:///") || !strings.HasSuffix(dsn, "/rel%20dir/pmai%20db.sqlite?mode=ro&_pragma=busy_timeout(5000)") {
		t.Fatalf("ReadOnlySQLiteDSN(relative) = %q, want absolute escaped file URI", dsn)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM kv`).Scan(&n); err != nil {
		t.Fatalf("raw read-only open via DSN: %v", err)
	}
	if n != 2 {
		t.Fatalf("raw count = %d, want 2", n)
	}
}

func TestSQLiteFileURIEscapesSpecialChars(t *testing.T) {
	uri := sqliteFileURI("weird ?#% name.db")
	if !strings.HasPrefix(uri, "file:///") {
		t.Fatalf("URI is not absolute file URI: %q", uri)
	}
	if !strings.HasSuffix(uri, "/weird%20%3F%23%25%20name.db") {
		t.Fatalf("URI escaping = %q, want spaces/?/#/%% percent-encoded", uri)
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
