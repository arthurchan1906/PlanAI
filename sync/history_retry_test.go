package sync

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

const legacyDecisionSQL = "INSERT INTO decisions (id,title,date,status,background,decision_text,impact_json,alternatives_json,related_tasks_json,updates_canon) VALUES (?,?,'2026-12-29','accepted','bg','d','[]','[]','[]',1)"

func TestRebindRetainsServerDecision(t *testing.T) {
	d, _, p := newReplayDBs(t)
	execT(t, d, legacyDecisionSQL, "server", "new")
	if _, err := applyRebindPreservation(d, p, 5); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow("SELECT count(*) FROM decisions WHERE id='server'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("server-only decision count after rebind=%d", n)
	}
}

func TestV13LocalHistoryIsPushed(t *testing.T) {
	d, _, _ := newReplayDBs(t)
	execT(t, d, legacyDecisionSQL, "old", "pre-v14")
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=1,cursor=1")
	execT(t, d, "PRAGMA user_version=13")
	if err := pmdb.EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	var rev, out int
	if err := d.QueryRow("SELECT (SELECT count(*) FROM _aipmc_sync_revisions WHERE table_name='decisions'), (SELECT count(*) FROM _aipmc_sync_outbox WHERE table_name='decisions')").Scan(&rev, &out); err != nil {
		t.Fatal(err)
	}
	if out != 1 || rev != 0 {
		t.Fatalf("local-only decision revisions=%d outbox=%d", rev, out)
	}
	f := newFakeServer()
	if s, err := newTestEngine(d, f).PushOnce(context.Background(), 50); err != nil || s.Accepted != 1 {
		t.Fatalf("push=%+v err=%v", s, err)
	}
	if v := f.cur["decisions|[\"old\"]"]; v == nil || !strings.Contains(*v, "pre-v14") {
		t.Fatal("missing history on server")
	}
}

