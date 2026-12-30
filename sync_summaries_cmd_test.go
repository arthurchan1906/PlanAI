package main

import (
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

func TestSyncSummariesConsent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	path, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec("INSERT INTO session_summaries(session_id,summary,created_at) VALUES ('s1','approved','2026')"); err != nil {
		t.Fatal(err)
	}
	if err := syncpkg.InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	command := func(ok bool, args ...string) {
		t.Helper()
		if err := syncSummariesCommand(path, root, args); (err == nil) != ok {
			t.Fatalf("%v: %v", args, err)
		}
	}
	command(false, "publish", "--all", "--yes")
	if err := syncpkg.SaveConfig(root, syncpkg.Config{ProjectID: "prj_test", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	command(false, "publish", "--yes")
	command(false, "publish", "--session-id", "", "--all", "--yes")
	command(false, "publish", "--session-id", "s1", "--all", "--yes")
	command(true, "publish", "--all")
	count := func(want int) {
		t.Helper()
		var n int
		if err := d.QueryRow("SELECT count(*) FROM shared_session_summaries").Scan(&n); err != nil || n != want {
			t.Fatalf("count %d, want %d: %v", n, want, err)
		}
	}
	count(0)
	command(true, "publish", "--session-id", "s1", "--yes")
	command(true, "list", "--session-id", "s1")
	command(false, "withdraw", "--session-id", "s1")
	count(1)
	command(true, "withdraw", "--session-id", "s1", "--yes")
	count(0)
}
