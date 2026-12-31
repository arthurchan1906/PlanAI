package sync

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	stdsync "sync"
	"testing"

	pmdb "aipmc/db"
)

// fakeServer implements the /api/v1/projects/{pid}/sync/* endpoints in memory.
type fakeServer struct {
	mu                    stdsync.Mutex
	registered            bool
	baseline              int64
	baselineSnap          string
	head                  int64
	epoch                 int64
	lastPushEpoch         int64
	lastPullEpoch         int64
	omitEpoch             bool
	downloadEpochOverride int64
	validateCommitTasks   bool
	rejectUnknownDelete   bool
	pushCounts            []int
	revs                  map[string]int64
	cur                   map[string]*string
	chg                   []Change
	ops                   map[string]int64
	snapshots             map[string][]byte
	schemaVersion         int
	// Optional server identity reported by /sync/status (empty = legacy).
	serverID    string
	instanceGen int64
}

func (f *fakeServer) effectiveEpoch() int64 {
	if f.epoch == 0 {
		return 1
	}
	return f.epoch
}

func (f *fakeServer) respEpoch() int64 {
	if f.omitEpoch {
		return 0
	}
	return f.effectiveEpoch()
}

func newFakeServer() *fakeServer {
	return &fakeServer{
		baseline: 1, head: 1, epoch: 1,
		revs: map[string]int64{}, cur: map[string]*string{},
		ops: map[string]int64{}, snapshots: map[string][]byte{},
	}
}

func newFreshFakeServer() *fakeServer {
	return &fakeServer{
		revs: map[string]int64{}, cur: map[string]*string{},
		ops: map[string]int64{}, snapshots: map[string][]byte{},
	}
}

