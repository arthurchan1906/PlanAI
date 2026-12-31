package sync

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"time"

	"aipmc/u"
)

// WorkerOptions configures the background push/pull loop that runs with
// `aipmc serve` (M2-DESIGN §10.1).
type WorkerOptions struct {
	DB            *sql.DB
	ProjectID     string
	Client        *Client
	Interval      time.Duration // idle poll interval (default 10s)
	PushLimit     int           // ops per push request (default 200)
	PullLimit     int           // changes per pull request (default 50)
	Pause         time.Duration // pause between batches (default 10ms per SPIKE)
	BaselineEpoch int64         // local baseline_epoch (0 treated as 1)
	OnStats       func(WorkerStats)
	OnError       func(error)
}

// WorkerStats summarizes one sync cycle.
type WorkerStats struct {
	Pushed     int  `json:"pushed"`
	Accepted   int  `json:"accepted"`
	Duplicates int  `json:"duplicates"`
	Conflicts  int  `json:"conflicts"`
	Merged     int  `json:"merged"`
	Blocked    int  `json:"blocked"`
	Errors     int  `json:"errors"`
	Pulled     int  `json:"pulled"`
	Applied    int  `json:"applied"`
	Shadowed   int  `json:"shadowed"`
	HasMore    bool `json:"has_more,omitempty"`
	// DoneGateViolations counts tasks touched by this pull cycle that ended up
	// status=done without a verified syncable commit (cross-device recheck).
	DoneGateViolations int `json:"done_gate_violations,omitempty"`
}

const (
	defaultWorkerInterval = 10 * time.Second
	defaultWorkerPause    = 10 * time.Millisecond
)

// SyncOnce runs one push-then-pull cycle. It checks the local capture switch
// first so a disabled device does no network I/O.
func SyncOnce(ctx context.Context, opts WorkerOptions) (WorkerStats, error) {
	var st WorkerStats
	if opts.DB == nil {
		return st, errors.New("sync db is nil")
	}
	enabled, err := syncCaptureEnabled(opts.DB)
	if err != nil {
		return st, err
	}
	if !enabled {
		return st, nil
	}
	if opts.Client == nil {
		return st, errors.New("sync client is nil")
	}
	if opts.ProjectID == "" {
		return st, errors.New("project id is required")
	}
	eng := &Engine{DB: opts.DB, ProjectID: opts.ProjectID, Client: opts.Client, BaselineEpoch: opts.BaselineEpoch}
	pushLimit := opts.PushLimit
	if pushLimit <= 0 {
		pushLimit = 200
	}
	pullLimit := opts.PullLimit
	if pullLimit <= 0 {
		pullLimit = 50
	}
	pause := opts.Pause
	if pause <= 0 {
		pause = defaultWorkerPause
	}

	// Push until the outbox is drained or only paused rows remain.
	for {
		ps, err := eng.PushOnce(ctx, pushLimit)
		if err != nil {
			return st, err
		}
		st.Pushed += ps.Sent
		st.Accepted += ps.Accepted
		st.Duplicates += ps.Duplicate
		st.Conflicts += ps.Conflict
		st.Merged += ps.Merged
		st.Blocked += ps.Blocked
		st.Errors += ps.Errors
		// Nothing cleared and nothing merged means the rest are paused
		// (conflict / blocked txn / poison) — stop instead of spinning.
		if ps.Accepted+ps.Duplicate+ps.Merged == 0 {
			break
		}
		if err := sleepCtx(ctx, pause); err != nil {
			return st, err
		}
	}
	// Pull until caught up.
	var touchedTasks []string
	touchedSeen := map[string]bool{}
	for {
		pl, err := eng.PullOnce(ctx, pullLimit)
		if err != nil {
			return st, err
		}
		st.Pulled += pl.Fetched
		st.Applied += pl.Applied
		st.Shadowed += pl.Shadow
		st.HasMore = pl.HasMore
		for _, id := range pl.TouchedTasks {
			if id != "" && !touchedSeen[id] {
				touchedSeen[id] = true
				touchedTasks = append(touchedTasks, id)
			}
		}
		if !pl.HasMore || pl.Fetched == 0 {
			break
		}
		if err := sleepCtx(ctx, pause); err != nil {
			return st, err
		}
	}
	// Cross-device done-gate recheck (task-111925): now that we are caught up,
	// any task touched by this pull cycle that is done without a verified
	// syncable commit is surfaced (never blocks the sync itself).
	if len(touchedTasks) > 0 {
		violations, verr := recheckDoneGate(eng.DB, touchedTasks)
		if verr != nil {
			u.LogShared("DONE-GATE", "cross-device recheck failed: %v", verr)
		} else if len(violations) > 0 {
			st.DoneGateViolations = len(violations)
			for _, id := range violations {
				u.LogShared("DONE-GATE", "cross-device violation: task %s is done without a verified syncable commit", id)
			}
		}
	}
	return st, nil
}

// RunWorker polls the server until ctx is cancelled. Transient errors use
// exponential backoff (capped at 5× the poll interval) instead of exiting.
func RunWorker(ctx context.Context, opts WorkerOptions) error {
	if opts.DB == nil {
		return errors.New("sync db is nil")
	}
	if opts.Client == nil {
		return errors.New("sync client is nil")
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = defaultWorkerInterval
	}
	backoff := interval
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		st, err := SyncOnce(ctx, opts)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrRebindRequired) {
				if opts.OnError != nil {
					opts.OnError(err)
				}
				// Stale epoch: stop retrying until the user rebinds (aipmc sync bind).
				<-ctx.Done()
				return ctx.Err()
			}
			if errors.Is(err, ErrUpgradeRequired) {
				if opts.OnError != nil {
					opts.OnError(err)
				}
				// The server has a newer table/column shape; retrying the same
				// page cannot succeed. Stop until the client is upgraded.
				<-ctx.Done()
				return ctx.Err()
			}
			if opts.OnError != nil {
				opts.OnError(err)
			}
			backoff *= 2
			if backoff > 5*interval {
				backoff = 5 * interval
			}
			timer.Reset(jittered(backoff))
			continue
		}
		backoff = interval
		if opts.OnStats != nil {
			opts.OnStats(st)
		}
		timer.Reset(interval)
	}
}

func syncCaptureEnabled(db *sql.DB) (bool, error) {
	var enabled int
	if err := db.QueryRow("SELECT enabled FROM _aipmc_sync_state WHERE id=1").Scan(&enabled); err != nil {
		return false, err
	}
	return enabled == 1, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// jittered spreads a retry delay by ±20% so multiple devices failing at the
// same time do not retry in lockstep.
func jittered(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	span := int64(d) / 5
	if span <= 0 {
		return d
	}
	return d - time.Duration(span) + time.Duration(rand.Int63n(2*span+1))
}
