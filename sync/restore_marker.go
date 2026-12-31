package sync

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const restoreMarkerFilename = "restore-pending.json"

// RestoreMarker records the binding that existed before a backup restore
// detached a live project's sync config. It contains no token or payload.
type RestoreMarker struct {
	ProjectID          string `json:"project_id"`
	ServerURL          string `json:"server_url,omitempty"`
	ServerID           string `json:"server_id,omitempty"`
	InstanceGeneration int64  `json:"instance_generation,omitempty"`
	DeviceID           string `json:"device_id,omitempty"`
}

// RestoreMarkerPath is the device-local marker consumed by the next Bind.
func RestoreMarkerPath(projectRoot string) string {
	return filepath.Join(projectRoot, ".pmai", restoreMarkerFilename)
}

// WriteRestoreMarker persists the pre-restore binding. The next Bind to the
// same project/server treats the restored database as a rebind so its
// device-local and capture-off data are preserved instead of discarded.
func WriteRestoreMarker(projectRoot string, cfg Config) error {
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(cfg.ProjectID) == "" {
		return nil
	}
	m := RestoreMarker{
		ProjectID:          strings.TrimSpace(cfg.ProjectID),
		ServerURL:          strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/"),
		ServerID:           strings.TrimSpace(cfg.ServerID),
		InstanceGeneration: cfg.InstanceGeneration,
		DeviceID:           strings.TrimSpace(cfg.DeviceID),
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	path := RestoreMarkerPath(projectRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func loadRestoreMarker(projectRoot string) (*RestoreMarker, error) {
	if strings.TrimSpace(projectRoot) == "" {
		return nil, nil
	}
	b, err := os.ReadFile(RestoreMarkerPath(projectRoot))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m RestoreMarker
	if err := json.Unmarshal(b, &m); err != nil {
		path := RestoreMarkerPath(projectRoot)
		return nil, fmt.Errorf("restore marker %s is invalid: %w; inspect the restored database and remove that marker only after deciding whether its data should be preserved", path, err)
	}
	if strings.TrimSpace(m.ProjectID) == "" {
		return nil, nil
	}
	return &m, nil
}

func clearRestoreMarker(projectRoot string) error {
	err := os.Remove(RestoreMarkerPath(projectRoot))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *RestoreMarker) matches(projectID, serverURL string) bool {
	// Project ID and server URL identify the restored binding. ServerID,
	// InstanceGeneration, and DeviceID are deliberately informational: a
	// server restore/rotate or device re-pair may legitimately change them
	// while the same project data still needs preservation.
	if m == nil || strings.TrimSpace(projectID) == "" {
		return false
	}
	if strings.TrimSpace(m.ProjectID) != strings.TrimSpace(projectID) {
		return false
	}
	if strings.TrimSpace(m.ServerURL) != "" && !sameServerURL(m.ServerURL, serverURL) {
		return false
	}
	return true
}
