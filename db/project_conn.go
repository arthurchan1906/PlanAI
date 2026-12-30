package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

const projectOptions = "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(15000)&_pragma=synchronous(NORMAL)"

// sqliteFileURI builds a SQLite file: URI for a filesystem path so URI query
// parameters such as mode=ro are honored by modernc (which ignores them for
// plain path DSNs and opens READWRITE|CREATE). The path is made absolute
// first because a file: URI with a relative path resolves against / rather
// than the process cwd, and EscapedPath percent-encodes spaces, ?, #, % and
// non-ASCII bytes.
func sqliteFileURI(path string) string {
	if path == ":memory:" || strings.HasPrefix(path, "file:") {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + (&url.URL{Path: p}).EscapedPath()
}

func optionsReadOnly(options string) bool {
	q := strings.TrimPrefix(options, "?")
	if q == "" {
		return false
	}
	vals, err := url.ParseQuery(q)
	if err != nil {
		return false
	}
	mode := strings.ToLower(vals.Get("mode"))
	return mode == "ro" || mode == "readonly" || vals.Get("immutable") == "1"
}

// OpenProjectSQL preserves custom SQLite options for callers that skip schema
// migration. Each physical connection participates in maintenance, including
// connections opened lazily or still checked out after sql.DB.Close.
//
// Read-only options (mode=ro / immutable=1) are honored: the DSN is converted
// to a file: URI, a missing database file is rejected instead of created, the
// connector enforces PRAGMA query_only, and no maintenance lock file is
// created next to the database (so read-only directories still work; the
// maintenance marker is still checked on every connect).
func OpenProjectSQL(path, options string) (*sql.DB, error) {
	isURI := strings.HasPrefix(path, "file:")
	if path != ":memory:" && !isURI {
		// Resolve relative paths once so maintenance checks, SQLite DSN and
		// lazily-opened connections all refer to the same absolute file even
		// if the process changes cwd later.
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	if err := CheckNotInMaintenance(path); err != nil {
		return nil, err
	}
	readOnly := optionsReadOnly(options)
	dsn := path + options
	if path != ":memory:" && !isURI {
		dsn = sqliteFileURI(path) + options
	}
	if readOnly && path != ":memory:" && !isURI {
		if _, err := os.Stat(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("PMAI database not found: %s", path)
			}
			return nil, err
		}
	}
	return sql.OpenDB(&projectConnector{path: path, dsn: dsn, readOnly: readOnly}), nil
}

// ReadOnlySQLiteDSN returns a file: URI DSN for path with mode=ro plus the
// given extra query string (e.g. "_pragma=busy_timeout(5000)"). Use it for
// raw sql.Open("sqlite", ...) read-only connections; plain path DSNs ignore
// mode=ro under modernc.
func ReadOnlySQLiteDSN(path, extraQuery string) string {
	q := "mode=ro"
	extra := strings.TrimPrefix(extraQuery, "?")
	if extra != "" {
		q += "&" + extra
	}
	return sqliteFileURI(path) + "?" + q
}

type projectConnector struct {
	path, dsn string
	readOnly  bool
	owner     *MaintenanceLock
}

func (c *projectConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c *projectConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := c.acquire()
	if err != nil {
		return nil, err
	}
	raw, err := c.Driver().Open(c.dsn)
	if err != nil {
		release()
		return nil, err
	}
	conn, ok := raw.(sqliteConn)
	if !ok {
		raw.Close()
		release()
		return nil, fmt.Errorf("unexpected SQLite driver %T", raw)
	}
	if c.readOnly {
		// Belt-and-suspenders: mode=ro already blocks writes at the SQLite
		// layer; query_only guarantees no statement can mutate the database
		// even if a DSN option was dropped.
		if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON", nil); err != nil {
			conn.Close()
			release()
			return nil, err
		}
	}
	return &projectConn{sqliteConn: conn, release: release}, nil
}

func (c *projectConnector) acquire() (func(), error) {
	if m := c.owner; m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.released {
			return nil, errors.New("maintenance lock already released")
		}
		m.active++
		return func() { m.mu.Lock(); m.active--; m.mu.Unlock() }, nil
	}
	if c.readOnly {
		// Read-only connections must not create the shared maintenance lock
		// file next to the database (read-only mounts/directories). They still
		// fail closed when a maintenance marker is active.
		if err := CheckNotInMaintenance(c.path); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	path, err := filepath.EvalSymlinks(c.path)
	if errors.Is(err, os.ErrNotExist) {
		path = c.path
	} else if err != nil {
		return nil, err
	}
	lock, err := tryFileLock(MaintenanceLockPath(path), false)
	if errors.Is(err, ErrLockHeld) {
		return nil, &MaintenanceError{DBPath: path, Info: readMaintenanceInfo(MaintenanceMarkerPath(path))}
	}
	if err != nil {
		return nil, err
	}
	return lock.release, nil
}

// Keep the context-aware interfaces used by database/sql for cancellation,
// transactions and multi-statement SQLite execution.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
}

type projectConn struct {
	sqliteConn
	release func()
}

func (c *projectConn) Close() error {
	defer c.release()
	return c.sqliteConn.Close()
}
