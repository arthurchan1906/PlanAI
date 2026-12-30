package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	pmdb "aipmc/db"
	"aipmc/store"
)

// TestRealServerThreeDeviceE2E is the M2a acceptance test: it builds and
// launches the real sibling aipmc-server binary, then drives three SQLite
// databases (master A, bound device B, confirmed-bind device C) plus the
// server's own state DB through the real client.
//
// Opt-in (builds ../aipmc-server and binds a localhost port):
//
//	AIPMC_REAL_E2E=1 go test -count=1 -v -run TestRealServerThreeDeviceE2E ./sync
func TestRealServerThreeDeviceE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, dataDir := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_e2e"
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	setTestSyncToken(t, token)
	client := NewClient(baseURL, token)
	workerOpts := func(db *sql.DB) WorkerOptions {
		return WorkerOptions{DB: db, ProjectID: projectID, Client: client, Pause: 5 * time.Millisecond}
	}

	// ---- Device A: master, enables sync with a seeded baseline ----
	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbA, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d0','s0','user','claude-code','baseline','2026-12-28T00:00:00Z')`)
	link0ID := pmdb.CanonicalLinkID(`["task","t0","rel","idea","i0"]`)
	execT(t, dbA, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES (?, 'task','t0','rel','idea','i0','n0','2026-12-28T00:00:00Z')`, link0ID)
	enableRes, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "E2E",
	})
	if err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	if enableRes.BaselineSeq != 1 || enableRes.Counts["discussion_log"] != 1 || enableRes.Counts["links"] != 1 {
		t.Fatalf("enable result: %+v", enableRes)
	}
	if err := dbA.Close(); err != nil {
		t.Fatal(err)
	}

	// ---- Device B: fresh, bind (no confirmation needed) ----
	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	bindB, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	})
	if err != nil {
		t.Fatalf("Bind fresh B: %v", err)
	}
	if bindB.LocalHadData || bindB.ArchivedTo != "" {
		t.Fatalf("fresh bind result: %+v", bindB)
	}
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	assertState(t, dbB, 1, true)
	assertRow(t, dbB, "SELECT content FROM discussion_log WHERE id='d0'", "baseline")
	if got := pmdb.LoadProjects()[rootB].ProjectID; got != projectID {
		t.Fatalf("B project_id binding = %q", got)
	}

	// ---- Device C: has local data → confirm error, then --yes soft-discard ----
	rootC := filepath.Join(home, "projC")
	t.Setenv("PMAI_HOME", filepath.Join(rootC, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathC, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbC, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbC, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('local-c','s9','user','codex-cli','only-local','2026-12-28T00:00:02Z')`)
	// A second device with local history must NOT be allowed to adopt the
	// baseline via `sync enable`; it must use bind.
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbC, DBPath: dbPathC, ProjectRoot: rootC,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_c",
	}); err == nil || !strings.Contains(err.Error(), "sync bind") {
		t.Fatalf("EnableSync on foreign device err = %v, want sync bind guidance", err)
	}
	_ = dbC.Close()

	_, err = Bind(ctx, BindOptions{
		ProjectRoot: rootC, DBPath: dbPathC,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_c",
	})
	var ce *ConfirmError
	if !errors.As(err, &ce) {
		t.Fatalf("Bind without --yes err = %v, want *ConfirmError", err)
	}
	if ce.Local["discussion_log"] != 1 || ce.Baseline["discussion_log"] != 1 || ce.Baseline["links"] != 1 {
		t.Fatalf("confirm counts: local=%v baseline=%v", ce.Local, ce.Baseline)
	}
	resC, err := Bind(ctx, BindOptions{
		ProjectRoot: rootC, DBPath: dbPathC,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_c",
		AllowDiscard: true,
	})
	if err != nil {
		t.Fatalf("Bind with --yes: %v", err)
	}
	if resC.ArchivedTo == "" {
		t.Fatal("C was not archived")
	}
	if _, err := os.Stat(resC.ArchivedTo); err != nil {
		t.Fatalf("C archive missing: %v", err)
	}
	dbC, err = pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	assertRow(t, dbC, "SELECT content FROM discussion_log WHERE id='d0'", "baseline")
	assertCount(t, dbC, "SELECT COUNT(*) FROM discussion_log WHERE id='local-c'", 0)
	_ = dbC.Close()

	// ---- A writes (insert + link update + link insert); B pulls ----
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	dbA, err = pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	execT(t, dbA, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','from A','2026-12-28T01:00:00Z')`)
	execT(t, dbA, `UPDATE links SET note='n0-a' WHERE source_id='t0'`)
	link1ID := pmdb.CanonicalLinkID(`["task","t1","rel","idea","i1"]`)
	execT(t, dbA, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES (?, 'task','t1','rel','idea','i1','n1','2026-12-28T01:00:00Z')`, link1ID)
	stA, err := SyncOnce(ctx, workerOpts(dbA))
	if err != nil || stA.Pushed != 3 || stA.Accepted != 3 {
		t.Fatalf("A write push: %+v %v", stA, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	stB, err := SyncOnce(ctx, workerOpts(dbB))
	if err != nil || stB.Pulled != 3 || stB.Applied != 3 {
		t.Fatalf("B pull: %+v %v", stB, err)
	}
	assertRow(t, dbB, "SELECT content FROM discussion_log WHERE id='d1'", "from A")
	assertRow(t, dbB, "SELECT note FROM links WHERE source_id='t0'", "n0-a")
	assertRow(t, dbB, "SELECT note FROM links WHERE source_id='t1'", "n1")

	// ---- B writes; A pulls ----
	execT(t, dbB, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d2','s2','assistant','claude-code','from B','2026-12-28T02:00:00Z')`)
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Pushed != 1 || st.Accepted != 1 {
		t.Fatalf("B write push: %+v %v", st, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if stA, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || stA.Pulled != 1 || stA.Applied != 1 {
		t.Fatalf("A pull from B: %+v %v", stA, err)
	}
	assertRow(t, dbA, "SELECT content FROM discussion_log WHERE id='d2'", "from B")

	// ---- Conflict: A and B both edit the same link ----
	execT(t, dbA, `UPDATE links SET note='from A conflict' WHERE source_id='t1'`)
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Accepted != 1 {
		t.Fatalf("A conflict write: %+v %v", st, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	execT(t, dbB, `UPDATE links SET note='from B conflict' WHERE source_id='t1'`)
	stB, err = SyncOnce(ctx, workerOpts(dbB))
	if err != nil || stB.Conflicts != 1 {
		t.Fatalf("B conflict push: %+v %v", stB, err)
	}
	list, err := ListConflicts(dbB)
	if err != nil || len(list) != 1 {
		t.Fatalf("B conflicts: %+v %v", list, err)
	}
	if err := ResolveConflict(dbB, list[0].ID, ResolveAcceptRemote); err != nil {
		t.Fatalf("resolve accept_remote: %v", err)
	}
	assertRow(t, dbB, "SELECT note FROM links WHERE source_id='t1'", "from A conflict")
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Pushed != 0 {
		t.Fatalf("B sync after resolve: %+v %v", st, err)
	}
	// B edits and pushes; A pulls the resolved value.
	execT(t, dbB, `UPDATE links SET note='from B after resolve' WHERE source_id='t1'`)
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Accepted != 1 {
		t.Fatalf("B post-resolve push: %+v %v", st, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Pulled != 1 || st.Applied != 1 {
		t.Fatalf("A pull post-resolve: %+v %v", st, err)
	}
	assertRow(t, dbA, "SELECT note FROM links WHERE source_id='t1'", "from B after resolve")

	// ---- M2b: tasks field-level three-way merge ----
	execT(t, dbA, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('task-e2e','Task E2E','todo','P1','p','[]','[]','[]','','2026-12-28T03:00:00Z',NULL,'plan-1','2026-12-28T03:00:00Z')`)
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Accepted != 1 {
		t.Fatalf("A task insert push: %+v %v", st, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Pulled != 1 || st.Applied != 1 {
		t.Fatalf("B task pull: %+v %v", st, err)
	}
	assertRow(t, dbB, "SELECT title FROM tasks WHERE id='task-e2e'", "Task E2E")

	// A changes status; B changes title (from the old base) → auto field merge.
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	execT(t, dbA, `UPDATE tasks SET status='in_progress', updated_at='2026-12-28T04:00:00Z' WHERE id='task-e2e'`)
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Accepted != 1 {
		t.Fatalf("A task status push: %+v %v", st, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	execT(t, dbB, `UPDATE tasks SET title='Task by B', updated_at='2026-12-28T05:00:00Z' WHERE id='task-e2e'`)
	stB, err = SyncOnce(ctx, workerOpts(dbB))
	// One SyncOnce cycle merges and then drains the rebased op in the same
	// cycle (Merged + Accepted), so no follow-up push is needed.
	if err != nil || stB.Conflicts != 1 || stB.Merged != 1 || stB.Accepted != 1 {
		t.Fatalf("B task auto-merge + push: %+v %v", stB, err)
	}
	if list, _ := ListConflicts(dbB); len(list) != 0 {
		t.Fatalf("auto-merged task left a conflict: %+v", list)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Pulled != 1 || st.Applied != 1 {
		t.Fatalf("A task pull merged: %+v %v", st, err)
	}
	assertRow(t, dbA, "SELECT title FROM tasks WHERE id='task-e2e'", "Task by B")
	assertRow(t, dbA, "SELECT status FROM tasks WHERE id='task-e2e'", "in_progress")

	// ---- M2b: task_notes append-only sync ----
	execT(t, dbA, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('tn-e2e','task-e2e','note from A','append','2026-12-28T06:00:00Z')`)
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Accepted != 1 {
		t.Fatalf("A task note push: %+v %v", st, err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Pulled != 1 || st.Applied != 1 {
		t.Fatalf("B task note pull: %+v %v", st, err)
	}
	assertRow(t, dbB, "SELECT content FROM task_notes WHERE id='tn-e2e'", "note from A")

	// ---- Verify the server's own state DB (third database) ----
	statePath := filepath.Join(dataDir, "projects", projectID, "sync", "state.db")
	sdb, err := sql.Open("sqlite", statePath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	var baseline, head int64
	if err := sdb.QueryRow("SELECT baseline_seq, head_seq FROM _aipmc_server_meta WHERE id=1").Scan(&baseline, &head); err != nil {
		t.Fatalf("server meta: %v", err)
	}
	if baseline != 1 || head < 11 {
		t.Fatalf("server meta baseline=%d head=%d, want baseline=1 head>=11", baseline, head)
	}
	var payload string
	if err := sdb.QueryRow(`SELECT payload_json FROM _aipmc_server_current WHERE table_name='discussion_log' AND record_key='["d1"]'`).Scan(&payload); err != nil {
		t.Fatalf("server current d1: %v", err)
	}
	if !strings.Contains(payload, `"content":"from A"`) {
		t.Fatalf("server current d1 payload = %s", payload)
	}
	var linkNote string
	if err := sdb.QueryRow(`SELECT payload_json FROM _aipmc_server_current WHERE table_name='links' AND record_key='["task","t1","rel","idea","i1"]'`).Scan(&linkNote); err != nil {
		t.Fatalf("server current link t1: %v", err)
	}
	if !strings.Contains(linkNote, `"note":"from B after resolve"`) {
		t.Fatalf("server current link t1 = %s", linkNote)
	}
	var taskPayload string
	if err := sdb.QueryRow(`SELECT payload_json FROM _aipmc_server_current WHERE table_name='tasks' AND record_key='["task-e2e"]'`).Scan(&taskPayload); err != nil {
		t.Fatalf("server current task: %v", err)
	}
	if !strings.Contains(taskPayload, `"title":"Task by B"`) || !strings.Contains(taskPayload, `"status":"in_progress"`) {
		t.Fatalf("server current task payload = %s", taskPayload)
	}
}

// startRealServer builds and launches the sibling aipmc-server binary on a
// free localhost port and waits for /healthz. It returns the base URL and the
// server data dir.
func startRealServer(t *testing.T) (baseURL, dataDir string) {
	t.Helper()
	baseURL, dataDir, _ = startRealServerWithBinary(t)
	return
}

func startRealServerWithBinary(t *testing.T) (baseURL, dataDir, bin string) {
	t.Helper()
	serverDir, err := filepath.Abs(filepath.Join("..", "..", "aipmc-server"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(serverDir, "go.mod")); err != nil {
		t.Skipf("aipmc-server not found at %s: %v", serverDir, err)
	}
	bin = filepath.Join(t.TempDir(), "aipmc-server")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = serverDir
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build aipmc-server: %v\n%s", err, out)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	dataDir = t.TempDir()
	const (
		token = "e2e-token-20261228"
	)
	var srvLog strings.Builder
	cmd := exec.Command(bin, "serve", "--data-dir", dataDir, "--token", token, "--addr", addr)
	cmd.Stdout = &srvLog
	cmd.Stderr = &srvLog
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if t.Failed() {
			t.Logf("aipmc-server log:\n%s", srvLog.String())
		}
	})
	baseURL = "http://" + addr
	waitForHealth(t, baseURL)
	return baseURL, dataDir, bin
}

// TestRealLargeDBSyncDrill is the M2a full-scale acceptance drill: it copies
// a real v10 database (~170MB, 45k discussions + 2.3k links), runs
// enable → bind → two-way writes → pull against a real aipmc-server and
// verifies convergence and canonical link ids.
//
// Opt-in:
//
//	AIPMC_SYNC_DRILL_DB=/tmp/m1a-drill/m2src.db go test -count=1 -v -run TestRealLargeDBSyncDrill ./sync
func TestRealLargeDBSyncDrill(t *testing.T) {
	src := os.Getenv("AIPMC_SYNC_DRILL_DB")
	if src == "" {
		t.Skip("set AIPMC_SYNC_DRILL_DB=/path/to/v10/pmai.db to run the real large-DB drill")
	}
	if testing.Short() {
		t.Skip("large-DB drill skipped in -short mode")
	}
	baseURL, dataDir := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_drill"
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	client := NewClient(baseURL, token)
	workerOpts := func(db *sql.DB) WorkerOptions {
		return WorkerOptions{DB: db, ProjectID: projectID, Client: client, Pause: 10 * time.Millisecond}
	}

	// Device A: copy the source DB into a project layout. pmdb.Open() repairs
	// a v10 DB that is missing the sync tables (m2src.db is exactly that case)
	// and canonicalizes legacy link ids.
	rootA := filepath.Join(home, "projA")
	dbPathA := filepath.Join(rootA, ".pmai", "data", "pmai.db")
	if err := os.MkdirAll(filepath.Dir(dbPathA), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := copyFileSync(src, dbPathA); err != nil {
		t.Fatalf("copy drill db: %v", err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatalf("open drill db: %v", err)
	}
	defer dbA.Close()
	var rowsA, linksA, nonCanon int
	if err := dbA.QueryRow("SELECT COUNT(*) FROM discussion_log").Scan(&rowsA); err != nil {
		t.Fatal(err)
	}
	if err := dbA.QueryRow("SELECT COUNT(*) FROM links").Scan(&linksA); err != nil {
		t.Fatal(err)
	}
	var tasksA int
	if err := dbA.QueryRow("SELECT COUNT(*) FROM tasks").Scan(&tasksA); err != nil {
		t.Fatal(err)
	}
	var notesA int
	if err := dbA.QueryRow("SELECT COUNT(*) FROM task_notes").Scan(&notesA); err != nil {
		t.Fatal(err)
	}
	linkRows, err := dbA.Query(`SELECT id, json_array(source_type, source_id, relation, target_type, target_id) FROM links`)
	if err != nil {
		t.Fatal(err)
	}
	for linkRows.Next() {
		var id, key string
		if err := linkRows.Scan(&id, &key); err != nil {
			linkRows.Close()
			t.Fatal(err)
		}
		if id != pmdb.CanonicalLinkID(key) {
			nonCanon++
		}
	}
	if err := linkRows.Err(); err != nil {
		linkRows.Close()
		t.Fatal(err)
	}
	linkRows.Close()
	if nonCanon != 0 {
		t.Fatalf("%d/%d links are not canonical after repair", nonCanon, linksA)
	}
	t.Logf("device A: %d discussion_log, %d links (all canonical)", rowsA, linksA)

	start := time.Now()
	enableRes, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "Drill",
	})
	if err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	t.Logf("EnableSync (snapshot + upload + bootstrap): %s (baseline_seq=%d counts=%v)",
		time.Since(start).Round(time.Millisecond), enableRes.BaselineSeq, enableRes.Counts)
	if enableRes.BaselineSeq != 1 || enableRes.Counts["discussion_log"] != rowsA || enableRes.Counts["links"] != linksA {
		t.Fatalf("enable result: %+v", enableRes)
	}

	// Device B: fresh bind — downloads the large clean baseline.
	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	start = time.Now()
	bindRes, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	t.Logf("Bind (download + verify + install baseline): %s (local_total=%d baseline_total=%d)",
		time.Since(start).Round(time.Millisecond), bindRes.LocalTotal, bindRes.BaselineTotal)
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	assertState(t, dbB, 1, true)
	assertCount(t, dbB, "SELECT COUNT(*) FROM discussion_log", rowsA)
	assertCount(t, dbB, "SELECT COUNT(*) FROM links", linksA)

	// A writes one row + one link; B pulls.
	execT(t, dbA, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('drill-a','s-drill','user','codex-cli','from large A','2026-12-28T05:00:00Z')`)
	linkDrillID := pmdb.CanonicalLinkID(`["task","drill-t1","relates_to","idea","drill-i1"]`)
	execT(t, dbA, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES (?, 'task','drill-t1','relates_to','idea','drill-i1','drill-note','2026-12-28T05:00:00Z')`, linkDrillID)
	start = time.Now()
	stA, err := SyncOnce(ctx, workerOpts(dbA))
	if err != nil || stA.Accepted != 2 {
		t.Fatalf("A push: %+v %v", stA, err)
	}
	t.Logf("A SyncOnce (push %d + pull own): %s", stA.Accepted, time.Since(start).Round(time.Millisecond))
	start = time.Now()
	stB, err := SyncOnce(ctx, workerOpts(dbB))
	if err != nil || stB.Pulled != 2 || stB.Applied != 2 {
		t.Fatalf("B pull: %+v %v", stB, err)
	}
	t.Logf("B SyncOnce (pull %d applied): %s", stB.Applied, time.Since(start).Round(time.Millisecond))
	assertRow(t, dbB, "SELECT content FROM discussion_log WHERE id='drill-a'", "from large A")
	assertRow(t, dbB, "SELECT note FROM links WHERE source_id='drill-t1'", "drill-note")

	// B writes; A pulls.
	execT(t, dbB, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('drill-b','s-drill','assistant','claude-code','from large B','2026-12-28T06:00:00Z')`)
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Accepted != 1 {
		t.Fatalf("B push: %+v %v", st, err)
	}
	start = time.Now()
	stA2, err := SyncOnce(ctx, workerOpts(dbA))
	if err != nil || stA2.Pulled != 1 || stA2.Applied != 1 {
		t.Fatalf("A pull from B: %+v %v", stA2, err)
	}
	t.Logf("A SyncOnce (pull %d from B): %s", stA2.Applied, time.Since(start).Round(time.Millisecond))
	assertRow(t, dbA, "SELECT content FROM discussion_log WHERE id='drill-b'", "from large B")

	// Server state: head advanced and revisions cover baseline + 3 new rows.
	statePath := filepath.Join(dataDir, "projects", projectID, "sync", "state.db")
	sdb, err := sql.Open("sqlite", statePath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	var head, revCount int64
	if err := sdb.QueryRow("SELECT head_seq FROM _aipmc_server_meta WHERE id=1").Scan(&head); err != nil {
		t.Fatal(err)
	}
	if err := sdb.QueryRow("SELECT COUNT(*) FROM _aipmc_server_revisions").Scan(&revCount); err != nil {
		t.Fatal(err)
	}
	if head != 4 {
		t.Fatalf("server head_seq = %d, want 4", head)
	}
	if want := int64(rowsA + linksA + tasksA + notesA + 3); revCount != want {
		t.Fatalf("server revisions = %d, want %d", revCount, want)
	}
}

// TestRealServerUpgradeBackfillE2E simulates an M2a-era baseline (no tasks /
// task_notes in the registry) upgraded to v12: the server backfills revisions/
// current from baseline.db on the next sync request, the client re-seeds local
// tasks/task_notes revisions via EnsureSchema, and a subsequent edit pushes
// cleanly (base 1 == server rev 1) and converges to the other device.
func TestRealServerUpgradeBackfillE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, dataDir := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_upgrade"
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	client := NewClient(baseURL, token)

	// Device A: v12 DB with one task + one note, enabled onto the real server.
	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbA, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES ('t1','Task 1','todo','P1','phase1','[]','[]','[]','','2026-12-28T00:00:00Z',NULL,'plan-1','2026-12-28T00:00:00Z')`)
	execT(t, dbA, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('tn1','t1','note 1','append','2026-12-28T00:00:01Z')`)
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "Upgrade",
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	if err := dbA.Close(); err != nil {
		t.Fatal(err)
	}

	// Device B: fresh bind (receives the v12 baseline).
	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	// Simulate an M2a-era server baseline: tasks/task_notes were never in the
	// registry and have no revisions/current rows.
	statePath := filepath.Join(dataDir, "projects", projectID, "sync", "state.db")
	sdb, err := sql.Open("sqlite", statePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"DELETE FROM _aipmc_server_registry",
		"DELETE FROM _aipmc_server_revisions WHERE table_name IN ('tasks','task_notes')",
		"DELETE FROM _aipmc_server_current WHERE table_name IN ('tasks','task_notes')",
	} {
		if _, err := sdb.Exec(q); err != nil {
			sdb.Close()
			t.Fatalf("%s: %v", q, err)
		}
	}
	sdb.Close()

	// Any sync request triggers the server-side EnsureRegistryTables backfill.
	if _, err := client.Status(ctx, projectID); err != nil {
		t.Fatalf("status after simulated downgrade: %v", err)
	}
	sdb, err = sql.Open("sqlite", statePath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	assertCount(t, sdb, "SELECT COUNT(*) FROM _aipmc_server_revisions WHERE table_name='tasks'", 1)
	assertCount(t, sdb, "SELECT COUNT(*) FROM _aipmc_server_revisions WHERE table_name='task_notes'", 1)
	sdb.Close()

	// Client A: simulate the v10→v12 upgrade backfill (EnsureSchema/migrateSync).
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	dbA, err = pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	execT(t, dbA, "DELETE FROM _aipmc_sync_revisions WHERE table_name IN ('tasks','task_notes')")
	if err := pmdb.EnsureSchema(dbA); err != nil {
		t.Fatalf("EnsureSchema upgrade backfill: %v", err)
	}
	assertCount(t, dbA, "SELECT COUNT(*) FROM _aipmc_sync_revisions WHERE table_name='tasks' AND version=1", 1)
	assertCount(t, dbA, "SELECT COUNT(*) FROM _aipmc_sync_revisions WHERE table_name='task_notes' AND version=1", 1)

	// The post-upgrade edit uses base 1 and is accepted (no conflict).
	execT(t, dbA, `UPDATE tasks SET status='in_progress' WHERE id='t1'`)
	engA := &Engine{DB: dbA, ProjectID: projectID, Client: client}
	if sum, err := engA.PushOnce(ctx, 0); err != nil || sum.Accepted != 1 || sum.Conflict != 0 {
		t.Fatalf("post-upgrade push: %+v %v", sum, err)
	}

	// Device B pulls the post-upgrade edit.
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	engB := &Engine{DB: dbB, ProjectID: projectID, Client: client}
	if sum, err := engB.PullOnce(ctx, 0); err != nil || sum.Applied != 1 {
		t.Fatalf("post-upgrade pull: %+v %v", sum, err)
	}
	assertRow(t, dbB, "SELECT status FROM tasks WHERE id='t1'", "in_progress")
	assertRow(t, dbB, "SELECT content FROM task_notes WHERE id='tn1'", "note 1")
}

// TestRealBacklogSyncDrill pushes/pulls 2,000 pending discussion rows through
// the real server to exercise the batched loops (push limit 200, pull limit
// 50, pause 10ms) and verify convergence.
func TestRealBacklogSyncDrill(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, _ := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_backlog"
		rows      = 2000
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	client := NewClient(baseURL, token)
	workerOpts := func(db *sql.DB) WorkerOptions {
		return WorkerOptions{DB: db, ProjectID: projectID, Client: client, Pause: time.Millisecond}
	}

	// Device A: empty baseline enabled.
	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "Backlog",
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	tx, err := dbA.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < rows; i++ {
		if _, err := tx.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES (?, 's1', 'user', 'claude-code', 'backlog', '2026-12-28T00:00:00Z')`,
			fmt.Sprintf("bl-%04d", i)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	stA, err := SyncOnce(ctx, workerOpts(dbA))
	if err != nil || stA.Pushed != rows || stA.Accepted != rows {
		t.Fatalf("A backlog push: %+v %v", stA, err)
	}
	t.Logf("A pushed %d ops in %s", stA.Accepted, time.Since(start).Round(time.Millisecond))

	// Device B: fresh bind then pull the 2,000-change backlog in 50-row pages.
	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	start = time.Now()
	stB, err := SyncOnce(ctx, workerOpts(dbB))
	if err != nil || stB.Pulled != rows || stB.Applied != rows {
		t.Fatalf("B backlog pull: %+v %v", stB, err)
	}
	t.Logf("B pulled %d changes in %s", stB.Applied, time.Since(start).Round(time.Millisecond))
	assertCount(t, dbB, "SELECT COUNT(*) FROM discussion_log", rows)
	assertRow(t, dbB, "SELECT content FROM discussion_log WHERE id='bl-0000'", "backlog")
	assertRow(t, dbB, "SELECT content FROM discussion_log WHERE id='bl-1999'", "backlog")
	// A pulls its own 2,000 changes in the same cycle (cursor closed to head).
	if st, _ := LocalStateOf(dbA); st.Cursor == 0 {
		t.Fatalf("A cursor not advanced: %+v", st)
	}
}

// TestRealPullLatencyWithForegroundWrites measures foreground write latency on
// device B while a background PullOnce loop replays 2,000 remote changes in
// 50-row batches with a 10ms pause (SPIKE-ATTRIBUTION defaults), repeated for
// 3 rounds (M2c spike re-test).
func TestRealPullLatencyWithForegroundWrites(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, _ := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_latency"
		rows      = 2000
		rounds    = 3
		fgWrites  = 200
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	client := NewClient(baseURL, token)

	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "Latency",
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	engA := &Engine{DB: dbA, ProjectID: projectID, Client: client}

	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	engB := &Engine{DB: dbB, ProjectID: projectID, Client: client}

	var latencies []time.Duration
	for round := 0; round < rounds; round++ {
		tx, err := dbA.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < rows; i++ {
			if _, err := tx.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES (?, 's1', 'user', 'claude-code', 'latency', '2026-12-28T00:00:00Z')`,
				fmt.Sprintf("lat-%d-%04d", round, i)); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for {
			sum, err := engA.PushOnce(ctx, 200)
			if err != nil {
				t.Fatalf("round %d push: %v", round, err)
			}
			if sum.Accepted+sum.Duplicate == 0 {
				break
			}
		}

		var wg stdsync.WaitGroup
		pullErr := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				sum, err := engB.PullOnce(ctx, 50)
				if err != nil {
					pullErr <- err
					return
				}
				if !sum.HasMore || sum.Fetched == 0 {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		for i := 0; i < fgWrites; i++ {
			start := time.Now()
			if _, err := store.LogDiscussion("lat-sess", "user", "fixture", fmt.Sprintf("round %d write %d", round, i), "{}"); err != nil {
				t.Fatalf("round %d foreground write %d: %v", round, i, err)
			}
			latencies = append(latencies, time.Since(start))
		}
		wg.Wait()
		select {
		case err := <-pullErr:
			t.Fatalf("round %d pull: %v", round, err)
		default:
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	n := len(latencies)
	t.Logf("foreground writes n=%d p50=%s p95=%s p99=%s max=%s", n,
		latencies[n/2].Round(time.Microsecond),
		latencies[n*95/100].Round(time.Microsecond),
		latencies[n*99/100].Round(time.Microsecond),
		latencies[n-1].Round(time.Microsecond))
	assertCount(t, dbB, "SELECT COUNT(*) FROM discussion_log WHERE id LIKE 'lat-%'", rounds*rows)
	assertCount(t, dbB, "SELECT COUNT(*) FROM discussion_log WHERE source='fixture'", rounds*fgWrites)
}

// TestRealServerCommitsSyncE2E is the M3 acceptance test: a canonical commit
// and its commit_tasks relation created on A are bound by B, reviewed on B,
// and propagated back to A through the real server.
func TestRealServerCommitsSyncE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, _ := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_commits"
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	client := NewClient(baseURL, token)
	workerOpts := func(db *sql.DB) WorkerOptions {
		return WorkerOptions{DB: db, ProjectID: projectID, Client: client, Pause: 2 * time.Millisecond}
	}

	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, tid := range []string{"task-1", "task-2"} {
		execT(t, dbA, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at)
 VALUES (?, ?, 'in_progress', 'P1', 'p', '[]', '[]', '[]', '', '2026-01-01', '2026-01-01')`, tid, tid)
	}
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "Commits",
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	_ = dbA.Close()

	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: filepath.Join(rootB, ".pmai", "data", "pmai.db"),
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	// A records a commit + task relation through the normal store path.
	hash := strings.Repeat("d", 40)
	commit, err := store.CreateCommit(rootA, "commit from A", "", "", "", "main", hash,
		"task-1", "", "committed", "not_run", "pending", []string{"a.go"})
	if err != nil {
		t.Fatalf("CreateCommit A: %v", err)
	}
	cid := commit["id"].(string)
	dbA, err = pmdb.OpenProject(rootA)
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	key, err := pmdb.CommitRecordKey(dbA, hash)
	if err != nil {
		t.Fatal(err)
	}
	if want := pmdb.CanonicalCommitID(key); cid != want {
		t.Fatalf("commit id = %s, want %s", cid, want)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Accepted != 2 {
		t.Fatalf("A commit push: %+v %v", st, err)
	}

	dbB, err := pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Applied != 2 {
		t.Fatalf("B commit pull: %+v %v", st, err)
	}
	assertRow(t, dbB, "SELECT title FROM commits WHERE id='"+cid+"'", "commit from A")
	assertCount(t, dbB, "SELECT COUNT(*) FROM commit_tasks WHERE commit_id='"+cid+"'", 1)

	// A approves/passes, B rejects/fails and attaches a second task. B pushes
	// first; A's push then sees a contradictory remote verdict (approved vs
	// rejected, passed vs failed). The merge must NOT auto-pick the pass-like
	// value (that would bypass the review/done gate): it surfaces a field
	// conflict that A resolves explicitly.
	if _, err := store.UpdateCommitFor(rootA, cid, map[string]any{
		"review_status": "approved", "test_status": "passed",
	}); err != nil {
		t.Fatalf("UpdateCommitFor A: %v", err)
	}
	if _, err := store.UpdateCommitFor(rootB, cid, map[string]any{
		"review_status": "rejected", "test_status": "failed",
	}); err != nil {
		t.Fatalf("UpdateCommitFor B: %v", err)
	}
	if _, err := store.AttachCommitTask(rootB, cid, "task-2", "", nil); err != nil {
		t.Fatalf("AttachCommitTask B: %v", err)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Accepted != 2 {
		t.Fatalf("B review push: %+v %v", st, err)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Conflicts != 1 {
		t.Fatalf("A conflicting push: %+v %v", st, err)
	}
	conflicts, err := ListConflicts(dbA)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("A conflicts = %+v err=%v", conflicts, err)
	}
	if !strings.Contains(conflicts[0].Note, "review_status") || !strings.Contains(conflicts[0].Note, "test_status") {
		t.Fatalf("conflict fields = %q, want review_status+test_status", conflicts[0].Note)
	}
	if err := ResolveConflictSelect(dbA, conflicts[0].ID, map[string]string{
		"review_status": "local", "test_status": "local",
	}); err != nil {
		t.Fatalf("A ResolveConflictSelect: %v", err)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbA)); err != nil || st.Accepted != 1 {
		t.Fatalf("A resolved push: %+v %v", st, err)
	}
	assertRow(t, dbA, "SELECT review_status FROM commits WHERE id='"+cid+"'", "approved")
	assertRow(t, dbA, "SELECT test_status FROM commits WHERE id='"+cid+"'", "passed")
	assertCount(t, dbA, "SELECT COUNT(*) FROM commit_tasks WHERE commit_id='"+cid+"'", 2)
	// B pulls A's resolved result and converges.
	if st, err := SyncOnce(ctx, workerOpts(dbB)); err != nil || st.Applied != 1 {
		t.Fatalf("B resolved pull: %+v %v", st, err)
	}
	assertRow(t, dbB, "SELECT review_status FROM commits WHERE id='"+cid+"'", "approved")
	assertRow(t, dbB, "SELECT test_status FROM commits WHERE id='"+cid+"'", "passed")
}

// TestRealServerV12BaselineMigrationE2E covers the highest-risk M2→M3 upgrade
// path on the real server: a v12 baseline containing a legacy commit id, a
// link referencing it, and server-side links state is migrated in place when
// /sync/status opens the project. We then verify the sidecar digest and bind a
// fresh v13 device from the migrated baseline.
func TestRealServerV12BaselineMigrationE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, dataDir := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_v12migrate"
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	client := NewClient(baseURL, token)

	// Create a real project/baseline first.
	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token,
		ProjectID: projectID, DeviceID: "dev_a", ProjectName: "V12 Upgrade",
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	_ = dbA.Close()

	syncDir := filepath.Join(dataDir, "projects", projectID, "sync")
	basePath := filepath.Join(syncDir, "baseline.db")
	statePath := filepath.Join(syncDir, "state.db")
	hash := strings.Repeat("a", 40)
	// Simulate an M2 v12 baseline: legacy commit id, no commit_tasks, link to
	// the legacy commit, and old server-side link state.
	bdb, err := sql.Open("sqlite", basePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"DROP TABLE IF EXISTS commit_tasks",
		"PRAGMA user_version = 12",
		"DELETE FROM _aipmc_sync_revisions WHERE table_name IN ('commits','commit_tasks')",
		"DELETE FROM _aipmc_sync_outbox",
		`INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-legacy','v12 commit','','','','main','` + hash + `','task-1','','committed','auto','auto','[]','2026-01-01','2026-01-01')`,
		`INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
 VALUES ('link-legacy','commit','commit-legacy','fixes','bug','bug-1','n','2026-01-01')`,
	} {
		if _, err := bdb.Exec(q); err != nil {
			bdb.Close()
			t.Fatalf("baseline fixture: %s: %v", q, err)
		}
	}
	bdb.Close()
	oldKey := `["commit","commit-legacy","fixes","bug","bug-1"]`
	oldPayload := `{"id":"link-legacy","source_type":"commit","source_id":"commit-legacy","relation":"fixes","target_type":"bug","target_id":"bug-1","note":"n","created_at":"2026-01-01"}`
	sdb, err := sql.Open("sqlite", statePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"DELETE FROM _aipmc_server_registry WHERE table_name IN ('commits','commit_tasks')",
		"DELETE FROM _aipmc_server_revisions WHERE table_name IN ('commits','commit_tasks')",
		"DELETE FROM _aipmc_server_current WHERE table_name IN ('commits','commit_tasks')",
		`INSERT INTO _aipmc_server_revisions (table_name, record_key, version, deleted) VALUES ('links', '` + oldKey + `', 1, 0)`,
		`INSERT INTO _aipmc_server_current (table_name, record_key, version, deleted, payload_json) VALUES ('links', '` + oldKey + `', 1, 0, '` + oldPayload + `')`,
	} {
		if _, err := sdb.Exec(q); err != nil {
			sdb.Close()
			t.Fatalf("state fixture: %s: %v", q, err)
		}
	}
	sdb.Close()

	// Any sync request triggers EnsureRegistryTablesReport (in-place baseline
	// migration + server link-state remap + sidecar digest refresh).
	if _, err := client.Status(ctx, projectID); err != nil {
		t.Fatalf("status after v12 fixture: %v", err)
	}
	bdb, err = sql.Open("sqlite", basePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	key, err := pmdb.CommitRecordKey(bdb, hash)
	if err != nil {
		t.Fatal(err)
	}
	canonical := pmdb.CanonicalCommitID(key)
	var gotID, gotHash, linkSource, linkID, taskID string
	if err := bdb.QueryRow("SELECT id, commit_hash FROM commits").Scan(&gotID, &gotHash); err != nil {
		t.Fatal(err)
	}
	if err := bdb.QueryRow("SELECT task_id FROM commit_tasks WHERE commit_id=?", canonical).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if err := bdb.QueryRow("SELECT source_id, id FROM links WHERE source_type='commit'").Scan(&linkSource, &linkID); err != nil {
		t.Fatal(err)
	}
	bdb.Close()
	if gotID != canonical || gotHash != hash {
		t.Fatalf("migrated commit = (%s,%s), want (%s,%s)", gotID, gotHash, canonical, hash)
	}
	if taskID != "task-1" || linkSource != canonical || linkID == "link-legacy" || !strings.HasPrefix(linkID, "link-") {
		t.Fatalf("migrated relations: task=%q link=(%q,%q)", taskID, linkSource, linkID)
	}
	// baseline.json digest must match the rewritten file.
	raw, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	metaRaw, err := os.ReadFile(filepath.Join(syncDir, "baseline.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("baseline.json sha = %s, want %s", meta.SHA256, hex.EncodeToString(sum[:]))
	}

	// A fresh device binding the migrated v12 baseline must succeed and end up
	// on schema v13 with canonical commit/relation/link rows.
	rootB := filepath.Join(home, "projB")
	dbPathB := filepath.Join(rootB, ".pmai", "data", "pmai.db")
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	}); err != nil {
		t.Fatalf("Bind after migrated v12 baseline: %v", err)
	}
	dbB, err := sql.Open("sqlite", dbPathB+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	var version int
	if err := dbB.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != pmdb.SCHEMA_VERSION {
		t.Fatalf("B schema = %d %v, want %d", version, err, pmdb.SCHEMA_VERSION)
	}
	if err := dbB.QueryRow("SELECT id, commit_hash FROM commits").Scan(&gotID, &gotHash); err != nil {
		t.Fatal(err)
	}
	if err := dbB.QueryRow("SELECT task_id FROM commit_tasks WHERE commit_id=?", canonical).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if err := dbB.QueryRow("SELECT source_id FROM links WHERE source_type='commit'").Scan(&linkSource); err != nil {
		t.Fatal(err)
	}
	if gotID != canonical || gotHash != hash || taskID != "task-1" || linkSource != canonical {
		t.Fatalf("B migrated data = (%s,%s,%s,%s)", gotID, gotHash, taskID, linkSource)
	}
}

func waitForHealth(t *testing.T, baseURL string) {
	t.Helper()
	hc := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(10 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		resp, err := hc.Get(baseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			last = fmt.Errorf("healthz status %d", resp.StatusCode)
		} else {
			last = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("aipmc-server not healthy at %s: %v", baseURL, last)
}

func assertState(t *testing.T, db *sql.DB, cursor int64, enabled bool) {
	t.Helper()
	st, err := LocalStateOf(db)
	if err != nil {
		t.Fatalf("LocalStateOf: %v", err)
	}
	if st.Cursor != cursor || st.Enabled != enabled {
		t.Fatalf("sync state = %+v, want cursor=%d enabled=%v", st, cursor, enabled)
	}
}

func assertCount(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != want {
		t.Fatalf("%s = %d, want %d", query, got, want)
	}
}

func getSyncStatus(t *testing.T, baseURL, token, projectID string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/projects/"+projectID+"/sync/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("sync status = %d: %s", resp.StatusCode, b)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func postRebaseline(t *testing.T, baseURL, token, projectID string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/projects/"+projectID+"/sync/rebaseline", strings.NewReader(`{"confirm":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("rebaseline = %d: %s", resp.StatusCode, b)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRealServerRebaselineE2E covers the M3 follow-up on the real server:
// explicit rebaseline (baseline_seq = old head, epoch+1, changes cleared),
// stale-epoch rejection (409 → ErrRebindRequired → worker stops), status
// rebind_required, and Bind rebind preserving non-synced tables, local-only
// rows and replaying the pending outbox, then convergence across devices.
//
// Opt-in: AIPMC_REAL_E2E=1 go test -count=1 -v -run TestRealServerRebaselineE2E ./sync
func TestRealServerRebaselineE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" {
		t.Skip("set AIPMC_REAL_E2E=1 to run the real aipmc-server E2E")
	}
	if testing.Short() {
		t.Skip("real E2E skipped in -short mode")
	}
	baseURL, _ := startRealServer(t)
	const (
		token     = "e2e-token-20261228"
		projectID = "prj_rebaseline"
	)
	ctx := context.Background()
	home := t.TempDir()
	defer pmdb.ResetSharedForTest()
	t.Setenv("HOME", home)
	setTestSyncToken(t, token)
	client := NewClient(baseURL, token)
	workerOpts := func(db *sql.DB, epoch int64) WorkerOptions {
		return WorkerOptions{DB: db, ProjectID: projectID, Client: client, Pause: 2 * time.Millisecond, BaselineEpoch: epoch}
	}
	taskInsert := `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, roadmap_id, plan_id, created_at) VALUES (?, ?, 'in_progress', 'P1', 'p', '[]', '[]', '[]', '', '2026-12-29', NULL, 'plan-1', '2026-12-29')`

	// A (master): 2 tasks + a shared bug, then enable sync.
	rootA := filepath.Join(home, "projA")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	dbPathA, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	dbA, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbA, taskInsert, "task-1", "Task 1")
	execT(t, dbA, taskInsert, "task-2", "Task 2")
	execT(t, dbA, `INSERT INTO bugs (id, title, description, severity, status, created_at, updated_at) VALUES ('bug-a','bug A','d','major','open','2026-12-29','2026-12-29')`)
	if _, err := EnableSync(ctx, EnableOptions{
		DB: dbA, DBPath: dbPathA, ProjectRoot: rootA,
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_a", ProjectName: "Rebaseline",
	}); err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	execT(t, dbA, "INSERT INTO session_summaries(session_id,summary,review_json,created_at) VALUES ('rebind','approved','private','2026')")
	if n, err := PublishSummaries(dbA, "rebind", true); err != nil || n != 1 {
		t.Fatalf("publish %d %v", n, err)
	}
	dbA.Close()

	// B: fresh bind from the baseline.
	rootB := filepath.Join(home, "projB")
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: filepath.Join(rootB, ".pmai", "data", "pmai.db"),
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
	}); err != nil {
		t.Fatalf("Bind B: %v", err)
	}
	// v14 shares bugs, but session summaries remain private.
	dbBCheck, err := pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	assertCount(t, dbBCheck, `SELECT COUNT(*) FROM bugs WHERE id='bug-a'`, 1)
	assertCount(t, dbBCheck, `SELECT COUNT(*) FROM session_summaries`, 0)
	dbBCheck.Close()

	// A records a full-hash commit + relation; B creates a task; exchange so
	// head_seq > baseline_seq.
	hash := strings.Repeat("f", 40)
	commit, err := store.CreateCommit(rootA, "commit from A", "", "", "", "main", hash, "task-1", "", "committed", "not_run", "pending", []string{"a.go"})
	if err != nil {
		t.Fatalf("CreateCommit A: %v", err)
	}
	cid := commit["id"].(string)
	dbA, err = pmdb.OpenProject(rootA)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbA, 1)); err != nil || st.Accepted < 2 {
		t.Fatalf("A commit push: %+v %v", st, err)
	}
	dbA.Close()
	dbB, err := pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbB, taskInsert, "task-b", "Task B")
	if st, err := SyncOnce(ctx, workerOpts(dbB, 1)); err != nil || st.Accepted < 1 {
		t.Fatalf("B task push: %+v %v", st, err)
	}
	dbB.Close()
	dbA, err = pmdb.OpenProject(rootA)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbA, 1)); err != nil || st.Applied < 1 {
		t.Fatalf("A pull task-b: %+v %v", st, err)
	}
	assertCount(t, dbA, `SELECT COUNT(*) FROM tasks WHERE id='task-b'`, 1)
	dbA.Close()

	// Rebaseline on the real server.
	before := getSyncStatus(t, baseURL, token, projectID)
	oldHead := int64(before["head_seq"].(float64))
	if oldHead <= 1 {
		t.Fatalf("head_seq should exceed baseline_seq before rebaseline: %v", before)
	}
	res := postRebaseline(t, baseURL, token, projectID)
	if res["baseline_epoch"].(float64) != 2 || int64(res["baseline_seq"].(float64)) != oldHead {
		t.Fatalf("rebaseline response = %v (oldHead=%d)", res, oldHead)
	}
	after := getSyncStatus(t, baseURL, token, projectID)
	if after["baseline_epoch"].(float64) != 2 || int64(after["baseline_seq"].(float64)) != oldHead ||
		after["changes_count"].(float64) != after["head_seq"].(float64)-after["baseline_seq"].(float64) {
		t.Fatalf("status after rebaseline = %v", after)
	}

	// Old-epoch devices: SyncOnce → ErrRebindRequired; status rebind_required.
	for _, dev := range []struct {
		root string
	}{{rootA}, {rootB}} {
		db, err := pmdb.OpenProject(dev.root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SyncOnce(ctx, workerOpts(db, 1)); !errors.Is(err, ErrRebindRequired) {
			db.Close()
			t.Fatalf("%s SyncOnce with epoch 1 err = %v, want ErrRebindRequired", dev.root, err)
		}
		st, err := Status(ctx, db, dev.root)
		if err != nil || !st.RebindRequired || !strings.Contains(st.RebindHint, "aipmc sync bind --project-id "+projectID+" --yes") {
			db.Close()
			t.Fatalf("%s status = %+v err=%v", dev.root, st, err)
		}
		db.Close()
	}

	// B: pre-rebind local data (pending outbox task + local-only short commit + bug), then rebind.
	dbB, err = pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	execT(t, dbB, taskInsert, "task-b-local", "B local task")
	execT(t, dbB, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at) VALUES ('local-short','short','main','deadbeef','committed','auto','auto','[]','2026-12-29','2026-12-29')`)
	execT(t, dbB, `INSERT INTO bugs (id, title, description, severity, status, created_at, updated_at) VALUES ('bug-b','B bug','d','major','open','2026-12-29','2026-12-29')`)
	dbB.Close()
	resB, err := Bind(ctx, BindOptions{
		ProjectRoot: rootB, DBPath: filepath.Join(rootB, ".pmai", "data", "pmai.db"),
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_b",
		AllowDiscard: true,
	})
	if err != nil {
		t.Fatalf("rebind B: %v", err)
	}
	if resB.Rebind == nil || resB.Rebind.LocalOnlyRows < 1 || resB.Rebind.ReplayedOps < 1 {
		t.Fatalf("B rebind summary = %+v", resB.Rebind)
	}
	hasBugs := false
	for _, tbl := range resB.Rebind.NonSyncedTables {
		if tbl == "bugs" {
			hasBugs = true
		}
	}
	if hasBugs {
		t.Fatalf("B NonSyncedTables = %v", resB.Rebind.NonSyncedTables)
	}
	if cfg, _ := LoadConfig(rootB); cfg.BaselineEpoch != 2 || cfg.BaselineSeq != oldHead {
		t.Fatalf("B config after rebind: %+v", cfg)
	}
	dbB, err = pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	assertCount(t, dbB, "SELECT count(*) FROM shared_session_summaries WHERE summary='approved'", 1)
	assertCount(t, dbB, `SELECT COUNT(*) FROM bugs WHERE id IN ('bug-a','bug-b')`, 2)
	assertCount(t, dbB, `SELECT COUNT(*) FROM commits WHERE id='local-short'`, 1)
	assertCount(t, dbB, `SELECT COUNT(*) FROM tasks WHERE id='task-b-local'`, 1)
	if st, err := SyncOnce(ctx, workerOpts(dbB, 2)); err != nil || st.Accepted < 1 {
		t.Fatalf("B post-rebind push: %+v %v", st, err)
	}
	dbB.Close()

	// A: rebind (bug-a preserved) then pull B's replayed task.
	resA, err := Bind(ctx, BindOptions{
		ProjectRoot: rootA, DBPath: filepath.Join(rootA, ".pmai", "data", "pmai.db"),
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_a",
		AllowDiscard: true,
	})
	if err != nil {
		t.Fatalf("rebind A: %v", err)
	}
	if resA.Rebind == nil {
		t.Fatalf("A rebind summary missing")
	}
	dbA, err = pmdb.OpenProject(rootA)
	if err != nil {
		t.Fatal(err)
	}
	assertCount(t, dbA, "SELECT count(*) FROM shared_session_summaries WHERE summary='approved'", 1)
	assertCount(t, dbA, "SELECT count(*) FROM session_summaries WHERE review_json='private'", 1)
	assertCount(t, dbA, `SELECT COUNT(*) FROM bugs WHERE id='bug-a'`, 1)
	if st, err := SyncOnce(ctx, workerOpts(dbA, 2)); err != nil || st.Applied < 1 {
		t.Fatalf("A post-rebind pull: %+v %v", st, err)
	}
	assertCount(t, dbA, `SELECT COUNT(*) FROM tasks WHERE id='task-b-local'`, 1)
	dbA.Close()

	// C: brand-new device binds the new baseline generation.
	rootC := filepath.Join(home, "projC")
	t.Setenv("PMAI_HOME", filepath.Join(rootC, ".pmai"))
	if _, err := Bind(ctx, BindOptions{
		ProjectRoot: rootC, DBPath: filepath.Join(rootC, ".pmai", "data", "pmai.db"),
		ServerURL: baseURL, Token: token, ProjectID: projectID, DeviceID: "dev_c",
	}); err != nil {
		t.Fatalf("Bind C: %v", err)
	}
	if cfg, _ := LoadConfig(rootC); cfg.BaselineEpoch != 2 || cfg.BaselineSeq != oldHead {
		t.Fatalf("C config: %+v", cfg)
	}
	dbC, err := pmdb.OpenProject(rootC)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := SyncOnce(ctx, workerOpts(dbC, 2)); err != nil || st.Applied < 1 {
		t.Fatalf("C sync: %+v %v", st, err)
	}
	assertCount(t, dbC, `SELECT COUNT(*) FROM tasks WHERE id='task-b-local'`, 1)
	assertCount(t, dbC, `SELECT COUNT(*) FROM commits WHERE id='`+cid+`'`, 1)
	// C receives both bugs without private session data or short commits.
	assertCount(t, dbC, `SELECT COUNT(*) FROM bugs WHERE id IN ('bug-a','bug-b')`, 2)
	assertCount(t, dbC, "SELECT count(*) FROM shared_session_summaries WHERE summary='approved'", 1)
	assertCount(t, dbC, `SELECT COUNT(*) FROM session_summaries`, 0)
	assertCount(t, dbC, `SELECT COUNT(*) FROM commits WHERE id='local-short'`, 0)
	cfgC, err := LoadConfig(rootC)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := Audit(ctx, dbC, client, cfgC); err != nil || !rep.Match || rep.BaselineEpoch != 2 {
		t.Fatalf("audit after rebaseline: %+v %v", rep, err)
	}
	dbC.Close()

	// changes_count invariant after all traffic.
	final := getSyncStatus(t, baseURL, token, projectID)
	if final["changes_count"].(float64) != final["head_seq"].(float64)-final["baseline_seq"].(float64) {
		t.Fatalf("final status invariant broken: %v", final)
	}
}

// Fail after the server has staged the first fragment.
type interruptedUpload struct{ posts int }

func (tr *interruptedUpload) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/sync/chunk") {
		tr.posts++
		if tr.posts == 2 {
			req.Body.Close()
			return nil, io.ErrUnexpectedEOF
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestRealServerInterruptedUploadE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" || testing.Short() {
		t.Skip("requires AIPMC_REAL_E2E=1")
	}
	url, _ := startRealServer(t)
	const token = "e2e-token-20261228"
	const project = "prj_retry"
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setTestSyncToken(t, token)
	rootA, rootB := filepath.Join(home, "a"), filepath.Join(home, "b")
	t.Setenv("PMAI_HOME", filepath.Join(rootA, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	path, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	a, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := EnableSync(ctx, EnableOptions{DB: a, DBPath: path, ProjectRoot: rootA, ServerURL: url, Token: token, ProjectID: project, DeviceID: "dev_a", ProjectName: "Retry"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PMAI_HOME", filepath.Join(rootB, ".pmai"))
	if _, err := Bind(ctx, BindOptions{ProjectRoot: rootB, DBPath: filepath.Join(rootB, ".pmai", "data", "pmai.db"), ServerURL: url, Token: token, ProjectID: project, DeviceID: "dev_b"}); err != nil {
		t.Fatal(err)
	}
	b, err := pmdb.OpenProject(rootB)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	execT(t, a, legacyDecisionSQL, "small", "first")
	large := strings.Repeat("chunk", 120000)
	execT(t, a, legacyDecisionSQL, "large", large)
	client := NewClient(url, token)
	client.HTTP.Transport = &interruptedUpload{}
	opts := WorkerOptions{DB: a, ProjectID: project, Client: client, BaselineEpoch: 1, Pause: time.Millisecond}
	if _, err := SyncOnce(ctx, opts); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected interrupted upload, got %v", err)
	}
	assertCount(t, a, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 1)
	execT(t, a, "UPDATE decisions SET title='second' WHERE id='small'")
	opts.Client = NewClient(url, token)
	for _, d := range []*sql.DB{a, b} {
		opts.DB = d
		if st, err := SyncOnce(ctx, opts); err != nil || st.Conflicts != 0 || st.Errors != 0 {
			t.Fatalf("sync %+v: %v", st, err)
		}
		assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 0)
		assertRow(t, d, "SELECT title FROM decisions WHERE id='small'", "second")
		var got string
		if err := d.QueryRow("SELECT title FROM decisions WHERE id='large'").Scan(&got); err != nil || got != large {
			t.Fatalf("large payload length %d, err=%v", len(got), err)
		}
	}
	cfgB, err := LoadConfig(rootB)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := Audit(ctx, b, opts.Client, cfgB); err != nil || !rep.Match {
		t.Fatalf("audit after chunked upload: %+v %v", rep, err)
	}
}

// TestRealServerFullBackupE2E exercises the encrypted full-backup channel
// against the real aipmc-server binary: create full snapshot (including
// private tables) → encrypt → upload → list → download → decrypt/verify →
// delete. Opt-in: AIPMC_REAL_E2E=1.
func TestRealServerFullBackupE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" || testing.Short() {
		t.Skip("requires AIPMC_REAL_E2E=1")
	}
	baseURL, _ := startRealServer(t)
	const token = "e2e-token-20261228"
	const projectID = "prj_backup_e2e"
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dbPath := filepath.Join(home, "pmai.db")
	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE private_notes (id TEXT PRIMARY KEY, body TEXT)`,
		`INSERT INTO private_notes VALUES ('n1','real server private payload')`,
		`CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT)`,
		`INSERT INTO tasks VALUES ('t1','shared task')`,
		`PRAGMA user_version = 17`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()

	client := NewClient(baseURL, token)
	if err := client.RegisterProject(ctx, projectID, "Backup E2E"); err != nil {
		t.Fatalf("RegisterProject: %v", err)
	}
	tmp := t.TempDir()
	snap := filepath.Join(tmp, "full.db")
	ver, err := CreateFullBackupSnapshot(dbPath, snap)
	if err != nil {
		t.Fatalf("CreateFullBackupSnapshot: %v", err)
	}
	if ver != 17 {
		t.Fatalf("schema version = %d", ver)
	}
	enc := filepath.Join(tmp, "backup.aipmbk")
	size, sum, err := EncryptBackupFile(snap, enc, "e2e-recovery-pass-123")
	if err != nil {
		t.Fatalf("EncryptBackupFile: %v", err)
	}
	if raw, _ := os.ReadFile(enc); bytes.Contains(raw, []byte("real server private payload")) {
		t.Fatal("plaintext leaked into uploaded backup")
	}
	meta := BackupMeta{
		Format: BackupFormat, ProjectID: projectID, SchemaVersion: ver,
		DeviceID: "dev_e2e_backup", AppVersion: "e2e", CreatedAt: time.Now().UTC().Format(time.RFC3339),
		SizeBytes: size, SHA256: sum,
	}
	rec, err := client.UploadBackup(ctx, projectID, meta, enc)
	if err != nil {
		t.Fatalf("UploadBackup: %v", err)
	}
	if !strings.HasPrefix(rec.BackupID, "bkp_") || rec.SizeBytes != size || rec.SHA256 != sum || rec.SchemaVersion != 17 {
		t.Fatalf("upload record = %+v", rec)
	}
	list, err := client.ListBackups(ctx, projectID)
	if err != nil || len(list) != 1 || list[0].BackupID != rec.BackupID {
		t.Fatalf("ListBackups = %+v %v", list, err)
	}
	dl := filepath.Join(tmp, "download.aipmbk")
	dsum, dsize, err := client.DownloadBackup(ctx, projectID, rec.BackupID, dl)
	if err != nil || dsum != sum || dsize != size {
		t.Fatalf("DownloadBackup = %s %d %v", dsum, dsize, err)
	}
	dec := filepath.Join(tmp, "restored.db")
	if err := DecryptBackupFile(dl, dec, "e2e-recovery-pass-123"); err != nil {
		t.Fatalf("DecryptBackupFile: %v", err)
	}
	if v, err := VerifyRestoredBackupDB(dec); err != nil || v != 17 {
		t.Fatalf("VerifyRestoredBackupDB = %d %v", v, err)
	}
	rd, err := sql.Open("sqlite", dec)
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err := rd.QueryRow(`SELECT body FROM private_notes WHERE id='n1'`).Scan(&body); err != nil || body != "real server private payload" {
		t.Fatalf("restored private row = %q %v", body, err)
	}
	rd.Close()
	// Wrong passphrase cannot decrypt the downloaded ciphertext.
	if err := DecryptBackupFile(dl, filepath.Join(tmp, "wrong.db"), "wrong-passphrase"); err == nil {
		t.Fatal("wrong passphrase decrypted backup")
	}
	if err := client.DeleteBackup(ctx, projectID, rec.BackupID); err != nil {
		t.Fatalf("DeleteBackup: %v", err)
	}
	if _, _, err := client.DownloadBackup(ctx, projectID, rec.BackupID, filepath.Join(tmp, "gone.aipmbk")); err == nil {
		t.Fatal("deleted backup still downloadable")
	}
}
