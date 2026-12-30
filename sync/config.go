package sync

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Config is the device-local sync configuration stored in .pmai/sync.json
// (never synced / never included in snapshots).
type Config struct {
	ServerURL string `json:"server_url"`
	ProjectID string `json:"project_id"`
	DeviceID  string `json:"device_id,omitempty"`
	// ServerID / InstanceGeneration pin which server instance this binding
	// belongs to (from /sync/status or /device/v1/identity). Every device
	// request carries the expectation; a mismatch (same URL now serving a
	// different instance, restored backup or rotated generation) is refused.
	ServerID           string `json:"server_id,omitempty"`
	InstanceGeneration int64  `json:"instance_generation,omitempty"`
	BaselineSeq        int64  `json:"baseline_seq"`
	BaselineEpoch      int64  `json:"baseline_epoch"`
	Enabled            bool   `json:"enabled"`
	// Token is deprecated / read-only for legacy detection: plaintext tokens
	// are never written to sync.json anymore (SaveConfig strips it). Use the
	// encrypted credential store (`aipmc sync token set`).
	Token string `json:"token,omitempty"`
	// PendingEnable/PendingSnapshotID mark an in-flight `sync enable` so a
	// crash after bootstrap (before InitLocal) can resume on the same device
	// without another device silently adopting someone else's baseline.
	PendingEnable      bool   `json:"pending_enable,omitempty"`
	PendingSnapshotID  string `json:"pending_snapshot_id,omitempty"`
	PendingSnapshotSHA string `json:"pending_snapshot_sha256,omitempty"`
}

// ConfigPath returns the device-local config path for a project root.
func ConfigPath(projectRoot string) string {
	return filepath.Join(projectRoot, ".pmai", "sync.json")
}

// LoadConfig reads .pmai/sync.json. A missing file returns a zero Config.
func LoadConfig(projectRoot string) (Config, error) {
	var c Config
	b, err := os.ReadFile(ConfigPath(projectRoot))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	return c, nil
}

// SaveConfig writes .pmai/sync.json (0600, atomic).
func SaveConfig(projectRoot string, c Config) error {
	// Never persist a bearer token in plaintext: the sync token belongs in the
	// encrypted credential store (`aipmc sync token set`).
	// Strip any caller-provided value so it can never leak to disk.
	c.Token = ""
	path := ConfigPath(projectRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
