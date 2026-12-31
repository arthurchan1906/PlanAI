package sync

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestEnableUploadWindow(t *testing.T) {
	for _, mode := range []string{"normal", "lost-response", "damaged-copy", "config-failure", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			root, path := newLocalDevice(t, home, "master")
			d, err := pmdb.OpenPath(path)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			insertTaskRow(t, d, "edit", "before", "todo")
			insertTaskRow(t, d, "remove", "remove", "todo")
			f := newFreshFakeServer()
			hc := &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/snapshots") {
					writer, err := pmdb.OpenPath(path)
					if err != nil {
						t.Fatal(err)
					}
					defer writer.Close()
					execT(t, writer, "UPDATE tasks SET title='during' WHERE id='edit'")
					execT(t, writer, "DELETE FROM tasks WHERE id='remove'")
					execT(t, writer, "UPDATE discussion_log SET metadata='{}', session_id='changed' WHERE id='local-only'")
					insertTaskRow(t, writer, "new", "added", "todo")
					if mode == "rollback" {
						execT(t, writer, `CREATE TRIGGER fail_queue BEFORE INSERT ON _aipmc_sync_outbox WHEN NEW.table_name='tasks' BEGIN SELECT RAISE(ABORT,'simulated queue failure'); END`)
					}
					if err := DisableSync(writer, root); !errors.Is(err, pmdb.ErrLockHeld) {
						t.Fatalf("disable during enable: %v", err)
					}
				}
				if mode == "config-failure" && strings.HasSuffix(r.URL.Path, "/sync/bootstrap") {
					if err := os.Mkdir(ConfigPath(root)+".tmp", 0700); err != nil {
						t.Fatal(err)
					}
				}
				if (mode == "lost-response" || mode == "damaged-copy") && strings.HasSuffix(r.URL.Path, "/sync/bootstrap") {
					_, err := (handlerTransport{h: f}).RoundTrip(r)
					if err != nil {
						t.Fatal(err)
					}
					w.WriteHeader(201)
					return
				}
				f.ServeHTTP(w, r)
			})}}
			opts := EnableOptions{DB: d, DBPath: path, ProjectRoot: root, ServerURL: "https://aipmc.test", Token: "tok", ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc}
			_, err = EnableSync(t.Context(), opts)
			if mode == "rollback" {
				if err == nil || !strings.Contains(err.Error(), "simulated queue failure") {
					t.Fatalf("injected failure: %v", err)
				}
				assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 0)
				assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_revisions", 0)
				assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_state WHERE enabled=0 AND cursor=0", 1)
				execT(t, d, "DROP TRIGGER fail_queue")
				_, err = EnableSync(t.Context(), opts)
			}
			if mode == "config-failure" {
				if err == nil {
					t.Fatal("expected sync.json write failure")
				}
				if err := os.Remove(ConfigPath(root) + ".tmp"); err != nil {
					t.Fatal(err)
				}
				assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 4)
				insertTaskRow(t, d, "extra", "after commit", "todo")
				_, err = EnableSync(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 5)
				return
			}
			if mode == "lost-response" || mode == "damaged-copy" {
				if !errors.Is(err, io.EOF) {
					t.Fatalf("expected interrupted response, got %v", err)
				}
				cfg, loadErr := LoadConfig(root)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				if mode == "damaged-copy" {
					if err := os.WriteFile(filepath.Join(root, ".pmai", "sync", cfg.PendingSnapshotID+".db"), []byte("corrupt"), 0600); err != nil {
						t.Fatal(err)
					}
					if _, err := EnableSync(t.Context(), opts); err == nil {
						t.Fatal("accepted damaged snapshot")
					}
					if st, _ := LocalStateOf(d); st.Enabled || st.Cursor != 0 {
						t.Fatal(st)
					}
					return
				}
				execT(t, d, "UPDATE tasks SET title='after interruption' WHERE id='edit'")
				_, err = EnableSync(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox", 4)
			assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE op='insert' AND base_version=0", 1)
			assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE op='update' AND base_version=1", 2)
			assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE op='delete' AND base_version=1", 1)
			assertCount(t, d, "SELECT COUNT(*) FROM _aipmc_sync_revisions WHERE json_extract(base_json,'$.title')='before'", 1)
			leftovers, err := filepath.Glob(filepath.Join(root, ".pmai", "sync", "snap_*.db"))
			if err != nil || len(leftovers) != 0 {
				t.Fatal(leftovers, err)
			}
		})
	}
}

// task_notes is key-captured, so its revision base_json is NULL. An edit to
// an existing note during the enable upload window must still be compared
// against the uploaded snapshot row and queued as an update.
func TestEnableWindowReconcilesTaskNoteContentEdit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, path := newLocalDevice(t, home, "master-task-note")
	d, err := pmdb.OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	insertTaskRow(t, d, "t1", "T1", "todo")
	execT(t, d, `INSERT INTO task_notes (id, task_id, content, mode, created_at) VALUES ('n1','t1','before','append','2026-01-01')`)

	f := newFreshFakeServer()
	hc := &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/snapshots") {
			writer, err := pmdb.OpenPath(path)
			if err != nil {
				t.Fatal(err)
			}
			execT(t, writer, `UPDATE task_notes SET content='changed-during-upload' WHERE id='n1'`)
			writer.Close()
		}
		f.ServeHTTP(w, r)
	})}}
	opts := EnableOptions{
		DB: d, DBPath: path, ProjectRoot: root,
		ServerURL: "https://aipmc.test", Token: "tok",
		ProjectID: "prj_test", DeviceID: "dev_a", HTTP: hc,
	}
	if _, err := EnableSync(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	assertCount(t, d,
		`SELECT COUNT(*) FROM _aipmc_sync_outbox WHERE table_name='task_notes' AND record_key='["n1"]' AND op='update' AND base_version=1`,
		1)
}
