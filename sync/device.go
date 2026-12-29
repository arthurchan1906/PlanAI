package sync

import (
	"os"
	"path/filepath"
	"strings"
)

// ResolveDeviceID returns the stable per-machine device identity:
// explicit value → AIPMC_DEVICE_ID env → ~/.aipmc/device_id (generated on
// first use, 0600). Shared by the CLI (`aipmc sync enable/bind`) and the web
// API so both produce the same device id.
func ResolveDeviceID(explicit string) (string, error) {
	if v := strings.TrimSpace(explicit); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv("AIPMC_DEVICE_ID")); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(home, ".aipmc", "device_id")
	if b, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			return id, nil
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	id := NewID("dev")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		return "", err
	}
	return id, nil
}
