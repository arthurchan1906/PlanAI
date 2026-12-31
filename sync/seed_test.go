package sync

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestEnableManifestGuards(t *testing.T) {
	for _, code := range []int{200, 403, 500} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			root, path := newLocalDevice(t, home, "guard")
			d, err := pmdb.OpenPath(path)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			f := newFreshFakeServer()
			f.registered = true
			checked := false
			hc := &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/projects":
					t.Error("attempted admin registration on existing project")
					w.WriteHeader(403)
				case "/device/v1/manifest":
					checked = true
					w.WriteHeader(code)
					writeJSONTest(w, map[string]any{"format": "shared-v1", "schema_version": SchemaVersion, "digest": "wrong"})
				default:
					if r.Method != "GET" {
						t.Errorf("unexpected upload: %s", r.URL.Path)
					}
					f.ServeHTTP(w, r)
				}
			})}}
			_, err = EnableSync(t.Context(), EnableOptions{DB: d, DBPath: path, ProjectRoot: root, ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc})
			if !checked || err == nil || !strings.Contains(err.Error(), "manifest") {
				t.Fatalf("manifest checked=%t err=%v", checked, err)
			}
			cfg, err := LoadConfig(root)
			if err != nil || cfg.PendingEnable || cfg.Enabled {
				t.Fatalf("unexpected local state %+v %v", cfg, err)
			}
		})
	}
}

