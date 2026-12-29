package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	pmdb "aipmc/db"
	"aipmc/u"
)

// EnableOptions configures the single-master bootstrap of a project.
type EnableOptions struct {
	DB          *sql.DB
	DBPath      string
	ProjectRoot string
	ServerURL   string
	Token       string
	ProjectID   string
	DeviceID    string
	ProjectName string
	HTTP        *http.Client // optional (tests / custom transport)
}

// EnableResult summarizes what EnableSync did.
type EnableResult struct {
	Counts             map[string]int `json:"counts,omitempty"`
	SnapshotID         string         `json:"snapshot_id,omitempty"`
	SnapshotSHA        string         `json:"snapshot_sha256,omitempty"`
	BaselineSeq        int64          `json:"baseline_seq"`
	BaselineEpoch      int64          `json:"baseline_epoch"`
	AlreadyReady       bool           `json:"already_ready,omitempty"`
	LinksDeduped       int            `json:"links_deduped,omitempty"`
	CommitsRenamed     int            `json:"commits_renamed,omitempty"`
	CommitsMerged      int            `json:"commits_merged,omitempty"`
	CommitTasksCreated int            `json:"commit_tasks_created,omitempty"`
	CommitsUnresolved  int            `json:"commits_unresolved,omitempty"`
}

