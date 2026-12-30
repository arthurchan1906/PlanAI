//go:build !windows

package db

import "os"

// replaceRegistryFile atomically replaces projects.json with tmpName. On Unix
// rename over an existing file is atomic (readers see either the old or the
// new complete file).
func replaceRegistryFile(tmpName, path string) error {
	return os.Rename(tmpName, path)
}