func TestRealDeviceSeedBootstrap(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" || testing.Short() {
		t.Skip("requires AIPMC_REAL_E2E=1")
	}
	base, data, bin := startRealServerWithBinary(t)
	const pid = "prj_seed"
	if err := NewClient(base, "e2e-token-20261228").RegisterProject(t.Context(), pid, "seed"); err != nil {
		t.Fatal(err)
	}
	issue := func(name, actions string) (string, string) {
		t.Helper()
		out, err := exec.Command(bin, "device", "add", "--data-dir", data, "--name", name, "--projects", pid, "--actions", actions).Output()
		if err != nil {
			t.Fatal(err)
		}
		var token, id string
		for _, line := range strings.Split(string(out), "\n") {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch key {
			case "token":
				token = value
			case "device_id":
				id = value
			}
		}
		if token == "" || id == "" {
			t.Fatal("missing device credentials")
		}
		return token, id
	}
	token, id := issue("seed-device", "sync.exchange,sync.bootstrap")
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, path := newLocalDevice(t, home, "master")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	opts := EnableOptions{DB: d, DBPath: path, ProjectRoot: root, ServerURL: base, Token: token, ProjectID: pid, DeviceID: id}
	execT(t, d, `INSERT INTO session_summaries (session_id,summary,created_at) VALUES ('private','local summary','2026-12-30')`)
	insertTaskRow(t, d, "edit", "before", "todo")
	insertTaskRow(t, d, "remove", "to delete", "todo")
	opts.HTTP = &http.Client{Transport: dropBootstrapResponse{}}
	res, err := EnableSync(t.Context(), opts)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected interrupted bootstrap response, got %v", err)
	}
	cfg, err := LoadConfig(root)
	if err != nil || !cfg.PendingEnable || cfg.PendingSnapshotID != res.SnapshotID || cfg.Enabled {
		t.Fatalf("missing recovery marker: %v", err)
	}
	execT(t, d, "UPDATE tasks SET title='new title' WHERE id='edit'")
	execT(t, d, "DELETE FROM tasks WHERE id='remove'")
	insertTaskRow(t, d, "added", "new row", "todo")
	execT(t, d, "UPDATE discussion_log SET session_id='edited' WHERE id='local-only'")
	opts.HTTP = nil
	if _, err := EnableSync(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(root)
	if err != nil || cfg.PendingEnable || !cfg.Enabled || cfg.PendingSnapshotID != "" {
		t.Fatalf("unfinished recovery: %v", err)
	}

	// The consumed seed copy is removed once it has been installed as the baseline.
	seeds, err := filepath.Glob(filepath.Join(data, "projects", pid, "sync", "seeds", "*.json"))
	if err != nil || len(seeds) != 0 {
		t.Fatalf("consumed seed still on disk: count %d, %v", len(seeds), err)
	}
	st, err := NewClient(base, token).Status(t.Context(), pid)
	if err != nil || !st.HasBaseline || st.BaselineSnapshotID != res.SnapshotID || st.BaselineDeviceID != id {
		t.Fatalf("baseline %+v %v", st, err)
	}
	if again, err := EnableSync(t.Context(), opts); err != nil || !again.AlreadyReady {
		t.Fatalf("retry: %+v %v", again, err)
	}
	secondToken, secondID := issue("join-device", "sync.exchange,sync.baseline")
	dest := filepath.Join(home, "second")
	destDB := filepath.Join(dest, ".pmai", "data", "pmai.db")
	if _, err := Bind(t.Context(), BindOptions{ProjectRoot: dest, DBPath: destDB, ServerURL: base, Token: secondToken, ProjectID: pid, DeviceID: secondID}); err != nil {
		t.Fatal(err)
	}
	joined, err := pmdb.OpenPath(destDB)
	if err != nil {
		t.Fatal(err)
	}
	defer joined.Close()
	assertCount(t, joined, `SELECT COUNT(*) FROM discussion_log WHERE id='local-only'`, 1)
	assertCount(t, joined, `SELECT COUNT(*) FROM session_summaries`, 0)
	assertCount(t, d, `SELECT COUNT(*) FROM session_summaries WHERE session_id='private'`, 1)
	assertCount(t, joined, "SELECT COUNT(*) FROM tasks WHERE id='remove'", 1)
	first, err := SyncOnce(t.Context(), WorkerOptions{DB: d, ProjectID: pid, Client: NewClient(base, token), BaselineEpoch: st.BaselineEpoch})
	if err != nil || first.Accepted != 4 || first.Conflicts != 0 || first.Errors != 0 {
		t.Fatalf("publish recovered edits: %+v %v", first, err)
	}
	joinedCfg, err := LoadConfig(dest)
	if err != nil {
		t.Fatal(err)
	}
	auditClient := NewClient(base, secondToken)
	stale, err := Audit(t.Context(), joined, auditClient, joinedCfg)
	if err != nil || stale.Match || stale.Tables["tasks"].LocalOnly != 1 || stale.Tables["tasks"].RemoteOnly != 1 || stale.Tables["tasks"].Different != 1 || stale.Tables["discussion_log"].Different != 1 {
		t.Fatalf("audit before pull: %+v %v", stale, err)
	}
	if _, err := SyncOnce(t.Context(), WorkerOptions{DB: joined, ProjectID: pid, Client: NewClient(base, secondToken), BaselineEpoch: st.BaselineEpoch}); err != nil {
		t.Fatal(err)
	}
	assertCount(t, joined, "SELECT COUNT(*) FROM tasks WHERE id='remove'", 0)
	assertCount(t, joined, "SELECT COUNT(*) FROM tasks WHERE id='edit' AND title='new title'", 1)
	assertCount(t, joined, "SELECT COUNT(*) FROM tasks WHERE id='added' AND title='new row'", 1)
	assertCount(t, joined, "SELECT COUNT(*) FROM discussion_log WHERE id='local-only' AND session_id='edited'", 1)
	clean, err := Audit(t.Context(), joined, auditClient, joinedCfg)
	if err != nil || !clean.Match {
		t.Fatalf("audit after pull: %+v %v", clean, err)
	}
	assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 0)
	a := WorkerOptions{DB: d, ProjectID: pid, Client: NewClient(base, token), BaselineEpoch: st.BaselineEpoch}
	b := WorkerOptions{DB: joined, ProjectID: pid, Client: auditClient, BaselineEpoch: st.BaselineEpoch}
	exchange := func(o WorkerOptions, conflict bool) {
		t.Helper()
		result, err := SyncOnce(t.Context(), o)
		if err != nil || result.Errors != 0 || (result.Conflicts > 0) != conflict {
			t.Fatalf("summary exchange %+v %v", result, err)
		}
	}
	publish := func(db *sql.DB) {
		t.Helper()
		if n, err := PublishSummaries(db, "private", true); err != nil || n != 1 {
			t.Fatalf("publish %d %v", n, err)
		}
	}
	publish(d)
	exchange(a, false)
	exchange(b, false)
	assertCount(t, joined, "SELECT count(*) FROM shared_session_summaries WHERE summary='local summary'", 1)
	assertCount(t, joined, "SELECT count(*) FROM session_summaries", 0)
	execT(t, d, "UPDATE session_summaries SET summary='A edit' WHERE session_id='private'")
	execT(t, joined, "INSERT INTO session_summaries(session_id,summary,created_at) VALUES ('private','B edit','2026-12-30')")
	publish(d)
	publish(joined)
	exchange(a, false)
	exchange(b, true)
	conflicts, err := ListConflicts(joined)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("conflicts %v %v", conflicts, err)
	}
	if err := WithdrawSummary(joined, "private"); err == nil {
		t.Fatal("withdrew conflicted publication")
	}
	if err := ResolveConflict(joined, conflicts[0].ID, ResolveAcceptRemote); err != nil {
		t.Fatal(err)
	}
	assertCount(t, joined, "SELECT count(*) FROM shared_session_summaries WHERE summary='A edit'", 1)
	if err := WithdrawSummary(d, "private"); err != nil {
		t.Fatal(err)
	}
	exchange(a, false)
	exchange(b, false)
	assertCount(t, joined, "SELECT count(*) FROM shared_session_summaries", 0)
	assertCount(t, joined, "SELECT count(*) FROM session_summaries WHERE summary='B edit'", 1)
	if n, err := PublishSummaries(d, "", true); err != nil || n != 0 {
		t.Fatalf("republished withdrawal %d %v", n, err)
	}

}

