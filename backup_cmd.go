package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
	"aipmc/u"

	"golang.org/x/term"
)

// backupCommand implements the encrypted full-backup maintenance channel:
//
//	aipmc backup create|list|restore|delete
//
// The backup is a complete database snapshot (including device-local tables
// that never enter shared sync), encrypted locally before upload. The server
// stores only ciphertext + non-sensitive metadata under an independent
// directory/endpoint guarded by the backup.manage action; the recovery
// passphrase never leaves this device.
func backupCommand(args []string) int {
	if len(args) == 0 {
		backupUsage()
		return 1
	}
	if profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE")); profile != "" {
		unlockCredentialsFromEnv(profile)
	} else {
		unlockCredentialsFromEnv("default")
	}
	switch args[0] {
	case "create":
		return backupCreateCommand(args[1:])
	case "list":
		return backupListCommand(args[1:])
	case "restore":
		return backupRestoreCommand(args[1:])
	case "delete":
		return backupDeleteCommand(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "backup: unknown subcommand %q\n", args[0])
		backupUsage()
		return 1
	}
}

func backupUsage() {
	fmt.Fprintln(os.Stderr, `Usage:
  aipmc backup create  [--server URL] [--project-id ID] [--token TOKEN] [--db PATH] [--passphrase-file FILE]
  aipmc backup list    [--server URL] [--project-id ID] [--token TOKEN]
  aipmc backup restore --backup-id ID --to PATH [--force] [--server URL] [--project-id ID] [--token TOKEN] [--passphrase-file FILE]
  aipmc backup delete  --backup-id ID --yes [--server URL] [--project-id ID] [--token TOKEN]

The backup.manage action is required (the default sync device token only has
sync.exchange). Create a dedicated maintenance device with:
  aipmc-server device add --name backup-client --projects <project_id> --actions backup.manage
and pass its token via --token or the encrypted credential store:
  aipmc key set aipmc-backup <token>
(The dedicated backup key is kept separate from the sync token.)`)
}

type backupCommon struct {
	serverURL string
	token     string
	projectID string
	dbPath    string
	root      string
	cfg       syncpkg.Config
}

func resolveBackupCommon(serverURL, token, projectID, dbPath string) (backupCommon, error) {
	var c backupCommon
	if strings.TrimSpace(dbPath) == "" {
		p, err := pmdb.FindPath()
		if err != nil {
			return c, err
		}
		dbPath = p
	}
	c.dbPath = dbPath
	c.root = pmdb.ProjectRoot(dbPath)
	cfg, _ := syncpkg.LoadConfig(c.root)
	c.cfg = cfg
	c.serverURL = strings.TrimSpace(serverURL)
	if c.serverURL == "" {
		c.serverURL = cfg.ServerURL
	}
	c.projectID = strings.TrimSpace(projectID)
	if c.projectID == "" {
		c.projectID = cfg.ProjectID
	}
	c.token = strings.TrimSpace(token)
	var unlockErr error
	if c.token == "" {
		profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
		if profile == "" {
			profile = "default"
		}
		unlockErr = unlockCredentialsInteractive(profile)
		if unlockErr == nil {
			c.token = strings.TrimSpace(syncpkg.ResolveBackupToken(cfg))
		}
	}
	if err := syncpkg.ValidateServerURL(c.serverURL); err != nil {
		return c, fmt.Errorf("--server is required (or configure .pmai/sync.json): %w", err)
	}
	if c.projectID == "" {
		return c, errors.New("--project-id is required (or run sync enable/bind first)")
	}
	if c.token == "" {
		if unlockErr != nil {
			return c, unlockErr
		}
		profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
		if profile == "" {
			profile = "default"
		}
		if pmdb.CredentialsExistForProfile(profile) && pmdb.GetCredentialStore() == nil {
			return c, fmt.Errorf("credential store profile %q is locked: set AIPMC_MASTER_PASSWORD or run in an interactive terminal (or pass --token)", profile)
		}
		return c, errors.New("--token is required (or store a backup.manage device token with `aipmc key set aipmc-backup <token>`)")
	}
	return c, nil
}