// EnableSync performs the single-master bootstrap for this device:
// check status -> (register + snapshot + upload + bootstrap) -> InitLocal ->
// write .pmai/sync.json. Re-running is idempotent: if the server already has
// a baseline (e.g. a previous run failed after bootstrap), it resumes with
// that baseline_seq instead of uploading a second baseline — but only on the
// device that created it; other devices must use Bind.
func EnableSync(ctx context.Context, opts EnableOptions) (EnableResult, error) {
	var res EnableResult
	if err := ValidateServerURL(opts.ServerURL); err != nil {
		return res, err
	}
	if opts.Token == "" {
		return res, errors.New("sync token is required (set AIPMC_SYNC_TOKEN or --token)")
	}
	if opts.DB == nil || opts.DBPath == "" || opts.ProjectRoot == "" || opts.ProjectID == "" {
		return res, errors.New("DB, DBPath, ProjectRoot and ProjectID are required")
	}
	cfg, err := LoadConfig(opts.ProjectRoot)
	if err != nil {
		return res, err
	}
	local, err := LocalStateOf(opts.DB)
	if err != nil {
		return res, err
	}
	// Only a paused binding may retain pending work. Never bootstrap or
	// reset it, even if the remote server has lost its baseline.
	paused := !cfg.Enabled && !cfg.PendingEnable && cfg.BaselineSeq > 0 && local.Cursor >= cfg.BaselineSeq &&
		cfg.ProjectID == opts.ProjectID && sameServerURL(cfg.ServerURL, opts.ServerURL)
	if local.Outbox > 0 && !paused {
		return res, fmt.Errorf("local outbox is not empty (%d pending ops); push pending changes before enabling sync", local.Outbox)
	}
	// Canonicalize commit ids first (the rewrite changes commit ids referenced
	// by links), then canonicalize links.id. Both are idempotent and suppress
	// capture for the rewrite.
	cstats, err := pmdb.MigrateCommitCanonicalIDs(opts.DB, opts.ProjectRoot)
	if err != nil {
		return res, fmt.Errorf("migrate canonical commit ids: %w", err)
	}
	res.CommitsRenamed = cstats.Renamed
	res.CommitsMerged = cstats.Merged
	res.CommitTasksCreated = cstats.Tasks
	res.CommitsUnresolved = cstats.Unresolved
	if cstats.Unresolved > 0 {
		u.LogShared("SYNC", "commit canonical migration left %d rows with unresolved hashes (local-only, not synced)", cstats.Unresolved)
	}
	deduped, err := pmdb.MigrateLinkCanonicalIDs(opts.DB)
	if err != nil {
		return res, fmt.Errorf("migrate canonical link ids: %w", err)
	}
	res.LinksDeduped = deduped
	if deduped > 0 {
		u.LogShared("SYNC", "link canonical id migration merged %d duplicate rows", deduped)
	}
	client := NewClient(opts.ServerURL, opts.Token)
	if opts.HTTP != nil {
		client.HTTP = opts.HTTP
	}
	if !paused {
		// Register first (idempotent): /sync/status returns 404 for projects that
		// have never been registered on the server.
		name := opts.ProjectName
		if name == "" {
			name = filepath.Base(opts.ProjectRoot)
		}
		if rerr := client.RegisterProject(ctx, opts.ProjectID, name); rerr != nil {
			return res, fmt.Errorf("register project: %w", rerr)
		}
	}
	st, err := client.Status(ctx, opts.ProjectID)
	if err != nil {
		return res, fmt.Errorf("sync status: %w", err)
	}
	if st.SchemaVersion != SchemaVersion {
		return res, fmt.Errorf("server schema v%d does not match client schema v%d; upgrade aipmc-server and all devices to the same version before sync", st.SchemaVersion, SchemaVersion)
	}
	if paused && (!st.HasBaseline || local.Cursor > st.HeadSeq || cfg.BaselineSeq != st.BaselineSeq || NormalizeEpoch(cfg.BaselineEpoch) != NormalizeEpoch(st.BaselineEpoch)) {
		return res, errors.New("cannot resume: server baseline missing, changed or behind local cursor; verify server and sync bind before continuing")
	}
	if st.HasBaseline {
		res.BaselineSeq = st.BaselineSeq
		res.BaselineEpoch = st.BaselineEpoch
		// Only the device that created this baseline (or is resuming its own
		// crashed enable) may adopt it via InitLocal. Another device with its
		// own local history must `sync bind` so its data is confirmed/archived.
		sameProject := cfg.ProjectID == opts.ProjectID && sameServerURL(cfg.ServerURL, opts.ServerURL)
		sameEpoch := NormalizeEpoch(cfg.BaselineEpoch) == NormalizeEpoch(st.BaselineEpoch)
		ownBaseline := sameProject && sameEpoch && cfg.BaselineSeq > 0 && cfg.BaselineSeq == st.BaselineSeq
		resumingOwn := sameProject && cfg.PendingEnable && cfg.PendingSnapshotID != "" &&
			st.BaselineSnapshotID != "" && st.BaselineSnapshotID == cfg.PendingSnapshotID
		if !ownBaseline && !resumingOwn {
			return res, fmt.Errorf("server already has a baseline for project %s (baseline_seq=%d, baseline_epoch=%d) that this device did not create or that has been rebaselined; run `aipmc sync bind --project-id %s` to join (your local data is archived after confirmation)", opts.ProjectID, st.BaselineSeq, st.BaselineEpoch, opts.ProjectID)
		}
		if cfg.Enabled && local.Enabled && sameEpoch && cfg.BaselineSeq == st.BaselineSeq && local.Cursor >= st.BaselineSeq {
			res.AlreadyReady = true
			return res, nil
		}
	} else {
		counts, cerr := PreviewCounts(opts.DB)
		if cerr != nil {
			return res, cerr
		}
		res.Counts = counts
		tmpDir, terr := os.MkdirTemp("", "aipmc-sync-baseline-*")
		if terr != nil {
			return res, terr
		}
		defer os.RemoveAll(tmpDir)
		snapPath := filepath.Join(tmpDir, "snapshot.db")
		meta, serr := CreateSnapshot(opts.DBPath, snapPath, opts.ProjectID, opts.DeviceID)
		if serr != nil {
			return res, serr
		}
		res.SnapshotID = meta.SnapshotID
		res.SnapshotSHA = meta.SHA256
		// Mark the in-flight enable before any server write so a crash after
		// bootstrap can be resumed on this device (and only this device).
		cfg.ServerURL = opts.ServerURL
		cfg.ProjectID = opts.ProjectID
		cfg.DeviceID = opts.DeviceID
		cfg.PendingEnable = true
		cfg.PendingSnapshotID = meta.SnapshotID
		cfg.Enabled = false
		if err := SaveConfig(opts.ProjectRoot, cfg); err != nil {
			return res, err
		}
		if uerr := client.UploadSnapshot(ctx, opts.ProjectID, meta, snapPath); uerr != nil {
			return res, fmt.Errorf("upload baseline snapshot: %w", uerr)
		}
		br, berr := client.Bootstrap(ctx, opts.ProjectID, meta.SnapshotID)
		if berr != nil {
			return res, fmt.Errorf("bootstrap: %w", berr)
		}
		res.BaselineSeq = br.BaselineSeq
		res.BaselineEpoch = br.BaselineEpoch
	}
	if paused {
		if err := pmdb.ResumeSyncCapture(opts.DB, local.Cursor); err != nil {
			return res, err
		}
	} else if err := InitLocal(opts.DB, res.BaselineSeq); err != nil {
		return res, err
	}
	cfg.ServerURL = opts.ServerURL
	cfg.ProjectID = opts.ProjectID
	cfg.DeviceID = opts.DeviceID
	cfg.BaselineSeq = res.BaselineSeq
	cfg.BaselineEpoch = res.BaselineEpoch
	cfg.Enabled = true
	cfg.PendingEnable = false
	cfg.PendingSnapshotID = ""
	if err := SaveConfig(opts.ProjectRoot, cfg); err != nil {
		return res, err
	}
	return res, nil
}

