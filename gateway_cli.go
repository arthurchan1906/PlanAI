package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	pmdb "aipmc/db"
)

// gatewayCommand implements `aipmc gateway setup|status|clear`.
//
//	setup  --server URL --project-id PID (--token-stdin | --token TOKEN)
//	       stores the server-issued gateway device credential in the local
//	       encrypted credential store and writes ~/.aipmc/gateway.json
//	status prints the non-sensitive binding and whether the credential is
//	       present (never the value)
//	clear  removes the binding and stored credential
func gatewayCommand(args []string) int {
	if len(args) == 0 {
		fmt.Println("Usage: aipmc gateway setup --server URL --project-id PID [--token-stdin | --token TOKEN] [--device-id ID] | status | clear")
		return 1
	}
	switch args[0] {
	case "setup":
		if err := gatewaySetup(args[1:]); err != nil {
			fmt.Fprintf(os.Stderr, "gateway setup: %v\n", err)
			return 1
		}
		return 0
	case "status":
		return gatewayStatus()
	case "clear":
		return gatewayClear()
	default:
		fmt.Fprintln(os.Stderr, "Usage: aipmc gateway setup|status|clear")
		return 1
	}
}

func gatewaySetup(args []string) error {
	fs := flag.NewFlagSet("gateway setup", flag.ContinueOnError)
	server := fs.String("server", "", "aipmc-server base URL (e.g. http://127.0.0.1:8787)")
	project := fs.String("project-id", "", "project id authorized for the gateway device credential")
	deviceID := fs.String("device-id", "", "optional device id label")
	token := fs.String("token", "", "gateway device credential (prefer --token-stdin)")
	tokenStdin := fs.Bool("token-stdin", false, "read the device credential from stdin")
	profile := fs.String("profile", os.Getenv("AIPMC_CREDENTIALS_PROFILE"), "credential store profile")
	if err := fs.Parse(args); err != nil {
		return err
	}
	srv := strings.TrimRight(strings.TrimSpace(*server), "/")
	if srv == "" {
		return errors.New("--server is required")
	}
	if !strings.HasPrefix(srv, "http://") && !strings.HasPrefix(srv, "https://") {
		return errors.New("--server must be an http(s) URL")
	}
	pid := strings.TrimSpace(*project)
	if pid == "" {
		return errors.New("--project-id is required")
	}
	if strings.TrimSpace(*profile) == "" {
		*profile = "default"
	}
	tok := strings.TrimSpace(*token)
	if *tokenStdin {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			return fmt.Errorf("read token from stdin: %w", err)
		}
		tok = strings.TrimSpace(string(raw))
	}
	if tok == "" {
		return errors.New("gateway device credential is required (use --token-stdin; the token is shown once by `aipmc-server device add`)")
	}
	binding := &pmdb.GatewayBinding{ServerURL: srv, ProjectID: pid, DeviceID: strings.TrimSpace(*deviceID)}
	// Fetch the anonymous server identity so the proxy can pin the instance
	// (non-fatal when unavailable).
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, ierr := hc.Get(srv + "/device/v1/identity")
	if ierr == nil {
		func() {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			var ident struct {
				ServerID           string `json:"server_id"`
				InstanceGeneration int64  `json:"instance_generation"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&ident) == nil {
				binding.ServerID = ident.ServerID
				binding.InstanceGeneration = ident.InstanceGeneration
			}
		}()
	} else {
		fmt.Fprintf(os.Stderr, "⚠️ could not fetch %s/device/v1/identity (%v); binding saved without pinned server identity\n", srv, ierr)
	}
	if err := setGatewayCredential(*profile, tok); err != nil {
		return err
	}
	if err := pmdb.SaveGatewayBinding(binding); err != nil {
		return err
	}
	fmt.Printf("✓ gateway binding saved: server=%s project=%s", binding.ServerURL, binding.ProjectID)
	if binding.ServerID != "" {
		fmt.Printf(" server_id=%s generation=%d", binding.ServerID, binding.InstanceGeneration)
	}
	fmt.Printf("\n✓ gateway device credential stored encrypted (profile=%s, key=%s)\n", *profile, pmdb.GatewayCredentialKey)
	return nil
}

// setGatewayCredential stores the gateway device credential in the encrypted
// credential store profile, creating the profile when needed (same flow as
// `aipmc sync token set`).
func setGatewayCredential(profile, token string) error {
	pass, err := syncMasterPassword(profile, true)
	if err != nil {
		return err
	}
	var store *pmdb.CredentialStore
	if pmdb.CredentialsExistForProfile(profile) {
		store, err = pmdb.LoadCredentialsProfile([]byte(pass), profile)
		if err != nil || store == nil {
			return fmt.Errorf("wrong master password or unreadable credential profile %q", profile)
		}
	} else {
		store = &pmdb.CredentialStore{Keys: map[string]string{}, Profile: profile}
	}
	store.Set(pmdb.GatewayCredentialKey, token)
	store.Profile = profile
	if err := pmdb.SaveCredentialsToProfile(store, []byte(pass), profile); err != nil {
		return err
	}
	store.UnlockSession([]byte(pass))
	pmdb.SetCredentialStore(store)
	return nil
}

func gatewayStatus() int {
	profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
	if profile == "" {
		profile = "default"
	}
	unlockCredentialsFromEnv(profile)
	b, err := pmdb.LoadGatewayBinding()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gateway status: %v\n", err)
		return 1
	}
	credSet := false
	if cs := pmdb.GetCredentialStore(); cs != nil && strings.TrimSpace(cs.Get(pmdb.GatewayCredentialKey)) != "" {
		credSet = true
	}
	out := map[string]any{"binding": b, "credential_set": credSet, "profile": profile}
	raw, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(raw))
	return 0
}

func gatewayClear() int {
	profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
	if profile == "" {
		profile = "default"
	}
	unlockCredentialsFromEnv(profile)
	if cs := pmdb.GetCredentialStore(); cs != nil && cs.Profile == profile {
		cs.Remove(pmdb.GatewayCredentialKey)
		if err := cs.SaveToFile(); err != nil {
			fmt.Fprintf(os.Stderr, "gateway clear: %v\n", err)
			return 1
		}
	}
	if err := pmdb.ClearGatewayBinding(); err != nil {
		fmt.Fprintf(os.Stderr, "gateway clear: %v\n", err)
		return 1
	}
	fmt.Println("✓ gateway binding and credential cleared")
	return 0
}
