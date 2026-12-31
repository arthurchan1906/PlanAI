package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	stdsync "sync"
	"testing"
	"time"
)

func TestSyncOncePushesThenPulls(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d2','s1','user','claude-code','world','2026-12-28T00:00:01Z')`)
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)

	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:  time.Millisecond,
	}
	st, err := SyncOnce(ctx, opts)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	// Push first; pulling then replays this device's own three changes (seq
	// 2..4) because the cursor still sits at the baseline (1). Replaying is
	// idempotent and advances the cursor to head.
	if st.Pushed != 3 || st.Accepted != 3 || st.Pulled != 3 || st.Applied != 3 {
		t.Fatalf("first cycle stats: %+v", st)
	}
	if local, _ := LocalStateOf(d); local.Outbox != 0 {
		t.Fatalf("outbox after push = %d", local.Outbox)
	}

	// A remote device writes an update to the link; the next cycle pulls it.
	linkKey := `["task","t1","rel","idea","i1"]`
	f.mu.Lock()
	f.head++
	f.revs["links|"+linkKey] = f.head
	f.cur["links|"+linkKey] = strp(`{"id":"link-1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"remote-note","created_at":"2026-12-28T00:00:00Z"}`)
	f.chg = append(f.chg, Change{Seq: f.head, OpID: "remote-1", Table: "links", Key: linkKey,
		Op: "update", Payload: f.cur["links|"+linkKey]})
	f.mu.Unlock()

	st, err = SyncOnce(ctx, opts)
	if err != nil {
		t.Fatalf("second SyncOnce: %v", err)
	}
	if st.Pulled != 1 || st.Applied != 1 {
		t.Fatalf("second cycle stats: %+v", st)
	}
	var note string
	if err := d.QueryRow("SELECT note FROM links WHERE id='link-1'").Scan(&note); err != nil || note != "remote-note" {
		t.Fatalf("pulled note = %q %v", note, err)
	}
}

func TestSyncOnceNoopWhenDisabled(t *testing.T) {
	d := newTestDB(t)
	// Fresh DB: capture disabled (enabled=0). No network client is needed.
	st, err := SyncOnce(context.Background(), WorkerOptions{DB: d, ProjectID: "prj_test"})
	if err != nil {
		t.Fatalf("disabled SyncOnce err = %v", err)
	}
	if st != (WorkerStats{}) {
		t.Fatalf("disabled SyncOnce stats = %+v, want zero", st)
	}
}

func TestRunWorkerDrainsAndStopsOnCancel(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)

	ctx, cancel := context.WithCancel(context.Background())
	statsCh := make(chan WorkerStats, 16)
	done := make(chan error, 1)
	go func() {
		done <- RunWorker(ctx, WorkerOptions{
			DB: d, ProjectID: "prj_test",
			Client:   &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
			Interval: 5 * time.Millisecond, PushLimit: 1, PullLimit: 1, Pause: time.Millisecond,
			OnStats: func(s WorkerStats) { statsCh <- s },
		})
	}()
	deadline := time.After(3 * time.Second)
	accepted := 0
	for accepted < 2 {
		select {
		case s := <-statsCh:
			accepted += s.Accepted
		case <-deadline:
			cancel()
			t.Fatalf("worker did not drain outbox in time (accepted=%d)", accepted)
		}
	}
	// Outbox is drained and no duplicate pushes happen.
	if local, _ := LocalStateOf(d); local.Outbox != 0 {
		cancel()
		t.Fatalf("outbox = %d after worker drain", local.Outbox)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunWorker err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunWorker did not stop after cancel")
	}
}

func TestRunWorkerBacksOffOnError(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)

	// A server that always fails.
	httpClient := &http.Client{Transport: handlerTransport{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	})}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 4)
	done := make(chan error, 1)
	go func() {
		done <- RunWorker(ctx, WorkerOptions{
			DB: d, ProjectID: "prj_test",
			Client:   &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: httpClient},
			Interval: 5 * time.Millisecond, Pause: time.Millisecond,
			OnError: func(e error) { errCh <- e },
		})
	}()
	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("worker did not report error")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop after error + cancel")
	}
}

// TestConcurrentSyncOnceOnSameDevice covers Claude 16:36 #9d: two workers
// (e.g. `serve` + a CLI call) syncing the same DB must converge without
// losing outbox rows or double-applying.
func TestConcurrentSyncOnceOnSameDevice(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	const rows = 20
	for i := 0; i < rows; i++ {
		execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES (?, 's1', 'user', 'claude-code', 'msg', '2026-12-28T00:00:00Z')`,
			fmt.Sprintf("dc%02d", i))
	}
	client := &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}}
	var wg stdsync.WaitGroup
	errCh := make(chan error, 4)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				if _, err := SyncOnce(ctx, WorkerOptions{DB: d, ProjectID: "prj_test", Client: client, Pause: time.Millisecond}); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SyncOnce: %v", err)
	}
	if st, _ := LocalStateOf(d); st.Outbox != 0 {
		t.Fatalf("outbox after concurrent sync = %d, want 0", st.Outbox)
	}
	f.mu.Lock()
	n := len(f.cur)
	f.mu.Unlock()
	if n != rows {
		t.Fatalf("server current rows = %d, want %d", n, rows)
	}
}
