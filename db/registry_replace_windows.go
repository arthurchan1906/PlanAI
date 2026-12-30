//go:build windows

package db

import (
	"time"

	"golang.org/x/sys/windows"
)

// replaceRegistryFile atomically replaces projects.json with tmpName using
// MoveFileEx(MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH). A transient
// failure (AV/reader holding the destination) is retried; the destination is
// never removed first, so a failed replacement leaves the old registry intact
// instead of erasing projects.json.
func replaceRegistryFile(tmpName, path string) error {
	from, err := windows.UTF16PtrFromString(tmpName)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	flags := uint32(windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH)
	var lastErr error
	for i := 0; i < 5; i++ {
		if err := windows.MoveFileEx(from, to, flags); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return lastErr
}
