package db

import (
	"errors"
	"os"
	"path/filepath"
)

// ProcessLock is a cross-process exclusive OS lock on an arbitrary file path
// (flock on Unix, LockFileEx on Windows). AcquireProcessLock fails fast with
// ErrLockHeld when another process holds it; the kernel releases it on crash.
type ProcessLock struct {
	path string
	lock *registryLock
}

// AcquireProcessLock takes a non-blocking exclusive lock on path.
func AcquireProcessLock(path string) (*ProcessLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	l, err := acquireRegistryLockNonBlocking(path)
	if err != nil {
		if errors.Is(err, ErrLockHeld) {
			return nil, ErrLockHeld
		}
		return nil, err
	}
	return &ProcessLock{path: path, lock: l}, nil
}

// Release releases the lock. Safe to call more than once.
func (p *ProcessLock) Release() {
	if p == nil || p.lock == nil {
		return
	}
	p.lock.release()
	p.lock = nil
}

// Path returns the lock file path.
func (p *ProcessLock) Path() string { return p.path }