// DisableSync stops local capture (data and pending outbox are kept).
func DisableSync(db *sql.DB, projectRoot string) error {
	if _, err := db.Exec("UPDATE _aipmc_sync_state SET enabled=0 WHERE id=1"); err != nil {
		return err
	}
	cfg, err := LoadConfig(projectRoot)
	if err != nil {
		return err
	}
	cfg.Enabled = false
	return SaveConfig(projectRoot, cfg)
}

// Remote check states reported by Status.RemoteCheck. They distinguish "the
// server was not queried" from "the server confirmed no rebind is needed";
// callers must not read rebind_required=false as caught up unless RemoteCheck
// is ok.
const (
	RemoteCheckNotChecked     = "not_checked"
	RemoteCheckError          = "error"
	RemoteCheckRebindRequired = "rebind_required"
	RemoteCheckOK             = "ok"
)

// LocalStatus is the combined local + remote status for `aipmc sync status`.
type LocalStatus struct {
	Config            Config
	State             LocalState
	Remote            *RemoteStatus
	Err               string
	RemoteCheck       string `json:"remote_check,omitempty"`
	RemoteCheckReason string `json:"remote_check_reason,omitempty"`
	RebindRequired    bool   `json:"rebind_required,omitempty"`
	RebindReason      string `json:"rebind_reason,omitempty"`
	RebindHint        string `json:"rebind_hint,omitempty"`
}

// Status reads the local sync state and (best effort) the remote status.
func Status(ctx context.Context, db *sql.DB, projectRoot string) (LocalStatus, error) {
	cfg, err := LoadConfig(projectRoot)
	if err != nil {
		return LocalStatus{}, err
	}
	st, err := LocalStateOf(db)
	if err != nil {
		return LocalStatus{}, err
	}
	out := LocalStatus{Config: cfg, State: st}
	out.checkRemote(ctx)
	out.computeRebind()
	return out, nil
}

// checkRemote performs the best-effort remote status query and classifies the
// outcome: not_checked (no server/project config, no token, credential store
// locked, or legacy plaintext token ignored), error, or ok.
func (ls *LocalStatus) checkRemote(ctx context.Context) {
	if strings.TrimSpace(ls.Config.ServerURL) == "" || strings.TrimSpace(ls.Config.ProjectID) == "" {
		ls.RemoteCheck = RemoteCheckNotChecked
		ls.RemoteCheckReason = "not_configured"
		return
	}
	token := ResolveToken(ls.Config)
	if token == "" {
		ls.RemoteCheck = RemoteCheckNotChecked
		switch {
		case strings.TrimSpace(ls.Config.Token) != "":
			ls.RemoteCheckReason = "legacy_plaintext_ignored"
		case pmdb.CredentialsExist():
			ls.RemoteCheckReason = "credential_locked"
		default:
			ls.RemoteCheckReason = "token_missing"
		}
		return
	}
	rs, rerr := NewClient(ls.Config.ServerURL, token).Status(ctx, ls.Config.ProjectID)
	if rerr != nil {
		ls.Err = rerr.Error()
		ls.RemoteCheck = RemoteCheckError
		return
	}
	ls.Remote = &rs
	ls.RemoteCheck = RemoteCheckOK
}