type dropBootstrapResponse struct{}

func (dropBootstrapResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil && strings.HasSuffix(req.URL.Path, "/sync/bootstrap") && resp.StatusCode == http.StatusCreated {
		resp.Body.Close()
		return nil, io.ErrUnexpectedEOF
	}
	return resp, err
}

func TestSeedRejectsInvalidReceiptWithoutFallback(t *testing.T) {
	file := filepath.Join(t.TempDir(), "seed.db")
	if err := os.WriteFile(file, []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	meta := SnapshotMeta{ProjectID: "prj_test", SnapshotID: "snap_test", SchemaVersion: SchemaVersion, SizeBytes: 6, SHA256: "expected"}
	for _, code := range []int{201, 403, 404, 500} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			c := NewClient("https://aipmc.test", "tok")
			calls := 0
			c.HTTP = &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/device/v1/projects/prj_test/seeds" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Fatal(err)
				}
				w.WriteHeader(code)
				writeJSONTest(w, map[string]any{"seed_id": "seed_1", "project_id": meta.ProjectID, "snapshot_id": meta.SnapshotID, "schema_version": SchemaVersion, "op_id": meta.SnapshotID, "format": "shared-v1", "size_bytes": 6, "sha256": "mismatch"})
			})}}
			if _, err := c.uploadBaseline(t.Context(), meta, file, true); err == nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

// TestSharedV17DigestPinnedToServerManifest pins the client contract digest to
// the value asserted by aipmc-server/syncsvc/manifest_test.go. A change to the
// shared table registry on either side must update both pins (and the schema
// version) together.
func TestSharedV17DigestPinnedToServerManifest(t *testing.T) {
	const serverPinned = "sha256:f497399dcc8820e60fffb3fa4ca384c41b629e17c42ba1c640f03677603d2e0b"
	if sharedV17Digest != serverPinned {
		t.Fatalf("client sharedV17Digest = %q, want %q pinned with aipmc-server/syncsvc/manifest_test.go", sharedV17Digest, serverPinned)
	}
}