func (f *fakeServer) seed(table, key string, payload *string) {
	f.revs[table+"|"+key] = 1
	f.cur[table+"|"+key] = payload
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer zr.Close()
		r.Body = zr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/api/v1/projects" {
		f.registered = true
		writeJSONTest(w, map[string]any{"project_id": "prj_test"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
	parts := strings.Split(rest, "/")
	if len(parts) == 2 && parts[1] == "snapshots" {
		_ = r.ParseMultipartForm(32 << 20)
		var meta SnapshotMeta
		if err := json.Unmarshal([]byte(r.FormValue("meta")), &meta); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		file.Close()
		f.snapshots[meta.SnapshotID] = data
		w.WriteHeader(http.StatusCreated)
		writeJSONTest(w, map[string]any{"snapshot_id": meta.SnapshotID})
		return
	}
	if len(parts) < 3 || parts[1] != "sync" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	switch parts[2] {
	case "status":
		if !f.registered {
			w.WriteHeader(http.StatusNotFound)
			writeJSONTest(w, map[string]any{"error": "project not found"})
			return
		}
		sv := f.schemaVersion
		if sv == 0 {
			sv = SchemaVersion
		}
		writeJSONTest(w, RemoteStatus{
			BaselineSeq: f.baseline, HeadSeq: f.head, BaselineEpoch: f.effectiveEpoch(),
			SchemaVersion: sv, HasBaseline: f.baseline > 0,
			BaselineSnapshotID: f.baselineSnap,
			ServerID:           f.serverID,
			InstanceGeneration: f.instanceGen,
		})
	case "bootstrap":
		var req struct {
			SnapshotID string `json:"snapshot_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.baseline > 0 {
			w.WriteHeader(http.StatusConflict)
			writeJSONTest(w, map[string]any{"error": "baseline_exists"})
			return
		}
		if err := f.rewriteBaselineLocked(req.SnapshotID); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.baselineSnap = req.SnapshotID
		f.baseline, f.head = 1, 1
		w.WriteHeader(http.StatusCreated)
		writeJSONTest(w, map[string]any{"baseline_seq": f.baseline, "baseline_epoch": 1})
	case "baseline":
		var data []byte
		for _, b := range f.snapshots {
			data = b
		}
		if data == nil {
			http.Error(w, "baseline not found", http.StatusNotFound)
			return
		}
		sum := sha256.Sum256(data)
		w.Header().Set("X-Snapshot-SHA256", hex.EncodeToString(sum[:]))
		ep := f.effectiveEpoch()
		if f.downloadEpochOverride != 0 {
			ep = f.downloadEpochOverride
		}
		w.Header().Set("X-Baseline-Epoch", strconv.FormatInt(ep, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case "push":
		var req struct {
			SchemaVersion int   `json:"schema_version"`
			BaselineEpoch int64 `json:"baseline_epoch"`
			Ops           []Op  `json:"ops"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.lastPushEpoch = req.BaselineEpoch
		f.pushCounts = append(f.pushCounts, len(req.Ops))
		if !f.omitEpoch && NormalizeEpoch(req.BaselineEpoch) != f.effectiveEpoch() {
			w.WriteHeader(http.StatusConflict)
			writeJSONTest(w, map[string]any{"error": "baseline_epoch_mismatch", "baseline_seq": f.baseline, "baseline_epoch": f.effectiveEpoch()})
			return
		}
		res := PushResult{HeadSeq: f.head, BaselineSeq: f.baseline, BaselineEpoch: f.respEpoch()}
		// Group ops by non-empty txn_id (first-occurrence order) with
		// all-or-nothing semantics.
		type grp struct{ idx []int }
		var groups []grp
		gi := map[string]int{}
		for i, op := range req.Ops {
			if op.TxnID == "" {
				groups = append(groups, grp{idx: []int{i}})
				continue
			}
			if k, ok := gi[op.TxnID]; ok {
				groups[k].idx = append(groups[k].idx, i)
				continue
			}
			gi[op.TxnID] = len(groups)
			groups = append(groups, grp{idx: []int{i}})
		}
		res.Results = make([]OpResult, len(req.Ops))
		for _, g := range groups {
			conflict := false
			groupFailed := false
			for _, i := range g.idx {
				op := req.Ops[i]
				key := op.Table + "|" + op.Key
				if seq, ok := f.ops[op.OpID]; ok {
					res.Results[i] = OpResult{OpID: op.OpID, Status: "duplicate", Seq: seq}
					continue
				}
				if f.validateCommitTasks && op.Table == "commit_tasks" && op.Op != "delete" {
					var parts []string
					if json.Unmarshal([]byte(op.Key), &parts) == nil && len(parts) == 2 {
						ck := `["` + parts[0] + `"]`
						if f.revs["commits|"+ck] == 0 {
							res.Results[i] = OpResult{OpID: op.OpID, Status: "error", Error: `commit_tasks commit_id "` + parts[0] + `" does not exist on server`}
							groupFailed = true
							break
						}
					}
				}
				if (f.rejectUnknownDelete || f.revs[key] == 0) && op.Op == "delete" {
					res.Results[i] = OpResult{OpID: op.OpID, Status: "error", Error: "delete of unknown key", Reason: "delete_unknown_key"}
					groupFailed = true
					break
				}
				if f.revs[key] != op.BaseVersion {
					res.Results[i] = OpResult{OpID: op.OpID, Status: "conflict", Version: f.revs[key], CurrentPayload: f.cur[key]}
					conflict = true
				}
			}
			if conflict || groupFailed {
				for _, i := range g.idx {
					if res.Results[i].Status == "" {
						res.Results[i] = OpResult{OpID: req.Ops[i].OpID, Status: "blocked", Reason: "txn_aborted"}
					}
				}
				continue
			}
			for _, i := range g.idx {
				if res.Results[i].Status == "duplicate" {
					continue
				}
				op := req.Ops[i]
				key := op.Table + "|" + op.Key
				f.head++
				seq := f.head
				f.ops[op.OpID] = seq
				f.revs[key] = seq
				if op.Op == "delete" {
					f.cur[key] = nil
				} else {
					f.cur[key] = op.Payload
				}
				f.chg = append(f.chg, Change{
					Seq: seq, OpID: op.OpID, Table: op.Table, Key: op.Key,
					Op: op.Op, Payload: op.Payload, TxnID: op.TxnID,
				})
				res.Results[i] = OpResult{OpID: op.OpID, Status: "accepted", Seq: seq}
			}
		}
		res.HeadSeq = f.head
		writeJSONTest(w, res)
	case "pull":
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		ep, _ := strconv.ParseInt(r.URL.Query().Get("epoch"), 10, 64)
		f.lastPullEpoch = ep
		if !f.omitEpoch && NormalizeEpoch(ep) != f.effectiveEpoch() {
			w.WriteHeader(http.StatusConflict)
			writeJSONTest(w, map[string]any{"error": "baseline_epoch_mismatch", "baseline_seq": f.baseline, "baseline_epoch": f.effectiveEpoch()})
			return
		}
		res := PullResult{HeadSeq: f.head, BaselineSeq: f.baseline, NextSeq: since, BaselineEpoch: f.respEpoch()}
		for _, ch := range f.chg {
			if ch.Seq > since {
				res.Changes = append(res.Changes, ch)
				res.NextSeq = ch.Seq
			}
		}
		writeJSONTest(w, res)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// rewriteBaselineLocked mirrors syncsvc.Bootstrap: the uploaded snapshot is
// turned into a clean baseline (cursor=1, capture disabled, no outbox/shadow/
// conflicts, revisions rebuilt at version 1) before it is served by /baseline.
// Must be called with f.mu held.
func (f *fakeServer) rewriteBaselineLocked(snapID string) error {
	data, ok := f.snapshots[snapID]
	if !ok {
		return fmt.Errorf("snapshot %s not found", snapID)
	}
	tmp, err := os.CreateTemp("", "fake-baseline-*.db")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	d, err := sql.Open("sqlite", tmpPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer d.Close()
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM _aipmc_sync_outbox",
		"DELETE FROM _aipmc_sync_shadow",
		"DELETE FROM _aipmc_sync_conflicts",
		"DELETE FROM _aipmc_sync_revisions",
		`INSERT INTO _aipmc_sync_state (id, cursor, remote, txn_id, enabled) VALUES (1, 1, 0, '', 0)
 ON CONFLICT(id) DO UPDATE SET cursor=1, remote=0, txn_id='', enabled=0`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("rewrite baseline: %w", err)
		}
	}
	for _, spec := range syncedTables {
		rows, err := selectRowKeys(tx, spec)
		if err != nil {
			return err
		}
		for _, r := range rows {
			var base *string
			if spec.capture == "full" {
				base = r.payload
			}
			if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES (?, ?, 1, 0, ?)`,
				spec.name, r.key, base); err != nil {
				return err
			}
			f.revs[spec.name+"|"+r.key] = 1
			f.cur[spec.name+"|"+r.key] = r.payload
		}
	}
	var hasMeta int
	if err := tx.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_aipmc_snapshot_meta'").Scan(&hasMeta); err != nil {
		return err
	}
	if hasMeta > 0 {
		if _, err := tx.Exec("UPDATE _aipmc_snapshot_meta SET value='1' WHERE key='cursor_seq'"); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE _aipmc_snapshot_meta SET value='0' WHERE key='pending_outbox_count'"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	rewritten, err := os.ReadFile(tmpPath)
	if err != nil {
		return err
	}
	f.snapshots[snapID] = rewritten
	return nil
}

func writeJSONTest(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PMAI_HOME", dir)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	d, err := pmdb.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func newTestEngine(d *sql.DB, f *fakeServer) *Engine {
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = &http.Client{Transport: handlerTransport{h: f}}
	return &Engine{DB: d, ProjectID: "prj_test", Client: c}
}

func execT(t *testing.T, d *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := d.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func strp(s string) *string { return &s }

func TestInitLocalAndPushPullConverge(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	// Seed baseline rows on both devices (capture disabled during seed).
	mkDevice := func() *sql.DB {
		d := newTestDB(t)
		execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
		execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
		if err := InitLocal(d, 1); err != nil {
			t.Fatalf("InitLocal: %v", err)
		}
		st, err := LocalStateOf(d)
		if err != nil || st.Cursor != 1 || !st.Enabled {
			t.Fatalf("state after init: %+v %v", st, err)
		}
		return d
	}
	dA := mkDevice()
	dB := mkDevice()
	f.seed("discussion_log", `["d1"]`, nil)
	f.seed("links", `["task","t1","rel","idea","i1"]`, strp(`{"id":"link-1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"n1","created_at":"2026-12-28T00:00:00Z"}`))

	// Device A writes: new discussion row, new link, update existing link.
	execT(t, dA, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d2','s1','user','claude-code','world','2026-12-28T00:00:01Z')`)
	execT(t, dA, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-2','task','t2','rel','idea','i2','n2','2026-12-28T00:00:01Z')`)
	execT(t, dA, `UPDATE links SET note='n1-updated' WHERE id='link-1'`)

	engA := newTestEngine(dA, f)
	before, _ := LocalStateOf(dA)
	if before.Outbox != 3 {
		t.Fatalf("outbox after 3 writes = %d, want 3", before.Outbox)
	}
	sum, err := engA.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 3 || sum.Accepted != 3 {
		t.Fatalf("push: %+v %v", sum, err)
	}
	st, _ := LocalStateOf(dA)
	if st.Outbox != 0 {
		t.Fatalf("outbox after push = %d", st.Outbox)
	}

	// Device B pulls and converges.
	engB := newTestEngine(dB, f)
	psum, err := engB.PullOnce(ctx, 0)
	if err != nil || psum.Applied != 3 {
		t.Fatalf("pull B: %+v %v", psum, err)
	}
	var content, note, note1 string
	var n int
	if err := dB.QueryRow("SELECT content FROM discussion_log WHERE id='d2'").Scan(&content); err != nil || content != "world" {
		t.Fatalf("B d2 = %q %v", content, err)
	}
	if err := dB.QueryRow("SELECT note FROM links WHERE id='link-2'").Scan(&note); err != nil || note != "n2" {
		t.Fatalf("B link-2 = %q %v", note, err)
	}
	if err := dB.QueryRow("SELECT note FROM links WHERE id='link-1'").Scan(&note1); err != nil || note1 != "n1-updated" {
		t.Fatalf("B link-1 = %q %v", note1, err)
	}
	if err := dB.QueryRow("SELECT COUNT(*) FROM links").Scan(&n); err != nil || n != 2 {
		t.Fatalf("B links count = %d %v", n, err)
	}
	bst, _ := LocalStateOf(dB)
	if bst.Cursor == 1 {
		t.Fatalf("B cursor not advanced: %+v", bst)
	}
}

func TestPushDuplicateConflictAndDirtyPull(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f.seed("links", `["task","t1","rel","idea","i1"]`, strp(`{"id":"link-1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"n1","created_at":"2026-12-28T00:00:00Z"}`))
	eng := newTestEngine(d, f)

	// A local update becomes an outbox row; capture its op_id before push.
	execT(t, d, `UPDATE links SET note='n2' WHERE id='link-1'`)
	var opID string
	if err := d.QueryRow("SELECT op_id FROM _aipmc_sync_outbox").Scan(&opID); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.PushOnce(ctx, 0); err != nil {
		t.Fatal(err)
	}
	// Re-inject the same op_id (simulating a crash before outbox cleanup):
	// server returns duplicate and the outbox row is removed.
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
 VALUES (?, 'links', '["task","t1","rel","idea","i1"]', 'update', 1, '{"note":"n2"}', '', '2026-12-28T00:00:00Z')`, opID)
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Duplicate != 1 {
		t.Fatalf("duplicate push: %+v %v", sum, err)
	}
	// Server moves on (another device writes seq 3).
	f.mu.Lock()
	f.head++
	f.revs[`links|["task","t1","rel","idea","i1"]`] = f.head
	f.cur[`links|["task","t1","rel","idea","i1"]`] = strp(`{"note":"remote"}`)
	f.chg = append(f.chg, Change{Seq: f.head, OpID: "remote-op", Table: "links", Key: `["task","t1","rel","idea","i1"]`,
		Op: "update", Payload: strp(`{"note":"remote"}`)})
	f.mu.Unlock()

	// Local stale edit (base = 2) conflicts; conflict recorded, outbox kept,
	// key is paused for subsequent pushes.
	execT(t, d, `UPDATE links SET note='local-stale' WHERE id='link-1'`)
	sum, err = eng.PushOnce(ctx, 0)
	if err != nil || sum.Conflict != 1 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	var conflictRemote sql.NullString
	if err := d.QueryRow("SELECT remote_json FROM _aipmc_sync_conflicts").Scan(&conflictRemote); err != nil || !conflictRemote.Valid || !strings.Contains(conflictRemote.String, "remote") {
		t.Fatalf("conflict remote = %v %v", conflictRemote, err)
	}
	// Paused key: second push sends nothing.
	sum, err = eng.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 0 {
		t.Fatalf("paused push: %+v %v", sum, err)
	}
	// Pull while dirty: remote change goes to shadow, local working copy stays.
	if _, err := eng.PullOnce(ctx, 0); err != nil {
		t.Fatal(err)
	}
	var note string
	if err := d.QueryRow("SELECT note FROM links WHERE id='link-1'").Scan(&note); err != nil || note != "local-stale" {
		t.Fatalf("dirty local note = %q %v", note, err)
	}
	var shadow int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_shadow WHERE table_name='links'").Scan(&shadow); err != nil || shadow != 1 {
		t.Fatalf("shadow count = %d %v", shadow, err)
	}
}

func TestInitLocalRefusesNonEmptyOutbox(t *testing.T) {
	d := newTestDB(t)
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1")
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hi','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err == nil || !strings.Contains(err.Error(), "outbox") {
		t.Fatalf("InitLocal with pending outbox err = %v", err)
	}
	_ = fmt.Sprint
}

func TestPushCoalescesDeletedKeyCaptureRow(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','a','2026-12-28T00:00:00Z')`)
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d2','s1','user','claude-code','b','2026-12-28T00:00:01Z')`)
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d3','s1','user','claude-code','c','2026-12-28T00:00:02Z')`)
	// A locally created key deleted before the first push coalesces to a lone
	// delete for a key the server has never seen; the server rejects that as
	// delete_unknown_key and the engine converges by dropping it.
	execT(t, d, `DELETE FROM discussion_log WHERE id='d3'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 3 || sum.Accepted != 2 || sum.Merged != 1 {
		t.Fatalf("push: %+v %v", sum, err)
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&n); err != nil || n != 0 {
		t.Fatalf("outbox after push = %d %v", n, err)
	}
}

func TestTxnBlockedGroupStaysPaused(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	linkKey := `["task","t1","rel","idea","i1"]`
	f.seed("links", linkKey, strp(`{"id":"link-1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"n1","created_at":"2026-12-28T00:00:00Z"}`))
	// Another device moved link-1 to version 5: the local base=1 update conflicts.
	f.mu.Lock()
	f.head = 5
	f.revs["links|"+linkKey] = 5
	f.cur["links|"+linkKey] = strp(`{"note":"remote"}`)
	f.mu.Unlock()

	execT(t, d, "UPDATE _aipmc_sync_state SET txn_id='tx1' WHERE id=1")
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-2','task','t2','rel','idea','i2','n2','2026-12-28T00:00:01Z')`)
	execT(t, d, `UPDATE links SET note='local' WHERE id='link-1'`)
	execT(t, d, "UPDATE _aipmc_sync_state SET txn_id='' WHERE id=1")

	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 2 || sum.Conflict != 1 || sum.Blocked != 1 {
		t.Fatalf("txn push: %+v %v", sum, err)
	}
	var ob, cf int
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&ob); err != nil || ob != 2 {
		t.Fatalf("outbox after blocked txn = %d %v", ob, err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_conflicts").Scan(&cf); err != nil || cf != 1 {
		t.Fatalf("conflicts = %d %v", cf, err)
	}
	// The blocked sibling must NOT be re-sent alone while its txn conflict remains.
	sum, err = eng.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 0 {
		t.Fatalf("second push while txn paused: %+v %v", sum, err)
	}
}

func TestInitLocalRefusesRollback(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, "UPDATE _aipmc_sync_state SET cursor=5 WHERE id=1")
	if err := InitLocal(d, 1); err == nil || !strings.Contains(err.Error(), "ahead") {
		t.Fatalf("rollback guard err = %v", err)
	}
	if err := InitLocalForce(d, 1); err != nil {
		t.Fatalf("InitLocalForce: %v", err)
	}
	var cur int64
	if err := d.QueryRow("SELECT cursor FROM _aipmc_sync_state WHERE id=1").Scan(&cur); err != nil || cur != 1 {
		t.Fatalf("cursor after force = %d %v", cur, err)
	}
}

func TestPushUnknownTablePausesPoisonRow(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
 VALUES ('poison-1', 'widgets', '["t1"]', 'insert', 0, '{}', '', '2026-12-28T00:00:00Z')`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Errors != 1 || sum.Sent != 0 {
		t.Fatalf("poison push: %+v %v", sum, err)
	}
	// Paused by an err-conflict marker: second push sends nothing.
	sum, err = eng.PushOnce(ctx, 0)
	if err != nil || sum.Sent != 0 || sum.Errors != 0 {
		t.Fatalf("second poison push: %+v %v", sum, err)
	}
}

func TestEnableSyncIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	root := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dbPath, err := pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	execT(t, db, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)

	httpClient := &http.Client{Transport: handlerTransport{h: f}}
	opts := EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_test", ProjectName: "AIPMC",
		HTTP: httpClient,
	}
	res, err := EnableSync(ctx, opts)
	if err != nil {
		t.Fatalf("EnableSync: %v", err)
	}
	if res.BaselineSeq != 1 || res.BaselineEpoch != 1 || res.Counts["discussion_log"] != 1 || res.Counts["links"] != 1 {
		t.Fatalf("enable result: %+v", res)
	}
	cfg, err := LoadConfig(root)
	if err != nil || !cfg.Enabled || cfg.BaselineSeq != 1 || cfg.ProjectID != "prj_test" {
		t.Fatalf("config: %+v %v", cfg, err)
	}
	st, err := LocalStateOf(db)
	if err != nil || !st.Enabled || st.Cursor != 1 {
		t.Fatalf("state: %+v %v", st, err)
	}
	var revs int
	if err := db.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_revisions").Scan(&revs); err != nil || revs != 2 {
		t.Fatalf("revisions = %d %v", revs, err)
	}
	// Re-running enable is idempotent.
	res2, err := EnableSync(ctx, opts)
	if err != nil || !res2.AlreadyReady || res2.BaselineSeq != 1 {
		t.Fatalf("second EnableSync: %+v %v", res2, err)
	}
	// Disable stops capture but keeps data.
	if err := DisableSync(db, root); err != nil {
		t.Fatal(err)
	}
	if st, _ := LocalStateOf(db); st.Enabled {
		t.Fatal("capture still enabled after disable")
	}
	if cfg, _ := LoadConfig(root); cfg.Enabled {
		t.Fatal("config still enabled after disable")
	}
}

// bootstrapMaster enables sync on a fresh master device with one discussion
// row and one link row, then closes its DB. It returns the fake server and the
// project root.
func bootstrapMaster(t *testing.T, f *fakeServer, home, name string) (string, *http.Client) {
	t.Helper()
	// Tokens are never persisted to sync.json anymore: tests that later call
	// Status() need a token in the credential store (same as production).
	setTestSyncToken(t, "tok")
	root := filepath.Join(home, name)
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	dbPath, err := pmdb.FindPath()
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	execT(t, db, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
	hc := &http.Client{Transport: handlerTransport{h: f}}
	if _, err := EnableSync(context.Background(), EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_master", ProjectName: "AIPMC",
		HTTP: hc,
	}); err != nil {
		db.Close()
		t.Fatalf("EnableSync: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return root, hc
}

// newLocalDevice creates a project root with an initialized local DB holding
// one row that exists only on this device.
func newLocalDevice(t *testing.T, home, name string) (root, dbPath string) {
	t.Helper()
	root = filepath.Join(home, name)
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dbPath, err = pmdb.FindPath()
	if err != nil {
		t.Fatal(err)
	}
	execT(t, db, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('local-only','s9','user','codex-cli','local','2026-12-28T00:00:02Z')`)
	return root, dbPath
}

func TestBindRequiresConfirmThenInstallsBaseline(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projMaster")

	rootB, dbPathB := newLocalDevice(t, home, "projBind")
	opts := BindOptions{
		ProjectRoot: rootB, DBPath: dbPathB,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_bind", HTTP: hc,
	}
	// Without AllowDiscard the call must refuse with counts and leave the DB
	// untouched.
	_, err := Bind(ctx, opts)
	var ce *ConfirmError
	if !errors.As(err, &ce) {
		t.Fatalf("Bind without confirm err = %v, want *ConfirmError", err)
	}
	if ce.Local["discussion_log"] != 1 || ce.Baseline["discussion_log"] != 1 || ce.Baseline["links"] != 1 {
		t.Fatalf("confirm counts: local=%v baseline=%v", ce.Local, ce.Baseline)
	}
	if _, err := os.Stat(dbPathB); err != nil {
		t.Fatalf("local DB removed despite missing confirmation: %v", err)
	}

	// With confirmation: archive local DB, install verified baseline.
	opts.AllowDiscard = true
	res, err := Bind(ctx, opts)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if res.BaselineSeq != 1 || res.BaselineEpoch != 1 || res.ArchivedTo == "" {
		t.Fatalf("bind result: %+v", res)
	}
	if _, err := os.Stat(res.ArchivedTo); err != nil {
		t.Fatalf("archived DB missing: %v", err)
	}
	// Archived DB keeps the old local data.
	arch, err := sql.Open("sqlite", res.ArchivedTo+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var archivedContent string
	if err := arch.QueryRow("SELECT content FROM discussion_log WHERE id='local-only'").Scan(&archivedContent); err != nil || archivedContent != "local" {
		arch.Close()
		t.Fatalf("archived local row = %q %v", archivedContent, err)
	}
	arch.Close()
	// Installed baseline replaces local data.
	dbB, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	var content string
	if err := dbB.QueryRow("SELECT content FROM discussion_log WHERE id='d1'").Scan(&content); err != nil || content != "hello" {
		t.Fatalf("baseline row = %q %v", content, err)
	}
	var n int
	if err := dbB.QueryRow("SELECT COUNT(*) FROM discussion_log WHERE id='local-only'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("local-only row survived bind: %d %v", n, err)
	}
	st, err := LocalStateOf(dbB)
	if err != nil || st.Cursor != 1 || !st.Enabled {
		t.Fatalf("state after bind: %+v %v", st, err)
	}
	if cfg, err := LoadConfig(rootB); err != nil || !cfg.Enabled || cfg.ProjectID != "prj_test" || cfg.BaselineSeq != 1 || cfg.Token != "" {
		t.Fatalf("config after bind: %+v %v", cfg, err)
	}
	if got := pmdb.LoadProjects()[rootB].ProjectID; got != "prj_test" {
		t.Fatalf("projects.json project_id = %q, want prj_test", got)
	}
}

func TestBindFreshDeviceNoConfirmNeeded(t *testing.T) {
	ctx := context.Background()
	f := newFreshFakeServer()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, hc := bootstrapMaster(t, f, home, "projMaster")

	rootC := filepath.Join(home, "projFresh")
	dbPathC := filepath.Join(rootC, ".pmai", "data", "pmai.db")
	t.Setenv("PMAI_HOME", filepath.Join(rootC, ".pmai"))
	res, err := Bind(ctx, BindOptions{
		ProjectRoot: rootC, DBPath: dbPathC,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_fresh", HTTP: hc,
	})
	if err != nil {
		t.Fatalf("Bind fresh device: %v", err)
	}
	if res.LocalHadData || res.ArchivedTo != "" || res.BaselineSeq != 1 {
		t.Fatalf("fresh bind result: %+v", res)
	}
	dbC, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dbC.Close()
	st, err := LocalStateOf(dbC)
	if err != nil || st.Cursor != 1 || !st.Enabled {
		t.Fatalf("fresh state after bind: %+v %v", st, err)
	}
	var content string
	if err := dbC.QueryRow("SELECT content FROM discussion_log WHERE id='d1'").Scan(&content); err != nil || content != "hello" {
		t.Fatalf("fresh baseline row = %q %v", content, err)
	}
}