// computeRebind sets RebindRequired when this device's baseline generation is
// stale relative to the server (epoch changed or cursor behind baseline_seq).
func (ls *LocalStatus) computeRebind() {
	if !ls.Config.Enabled || ls.Remote == nil {
		return
	}
	le := NormalizeEpoch(ls.Config.BaselineEpoch)
	re := NormalizeEpoch(ls.Remote.BaselineEpoch)
	switch {
	case re != le:
		ls.RebindRequired = true
		ls.RebindReason = fmt.Sprintf("server baseline_epoch %d != local %d", re, le)
	case ls.State.Cursor < ls.Remote.BaselineSeq:
		ls.RebindRequired = true
		ls.RebindReason = fmt.Sprintf("local cursor %d behind server baseline_seq %d", ls.State.Cursor, ls.Remote.BaselineSeq)
	}
	if ls.RebindRequired {
		ls.RemoteCheck = RemoteCheckRebindRequired
		ls.RebindHint = fmt.Sprintf("stop AIPMC and run: aipmc sync bind --project-id %s --yes", ls.Config.ProjectID)
	}
}

// BindOptions configures binding this device to an existing remote baseline.
type BindOptions struct {
	ProjectRoot  string
	DBPath       string
	ServerURL    string
	Token        string
	ProjectID    string
	DeviceID     string
	HTTP         *http.Client
	AllowDiscard bool // user confirmed replacing existing local data
	HardDiscard  bool // delete instead of archiving (requires AllowDiscard)
}

// ConfirmError means the local database has data and the user must confirm
// discarding it (re-run with AllowDiscard / --yes).
type ConfirmError struct {
	Local         map[string]int
	Baseline      map[string]int
	LocalTotal    int
	BaselineTotal int
	Rebind        bool // true when the existing local DB would be preserved/replayed, not discarded
}

func (e *ConfirmError) Error() string {
	return fmt.Sprintf("local database has data (%d rows; tasks=%d discussion_log=%d commits=%d links=%d) that will be discarded; re-run with --yes to archive it and install the remote baseline",
		e.LocalTotal,
		e.Local["tasks"], e.Local["discussion_log"], e.Local["commits"], e.Local["links"])
}

// BindResult summarizes a successful Bind.
type BindResult struct {
	BaselineSeq    int64          `json:"baseline_seq"`
	BaselineEpoch  int64          `json:"baseline_epoch"`
	LocalCounts    map[string]int `json:"local_counts,omitempty"`
	BaselineCounts map[string]int `json:"baseline_counts,omitempty"`
	LocalTotal     int            `json:"local_total"`
	BaselineTotal  int            `json:"baseline_total"`
	ArchivedTo     string         `json:"archived_to,omitempty"`
	LocalHadData   bool           `json:"local_had_data"`
	Rebind         *RebindSummary `json:"rebind,omitempty"`
}

