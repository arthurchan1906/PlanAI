package sessionmap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pmdb "aipmc/db"
)

func TestRecordLookupDelete(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Record("sess-1", "claude-code", "", root); err != nil {
		t.Fatalf("Record: %v", err)
	}
	e, ok := Lookup("sess-1")
	if !ok || e.ProjectRoot != root || e.Agent != "claude-code" {
		t.Fatalf("Lookup = %+v %v", e, ok)
	}
	// Empty/unknown session is ignored.
	if err := Record("", "claude-code", root, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup("missing"); ok {
		t.Fatal("missing session found")
	}
	// Expired entry (manually backdate) is rejected and pruned on next write.
	m := readAllUnlocked()
	e.UpdatedAt = time.Now().UTC().Add(-TTL - time.Hour).Format(time.RFC3339)
	m["sess-1"] = e
	writeRawForTest(t, m)
	if _, ok := Lookup("sess-1"); ok {
		t.Fatal("expired session returned")
	}
	if err := Record("sess-2", "codex-cli", root, root); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup("sess-1"); ok {
		t.Fatal("expired session not pruned")
	}
	if err := Delete("sess-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup("sess-2"); ok {
		t.Fatal("deleted session returned")
	}
}

// TestRecordWaitsForConcurrentLock: the mapping lock is non-blocking at the
// OS layer, so a hook that arrives while another hook is writing must wait
// briefly instead of returning ErrLockHeld and silently losing its mapping.
func TestRecordWaitsForConcurrentLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, lockPath, err := mapPaths()
	if err != nil {
		t.Fatal(err)
	}
	hold, err := pmdb.AcquireProcessLock(lockPath)
	if err != nil {
		t.Fatalf("hold map lock: %v", err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			hold.Release()
		}
	}
	t.Cleanup(release)

	done := make(chan error, 1)
	go func() {
		done <- Record("sess-contended", "codex-cli", "", root)
	}()
	select {
	case err := <-done:
		t.Fatalf("Record returned while another process held the map lock: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Record after lock release: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Record did not complete after map lock release")
	}
	if e, ok := Lookup("sess-contended"); !ok || e.ProjectRoot != root {
		t.Fatalf("contended mapping lost: %+v ok=%v", e, ok)
	}
}

func TestConcurrentRecordNoLostMappings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- Record(fmt.Sprintf("sess-%d", i), "codex-cli", "", root)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Record: %v", err)
		}
	}
	for i := 0; i < n; i++ {
		if e, ok := Lookup(fmt.Sprintf("sess-%d", i)); !ok || e.ProjectRoot != root {
			t.Fatalf("mapping sess-%d lost: %+v ok=%v", i, e, ok)
		}
	}
}

func writeRawForTest(t *testing.T, m map[string]Entry) {
	t.Helper()
	mapPath, _, err := mapPaths()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(mapPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
