package sync

import (
	"errors"
	"fmt"
	"os"
	"strings"

	pmdb "aipmc/db"
)

// SyncTokenKey is the credential-store entry name for the sync bearer token
// (encrypted with the master password, AES-256-GCM via db.CredentialStore).
const SyncTokenKey = syncCredentialKey

// TokenSource classifies where the effective sync token comes from.
type TokenSource struct {
	Env        bool   `json:"env"`
	Config     bool   `json:"config_token"`
	Credential bool   `json:"credential_token"`
	Effective  string `json:"effective_source"` // env | config | credential | none
}

// InspectTokenSource reports which token sources are populated (never reveals
// the token value). Credential is true only when the credential store is
// unlocked in this process.
func InspectTokenSource(cfg Config) TokenSource {
	ts := TokenSource{}
	if strings.TrimSpace(os.Getenv("AIPMC_SYNC_TOKEN")) != "" {
		ts.Env = true
	}
	if strings.TrimSpace(cfg.Token) != "" {
		ts.Config = true
	}
	if strings.TrimSpace(CredentialToken()) != "" {
		ts.Credential = true
	}
	switch {
	case ts.Env:
		ts.Effective = "env"
	case ts.Config:
		ts.Effective = "config"
	case ts.Credential:
		ts.Effective = "credential"
	default:
		ts.Effective = "none"
	}
	return ts
}

// SetCredentialToken stores token into the encrypted credential store
// (`aipmc-sync`, encrypted with masterPassword) and clears any plaintext copy
// from .pmai/sync.json. Creates the profile when it does not exist yet.
func SetCredentialToken(projectRoot, profile, masterPassword, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("token is empty")
	}
	if profile == "" {
		profile = "default"
	}
	if strings.TrimSpace(masterPassword) == "" {
		return errors.New("master password is required")
	}
	if !pmdb.CredentialsExistForProfile(profile) {
		if err := pmdb.CreateProfile(profile, masterPassword); err != nil {
			return err
		}
	}
	store, err := pmdb.LoadCredentialsProfile([]byte(masterPassword), profile)
	if err != nil || store == nil {
		return errors.New("invalid master password or missing credentials profile")
	}
	store.Set(SyncTokenKey, token)
	store.Profile = profile
	store.UnlockSession([]byte(masterPassword))
	if err := pmdb.SaveCredentialsToProfile(store, []byte(masterPassword), profile); err != nil {
		return err
	}
	pmdb.SetCredentialStore(store)
	// Keep a single source of truth: drop any plaintext token from sync.json.
	if cfg, cerr := LoadConfig(projectRoot); cerr == nil && cfg.Token != "" {
		cfg.Token = ""
		if err := SaveConfig(projectRoot, cfg); err != nil {
			return err
		}
	}
	return nil
}

// ClearCredentialToken removes aipmc-sync from the credential store (when the
// profile exists) and clears any plaintext token from .pmai/sync.json.
func ClearCredentialToken(projectRoot, profile, masterPassword string) error {
	if profile == "" {
		profile = "default"
	}
	if pmdb.CredentialsExistForProfile(profile) {
		if strings.TrimSpace(masterPassword) == "" {
			return errors.New("master password is required")
		}
		store, err := pmdb.LoadCredentialsProfile([]byte(masterPassword), profile)
		if err != nil || store == nil {
			return errors.New("invalid master password or missing credentials profile")
		}
		store.Remove(SyncTokenKey)
		store.Profile = profile
		if err := pmdb.SaveCredentialsToProfile(store, []byte(masterPassword), profile); err != nil {
			return fmt.Errorf("save credentials: %w", err)
		}
		pmdb.SetCredentialStore(store)
	}
	if cfg, err := LoadConfig(projectRoot); err == nil && cfg.Token != "" {
		cfg.Token = ""
		if err := SaveConfig(projectRoot, cfg); err != nil {
			return err
		}
	}
	return nil
}
