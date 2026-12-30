package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// GatewayCredentialKey is the encrypted credential-store entry holding the
// device credential used by the local proxy to call aipmc-server's model
// gateway (route=gateway, auth=device_session).
const GatewayCredentialKey = "aipmc-gateway"

// GatewayBinding is the non-sensitive local gateway configuration stored at
// ~/.aipmc/gateway.json. The bearer credential itself lives only in the
// encrypted credential store under GatewayCredentialKey.
type GatewayBinding struct {
	ServerURL          string `json:"server_url"`
	ProjectID          string `json:"project_id"`
	DeviceID           string `json:"device_id,omitempty"`
	ServerID           string `json:"server_id,omitempty"`
	InstanceGeneration int64  `json:"instance_generation,omitempty"`
}

func gatewayBindingPath() string {
	return filepath.Join(aipmcDir(), "gateway.json")
}

// LoadGatewayBinding returns nil when no binding is configured.
func LoadGatewayBinding() (*GatewayBinding, error) {
	raw, err := os.ReadFile(gatewayBindingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var b GatewayBinding
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("invalid gateway.json: %w", err)
	}
	return &b, nil
}

// SaveGatewayBinding atomically writes ~/.aipmc/gateway.json (0600).
func SaveGatewayBinding(b *GatewayBinding) error {
	if b == nil {
		return errors.New("nil gateway binding")
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(aipmcDir(), 0o700); err != nil {
		return err
	}
	path := gatewayBindingPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClearGatewayBinding removes ~/.aipmc/gateway.json (missing is ignored).
func ClearGatewayBinding() error {
	if err := os.Remove(gatewayBindingPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
