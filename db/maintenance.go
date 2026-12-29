package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrLockHeld is returned by non-blocking file lock acquisition when another
// process (or another open file description) already holds the lock.
var ErrLockHeld = errors.New("lock held by another process")

const maintenanceMarkerSuffix = ".maintenance"
const maintenanceLockSuffix = ".maintenance.lock"

// MaintenanceInfo is persisted in the <db>.maintenance marker while a
// maintenance operation (bind/rebind replace, restore, rebase) holds the
// exclusive maintenance lock.
type MaintenanceInfo struct {
	PID       int    `json:"pid"`
	Reason    string `json:"reason,omitempty"`
	StartedAt string `json:"started_at"`
}

// MaintenanceError reports that the database is under maintenance. Callers
// should abort and ask the user to retry after maintenance finishes; new
// connections must not open the database while maintenance is active.
type MaintenanceError struct {
	DBPath string
	Info   *MaintenanceInfo
}

func (e *MaintenanceError) Error() string {
	if e.Info != nil && e.Info.PID != 0 {
		return fmt.Sprintf("database %s is under maintenance (pid %d, since %s, reason %q); retry after maintenance finishes",
			e.DBPath, e.Info.PID, e.Info.StartedAt, e.Info.Reason)
	}
	return fmt.Sprintf("database %s is under maintenance; retry after maintenance finishes", e.DBPath)
}

// MaintenanceMarkerPath returns the marker file path next to dbPath.
func MaintenanceMarkerPath(dbPath string) string {
	return dbPath + maintenanceMarkerSuffix
}

// MaintenanceLockPath returns the OS-level lock file path next to dbPath.
func MaintenanceLockPath(dbPath string) string {
	return dbPath + maintenanceLockSuffix
}

// ownedMaintenance tracks database paths for which this process currently
// holds the maintenance lock. The maintenance owner itself is allowed to open
// the database during the operation (e.g. Bind upgrading/reopening the newly
// installed baseline).
var (
	ownedMaintenanceMu sync.Mutex
	ownedMaintenance   = map[string]int{}
)

func maintenanceOwnedByThisProcess(dbPath string) bool {
	ownedMaintenanceMu.Lock()
	defer ownedMaintenanceMu.Unlock()
	return ownedMaintenance[dbPath] > 0
}

func markMaintenanceOwned(dbPath string) {
	ownedMaintenanceMu.Lock()
	ownedMaintenance[dbPath]++
	ownedMaintenanceMu.Unlock()
}

func unmarkMaintenanceOwned(dbPath string) {
	ownedMaintenanceMu.Lock()
	if ownedMaintenance[dbPath] <= 1 {
		delete(ownedMaintenance, dbPath)
	} else {
		ownedMaintenance[dbPath]--
	}
	ownedMaintenanceMu.Unlock()
}

func readMaintenanceInfo(marker string) *MaintenanceInfo {
	data, err := os.ReadFile(marker)
	if err != nil {
		return nil
	}
	var info MaintenanceInfo
	if json.Unmarshal(data, &info) != nil {
		return nil
	}
	return &info
}

// CheckNotInMaintenance returns a *MaintenanceError when dbPath is currently
// being replaced by another process. A marker left behind by a crashed process
// is detected by probing the OS lock (released automatically on crash) and is
// cleaned up here. The common path is a single os.Stat.
func CheckNotInMaintenance(dbPath string) error {
	if dbPath == "" || dbPath == ":memory:" {
		return nil
	}
	if maintenanceOwnedByThisProcess(dbPath) {
		return nil
	}
	marker := MaintenanceMarkerPath(dbPath)
	if _, err := os.Stat(marker); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lock, err := acquireRegistryLockNonBlocking(MaintenanceLockPath(dbPath))
	if errors.Is(err, ErrLockHeld) {
		// Marker exists and the lock is held: a real maintenance operation.
		return &MaintenanceError{DBPath: dbPath, Info: readMaintenanceInfo(marker)}
	}
	if err != nil {
		// Cannot prove the lock is free: fail closed rather than let a new
		// connection race a possible database replacement.
		return &MaintenanceError{DBPath: dbPath, Info: readMaintenanceInfo(marker)}
	}
	// Marker exists but nobody holds the lock: stale marker from a crashed
	// process. Remove it while holding the lock (BeginMaintenance takes the
	// same lock before writing the marker).
	_ = os.Remove(marker)
	lock.release()
	return nil
}

// MaintenanceLock is an active maintenance operation on a database path. It
// holds the OS-level exclusive lock and the <db>.maintenance marker until
// Release is called. OS locks are released automatically if the process
// crashes; the stale marker is cleaned by the next CheckNotInMaintenance.
type MaintenanceLock struct {
	dbPath   string
	lock     *registryLock
	released bool
}

// BeginMaintenance acquires the exclusive maintenance lock for dbPath and
// writes the maintenance marker. It fails fast when another process already
// holds maintenance (no waiting).
func BeginMaintenance(dbPath, reason string) (*MaintenanceLock, error) {
	if dbPath == "" || dbPath == ":memory:" {
		return nil, errors.New("invalid database path for maintenance")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireRegistryLockNonBlocking(MaintenanceLockPath(dbPath))
	if errors.Is(err, ErrLockHeld) {
		marker := MaintenanceMarkerPath(dbPath)
		return nil, &MaintenanceError{DBPath: dbPath, Info: readMaintenanceInfo(marker)}
	}
	if err != nil {
		return nil, fmt.Errorf("acquire maintenance lock: %w", err)
	}
	info := MaintenanceInfo{
		PID:       os.Getpid(),
		Reason:    reason,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	data, _ := json.Marshal(info)
	marker := MaintenanceMarkerPath(dbPath)
	tmp := fmt.Sprintf("%s.tmp-%d", marker, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		lock.release()
		return nil, fmt.Errorf("write maintenance marker: %w", err)
	}
	if err := os.Rename(tmp, marker); err != nil {
		_ = os.Remove(tmp)
		lock.release()
		return nil, fmt.Errorf("install maintenance marker: %w", err)
	}
	// Evict any in-process cached Shared connection so future opens go through
	// the maintenance check and existing pool is closed before replacement.
	invalidateSharedPath(dbPath)
	markMaintenanceOwned(dbPath)
	return &MaintenanceLock{dbPath: dbPath, lock: lock}, nil
}

// Release removes the marker and releases the OS lock. Safe to call twice.
func (m *MaintenanceLock) Release() error {
	if m == nil || m.released {
		return nil
	}
	m.released = true
	var firstErr error
	if err := os.Remove(MaintenanceMarkerPath(m.dbPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		firstErr = err
	}
	unmarkMaintenanceOwned(m.dbPath)
	m.lock.release()
	return firstErr
}
