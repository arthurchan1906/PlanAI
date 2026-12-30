package sync

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

const bindMaintHelperEnv = "AIPMC_BIND_MAINT_HELPER"

func TestBindMaintenanceHelper(t *testing.T) {
	dbPath := os.Getenv(bindMaintHelperEnv)
	if dbPath == "" {
		t.Skip("helper process only")
	}
	lock, err := pmdb.BeginMaintenance(dbPath, "test-holder")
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

// TestBindRefusesDuringExternalMaintenance verifies Bind acquires the
// maintenance lock and backs off when another process is replacing the DB.
func TestBindRefusesDuringExternalMaintenance(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projMaintMaster")

	rootB, dbPathB := newLocalDevice(t, home, "projMaintBind")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestBindMaintenanceHelper", "-test.v")
	cmd.Env = append(os.Environ(), bindMaintHelperEnv+"="+dbPathB)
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
	if !scanUntil(t, sc, "MAINT_READY") {
		t.Fatal("helper did not acquire maintenance lock")
	}

	opts := BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: "http://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_bind", HTTP: hc,
		AllowDiscard: true,
	}
	_, berr := Bind(ctx, opts)
	var me *pmdb.MaintenanceError
	if !errors.As(berr, &me) {
		t.Fatalf("Bind during maintenance err = %v, want *pmdb.MaintenanceError", berr)
	}

	fmt.Fprintln(stdin, "release")
	stdin.Close()
	if !scanUntil(t, sc, "MAINT_RELEASED") {
		t.Fatal("helper did not release maintenance lock")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper exit: %v", err)
	}
	// Once maintenance is over, Bind succeeds and leaves no marker behind.
	if _, err := Bind(ctx, opts); err != nil {
		t.Fatalf("Bind after maintenance: %v", err)
	}
	if _, err := os.Stat(pmdb.MaintenanceMarkerPath(dbPathB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("maintenance marker left behind after Bind: %v", err)
	}
}

func scanUntil(t *testing.T, sc *bufio.Scanner, marker string) bool {
	t.Helper()
	for sc.Scan() {
		if sc.Text() == marker {
			return true
		}
	}
	return false
}

// TestBindRefusesWhileProjectSyncOwnerRuns verifies Bind cannot replace the
// database while aipmc daemon / serve sync worker owns the project sync lock.
func TestBindRefusesWhileProjectSyncOwnerRuns(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projOwnerMaster")
	rootB, dbPathB := newLocalDevice(t, home, "projOwnerBind")

	lock, err := pmdb.AcquireProcessLock(filepath.Join(rootB, ".pmai", "sync", "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	_, berr := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: "http://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_bind", HTTP: hc,
		AllowDiscard: true,
	})
	if berr == nil || !strings.Contains(berr.Error(), "sync worker/daemon") {
		t.Fatalf("Bind with running sync owner err = %v, want sync owner error", berr)
	}
	if _, statErr := os.Stat(pmdb.MaintenanceMarkerPath(dbPathB)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("maintenance marker left behind: %v", statErr)
	}
}

func TestBindRefusesLiveProjectConnection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, newFreshFakeServer(), home, "projLiveMaster")
	root, path := newLocalDevice(t, home, "projLiveBind")
	opts := BindOptions{ProjectRoot: root, DBPath: path, ServerURL: "http://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_bind", HTTP: hc, AllowDiscard: true}
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := Bind(t.Context(), opts); !errors.As(err, new(*pmdb.MaintenanceError)) {
		t.Fatalf("Bind with open connection: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Bind(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
}
