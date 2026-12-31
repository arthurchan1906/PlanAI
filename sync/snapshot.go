package sync

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	pmdb "aipmc/db"
)

const snapshotMetaTable = "_aipmc_snapshot_meta"

// SnapshotMeta mirrors the aipmc-server snapshot metadata JSON.
type SnapshotMeta struct {
	SnapshotID    string `json:"snapshot_id"`
	ProjectID     string `json:"project_id"`
	DeviceID      string `json:"device_id"`
	SchemaVersion int    `json:"schema_version"`
	CursorSeq     int64  `json:"cursor_seq"`
	PendingOutbox int64  `json:"pending_outbox_count"`
	CreatedAt     string `json:"created_at"`
	SHA256        string `json:"sha256"`
	SizeBytes     int64  `json:"size_bytes"`
}

// NewID returns a random identifier such as "snap_0123456789abcdef".
func NewID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// CreateSnapshot writes a consistent VACUUM INTO snapshot of dbPath to
// outPath, embeds _aipmc_snapshot_meta and returns its metadata (incl. sha256).
func CreateSnapshot(dbPath, outPath, projectID, deviceID string) (SnapshotMeta, error) {
	var meta SnapshotMeta
	if _, err := os.Stat(dbPath); err != nil {
		return meta, fmt.Errorf("source database: %w", err)
	}
	if _, err := os.Stat(outPath); err == nil {
		return meta, fmt.Errorf("snapshot output already exists: %s", outPath)
	}
	if err := pmdb.CheckNotInMaintenance(dbPath); err != nil {
		return meta, err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return meta, err
	}
	src, err := pmdb.OpenProjectSQL(dbPath, "?_pragma=busy_timeout(15000)")
	if err != nil {
		return meta, err
	}
	defer src.Close()
	if _, err := src.Exec("VACUUM INTO ?", outPath); err != nil {
		return meta, fmt.Errorf("vacuum into snapshot: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(outPath)
		}
	}()
	d, err := sql.Open("sqlite", outPath)
	if err != nil {
		return meta, err
	}
	var schemaVersion int
	verr := d.QueryRow("PRAGMA user_version").Scan(&schemaVersion)
	if verr != nil {
		d.Close()
		return meta, verr
	}
	var cursor, pending int64
	if ok, _ := syncTableExists(d, "_aipmc_sync_state"); ok {
		_ = d.QueryRow("SELECT COALESCE(MAX(cursor), 0) FROM _aipmc_sync_state").Scan(&cursor)
	}
	if ok, _ := syncTableExists(d, "_aipmc_sync_outbox"); ok {
		_ = d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&pending)
	}
	// The uploaded snapshot is the shared baseline: strip device-local /
	// non-synced data (keep schema) before computing the digest. The live
	// database is untouched; this only edits the VACUUMed copy.
	if err := scrubSnapshotDB(d); err != nil {
		d.Close()
		return meta, err
	}
	snapshotID := NewID("snap")
	createdAt := time.Now().UTC().Format(time.RFC3339)
	if _, err := d.Exec("CREATE TABLE IF NOT EXISTS " + snapshotMetaTable + " (key TEXT PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		d.Close()
		return meta, err
	}
	if _, err := d.Exec("DELETE FROM " + snapshotMetaTable); err != nil {
		d.Close()
		return meta, err
	}
	pairs := [][2]string{
		{"snapshot_id", snapshotID},
		{"project_id", projectID},
		{"device_id", deviceID},
		{"schema_version", strconv.Itoa(schemaVersion)},
		{"cursor_seq", strconv.FormatInt(cursor, 10)},
		{"pending_outbox_count", strconv.FormatInt(pending, 10)},
		{"created_at", createdAt},
	}
	for _, kv := range pairs {
		if _, err := d.Exec("INSERT INTO "+snapshotMetaTable+" (key, value) VALUES (?, ?)", kv[0], kv[1]); err != nil {
			d.Close()
			return meta, err
		}
	}
	if err := d.Close(); err != nil {
		return meta, err
	}
	if err := os.Chmod(outPath, 0o600); err != nil {
		return meta, err
	}
	sum, size, err := fileDigest(outPath)
	if err != nil {
		return meta, err
	}
	cleanup = false
	return SnapshotMeta{
		SnapshotID:    snapshotID,
		ProjectID:     projectID,
		DeviceID:      deviceID,
		SchemaVersion: schemaVersion,
		CursorSeq:     cursor,
		PendingOutbox: pending,
		CreatedAt:     createdAt,
		SHA256:        sum,
		SizeBytes:     size,
	}, nil
}

func syncTableExists(d *sql.DB, name string) (bool, error) {
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// PreviewCounts counts the shared rows visible at preview time. Read all
// tables in one transaction so related commits and tasks agree.
func PreviewCounts(db *sql.DB) (map[string]int, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := make(map[string]int, len(syncedTables))
	for _, spec := range syncedTables {
		q := "SELECT COUNT(*) FROM " + quoteIdent(spec.name)
		if spec.where != "" {
			q += " WHERE " + spec.where
		}
		var n int
		if err := tx.QueryRow(q).Scan(&n); err != nil {
			return nil, fmt.Errorf("count %s: %w", spec.name, err)
		}
		out[spec.name] = n
	}
	return out, nil
}

// businessTables are the user-facing tables counted when deciding whether a
// local database holds data that `sync bind` would discard. Internal tables
// (_aipmc_*, FTS shadow tables, *_search_pending) are excluded.
var businessTables = []string{
	"canon", "canon_items", "visions", "roadmap", "plans", "tasks", "principles",
	"decisions", "ideas", "idea_comments", "links", "doc_records", "daily_notes",
	"commits", "commit_tasks", "bugs", "task_notes", "threads", "thread_items", "events",
	"verification_log", "shared_session_summaries", "agent_profiles", "agent_status", "audit_log",
	"graph_edges", "inject_log", "session_summaries", "vectors", "discussion_log",
}

// BusinessCounts returns non-zero row counts for every user-facing table
// present in db, plus "total" (sum of those). Unlike PreviewCounts it covers
// all business tables, so a local DB with only local session summaries still
// counts as "has data" for bind confirmation.
func BusinessCounts(db *sql.DB) (map[string]int, int, error) {
	exists := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, 0, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, 0, err
		}
		exists[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	out := map[string]int{}
	total := 0
	for _, t := range businessTables {
		if !exists[t] {
			continue
		}
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(t)).Scan(&n); err != nil {
			return nil, 0, fmt.Errorf("count %s: %w", t, err)
		}
		if n > 0 {
			out[t] = n
		}
		total += n
	}
	out["total"] = total
	return out, total, nil
}

// ValidateServerURL rejects empty/malformed URLs and prevents a remote sync
// endpoint from silently using plaintext HTTP or carrying URL userinfo.
// Loopback HTTP remains allowed for local development and tests.
func ValidateServerURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("server URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" {
		return fmt.Errorf("server URL must be an absolute http(s) URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("server URL must not contain credentials")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("server URL must start with http:// or https://")
	}
	if scheme == "http" && !pmdb.IsLoopbackURL(raw) {
		return fmt.Errorf("remote server URL must use https://; http:// is only allowed for a loopback development server")
	}
	return nil
}