// Bind installs the project's remote clean baseline on this device:
// download + verify -> confirm (if local data exists) -> archive/remove the
// local DB -> install baseline -> bind project_id -> write config.
func Bind(ctx context.Context, opts BindOptions) (BindResult, error) {
	var res BindResult
	if err := ValidateServerURL(opts.ServerURL); err != nil {
		return res, err
	}
	if opts.Token == "" {
		return res, errors.New("sync token is required (set AIPMC_SYNC_TOKEN or --token)")
	}
	if opts.ProjectRoot == "" || opts.DBPath == "" || opts.ProjectID == "" {
		return res, errors.New("ProjectRoot, DBPath and ProjectID are required")
	}
	client := NewClient(opts.ServerURL, opts.Token)
	if opts.HTTP != nil {
		client.HTTP = opts.HTTP
	}
	st, err := client.Status(ctx, opts.ProjectID)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
			return res, fmt.Errorf("project %s is not registered on the server or has no baseline yet (run `aipmc sync enable` on the master device first)", opts.ProjectID)
		}
		return res, fmt.Errorf("sync status: %w", err)
	}
	if !st.HasBaseline {
		return res, fmt.Errorf("project %s has no baseline yet (run `aipmc sync enable` on the master device first)", opts.ProjectID)
	}
	if st.SchemaVersion != SchemaVersion {
		return res, fmt.Errorf("server schema v%d does not match client schema v%d; upgrade aipmc-server and all devices to the same version before bind", st.SchemaVersion, SchemaVersion)
	}
	tmpDir, err := os.MkdirTemp("", "aipmc-sync-bind-*")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(tmpDir)
	basePath := filepath.Join(tmpDir, "baseline.db")
	if _, dlEpoch, err := client.DownloadBaseline(ctx, opts.ProjectID, basePath); err != nil {
		return res, fmt.Errorf("download baseline: %w", err)
	} else if NormalizeEpoch(dlEpoch) != NormalizeEpoch(st.BaselineEpoch) {
		return res, fmt.Errorf("baseline epoch changed during download (got %d, status %d); retry `aipmc sync bind`", dlEpoch, st.BaselineEpoch)
	}

	// Validate the downloaded baseline.
	bdb, err := sql.Open("sqlite", basePath+"?mode=ro")
	if err != nil {
		return res, err
	}
	var integrity string
	if err := bdb.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		bdb.Close()
		return res, fmt.Errorf("baseline integrity_check failed: %q %v", integrity, err)
	}
	var baseVersion int
	if err := bdb.QueryRow("PRAGMA user_version").Scan(&baseVersion); err != nil {
		bdb.Close()
		return res, err
	}
	// Older M2 baselines (v10/v12) are upgraded in place after install by
	// EnsureSchema + InitLocal below. Reject only schemas older than M2a or
	// newer than this binary.
	if baseVersion < 10 || baseVersion > SchemaVersion {
		bdb.Close()
		return res, fmt.Errorf("baseline schema v%d is not supported by this binary (supported v10–v%d)", baseVersion, SchemaVersion)
	}
	var baseCursor int64
	if err := bdb.QueryRow("SELECT cursor FROM _aipmc_sync_state WHERE id=1").Scan(&baseCursor); err != nil {
		bdb.Close()
		return res, fmt.Errorf("baseline sync state: %w", err)
	}
	baseCounts, baseTotal, cerr := BusinessCounts(bdb)
	bdb.Close()
	if cerr != nil {
		return res, cerr
	}
	res.BaselineCounts = baseCounts
	res.BaselineTotal = baseTotal

	cfg, err := LoadConfig(opts.ProjectRoot)
	if err != nil {
		return res, err
	}
	// Count local data (if the DB exists).
	var localCounts map[string]int
	localTotal := 0
	_, statErr := os.Stat(opts.DBPath)
	switch {
	case statErr == nil:
		ldb, err := sql.Open("sqlite", opts.DBPath+"?mode=ro")
		if err != nil {
			return res, err
		}
		var tables int
		if err := ldb.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table'").Scan(&tables); err != nil {
			ldb.Close()
			return res, fmt.Errorf("existing database unreadable: %w", err)
		}
		if tables > 0 {
			localCounts, localTotal, err = BusinessCounts(ldb)
			if err != nil {
				ldb.Close()
				return res, err
			}
		}
		ldb.Close()
	case !errors.Is(statErr, os.ErrNotExist):
		return res, statErr
	}
	res.LocalCounts = localCounts
	res.LocalTotal = localTotal
	res.LocalHadData = localTotal > 0
	rebind := isRebindScenario(cfg, st, opts.ProjectID, opts.ServerURL, statErr == nil)
	if res.LocalHadData && !opts.AllowDiscard {
		return res, &ConfirmError{Local: localCounts, Baseline: baseCounts, LocalTotal: localTotal, BaselineTotal: baseTotal, Rebind: rebind}
	}
	res.BaselineSeq = st.BaselineSeq
	res.BaselineEpoch = st.BaselineEpoch
	// Replacing an existing database runs under the maintenance protocol:
	// new-version entrypoints check the marker/lock before opening and back
	// off while we probe, archive and swap. Acquiring here (before any local
	// reopen below) keeps the whole replace window covered until config is
	// saved; the owner is allowed to reopen via pmdb.OpenPath during Bind.
	if statErr == nil {
		// Project-level sync ownership: aipmc daemon / serve worker hold
		// <root>/.pmai/sync/daemon.lock while a sync loop is running. Replacing
		// the DB while another process writes it is unsafe — require the owner
		// to stop first (Windows rename also fails with handles open).
		ownerLock, oerr := pmdb.AcquireProcessLock(filepath.Join(opts.ProjectRoot, ".pmai", "sync", "daemon.lock"))
		if oerr != nil {
			if errors.Is(oerr, pmdb.ErrLockHeld) {
				return res, fmt.Errorf("project sync worker/daemon is running for %s; stop it before bind", opts.ProjectRoot)
			}
			return res, fmt.Errorf("acquire project sync lock: %w", oerr)
		}
		defer ownerLock.Release()
		maint, merr := pmdb.BeginMaintenance(opts.DBPath, "sync bind replace")
		if merr != nil {
			return res, merr
		}
		defer maint.Release()
	}
	if rebind && !opts.HardDiscard {
		// Make sure the old DB is at the current schema before archiving so
		// the ATTACH-based preservation sees identical tables/columns.
		olddb, oerr := pmdb.OpenPath(opts.DBPath)
		if oerr != nil {
			return res, fmt.Errorf("upgrade old db before rebind: %w", oerr)
		}
		if cerr := olddb.Close(); cerr != nil {
			return res, cerr
		}
	}

	// Stage the verified baseline next to the destination first, then swap it
	// in. A failure while copying/validating never removes the existing DB.
	if err := os.MkdirAll(filepath.Dir(opts.DBPath), 0o700); err != nil {
		return res, err
	}
	if statErr == nil {
		if err := ensureDBIdleForReplace(opts.DBPath); err != nil {
			return res, err
		}
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	staging := opts.DBPath + ".bind-staging-" + stamp
	defer func() {
		// Never leave a staging file behind on failure.
		if _, err := os.Stat(staging); err == nil {
			_ = os.Remove(staging)
		}
	}()
	if err := copyFileSync(basePath, staging); err != nil {
		return res, err
	}
	db, err := sql.Open("sqlite", staging+"?_pragma=busy_timeout(15000)")
	if err != nil {
		return res, err
	}
	var ok string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		db.Close()
		return res, fmt.Errorf("restored baseline integrity_check failed")
	}
	var cur int64
	if err := db.QueryRow("SELECT cursor FROM _aipmc_sync_state WHERE id=1").Scan(&cur); err != nil {
		db.Close()
		return res, fmt.Errorf("restored sync state: %w", err)
	}
	if cur != st.BaselineSeq {
		db.Close()
		return res, fmt.Errorf("baseline cursor %d != server baseline_seq %d", cur, st.BaselineSeq)
	}
	// Keep capture off through OpenPath so an older downloaded baseline
	// is not queued as local history during upgrade. InitLocal enables it.
	if _, err := db.Exec("UPDATE _aipmc_sync_state SET enabled=0, remote=0, txn_id='' WHERE id=1"); err != nil {
		db.Close()
		return res, err
	}
	if err := db.Close(); err != nil {
		return res, err
	}

	// Swap the staged baseline into place (WAL-safe; archive by default).
	if opts.HardDiscard {
		// Remove stale WAL/SHM first so the new main DB never replays old pages.
		for _, p := range []string{opts.DBPath + "-wal", opts.DBPath + "-shm"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return res, err
			}
		}
		if err := os.Rename(staging, opts.DBPath); err != nil {
			// Windows cannot rename over an existing file.
			if rerr := os.Remove(opts.DBPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return res, err
			}
			if err := os.Rename(staging, opts.DBPath); err != nil {
				return res, err
			}
		}
	} else if statErr == nil {
		archived := opts.DBPath + ".discarded-" + stamp
		if err := os.Rename(opts.DBPath, archived); err != nil {
			return res, err
		}
		res.ArchivedTo = archived
		for _, suf := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(opts.DBPath + suf); err == nil {
				if err := os.Rename(opts.DBPath+suf, archived+suf); err != nil {
					// Best effort: put the main DB back so nothing is lost.
					_ = os.Rename(archived, opts.DBPath)
					return res, err
				}
			}
		}
		if err := os.Rename(staging, opts.DBPath); err != nil {
			// Restore the archived DB rather than leaving the destination empty.
			_ = os.Rename(archived, opts.DBPath)
			return res, err
		}
	} else {
		if err := os.Rename(staging, opts.DBPath); err != nil {
			return res, err
		}
	}

	if err := pmdb.SetProjectID(opts.ProjectRoot, opts.ProjectID); err != nil {
		return res, err
	}
	// The installed baseline may be an older schema and its local revisions
	// may predate newly registered tables (commits/commit_tasks). Upgrade and
	// rebuild local revisions from the final rows at the server baseline seq.
	updb, err := pmdb.OpenPath(opts.DBPath)
	if err != nil {
		return res, err
	}
	if _, err := pmdb.MigrateCommitCanonicalIDs(updb, opts.ProjectRoot); err != nil {
		updb.Close()
		return res, fmt.Errorf("bind migrate commit ids: %w", err)
	}
	if _, err := pmdb.MigrateLinkCanonicalIDs(updb); err != nil {
		updb.Close()
		return res, fmt.Errorf("bind migrate link ids: %w", err)
	}
	if err := InitLocal(updb, st.BaselineSeq); err != nil {
		updb.Close()
		return res, fmt.Errorf("bind init local revisions: %w", err)
	}
	if rebind && !opts.HardDiscard {
		sum, perr := applyRebindPreservation(updb, res.ArchivedTo, st.BaselineSeq)
		if perr != nil {
			updb.Close()
			return res, fmt.Errorf("rebind preserve local data (old db archived at %s): %w", res.ArchivedTo, perr)
		}
		res.Rebind = &sum
	}
	if err := updb.Close(); err != nil {
		return res, err
	}
	cfg, err = LoadConfig(opts.ProjectRoot)
	if err != nil {
		return res, err
	}
	cfg.ServerURL = opts.ServerURL
	cfg.ProjectID = opts.ProjectID
	cfg.DeviceID = opts.DeviceID
	cfg.BaselineSeq = st.BaselineSeq
	cfg.BaselineEpoch = st.BaselineEpoch
	cfg.Enabled = true
	cfg.PendingEnable = false
	cfg.PendingSnapshotID = ""
	if err := SaveConfig(opts.ProjectRoot, cfg); err != nil {
		return res, err
	}
	return res, nil
}

