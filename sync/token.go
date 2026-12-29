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
	Env        bool `json:"env"`
	Credential bool `json:"credential_token"`
	// LegacyPlaintext reports a deprecated plaintext token still present in
	// .pmai/sync.json. It is ignored for authentication; run `aipmc sync token
	// set` (or let serve adopt it into the unlocked credential store).
	LegacyPlaintext bool   `json:"legacy_plaintext_token"`
	Effective       string `json:"effective_source"` // env | credential | none
}

// InspectTokenSource reports which token sources are populated (never reveals
// the token value). Credential is true only when the credential store is
// unlocked in this process.
func InspectTokenSource(cfg Config) TokenSource {
	ts := TokenSource{}
	if strings.TrimSpace(os.Getenv("AIPMC_SYNC_TOKEN")) != "" {
		ts.Env = true
	}
	if strings.TrimSpace(CredentialToken()) != "" {
		ts.Credential = true
	}
	ts.LegacyPlaintext = strings.TrimSpace(cfg.Token) != ""
	switch {
	case ts.Env:
		ts.Effective = "env"
	case ts.Credential:
		ts.Effective = "credential"
	default:
		ts.Effective = "none"
	}
	return ts
}

// AdoptLegacyPlaintextToken migrates a deprecated plaintext token found in
// .pmai/sync.json into the (already unlocked) credential store and clears the
// plaintext copy. Returns true when a migration happened. If the credential
// store is locked this is a no-op (callers should warn the user to run
// `aipmc sync token set`).
func AdoptLegacyPlaintextToken(projectRoot string) bool {
	cfg, err := LoadConfig(projectRoot)
	if err != nil {
		return false
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return false
	}
	cs := pmdb.GetCredentialStore()
	if cs == nil || len(cs.SessionPassword()) == 0 {
		return false
	}
	cs.Set(SyncTokenKey, token)
	if err := cs.SaveToFile(); err != nil {
		return false
	}
	cfg.Token = ""
	_ = SaveConfig(projectRoot, cfg)
	return true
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
