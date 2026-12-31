// Package daemon implements `aipmc daemon`: a per-user background scheduler
// that runs one sync loop per enabled project, owns a per-project writer lock
// and reports heartbeats to aipmc-server.
package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"aipmc/ai"
	"aipmc/app"
	pmdb "aipmc/db"
	"aipmc/session"
	syncpkg "aipmc/sync"
)

const (
	defaultScanInterval   = 30 * time.Second
	defaultReportInterval = 60 * time.Second
	defaultReviewInterval = 30 * time.Minute
)

// Project is one enabled sync project discovered from the local registry.
type Project struct {
	Root          string
	ProjectID     string
	ServerURL     string
	DeviceID      string
	BaselineEpoch int64
}

// Options configures the daemon manager.
type Options struct {
	ScanInterval   time.Duration
	ReportInterval time.Duration
	ReviewInterval time.Duration // session analysis ticker (0 disables)
	Once           bool
	Version        string
	Logf           func(format string, args ...any)
	Discover       func() []Project                       // optional override (tests)
	SummarizerFor  func(projectPath string) ai.Summarizer // optional override (tests)
}

func (o Options) logf() func(string, ...any) {
	if o.Logf != nil {
		return o.Logf
	}
	return func(format string, args ...any) { log.Printf(format, args...) }
}