// ensureDBIdleForReplace refuses to replace a database that is in use.
func ensureDBIdleForReplace(dbPath string) error {
	if fi, err := os.Stat(dbPath + "-wal"); err == nil && fi.Size() > 0 {
		return fmt.Errorf("destination WAL is not empty (%d bytes) — another process may be using the database; stop AIPMC before binding", fi.Size())
	}
	d, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	defer d.Close()
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA locking_mode=EXCLUSIVE"); err != nil {
		return fmt.Errorf("destination database probe: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("destination database is in use (stop AIPMC before binding): %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		return err
	}
	return nil
}

func copyFileSync(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	_ = os.Chmod(dst, 0o600)
	return nil
}

const syncCredentialKey = "aipmc-sync"

// CredentialToken returns the sync bearer token from the aipmc credential
// store (entry "aipmc-sync"), if the store is unlocked. Populate it with
// `aipmc key set aipmc-sync <token>`.
func CredentialToken() string {
	cs := pmdb.GetCredentialStore()
	if cs == nil {
		return ""
	}
	return strings.TrimSpace(cs.Get(syncCredentialKey))
}

// ResolveToken returns the effective sync token: AIPMC_SYNC_TOKEN env →
// aipmc credential store ("aipmc-sync"). Plaintext tokens in sync.json are
// ignored (and stripped on save) — `aipmc sync token set` migrates them into
// the encrypted credential store.
func ResolveToken(cfg Config) string {
	if v := strings.TrimSpace(os.Getenv("AIPMC_SYNC_TOKEN")); v != "" {
		return v
	}
	return CredentialToken()
}

func sameServerURL(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}