// TestRealServerV16MemoryTablesE2E verifies the v16 memory tables end to end
// against the real server: seed validation/baseline, bind to a second device,
// incremental push/pull (incl. integer-PK canon/canon_items), delete and audit.
func TestRealServerV16MemoryTablesE2E(t *testing.T) {
	if os.Getenv("AIPMC_REAL_E2E") != "1" || testing.Short() {
		t.Skip("requires AIPMC_REAL_E2E=1")
	}
	base, data, bin := startRealServerWithBinary(t)
	const pid = "prj_v16"
	if err := NewClient(base, "e2e-token-20261228").RegisterProject(t.Context(), pid, "v16"); err != nil {
		t.Fatal(err)
	}
	issue := func(name, actions string) (string, string) {
		t.Helper()
		out, err := exec.Command(bin, "device", "add", "--data-dir", data, "--name", name, "--projects", pid, "--actions", actions).Output()
		if err != nil {
			t.Fatal(err)
		}
		var token, id string
		for _, line := range strings.Split(string(out), "\n") {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch key {
			case "token":
				token = value
			case "device_id":
				id = value
			}
		}
		if token == "" || id == "" {
			t.Fatal("missing device credentials")
		}
		return token, id
	}
	tokenA, idA := issue("v16-master", "sync.exchange,sync.bootstrap")
	tokenB, idB := issue("v16-join", "sync.exchange,sync.baseline")
	home := t.TempDir()
	t.Setenv("HOME", home)
	rootA, pathA := newLocalDevice(t, home, "v16master")
	dbA, err := pmdb.OpenPath(pathA)
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()
	execT(t, dbA, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('disc-e','s-e','user','claude-code','DISC_DELETE_SECRET','2026-12-30T00:00:00Z')`)
	execT(t, dbA, `INSERT INTO idea_comments (id, idea_id, author_type, author_name, kind, content, created_at) VALUES ('ic-e','idea-e','human','u','review','IDEA_DELETE_SECRET','2026-12-30T00:00:00Z')`)
	execT(t, dbA, `INSERT INTO daily_notes (note_date, completed_json, problems_json, risks_json, next_json, updated_at) VALUES ('2026-12-30','["DAILY_DELETE_SECRET"]','[]','[]','["n"]','t1')`)
	execT(t, dbA, `INSERT INTO threads (id, title, summary, status, source, created_at, updated_at) VALUES ('th-e','T','S','active','manual','t0','t0')`)
	execT(t, dbA, `INSERT INTO thread_items (thread_id, entity_type, entity_id, added_at, note) VALUES ('th-e','task','task-1','t0','note')`)
	execT(t, dbA, `INSERT INTO canon (id, updated_at, product_goal, engineering_focus, architecture) VALUES (1,'t0','G','F','A')`)
	execT(t, dbA, `INSERT INTO canon_items (item_type, position, value) VALUES ('scope',0,'x'),('avoid',0,'y')`)
	execT(t, dbA, `INSERT INTO doc_records (path, type, status, layer, source_of_truth, last_reviewed, superseded_by) VALUES ('docs/e.md','doc','active','core',1,'2026-12-30',NULL)`)
	var edgeKey string
	if err := dbA.QueryRow("SELECT json_array(?, ?, ?, ?, ?)", "session", "s-e", "file_touch", "commit", "c-e").Scan(&edgeKey); err != nil {
		t.Fatal(err)
	}
	edgeID := pmdb.CanonicalGraphEdgeID(edgeKey)
	execT(t, dbA, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at) VALUES (?, 'session', 's-e', 'file_touch', 'commit', 'c-e', 0.6, '{"via":"test"}', '2026-12-30')`, edgeID)

	optsA := EnableOptions{DB: dbA, DBPath: pathA, ProjectRoot: rootA, ServerURL: base, Token: tokenA, ProjectID: pid, DeviceID: idA}
	if _, err := EnableSync(t.Context(), optsA); err != nil {
		t.Fatalf("enable master: %v", err)
	}
	// Seed validation must have accepted the new tables' rows.
	st, err := NewClient(base, tokenA).Status(t.Context(), pid)
	if err != nil || !st.HasBaseline || st.SchemaVersion != SchemaVersion {
		t.Fatalf("status after seed: %+v %v", st, err)
	}

	rootB, pathB := newLocalDevice(t, home, "v16join")
	if _, err := Bind(t.Context(), BindOptions{ProjectRoot: rootB, DBPath: pathB, ServerURL: base, Token: tokenB, ProjectID: pid, DeviceID: idB, AllowDiscard: true}); err != nil {
		t.Fatalf("bind joiner: %v", err)
	}
	dbB, err := pmdb.OpenPath(pathB)
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	assertCount(t, dbB, "SELECT COUNT(*) FROM canon WHERE id=1 AND product_goal='G'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM canon_items", 2)
	assertCount(t, dbB, "SELECT COUNT(*) FROM idea_comments WHERE idea_id='idea-e'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM daily_notes WHERE note_date='2026-12-30'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM threads WHERE title='T'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM thread_items WHERE thread_id='th-e'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM doc_records WHERE path='docs/e.md' AND superseded_by IS NULL", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM graph_edges WHERE edge_type='file_touch' AND source_id='s-e' AND weight=0.6", 1)

	cfgA, err := LoadConfig(rootA)
	if err != nil {
		t.Fatal(err)
	}
	cfgB, err := LoadConfig(rootB)
	if err != nil {
		t.Fatal(err)
	}
	clientA := NewClient(base, tokenA)
	clientB := NewClient(base, tokenB)
	execT(t, dbA, `UPDATE canon SET product_goal='G2', updated_at='t1' WHERE id=1`)
	execT(t, dbA, `DELETE FROM thread_items WHERE thread_id='th-e' AND entity_type='task' AND entity_id='task-1'`)
	execT(t, dbA, `INSERT INTO canon_items (item_type, position, value) VALUES ('scope',1,'x2')`)
	execT(t, dbA, `UPDATE graph_edges SET weight=0.9, evidence_json='{"via":"test","note":"u"}' WHERE id=?`, edgeID)
	if ws, err := SyncOnce(t.Context(), WorkerOptions{DB: dbA, ProjectID: pid, Client: clientA, BaselineEpoch: cfgA.BaselineEpoch}); err != nil || ws.Accepted != 4 || ws.Errors != 0 {
		t.Fatalf("push edits: %+v %v", ws, err)
	}
	if ws, err := SyncOnce(t.Context(), WorkerOptions{DB: dbB, ProjectID: pid, Client: clientB, BaselineEpoch: cfgB.BaselineEpoch}); err != nil || ws.Applied != 4 || ws.Errors != 0 {
		t.Fatalf("pull edits: %+v %v", ws, err)
	}
	assertCount(t, dbB, "SELECT COUNT(*) FROM canon WHERE id=1 AND product_goal='G2'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM thread_items WHERE thread_id='th-e'", 0)
	assertCount(t, dbB, "SELECT COUNT(*) FROM canon_items WHERE item_type='scope' AND position=1 AND value='x2'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM graph_edges WHERE edge_type='file_touch' AND source_id='s-e' AND weight=0.9 AND evidence_json LIKE '%u%'", 1)
	if rep, err := Audit(t.Context(), dbB, clientB, cfgB); err != nil || !rep.Match {
		t.Fatalf("audit after v16 sync: %+v %v", rep, err)
	}

	// v17 deletion policy against the real server: hard-delete tables scrub
	// server history/changes/baseline, soft tables keep history, and audit
	// still matches after the rewritten change log.
	execT(t, dbA, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('tn-e','task-e','NOTE_DELETE_SECRET','append','2026-12-30T00:00:01Z')`)
	if ws, err := SyncOnce(t.Context(), WorkerOptions{DB: dbA, ProjectID: pid, Client: clientA, BaselineEpoch: cfgA.BaselineEpoch}); err != nil || ws.Accepted != 1 || ws.Errors != 0 {
		t.Fatalf("push task_notes insert: %+v %v", ws, err)
	}
	if ws, err := SyncOnce(t.Context(), WorkerOptions{DB: dbB, ProjectID: pid, Client: clientB, BaselineEpoch: cfgB.BaselineEpoch}); err != nil || ws.Applied != 1 || ws.Errors != 0 {
		t.Fatalf("pull task_notes insert: %+v %v", ws, err)
	}
	assertCount(t, dbB, "SELECT COUNT(*) FROM task_notes WHERE id='tn-e'", 1)
	assertCount(t, dbB, "SELECT COUNT(*) FROM discussion_log WHERE id='disc-e'", 1)

	execT(t, dbA, `DELETE FROM discussion_log WHERE id='disc-e'`)
	execT(t, dbA, `DELETE FROM task_notes WHERE id='tn-e'`)
	execT(t, dbA, `DELETE FROM idea_comments WHERE id='ic-e'`)
	execT(t, dbA, `DELETE FROM daily_notes WHERE note_date='2026-12-30'`)
	execT(t, dbA, `DELETE FROM canon WHERE id=1`)
	if ws, err := SyncOnce(t.Context(), WorkerOptions{DB: dbA, ProjectID: pid, Client: clientA, BaselineEpoch: cfgA.BaselineEpoch}); err != nil || ws.Accepted != 5 || ws.Errors != 0 {
		t.Fatalf("push deletes: %+v %v", ws, err)
	}
	if ws, err := SyncOnce(t.Context(), WorkerOptions{DB: dbB, ProjectID: pid, Client: clientB, BaselineEpoch: cfgB.BaselineEpoch}); err != nil || ws.Applied != 5 || ws.Errors != 0 {
		t.Fatalf("pull deletes: %+v %v", ws, err)
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM discussion_log WHERE id='disc-e'",
		"SELECT COUNT(*) FROM task_notes WHERE id='tn-e'",
		"SELECT COUNT(*) FROM idea_comments WHERE id='ic-e'",
		"SELECT COUNT(*) FROM daily_notes WHERE note_date='2026-12-30'",
		"SELECT COUNT(*) FROM canon WHERE id=1",
	} {
		assertCount(t, dbB, q, 0)
	}
	if rep, err := Audit(t.Context(), dbB, clientB, cfgB); err != nil || !rep.Match {
		t.Fatalf("audit after deletes: %+v %v", rep, err)
	}
	blPath := filepath.Join(t.TempDir(), "post-delete-baseline.db")
	if _, _, err := clientB.DownloadBaseline(t.Context(), pid, blPath); err != nil {
		t.Fatalf("download baseline after deletes: %v", err)
	}
	blDB, err := sql.Open("sqlite", blPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM discussion_log WHERE id='disc-e'",
		"SELECT COUNT(*) FROM idea_comments WHERE id='ic-e'",
		"SELECT COUNT(*) FROM daily_notes WHERE note_date='2026-12-30'",
	} {
		assertCount(t, blDB, q, 0)
	}
	blDB.Close()
	raw, err := os.ReadFile(blPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"DISC_DELETE_SECRET", "IDEA_DELETE_SECRET", "DAILY_DELETE_SECRET"} {
		if strings.Contains(string(raw), marker) {
			t.Fatalf("post-delete baseline still contains %q", marker)
		}
	}
}
