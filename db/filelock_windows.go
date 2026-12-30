//go:build windows

package db

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// registryLock wraps an OS-level exclusive lock on projects.json.lock via
// LockFileEx. Windows releases file locks automatically when the handle is
// closed/process exits.
type registryLock struct {
	f          *os.File
	overlapped windows.Overlapped
}

// acquireRegistryLockNonBlocking is the non-blocking variant: it returns
// ErrLockHeld instead of waiting when another process (or handle) holds the lock.
func acquireRegistryLockNonBlocking(path string) (*registryLock, error) {
	return tryFileLock(path, true)
}

func tryFileLock(path string, exclusive bool) (*registryLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	l := &registryLock{f: f}
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &l.overlapped); err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrLockHeld
		}
		return nil, err
	}
	return l, nil
}

func acquireRegistryLock(path string) (*registryLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	l := &registryLock{f: f}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &l.overlapped); err != nil {
		f.Close()
		return nil, err
	}
	return l, nil
}

func (l *registryLock) release() {
	if l == nil || l.f == nil {
		return
	}
	_ = windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, &l.overlapped)
	_ = l.f.Close()
}
