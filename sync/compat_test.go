package sync

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestPullUnknownRemoteTableRequiresUpgrade(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer()
	f.registered = true
	f.baseline = 1
	f.head = 2
	payload := `{"id":"future"}`
	f.chg = []Change{{Seq: 2, Table: "future_table", Key: `["future"]`, Op: "insert", Payload: &payload}}
	eng := newTestEngine(d, f)
	if _, err := eng.PullOnce(context.Background(), 50); !errors.Is(err, ErrUpgradeRequired) {
		t.Fatalf("unknown remote table err = %v, want ErrUpgradeRequired", err)
	}
}

func TestPullColumnMismatchRequiresUpgrade(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer()
	f.registered = true
	f.baseline = 1
	f.head = 2
	payload := `{"id":"t1","future_column":"x"}`
	f.chg = []Change{{Seq: 2, Table: "tasks", Key: `["t1"]`, Op: "insert", Payload: &payload}}
	eng := newTestEngine(d, f)
	if _, err := eng.PullOnce(context.Background(), 50); !errors.Is(err, ErrUpgradeRequired) {
		t.Fatalf("payload column mismatch err = %v, want ErrUpgradeRequired", err)
	}
}

func TestRunWorkerStopsRetryingUpgradeRequired(t *testing.T) {
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer()
	f.registered = true
	f.baseline = 1
	f.head = 2
	payload := `{"id":"future"}`
	f.chg = []Change{{Seq: 2, Table: "future_table", Key: `["future"]`, Op: "insert", Payload: &payload}}
	c := NewClient("https://aipmc.test", "tok")
	c.HTTP = &http.Client{Transport: handlerTransport{h: f}}

	ctx, cancel := context.WithCancel(context.Background())
	var reported atomic.Int32
	seen := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		done <- RunWorker(ctx, WorkerOptions{
			DB: d, ProjectID: "prj_test", Client: c, BaselineEpoch: 1,
			Interval: 10 * time.Millisecond, Pause: time.Millisecond,
			OnError: func(err error) {
				reported.Add(1)
				select {
				case seen <- err:
				default:
				}
			},
		})
	}()
	select {
	case err := <-seen:
		if !errors.Is(err, ErrUpgradeRequired) {
			cancel()
			<-done
			t.Fatalf("worker error = %v, want ErrUpgradeRequired", err)
		}
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("worker did not report upgrade requirement")
	}
	time.Sleep(100 * time.Millisecond)
	if got := reported.Load(); got != 1 {
		cancel()
		<-done
		t.Fatalf("worker retried upgrade-required error %d times, want 1", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop after cancel")
	}
}