func (c backupCommon) client() *syncpkg.Client {
	cl := syncpkg.NewClient(c.serverURL, c.token)
	if c.cfg.ServerID != "" || c.cfg.InstanceGeneration > 0 {
		cl.SetExpectedInstance(c.cfg.ServerID, c.cfg.InstanceGeneration)
	}
	return cl
}

func backupErrorText(err error) string {
	if err == nil {
		return ""
	}
	var ae *syncpkg.APIError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusForbidden {
		return err.Error() + "（需要备份维护权限 backup.manage：请用 `aipmc-server device add --name backup-client --projects <project_id> --actions backup.manage` 创建专用设备令牌，并通过 --token 或 `aipmc key set aipmc-backup <token>` 提供）"
	}
	return err.Error()
}

func backupFail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "backup: "+format+"\n", args...)
	return 1
}

func readBackupPassphrase(file string, confirm, creating bool) (string, error) {
	if strings.TrimSpace(file) != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read passphrase file: %w", err)
		}
		p := strings.TrimRight(string(b), "\r\n")
		if p == "" {
			return "", errors.New("passphrase file is empty")
		}
		if creating && len([]rune(p)) < 8 {
			return "", errors.New("recovery passphrase must be at least 8 characters")
		}
		return p, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", errors.New("recovery passphrase required: pass --passphrase-file FILE or run in an interactive terminal")
	}
	if creating {
		fmt.Fprint(os.Stderr, "Set recovery passphrase (at least 8 characters): ")
	} else {
		fmt.Fprint(os.Stderr, "Recovery passphrase: ")
	}
	pw, err := pmdb.PromptPassword()
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("read passphrase: %w", err)
	}
	p := string(pw)
	if creating {
		if len([]rune(p)) < 8 {
			return "", errors.New("recovery passphrase must be at least 8 characters")
		}
		if confirm {
			fmt.Fprint(os.Stderr, "Confirm recovery passphrase: ")
			pw2, err2 := pmdb.PromptPassword()
			fmt.Fprintln(os.Stderr)
			if err2 != nil {
				return "", fmt.Errorf("read passphrase confirmation: %w", err2)
			}
			if string(pw2) != p {
				return "", errors.New("recovery passphrases do not match")
			}
		}
	}
	if p == "" {
		return "", errors.New("recovery passphrase is required")
	}
	return p, nil
}

