package db

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const maintHelperEnv = "AIPMC_MAINT_HELPER"
const openHolderEnv = "AIPMC_OPEN_HOLDER_ROOT"

// TestMaintenanceHelperProcess holds the maintenance lock in a child process
// until its stdin is closed.
func TestMaintenanceHelperProcess(t *testing.T) {
	dbPath := os.Getenv(maintHelperEnv)
	if dbPath == "" {
		t.Skip("helper process only")
	}
	lock, err := BeginMaintenance(dbPath, "test-helper")
	if err != nil {
		fmt.Println("HELPER_ERR:" + err.Error())
		os.Exit(2)
	}
	fmt.Println("MAINT_READY")
	rd := bufio.NewReader(os.Stdin)
	_, _ = rd.ReadString('\n')
	if err := lock.Release(); err != nil {
		fmt.Println("HELPER_ERR:" + err.Error())
		os.Exit(3)
	}
	fmt.Println("MAINT_RELEASED")
	os.Exit(0)
}

// TestOpenProjectHolderProcess is a long-lived cooperative client (the shape
// used by daemon/serve): it opens a project DB through the normal connector
// and keeps the pool alive until stdin closes.
func TestOpenProjectHolderProcess(t *testing.T) {
	root := os.Getenv(openHolderEnv)
	if root == "" {
		t.Skip("helper process only")
	}
	db, err := OpenProject(root)
	if err != nil {
		fmt.Println("HOLDER_ERR:" + err.Error())
		os.Exit(2)
	}
	fmt.Println("HOLDER_READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	if err := db.Close(); err != nil {
		fmt.Println("HOLDER_ERR:" + err.Error())
		os.Exit(3)
	}
	os.Exit(0)
}