func TestChunkFailureDoesNotDiscardLaterEdit(t *testing.T) {
	d := newTestDB(t)
	f := newFakeServer()
	e := newTestEngine(d, f)
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=1,cursor=1")
	execT(t, d, legacyDecisionSQL, "a", "first")
	execT(t, d, legacyDecisionSQL, "b", strings.Repeat("X", 600000))
	if _, err := e.PushOnce(context.Background(), 50); err == nil {
		t.Fatal("expected chunk failure")
	} else if !strings.Contains(err.Error(), "404") || len(f.ops) != 1 {
		t.Fatalf("expected one accepted op before chunk failure: %v, %v", f.ops, err)
	}
	if st, err := LocalStateOf(d); err != nil || st.Outbox != 1 {
		t.Fatalf("after chunk failure: %+v %v", st, err)
	}
	execT(t, d, "UPDATE decisions SET title='second' WHERE id='a'")
	execT(t, d, "UPDATE decisions SET title='small' WHERE id='b'")
	s, err := e.PushOnce(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow("SELECT count(*) FROM _aipmc_sync_outbox").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if v := f.cur["decisions|[\"a\"]"]; v == nil || !strings.Contains(*v, "second") || n != 0 {
		t.Fatalf("latest edit missing: outbox=%d stats=%+v", n, s)
	}
}

func TestV13DownloadedBaselineDoesNotQueueHistory(t *testing.T) {
	d, _, _ := newReplayDBs(t)
	execT(t, d, legacyDecisionSQL, "baseline", "shared")
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=0,cursor=5")
	execT(t, d, "PRAGMA user_version=13")
	if err := pmdb.EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	if err := InitLocal(d, 5); err != nil {
		t.Fatal(err)
	}
	assertRow(t, d, "SELECT version FROM _aipmc_sync_revisions WHERE table_name='decisions'", "5")
}

func TestV13HistoryConflictPreservesBothVersions(t *testing.T) {
	d, _, _ := newReplayDBs(t)
	execT(t, d, legacyDecisionSQL, "same", "local")
	execT(t, d, "UPDATE _aipmc_sync_state SET enabled=1,cursor=1")
	execT(t, d, "PRAGMA user_version=13")
	if err := pmdb.EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := d.QueryRow("SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name='decisions'").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	remote := strings.Replace(payload, "local", "remote", 1)
	f := newFakeServer()
	f.seed("decisions", `["same"]`, &remote)
	result, err := newTestEngine(d, f).PushOnce(context.Background(), 50)
	if err != nil || result.Conflict != 1 || result.Merged != 0 {
		t.Fatalf("expected manual conflict: %+v err=%v", result, err)
	}
	assertRow(t, d, "SELECT title FROM decisions WHERE id='same'", "local")
	assertRow(t, d, "SELECT count(*) FROM _aipmc_sync_conflicts WHERE table_name='decisions'", "1")
	if v := f.cur[`decisions|["same"]`]; v == nil || *v != remote {
		t.Fatal("remote decision overwritten")
	}
}

func TestResumePausedV13History(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
			t.Setenv("HOME", root)

			if _, err := pmdb.Bootstrap(); err != nil {
				t.Fatal(err)
			}
			path, err := pmdb.FindPath()
			if err != nil {
				t.Fatal(err)
			}
			d, err := pmdb.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			f := newFakeServer()
			f.registered = true
			if pending {
				f.head = 4
			}
			opts := EnableOptions{DB: d, DBPath: path, ProjectRoot: root, ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_a", HTTP: &http.Client{Transport: handlerTransport{h: f}}}
			if err := InitLocal(d, 1); err != nil {
				t.Fatal(err)
			}
			if pending {
				execT(t, d, "UPDATE _aipmc_sync_state SET cursor=4")
				insertTaskRow(t, d, "pending", "pending", "todo")
			}
			if err := SaveConfig(root, Config{Enabled: true, ProjectID: opts.ProjectID, ServerURL: opts.ServerURL, BaselineSeq: 1, BaselineEpoch: 1, DeviceID: opts.DeviceID}); err != nil {
				t.Fatal(err)
			}
			if err := DisableSync(d, root); err != nil {
				t.Fatal(err)
			}
			execT(t, d, legacyDecisionSQL, "paused", "offline")
			execT(t, d, "PRAGMA user_version=13")
			if err := pmdb.EnsureSchema(d); err != nil {
				t.Fatal(err)
			}
			assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='decisions'", 0)
			// A changed generation must not consume local history or re-enable capture.
			f.epoch = 2
			if _, err := EnableSync(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "sync bind") {
				t.Fatalf("expected rebind for stale epoch: %v", err)
			}
			f.epoch = 1
			head := f.head
			f.head = 0
			if _, err := EnableSync(context.Background(), opts); err == nil {
				t.Fatal("resumed ahead of server")
			}
			f.head = head
			if st, err := LocalStateOf(d); err != nil || st.Enabled || st.Cursor != head || st.Outbox != boolInt(pending) {
				t.Fatalf("failed resume mutated state: %+v %v", st, err)
			}
			for i := 0; i < 2; i++ {
				if _, err := EnableSync(context.Background(), opts); err != nil {
					t.Fatal(err)
				}
				st, err := LocalStateOf(d)
				if err != nil || !st.Enabled || st.Cursor != f.head || st.Outbox != 1+boolInt(pending) {
					t.Fatalf("resume %+v err=%v", st, err)
				}
				if err := DisableSync(d, root); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := EnableSync(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if s, err := newTestEngine(d, f).PushOnce(context.Background(), 50); err != nil || s.Accepted != 1+boolInt(pending) {
				t.Fatalf("push %+v %v", s, err)
			}
			if v := f.cur[`decisions|["paused"]`]; v == nil || !strings.Contains(*v, "offline") {
				t.Fatal("missing paused history")
			}
		})
	}
}