// DiscoverProjects scans ~/.aipmc/projects.json for projects with enabled sync
// config. Disabled, unbound, or unreadable entries are skipped; one bad
// project never blocks the others.
func DiscoverProjects() []Project {
	reg := pmdb.LoadProjects()
	var out []Project
	for root := range reg {
		cfg, err := syncpkg.LoadConfig(root)
		if err != nil || !cfg.Enabled || cfg.ServerURL == "" || cfg.ProjectID == "" {
			continue
		}
		out = append(out, Project{
			Root:          root,
			ProjectID:     cfg.ProjectID,
			ServerURL:     cfg.ServerURL,
			DeviceID:      cfg.DeviceID,
			BaselineEpoch: cfg.BaselineEpoch,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	return out
}

func projectLockPath(root string) string {
	return filepath.Join(root, ".pmai", "sync", "daemon.lock")
}

// Run starts the daemon. With Once=true it runs a single sync+report cycle for
// every discovered project and returns. Continuous mode rescans the registry
// periodically, starts runners for new projects and stops removed ones.
func Run(ctx context.Context, opts Options) error {
	logf := opts.logf()
	if opts.Discover == nil {
		opts.Discover = DiscoverProjects
	}
	if opts.ScanInterval <= 0 {
		opts.ScanInterval = defaultScanInterval
	}
	if opts.ReportInterval <= 0 {
		opts.ReportInterval = defaultReportInterval
	}
	if opts.ReviewInterval < 0 {
		opts.ReviewInterval = 0
	} else if opts.ReviewInterval == 0 {
		opts.ReviewInterval = defaultReviewInterval
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.SummarizerFor == nil {
		a := app.New()
		opts.SummarizerFor = a.SummarizerFor
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	global, err := pmdb.AcquireProcessLock(filepath.Join(home, ".aipmc", "daemon.lock"))
	if err != nil {
		if errors.Is(err, pmdb.ErrLockHeld) {
			return errors.New("another aipmc daemon is already running")
		}
		return fmt.Errorf("daemon lock: %w", err)
	}
	defer global.Release()

	if opts.Once {
		var errs []error
		for _, p := range opts.Discover() {
			if err := runOnce(ctx, p, opts, logf); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", p.Root, err))
			}
		}
		return errors.Join(errs...)
	}

	runners := map[string]*runner{}
	stopAll := func() {
		for root, r := range runners {
			r.stop()
			delete(runners, root)
		}
	}
	defer stopAll()

	scan := func() {
		projects := opts.Discover()
		seen := map[string]Project{}
		for _, p := range projects {
			seen[p.Root] = p
			if r, ok := runners[p.Root]; ok {
				if sameRunnerProject(r.project, p) {
					continue
				}
				logf("daemon: project %s config changed; restarting runner", p.Root)
				r.stop()
				delete(runners, p.Root)
			}
			r, err := startRunner(ctx, p, opts, logf)
			if err != nil {
				if errors.Is(err, pmdb.ErrLockHeld) {
					logf("daemon: project %s skipped (sync owner lock held by another process)", p.Root)
				} else {
					logf("daemon: project %s not started: %v", p.Root, err)
				}
				continue
			}
			runners[p.Root] = r
			logf("daemon: started project=%s server=%s", p.ProjectID, p.ServerURL)
		}
		for root, r := range runners {
			if _, ok := seen[root]; !ok {
				logf("daemon: stopping removed project %s", root)
				r.stop()
				delete(runners, root)
			}
		}
	}
	scan()
	ticker := time.NewTicker(opts.ScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			scan()
		}
	}
}

// sameRunnerProject reports whether a running worker still matches the
// discovered sync binding. A rebind changes BaselineEpoch (and possibly server
// identity); the scan loop must replace the runner instead of keeping stale
// config forever.
func sameRunnerProject(a, b Project) bool {
	return a.ProjectID == b.ProjectID &&
		a.ServerURL == b.ServerURL &&
		a.DeviceID == b.DeviceID &&
		a.BaselineEpoch == b.BaselineEpoch
}

// isStaticTokenReportError reports the server's refusal to accept a heartbeat
// from a static admin token (allowed for sync push/pull, but not a device
// credential). The server normally answers 403 "device credential required";
// we also recognize any 403 when the effective token is not a device token
// (tokens issued by aipmc-server always use the aipm_dev_ prefix). This is not
// a sync failure: sync succeeded, only the advisory heartbeat is unavailable.
func isStaticTokenReportError(client *syncpkg.Client, err error) bool {
	var ae *syncpkg.APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusForbidden {
		return false
	}
	if strings.Contains(strings.ToLower(ae.Message), "device credential required") {
		return true
	}
	if client == nil {
		return false
	}
	token := strings.TrimSpace(client.Token)
	if client.TokenFn != nil {
		if t := strings.TrimSpace(client.TokenFn()); t != "" {
			token = t
		}
	}
	return token != "" && !strings.HasPrefix(token, "aipm_dev_")
}

func logReportError(client *syncpkg.Client, projectID string, err error, logf func(string, ...any)) {
	if isStaticTokenReportError(client, err) {
		logf("daemon: report skipped project=%s: heartbeats require a device credential (static admin token cannot report; use a device token for heartbeats)", projectID)
		return
	}
	logf("daemon: report project=%s err=%v", projectID, err)
}

func classifyError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, syncpkg.ErrRebindRequired) {
		return "rebind_required"
	}
	if errors.Is(err, syncpkg.ErrUpgradeRequired) {
		return "upgrade_required"
	}
	var me *pmdb.MaintenanceError
	if errors.As(err, &me) {
		return "maintenance"
	}
	var ae *syncpkg.APIError
	if errors.As(err, &ae) {
		if ae.StatusCode == 401 || ae.StatusCode == 403 {
			return "auth"
		}
		if ae.StatusCode >= 500 {
			return "server"
		}
		return "api"
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return "network"
	}
	return "error"
}

func fetchInstanceGeneration(ctx context.Context, client *syncpkg.Client) int64 {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id, err := client.Identity(cctx)
	if err != nil {
		return 0
	}
	return id.InstanceGeneration
}

func runOnce(ctx context.Context, p Project, opts Options, logf func(string, ...any)) error {
	lock, err := pmdb.AcquireProcessLock(projectLockPath(p.Root))
	if err != nil {
		return err
	}
	defer lock.Release()
	db, err := pmdb.OpenProject(p.Root)
	if err != nil {
		return err
	}
	defer db.Close()
	cfg, err := syncpkg.LoadConfig(p.Root)
	if err != nil {
		return err
	}
	if !cfg.Enabled || cfg.ProjectID == "" || cfg.ServerURL == "" {
		return nil
	}
	client := syncpkg.NewDynamicClient(cfg.ServerURL, p.Root)
	gen := fetchInstanceGeneration(ctx, client)
	st, syncErr := syncpkg.SyncOnce(ctx, syncpkg.WorkerOptions{
		DB: db, ProjectID: cfg.ProjectID, Client: client, BaselineEpoch: cfg.BaselineEpoch,
	})
	errClass := classifyError(syncErr)
	lastSuccess := ""
	if syncErr == nil {
		lastSuccess = time.Now().UTC().Format(time.RFC3339)
	}
	local, lerr := syncpkg.LocalStateOf(db)
	if lerr != nil {
		return lerr
	}
	rep := syncpkg.DeviceReport{
		InstanceGeneration: gen,
		BaselineEpoch:      cfg.BaselineEpoch,
		Cursor:             local.Cursor,
		OutboxCount:        int64(local.Outbox),
		ConflictCount:      int64(local.Conflicts),
		LastSuccessAt:      lastSuccess,
		ErrorClass:         errClass,
		ClientVersion:      opts.Version,
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	_, rerr := client.Report(rctx, cfg.ProjectID, rep)
	cancel()
	if rerr != nil {
		logReportError(client, cfg.ProjectID, rerr, logf)
	}
	if syncErr != nil {
		return syncErr
	}
	if rerr != nil && !isStaticTokenReportError(client, rerr) {
		return fmt.Errorf("report: %w", rerr)
	}
	if st.Pushed+pulled(st) > 0 {
		logf("daemon: project=%s cycle pushed=%d pulled=%d applied=%d", cfg.ProjectID, st.Pushed, st.Pulled, st.Applied)
	}
	return nil
}

func pulled(st syncpkg.WorkerStats) int { return st.Pulled }

type runner struct {
	opts    Options
	logf    func(string, ...any)
	project Project
	db      *sql.DB
	client  *syncpkg.Client
	lock    *pmdb.ProcessLock
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu          sync.Mutex
	lastSuccess time.Time
	lastErr     string
	instanceGen int64
}

// pmdbProjectDB removed: runner.db is *sql.DB.

func startRunner(parent context.Context, p Project, opts Options, logf func(string, ...any)) (*runner, error) {
	lock, err := pmdb.AcquireProcessLock(projectLockPath(p.Root))
	if err != nil {
		return nil, err
	}
	db, err := pmdb.OpenProject(p.Root)
	if err != nil {
		lock.Release()
		return nil, err
	}
	cfg, err := syncpkg.LoadConfig(p.Root)
	if err != nil {
		db.Close()
		lock.Release()
		return nil, err
	}
	if !cfg.Enabled || cfg.ProjectID == "" || cfg.ServerURL == "" {
		db.Close()
		lock.Release()
		return nil, errors.New("sync not enabled")
	}
	proj := Project{Root: p.Root, ProjectID: cfg.ProjectID, ServerURL: cfg.ServerURL, DeviceID: cfg.DeviceID, BaselineEpoch: cfg.BaselineEpoch}
	r := &runner{
		opts:    opts,
		logf:    logf,
		project: proj,
		db:      db,
		client:  syncpkg.NewDynamicClient(cfg.ServerURL, p.Root),
		lock:    lock,
	}
	r.instanceGen = fetchInstanceGeneration(parent, r.client)
	r.ctx, r.cancel = context.WithCancel(parent)
	r.wg.Add(2)
	go r.workerLoop()
	go r.reportLoop()
	if r.opts.ReviewInterval > 0 {
		r.wg.Add(1)
		go r.reviewLoop()
	}
	return r, nil
}

func (r *runner) workerLoop() {
	defer r.wg.Done()
	err := syncpkg.RunWorker(r.ctx, syncpkg.WorkerOptions{
		DB:            r.db,
		ProjectID:     r.project.ProjectID,
		Client:        r.client,
		BaselineEpoch: r.project.BaselineEpoch,
		OnStats: func(st syncpkg.WorkerStats) {
			r.mu.Lock()
			r.lastSuccess = time.Now().UTC()
			r.lastErr = ""
			r.mu.Unlock()
		},
		OnError: func(e error) {
			r.mu.Lock()
			r.lastErr = classifyError(e)
			r.mu.Unlock()
		},
	})
	if err != nil && r.ctx.Err() == nil {
		r.logf("daemon: worker project=%s exited: %v", r.project.ProjectID, err)
	}
}

func (r *runner) reportLoop() {
	defer r.wg.Done()
	r.reportOnce()
	ticker := time.NewTicker(r.opts.ReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			r.reportOnce()
		}
	}
}

// reviewLoop periodically runs the per-project session analysis pipeline
// (review/reconcile/emerge). The project-level ownership lock inside
// session.RunProjectOnce ensures serve/CLI/daemon never duplicate a pass.
func (r *runner) reviewLoop() {
	defer r.wg.Done()
	// Initial delay mirrors the serve pipeline's 5s startup grace.
	timer := time.NewTimer(5 * time.Second)
	select {
	case <-r.ctx.Done():
		timer.Stop()
		return
	case <-timer.C:
	}
	for {
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					r.logf("daemon: review panic project=%s: %v", r.project.ProjectID, rec)
				}
			}()
			var sum ai.Summarizer
			if r.opts.SummarizerFor != nil {
				sum = r.opts.SummarizerFor(r.project.Root)
			}
			session.RunProjectOnce(r.project.Root, sum)
		}()
		ticker := time.NewTicker(r.opts.ReviewInterval)
		select {
		case <-r.ctx.Done():
			ticker.Stop()
			return
		case <-ticker.C:
			ticker.Stop()
		}
	}
}