// makeSchemaCurrentDB creates a minimal DB file whose user_version equals
// SCHEMA_VERSION, so OpenPath succeeds without running the full DDL.
func makeSchemaCurrentDB(t *testing.T, path string) {
	t.Helper()
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("PRAGMA user_version = " + strconv.Itoa(SCHEMA_VERSION)); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceOwnerCanOpenAndReleases(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pmai.db")
	makeSchemaCurrentDB(t, dbPath)

	lock, err := BeginMaintenance(dbPath, "test")
	if err != nil {
		t.Fatalf("BeginMaintenance: %v", err)
	}
	if _, err := os.Stat(MaintenanceMarkerPath(dbPath)); err != nil {
		t.Fatalf("marker missing while lock held: %v", err)
	}
	if err := CheckNotInMaintenance(dbPath); !errors.As(err, new(*MaintenanceError)) {
		t.Fatalf("same-process check = %v", err)
	}
	// Owner is allowed to open (Bind reopens the freshly installed baseline).
	d, err := lock.Open()
	if err != nil {
		t.Fatalf("OpenPath as maintenance owner: %v", err)
	}
	d.Close()
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Stat(MaintenanceMarkerPath(dbPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker still exists after Release: %v", err)
	}
	if err := CheckNotInMaintenance(dbPath); err != nil {
		t.Fatalf("check after release: %v", err)
	}
	// Double release must be a no-op.
	if err := lock.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
}

func TestMaintenanceStaleMarkerCleaned(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pmai.db")
	makeDataDir(t, dbPath)
	if err := os.WriteFile(MaintenanceMarkerPath(dbPath), []byte(`{"pid":999999,"reason":"crashed","started_at":"2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckNotInMaintenance(dbPath); err != nil {
		t.Fatalf("stale marker should not block: %v", err)
	}
	if _, err := os.Stat(MaintenanceMarkerPath(dbPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale marker not removed: %v", err)
	}
}

func makeDataDir(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceBlocksCachedSharedConnection(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, ".pmai", "data", "pmai.db")
	makeDataDir(t, dbPath)
	makeSchemaCurrentDB(t, dbPath)
	t.Cleanup(func() { invalidateSharedPath(dbPath) })
	d, err := SharedProject(root)
	if err != nil {
		t.Fatalf("SharedProject initial: %v", err)
	}
	if _, err := d.Exec(`SELECT 1`); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestMaintenanceHelperProcess", "-test.v")
	cmd.Env = append(os.Environ(), maintHelperEnv+"="+dbPath)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "is in use") {
		t.Fatalf("expected blocked maintenance, got %v %s", err, out)
	}
	if err := d.Ping(); err != nil {
		t.Fatal(err)
	}
	invalidateSharedPath(dbPath)
	// After release a fresh Shared connection works again.
	d2, err := SharedProject(root)
	if err != nil {
		t.Fatalf("SharedProject after release: %v", err)
	}
	if _, err := d2.Exec(`SELECT 1`); err != nil {
		t.Fatal(err)
	}
}

// A daemon/serve-like process holding a normal OpenProject pool must keep a
// shared maintenance lease for as long as its physical connection is alive.
// BeginMaintenance from another process must fail instead of replacing the DB.
func TestMaintenanceBlocksLongLivedOpenProjectConnection(t *testing.T) {
	root := t.TempDir()
	dbPath := ProjectDBPath(root)
	makeDataDir(t, dbPath)
	makeSchemaCurrentDB(t, dbPath)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestOpenProjectHolderProcess", "-test.v")
	cmd.Env = append(os.Environ(), openHolderEnv+"="+root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	ready := false
	for sc.Scan() {
		if sc.Text() == "HOLDER_READY" {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatalf("holder did not become ready: %v", sc.Err())
	}

	m, err := BeginMaintenance(dbPath, "test")
	if err == nil {
		_ = m.Release()
		t.Fatal("maintenance admitted while a long-lived OpenProject connection is alive")
	}
	var me *MaintenanceError
	if !errors.As(err, &me) || !me.Busy {
		t.Fatalf("BeginMaintenance err = %v, want busy *MaintenanceError", err)
	}

	fmt.Fprintln(stdin, "release")
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("holder exit: %v", err)
	}

	m, err = BeginMaintenance(dbPath, "after-holder")
	if err != nil {
		t.Fatalf("BeginMaintenance after holder exit: %v", err)
	}
	if err := m.Release(); err != nil {
		t.Fatalf("release maintenance: %v", err)
	}
}

func TestMaintenanceBlocksOtherProcessOpen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pmai.db")
	makeSchemaCurrentDB(t, dbPath)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestMaintenanceHelperProcess", "-test.v")
	cmd.Env = append(os.Environ(), maintHelperEnv+"="+dbPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	ready := false
	for sc.Scan() {
		line := sc.Text()
		if line == "MAINT_READY" {
			ready = true
			break
		}
		if strings.HasPrefix(line, "HELPER_ERR:") {
			t.Fatalf("helper: %s", line)
		}
	}
	if !ready {
		t.Fatalf("helper did not become ready: %v", sc.Err())
	}

	// While the child holds maintenance, another process (this test) must be
	// refused before opening the database.
	err = CheckNotInMaintenance(dbPath)
	var me *MaintenanceError
	if !errors.As(err, &me) {
		t.Fatalf("CheckNotInMaintenance = %v, want *MaintenanceError", err)
	}
	if _, err := OpenPath(dbPath); !errors.As(err, &me) {
		t.Fatalf("OpenPath during maintenance = %v, want *MaintenanceError", err)
	}
	// A second BeginMaintenance must also fail fast.
	if _, err := BeginMaintenance(dbPath, "second"); !errors.As(err, &me) {
		t.Fatalf("second BeginMaintenance = %v, want *MaintenanceError", err)
	}

	// Release the child and confirm normal access resumes.
	fmt.Fprintln(stdin, "release")
	stdin.Close()
	released := false
	for sc.Scan() {
		if strings.Contains(sc.Text(), "MAINT_RELEASED") {
			released = true
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper exit: %v", err)
	}
	if !released {
		t.Fatal("helper did not report MAINT_RELEASED")
	}
	if err := CheckNotInMaintenance(dbPath); err != nil {
		t.Fatalf("check after helper release: %v", err)
	}
	d, err := OpenPath(dbPath)
	if err != nil {
		t.Fatalf("OpenPath after release: %v", err)
	}
	d.Close()
}

func TestMaintenanceWaitsForPhysicalClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pmai.db")
	makeSchemaCurrentDB(t, path)
	pool, err := OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	if m, err := BeginMaintenance(path, "busy"); !errors.As(err, new(*MaintenanceError)) {
		if m != nil {
			m.Release()
		}
		t.Fatalf("maintenance admitted with a checked-out connection: %v", err)
	}
	if _, err := conn.ExecContext(t.Context(), "CREATE TABLE still_live(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	m, err := BeginMaintenance(path, "retry")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Release()
	if d, err := OpenPath(path); !errors.As(err, new(*MaintenanceError)) {
		if d != nil {
			d.Close()
		}
		t.Fatalf("unrelated same-process open allowed: %v", err)
	}
}

func TestMaintenanceBlocksLazyConnect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pmai.db")
	makeSchemaCurrentDB(t, path)
	pool, err := OpenProjectSQL(path, projectOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	lock, err := BeginMaintenance(path, "before first Ping")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if err := pool.Ping(); !errors.As(err, new(*MaintenanceError)) {
		t.Fatalf("delayed open during maintenance: %v", err)
	}
	owner, err := lock.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err == nil {
		t.Fatal("released lock with live owner connection")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(); err != nil {
		t.Fatal(err)
	}
	if d, err := lock.Open(); err == nil {
		d.Close()
		t.Fatal("released owner could reopen")
	}
}
