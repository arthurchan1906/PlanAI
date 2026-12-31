package sync

import (
	"context"
	"errors"
	"net/http"
	"strings"
	stdsync "sync"
	"testing"
	"time"
)

func TestPushPullSendEpoch(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
	hc := &http.Client{Transport: handlerTransport{h: f}}
	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test", Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: hc},
		Pause: time.Millisecond, BaselineEpoch: 1,
	}
	st, err := SyncOnce(ctx, opts)
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if st.Pushed != 2 || st.Accepted != 2 {
		t.Fatalf("stats: %+v", st)
	}
	f.mu.Lock()
	pushEpoch, pullEpoch := f.lastPushEpoch, f.lastPullEpoch
	f.mu.Unlock()
	if pushEpoch != 1 || pullEpoch != 1 {
		t.Fatalf("request epochs: push=%d pull=%d", pushEpoch, pullEpoch)
	}
}

func TestWorkerStopsOnRebindRequired(t *testing.T) {
	f := newFakeServer()
	f.epoch = 2
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	var mu stdsync.Mutex
	var errs []error
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunWorker(ctx, WorkerOptions{
			DB: d, ProjectID: "prj_test",
			Client:   &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
			Interval: time.Millisecond, Pause: time.Millisecond, BaselineEpoch: 1,
			OnError: func(e error) {
				mu.Lock()
				errs = append(errs, e)
				mu.Unlock()
			},
		})
	}()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	n := len(errs)
	var first error
	if n > 0 {
		first = errs[0]
	}
	mu.Unlock()
	if n != 1 || !errors.Is(first, ErrRebindRequired) {
		t.Fatalf("OnError calls = %d err = %v, want 1 ErrRebindRequired", n, first)
	}
	if msg := first.Error(); !strings.Contains(msg, "aipmc sync bind --project-id prj_test --yes") {
		t.Fatalf("error message = %q", msg)
	}
	// No retry storm while waiting.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	n2 := len(errs)
	mu.Unlock()
	if n2 != 1 {
		t.Fatalf("worker retried after rebind required: %d OnError calls", n2)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("worker returned %v after cancel", err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not stop after cancel")
	}
}

func TestOldServerOmittedEpochNoFalseRebind(t *testing.T) {
	f := newFakeServer()
	f.omitEpoch = true
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO discussion_log (id, session_id, role, source, content, created_at) VALUES ('d1','s1','user','claude-code','hello','2026-12-28T00:00:00Z')`)
	opts := WorkerOptions{
		DB: d, ProjectID: "prj_test",
		Client: &Client{BaseURL: "https://aipmc.test", Token: "tok", HTTP: &http.Client{Transport: handlerTransport{h: f}}},
		Pause:  time.Millisecond, BaselineEpoch: 1,
	}
	if _, err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("old server (no epoch in responses) must not trigger rebind: %v", err)
	}
	seq, ep, ok := epochMismatchFromErr(&APIError{StatusCode: 409, Message: "baseline_epoch_mismatch", BaselineSeq: 7, BaselineEpoch: 2})
	if !ok || seq != 7 || ep != 2 {
		t.Fatalf("epochMismatchFromErr = %d %d %v", seq, ep, ok)
	}
	if _, _, ok := epochMismatchFromErr(&APIError{StatusCode: 409, Message: "baseline_required"}); ok {
		t.Fatal("baseline_required must not be treated as epoch mismatch")
	}
}