func (r *runner) reportOnce() {
	// Refresh the instance generation on the heartbeat path so a server rotation
	// or rebind does not leave this runner reporting a stale generation forever.
	if gen := fetchInstanceGeneration(r.ctx, r.client); gen != 0 {
		r.instanceGen = gen
	}
	local, err := syncpkg.LocalStateOf(r.db)
	if err != nil {
		r.logf("daemon: local state project=%s err=%v", r.project.ProjectID, err)
		return
	}
	r.mu.Lock()
	lastSuccess := ""
	if !r.lastSuccess.IsZero() {
		lastSuccess = r.lastSuccess.Format(time.RFC3339)
	}
	errClass := r.lastErr
	r.mu.Unlock()
	rep := syncpkg.DeviceReport{
		InstanceGeneration: r.instanceGen,
		BaselineEpoch:      r.project.BaselineEpoch,
		Cursor:             local.Cursor,
		OutboxCount:        int64(local.Outbox),
		ConflictCount:      int64(local.Conflicts),
		LastSuccessAt:      lastSuccess,
		ErrorClass:         errClass,
		ClientVersion:      r.opts.Version,
	}
	parent := r.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	if _, err := r.client.Report(ctx, r.project.ProjectID, rep); err != nil {
		// A canceled daemon shutdown is not a heartbeat failure.
		if r.ctx == nil || r.ctx.Err() == nil {
			logReportError(r.client, r.project.ProjectID, err, r.logf)
		}
	}
}

func (r *runner) stop() {
	if r == nil {
		return
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
	if r.db != nil {
		_ = r.db.Close()
	}
	if r.lock != nil {
		r.lock.Release()
	}
}
