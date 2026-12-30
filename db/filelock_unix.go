//go:build !windows

package db

import (
	"os"
	"syscall"
)

// registryLock wraps an OS-level advisory lock on projects.json.lock. The
// kernel releases flock locks automatically when the process exits or crashes.
type registryLock struct {
	f *os.File
}

func acquireRegistryLock(path string) (*registryLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return &registryLock{f: f}, nil
}

// acquireRegistryLockNonBlocking is the non-blocking variant: it returns
// ErrLockHeld instead of waiting when another process (or another open file
// description) holds the lock.
func acquireRegistryLockNonBlocking(path string) (*registryLock, error) {
	return tryFileLock(path, true)
}

func tryFileLock(path string, exclusive bool) (*registryLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, ErrLockHeld
		}
		return nil, err
	}
	return &registryLock{f: f}, nil
}

func (l *registryLock) release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}
