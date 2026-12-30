package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

// syncWorkerController: start 会跑真实周期（立即 pull 一次）；stop 必须等
// worker 退出后不再轮询；重启可用；并发 start/stop 不卡死。
func TestSyncWorkerControllerStartStopRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PMAI_HOME", home)
	prevStore := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prevStore) })
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{syncpkg.SyncTokenKey: "tok-worker"}})
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var mu stdsync.Mutex
	pulls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pulls++
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/pull"):
			_ = json.NewEncoder(w).Encode(syncpkg.PullResult{NextSeq: 1, HeadSeq: 1, BaselineSeq: 1, BaselineEpoch: 1})
		case strings.HasSuffix(r.URL.Path, "/sync/push"):
			_ = json.NewEncoder(w).Encode(syncpkg.PushResult{HeadSeq: 1, BaselineSeq: 1, BaselineEpoch: 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := syncpkg.SaveConfig(home, syncpkg.Config{
		ServerURL: srv.URL, ProjectID: "prj_w", BaselineSeq: 1, BaselineEpoch: 1, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	pullCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return pulls
	}
	waitFor := func(cond func() bool) bool {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}

	ctl := &syncWorkerController{}
	ctl.start()
	if !waitFor(func() bool { return pullCount() > 0 }) {
		t.Fatal("worker never polled the server")
	}
	ctl.stop()
	afterStop := pullCount()
	time.Sleep(150 * time.Millisecond)
	if got := pullCount(); got != afterStop {
		t.Fatalf("worker still polling after stop: %d -> %d", afterStop, got)
	}

	// restart
	ctl.start()
	if !waitFor(func() bool { return pullCount() > afterStop }) {
		t.Fatal("worker did not restart")
	}
	// concurrent start/stop must serialize without deadlocking
	var wg stdsync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); ctl.start() }()
		go func() { defer wg.Done(); ctl.stop() }()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent start/stop deadlocked")
	}
	ctl.stop()
}
