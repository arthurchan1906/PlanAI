package api

import "aipmc/app"

// Deps holds shared application services for HTTP handlers.
type Deps struct {
	App         *app.App
	ProjectPath string // project root the web server is serving (agent launch cwd)
	// SyncStop / SyncStart let the sync API stop the background sync worker
	// (and wait for its DB handle to close) before `sync bind` replaces the
	// database file, then restart it against the new database. Optional: nil
	// in contexts that don't run a worker (tests, CLI).
	SyncStop  func()
	SyncStart func()
}
