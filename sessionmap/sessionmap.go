// Package sessionmap maintains a persistent session_id -> project mapping
// written by agent hooks and read by the proxy/daemon. Session ID is used for
// attribution only, never for authentication.
package sessionmap

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	pmdb "aipmc/db"
)

// Entry is one session attribution record.
type Entry struct {
	SessionID   string `json:"session_id"`
	Agent       string `json:"agent,omitempty"`
	ProjectRoot string `json:"project_root"`
	CWD         string `json:"cwd,omitempty"`
	UpdatedAt   string `json:"updated_at"`
}

// TTL is how long an unrenewed session mapping stays valid.
const TTL = 24 * time.Hour

// mapLockTimeout bounds how long Record/Delete wait for a concurrent hook to
// finish its read-modify-write. Hook processes run concurrently (multiple
// agents/tools), so the non-blocking lock must not drop mappings on the first
// ErrLockHeld; the lock is held only for a tiny JSON rewrite.
const (
	mapLockTimeout   = 2 * time.Second
	mapLockRetryStep = 10 * time.Millisecond
)

// acquireMapLock retries the process lock with a short bounded wait so
// concurrent hook processes do not silently lose session mappings.
func acquireMapLock(lockPath string) (*pmdb.ProcessLock, error) {
	deadline := time.Now().Add(mapLockTimeout)
	for {
		lock, err := pmdb.AcquireProcessLock(lockPath)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, pmdb.ErrLockHeld) || !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(mapLockRetryStep)
	}
}

func mapPaths() (mapPath, lockPath string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	dir := filepath.Join(home, ".aipmc")
	mapPath = filepath.Join(dir, "session_map.json")
	lockPath = mapPath + ".lock"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	return mapPath, lockPath, nil
}

// ProjectRootForDir walks up from dir looking for a .pmai directory.
func ProjectRootForDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		if cwd, err := os.Getwd(); err == nil {
			dir = cwd
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for cur := abs; ; {
		if fi, err := os.Stat(filepath.Join(cur, ".pmai")); err == nil && fi.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func readAllUnlocked() map[string]Entry {
	mapPath, _, err := mapPaths()
	if err != nil {
		return map[string]Entry{}
	}
	raw, err := os.ReadFile(mapPath)
	if err != nil {
		return map[string]Entry{}
	}
	var m map[string]Entry
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]Entry{}
	}
	return m
}

func prune(m map[string]Entry, now time.Time) {
	for sid, e := range m {
		ts, err := time.Parse(time.RFC3339, e.UpdatedAt)
		if err != nil || now.Sub(ts) > TTL {
			delete(m, sid)
		}
	}
}

// Record upserts session attribution (called by hooks; TTL is refreshed).
func Record(sessionID, agent, projectRoot, cwd string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || sessionID == "unknown" {
		return nil
	}
	if strings.TrimSpace(projectRoot) == "" {
		projectRoot = ProjectRootForDir(cwd)
	}
	if strings.TrimSpace(projectRoot) == "" {
		return nil
	}
	_, lockPath, err := mapPaths()
	if err != nil {
		return err
	}
	lock, err := acquireMapLock(lockPath)
	if err != nil {
		return err
	}
	defer lock.Release()
	m := readAllUnlocked()
	now := time.Now().UTC()
	prune(m, now)
	m[sessionID] = Entry{
		SessionID:   sessionID,
		Agent:       agent,
		ProjectRoot: projectRoot,
		CWD:         cwd,
		UpdatedAt:   now.Format(time.RFC3339),
	}
	mapPath, _, err := mapPaths()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := mapPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, mapPath)
}

// Lookup returns a valid (non-expired) session mapping.
func Lookup(sessionID string) (Entry, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return Entry{}, false
	}
	m := readAllUnlocked()
	e, ok := m[sessionID]
	if !ok {
		return Entry{}, false
	}
	ts, err := time.Parse(time.RFC3339, e.UpdatedAt)
	if err != nil || time.Since(ts) > TTL {
		return Entry{}, false
	}
	return e, true
}

// Delete removes a session mapping (e.g., Stop/TTL cleanup).
func Delete(sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	_, lockPath, err := mapPaths()
	if err != nil {
		return err
	}
	lock, err := acquireMapLock(lockPath)
	if err != nil {
		return err
	}
	defer lock.Release()
	m := readAllUnlocked()
	if _, ok := m[sessionID]; !ok {
		return nil
	}
	delete(m, sessionID)
	mapPath, _, err := mapPaths()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := mapPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, mapPath)
}