func backupCreateCommand(args []string) int {
	fs := flag.NewFlagSet("backup create", flag.ContinueOnError)
	serverURL := fs.String("server", "", "aipmc-server base URL")
	token := fs.String("token", "", "backup-capable bearer token (backup.manage)")
	projectID := fs.String("project-id", "", "project ID")
	dbPath := fs.String("db", "", "source database path (default: current project)")
	passFile := fs.String("passphrase-file", "", "read recovery passphrase from file instead of prompting")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 0 {
		backupUsage()
		return 1
	}
	common, err := resolveBackupCommon(*serverURL, *token, *projectID, *dbPath)
	if err != nil {
		return backupFail("%v", err)
	}
	if fi, serr := os.Stat(common.dbPath); serr != nil || fi.IsDir() {
		if serr == nil {
			serr = errors.New("is a directory")
		}
		return backupFail("source database %s: %v", common.dbPath, serr)
	}
	pass, err := readBackupPassphrase(*passFile, true, true)
	if err != nil {
		return backupFail("%v", err)
	}
	tmpDir, err := os.MkdirTemp("", "aipmc-backup-*")
	if err != nil {
		return backupFail("create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)
	snapPath := filepath.Join(tmpDir, "full.db")
	schemaVersion, err := syncpkg.CreateFullBackupSnapshot(common.dbPath, snapPath)
	if err != nil {
		return backupFail("snapshot: %v", err)
	}
	encPath := filepath.Join(tmpDir, "backup.aipmbk")
	size, sum, err := syncpkg.EncryptBackupFile(snapPath, encPath, pass)
	_ = os.Remove(snapPath)
	if err != nil {
		return backupFail("encrypt: %v", err)
	}
	devID, _ := syncpkg.ResolveDeviceID("")
	meta := syncpkg.BackupMeta{
		Format: syncpkg.BackupFormat, ProjectID: common.projectID, SchemaVersion: schemaVersion,
		DeviceID: devID, AppVersion: u.BuildVersion, CreatedAt: time.Now().UTC().Format(time.RFC3339),
		SizeBytes: size, SHA256: sum,
	}
	rec, err := common.client().UploadBackup(context.Background(), common.projectID, meta, encPath)
	if err != nil {
		return backupFail("upload: %s", backupErrorText(err))
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintln(os.Stderr, "✓ 已上传加密完整备份；恢复时必须提供创建时输入的恢复口令（服务器不保存口令）。")
	return 0
}

func backupListCommand(args []string) int {
	fs := flag.NewFlagSet("backup list", flag.ContinueOnError)
	serverURL := fs.String("server", "", "aipmc-server base URL")
	token := fs.String("token", "", "backup-capable bearer token (backup.manage)")
	projectID := fs.String("project-id", "", "project ID")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 0 {
		backupUsage()
		return 1
	}
	common, err := resolveBackupCommon(*serverURL, *token, *projectID, "")
	if err != nil {
		return backupFail("%v", err)
	}
	recs, err := common.client().ListBackups(context.Background(), common.projectID)
	if err != nil {
		return backupFail("list: %s", backupErrorText(err))
	}
	if recs == nil {
		recs = []syncpkg.BackupRecord{}
	}
	b, _ := json.MarshalIndent(map[string]any{"project_id": common.projectID, "backups": recs}, "", "  ")
	fmt.Println(string(b))
	return 0
}

func backupRestoreCommand(args []string) int {
	fs := flag.NewFlagSet("backup restore", flag.ContinueOnError)
	backupID := fs.String("backup-id", "", "backup ID to restore")
	to := fs.String("to", "", "destination database file, or an existing directory (writes <dir>/pmai.db)")
	force := fs.Bool("force", false, "archive and replace an existing destination database")
	serverURL := fs.String("server", "", "aipmc-server base URL")
	token := fs.String("token", "", "backup-capable bearer token (backup.manage)")
	projectID := fs.String("project-id", "", "project ID")
	passFile := fs.String("passphrase-file", "", "read recovery passphrase from file instead of prompting")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 0 {
		backupUsage()
		return 1
	}
	if strings.TrimSpace(*backupID) == "" || strings.TrimSpace(*to) == "" {
		return backupFail("--backup-id and --to are required")
	}
	common, err := resolveBackupCommon(*serverURL, *token, *projectID, "")
	if err != nil {
		return backupFail("%v", err)
	}
	pass, err := readBackupPassphrase(*passFile, false, false)
	if err != nil {
		return backupFail("%v", err)
	}
	tmpDir, err := os.MkdirTemp("", "aipmc-restore-*")
	if err != nil {
		return backupFail("create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)
	encPath := filepath.Join(tmpDir, "backup.aipmbk")
	sum, size, err := common.client().DownloadBackup(context.Background(), common.projectID, strings.TrimSpace(*backupID), encPath)
	if err != nil {
		return backupFail("download: %s", backupErrorText(err))
	}
	decPath := filepath.Join(tmpDir, "restored.db")
	if err := syncpkg.DecryptBackupFile(encPath, decPath, pass); err != nil {
		return backupFail("decrypt: %v", err)
	}
	schemaVersion, err := syncpkg.VerifyRestoredBackupDB(decPath)
	if err != nil {
		return backupFail("verify restored backup: %v", err)
	}
	dest := strings.TrimSpace(*to)
	if fi, serr := os.Stat(dest); serr == nil && fi.IsDir() {
		dest = filepath.Join(dest, "pmai.db")
	} else if strings.HasSuffix(dest, string(os.PathSeparator)) || strings.HasSuffix(dest, "/") {
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return backupFail("create destination dir: %v", err)
		}
		dest = filepath.Join(dest, "pmai.db")
	}
	if err := validateRestoreProjectBinding(dest, common.projectID); err != nil {
		return backupFail("%v", err)
	}
	guards, err := acquireRestoreGuards(dest)
	if err != nil {
		return backupFail("%v", err)
	}
	defer guards.Release()
	archived, err := installRestoredBackup(decPath, dest, *force)
	if err != nil {
		return backupFail("%v", err)
	}
	syncDetached := false
	if root := restoreProjectRoot(dest); root != "" {
		stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
		if err := detachRestoredProjectSync(root, dest, stamp); err != nil {
			return backupFail("%v", err)
		}
		// If the old sync.json was missing or unreadable, still leave a
		// minimal marker so the next bind preserves the restored database
		// instead of treating it as a first-time bind and discarding it.
		if _, statErr := os.Stat(syncpkg.RestoreMarkerPath(root)); os.IsNotExist(statErr) {
			if err := syncpkg.WriteRestoreMarker(root, syncpkg.Config{ProjectID: common.projectID}); err != nil {
				return backupFail("write restore marker: %v", err)
			}
		}
		syncDetached = true
	}
	out := map[string]any{
		"backup_id":         strings.TrimSpace(*backupID),
		"restored_to":       dest,
		"verified":          true,
		"schema_version":    schemaVersion,
		"size_bytes":        size,
		"ciphertext_sha256": sum,
	}
	if syncDetached {
		out["sync_binding"] = "detached — run an explicit sync bind before re-enabling sync"
	}
	if archived != "" {
		out["archived_previous"] = archived
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintln(os.Stderr, "✓ 备份已解密、校验并恢复到隔离目标；该文件不会自动参与 sync bind/bootstrap，替换当前库前请先停止 AIPMC 进程。")
	return 0
}

func backupDeleteCommand(args []string) int {
	fs := flag.NewFlagSet("backup delete", flag.ContinueOnError)
	backupID := fs.String("backup-id", "", "backup ID to delete")
	yes := fs.Bool("yes", false, "confirm deletion")
	serverURL := fs.String("server", "", "aipmc-server base URL")
	token := fs.String("token", "", "backup-capable bearer token (backup.manage)")
	projectID := fs.String("project-id", "", "project ID")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 0 || strings.TrimSpace(*backupID) == "" {
		return backupFail("--backup-id is required")
	}
	if !*yes {
		return backupFail("re-run with --yes to delete backup %s", *backupID)
	}
	common, err := resolveBackupCommon(*serverURL, *token, *projectID, "")
	if err != nil {
		return backupFail("%v", err)
	}
	if err := common.client().DeleteBackup(context.Background(), common.projectID, strings.TrimSpace(*backupID)); err != nil {
		return backupFail("delete: %s", backupErrorText(err))
	}
	fmt.Printf("deleted backup %s\n", strings.TrimSpace(*backupID))
	return 0
}

// restoreGuards holds the sync-owner locks and maintenance lock acquired while
// replacing an existing live database. Release order is maintenance first (so
// the marker disappears while process locks still exclude new workers), then
// the process locks.
type restoreGuards struct {
	maint *pmdb.MaintenanceLock
	locks []*pmdb.ProcessLock
}

func (g *restoreGuards) Release() {
	if g == nil {
		return
	}
	if g.maint != nil {
		_ = g.maint.Release()
		g.maint = nil
	}
	for i := len(g.locks) - 1; i >= 0; i-- {
		g.locks[i].Release()
	}
	g.locks = nil
}

// restoreProjectRoot returns the project root only when dest follows a known
// AIPMC layout and that root actually has a .pmai directory. Arbitrary --to
// paths (e.g. /tmp/restore.db) must never create lock files under unrelated
// directories.
func restoreProjectRoot(dest string) string {
	abs, err := filepath.Abs(dest)
	if err != nil {
		return ""
	}
	dir := filepath.Dir(abs)
	if filepath.Base(dir) != "data" {
		return ""
	}
	parent := filepath.Dir(dir)
	if filepath.Base(parent) == ".pmai" {
		root := filepath.Dir(parent)
		if st, err := os.Stat(filepath.Join(root, ".pmai")); err == nil && st.IsDir() {
			return root
		}
		return ""
	}
	// Env-mode layout: <root>/data/pmai.db with <root>/.pmai present.
	if st, err := os.Stat(filepath.Join(parent, ".pmai")); err == nil && st.IsDir() {
		return parent
	}
	return ""
}

// validateRestoreProjectBinding refuses to install a backup from project A
// into a live project root that is bound to project B. Arbitrary --to paths
// and unbound project roots remain allowed because they have no destination
// identity to contradict.
func validateRestoreProjectBinding(dest, backupProjectID string) error {
	root := restoreProjectRoot(dest)
	backupProjectID = strings.TrimSpace(backupProjectID)
	if root == "" || backupProjectID == "" {
		return nil
	}
	cfg, err := syncpkg.LoadConfig(root)
	if err != nil {
		return fmt.Errorf("read destination sync config: %w", err)
	}
	if cfg.ProjectID != "" && cfg.ProjectID != backupProjectID {
		return fmt.Errorf("backup belongs to project %q but destination %s is bound to %q; restore to a new path or explicitly rebind", backupProjectID, root, cfg.ProjectID)
	}
	return nil
}

// detachRestoredProjectSync forces a restored live project through an explicit
// rebind: capture is disabled in the restored database and the old sync.json
// is retained under a .before-restore-* name instead of being auto-activated.
func detachRestoredProjectSync(root, dest, stamp string) error {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(dest) == "" {
		return nil
	}
	db, err := sql.Open("sqlite", dest+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("open restored database for sync detach: %w", err)
	}
	var exists int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='_aipmc_sync_state'`).Scan(&exists); err != nil {
		db.Close()
		return fmt.Errorf("inspect restored sync state: %w", err)
	}
	if exists > 0 {
		if _, err := db.Exec(`UPDATE _aipmc_sync_state SET enabled=0, remote=0, cursor=0, txn_id='' WHERE id=1`); err != nil {
			db.Close()
			return fmt.Errorf("disable restored sync capture: %w", err)
		}
	}
	if err := db.Close(); err != nil {
		return err
	}

	cfgPath := syncpkg.ConfigPath(root)
	if _, err := os.Stat(cfgPath); err == nil {
		if cfg, lerr := syncpkg.LoadConfig(root); lerr == nil {
			if werr := syncpkg.WriteRestoreMarker(root, cfg); werr != nil {
				return fmt.Errorf("write restore marker: %w", werr)
			}
		}
		archived := cfgPath + ".before-restore-" + stamp
		if err := os.Rename(cfgPath, archived); err != nil {
			return fmt.Errorf("detach restored sync config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ensureRestoreTargetIdle refuses to replace a database another process has
// open or has left a live WAL for. Mirrors sync Bind's ensureDBIdleForReplace.
func ensureRestoreTargetIdle(dest string) error {
	if fi, err := os.Stat(dest + "-wal"); err == nil && fi.Size() > 0 {
		return fmt.Errorf("destination WAL is not empty (%d bytes) — another process may be using %s; stop AIPMC before restoring", fi.Size(), dest)
	}
	d, err := sql.Open("sqlite", dest+"?_pragma=busy_timeout(0)")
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
		return fmt.Errorf("destination database is in use (stop AIPMC before restoring): %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		return err
	}
	return nil
}

// acquireRestoreGuards acquires the maintenance lock (all destinations) plus
// the sync-owner daemon/enable locks (known AIPMC layouts). Existing target
// databases are additionally probed for active connections/WAL before the
// caller archives and replaces them.
func acquireRestoreGuards(dest string) (*restoreGuards, error) {
	fi, err := os.Stat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return &restoreGuards{}, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("destination %s is a directory", dest)
	}
	g := &restoreGuards{}
	cleanup := func(err error) (*restoreGuards, error) {
		g.Release()
		return nil, err
	}
	if root := restoreProjectRoot(dest); root != "" {
		for _, name := range []string{"daemon.lock", "enable.lock"} {
			l, lerr := pmdb.AcquireProcessLock(filepath.Join(root, ".pmai", "sync", name))
			if lerr != nil {
				if errors.Is(lerr, pmdb.ErrLockHeld) {
					return cleanup(fmt.Errorf("project sync worker/daemon is running for %s (held %s); stop AIPMC before restoring over %s", root, name, dest))
				}
				return cleanup(fmt.Errorf("acquire %s: %w", name, lerr))
			}
			g.locks = append(g.locks, l)
		}
	}
	m, merr := pmdb.BeginMaintenance(dest, "backup restore")
	if merr != nil {
		return cleanup(merr)
	}
	g.maint = m
	if ierr := ensureRestoreTargetIdle(dest); ierr != nil {
		return cleanup(ierr)
	}
	return g, nil
}

// installRestoredBackup places a verified decrypted DB at dest. Existing dest
// (and its -wal/-shm sidecars) are archived as dest+".before-restore-<ts>"
// when force is true; never removed before the new file is ready.
func installRestoredBackup(srcPath, dest string, force bool) (string, error) {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if fi, err := os.Stat(dest); err == nil {
		if fi.IsDir() {
			return "", fmt.Errorf("destination %s is a directory", dest)
		}
		if !force {
			return "", fmt.Errorf("destination %s already exists; pass --force to archive and replace it (or choose a new path)", dest)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".aipmc-restore-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	in, err := os.Open(srcPath)
	if err != nil {
		tmp.Close()
		return "", err
	}
	_, copyErr := io.Copy(tmp, in)
	_ = in.Close()
	if copyErr != nil {
		tmp.Close()
		return "", copyErr
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return "", err
	}
	archived := ""
	if _, err := os.Stat(dest); err == nil {
		stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
		archived = dest + ".before-restore-" + stamp
		type movedFile struct{ from, to string }
		var moved []movedFile
		move := func(from, to string) error {
			if _, serr := os.Stat(from); serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					return nil
				}
				return serr
			}
			if rerr := os.Rename(from, to); rerr != nil {
				return rerr
			}
			moved = append(moved, movedFile{from: from, to: to})
			return nil
		}
		restoreArchived := func() {
			for i := len(moved) - 1; i >= 0; i-- {
				_ = os.Rename(moved[i].to, moved[i].from)
			}
		}
		if err := move(dest, archived); err != nil {
			return "", fmt.Errorf("archive existing destination: %w", err)
		}
		for _, suf := range []string{"-wal", "-shm"} {
			if err := move(dest+suf, archived+suf); err != nil {
				restoreArchived()
				return "", fmt.Errorf("archive existing %s: %w", suf, err)
			}
		}
		if err := os.Rename(tmpPath, dest); err != nil {
			restoreArchived()
			return "", fmt.Errorf("install restored database: %w", err)
		}
		cleanup = false
		return archived, nil
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return "", fmt.Errorf("install restored database: %w", err)
	}
	cleanup = false
	return "", nil
}
