package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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
		fmt.Println("Usage: aipmc gateway setup --server URL --project-id PID --token-stdin [--device-id ID] [--allow-unpinned] | status | clear")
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

// validateGatewayServerURL normalizes and validates the aipmc-server URL:
// plain HTTP is allowed only for loopback hosts (the device credential would
// otherwise travel in cleartext).
func validateGatewayServerURL(raw string) (string, error) {
	srv := strings.TrimRight(strings.TrimSpace(raw), "/")
	if srv == "" {
		return "", errors.New("--server is required")
	}
	u, err := url.Parse(srv)
	if err != nil || u.Host == "" {
		return "", errors.New("--server must be a valid http(s) URL")
	}
	switch u.Scheme {
	case "https":
		return srv, nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return srv, nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return srv, nil
		}
		return "", fmt.Errorf("refusing plaintext HTTP to non-loopback server %q: use https", u.Host)
	default:
		return "", errors.New("--server must be an http(s) URL")
	}
}

func gatewaySetup(args []string) error {
	fs := flag.NewFlagSet("gateway setup", flag.ContinueOnError)
	server := fs.String("server", "", "aipmc-server base URL (https required unless loopback)")
	project := fs.String("project-id", "", "project id authorized for the gateway device credential")
	deviceID := fs.String("device-id", "", "optional device id label")
	tokenStdin := fs.Bool("token-stdin", false, "read the gateway device credential from stdin (required)")
	allowUnpinned := fs.Bool("allow-unpinned", false, "allow saving the binding when the server identity cannot be fetched")
	profile := fs.String("profile", os.Getenv("AIPMC_CREDENTIALS_PROFILE"), "credential store profile")
	if err := fs.Parse(args); err != nil {
		return err
	}
	srv, err := validateGatewayServerURL(*server)
	if err != nil {
		return err
	}
	pid := strings.TrimSpace(*project)
	if pid == "" {
		return errors.New("--project-id is required")
	}
	if strings.TrimSpace(*profile) == "" {
		*profile = "default"
	}
	if !*tokenStdin {
		return errors.New("--token-stdin is required (the device credential is shown once by `aipmc-server device add`; avoid putting tokens in argv/shell history)")
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
	if err != nil {
		return fmt.Errorf("read token from stdin: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return errors.New("gateway device credential from stdin is empty")
	}
	binding := &pmdb.GatewayBinding{ServerURL: srv, ProjectID: pid, DeviceID: strings.TrimSpace(*deviceID)}
	// Fetch the anonymous server identity so the proxy can pin the instance.
	// Fail closed unless the operator explicitly opts out with --allow-unpinned.
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, ierr := hc.Get(srv + "/device/v1/identity")
	var identErr error
	if ierr != nil {
		identErr = ierr
	} else {
		func() {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				identErr = fmt.Errorf("identity endpoint returned %d", resp.StatusCode)
				return
			}
			var ident struct {
				ServerID           string `json:"server_id"`
				InstanceGeneration int64  `json:"instance_generation"`
			}
			if derr := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&ident); derr != nil {
				identErr = fmt.Errorf("invalid identity response: %w", derr)
				return
			}
			if strings.TrimSpace(ident.ServerID) == "" {
				identErr = errors.New("identity response has no server_id")
				return
			}
			binding.ServerID = ident.ServerID
			binding.InstanceGeneration = ident.InstanceGeneration
		}()
	}
	if identErr != nil {
		if !*allowUnpinned {
			return fmt.Errorf("could not pin server identity (%v); refusing to save an unpinned binding (pass --allow-unpinned to override)", identErr)
		}
		fmt.Fprintf(os.Stderr, "⚠️ could not fetch server identity (%v); saving unpinned binding (--allow-unpinned)\n", identErr)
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
	// Always unlock with the master password (env or interactive prompt) so
	// the stored gateway credential is actually removed; never report
	// "cleared" while the encrypted token is still on disk.
	if pmdb.CredentialsExistForProfile(profile) {
		pass, err := syncMasterPassword(profile, false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gateway clear: %v\n", err)
			return 1
		}
		store, err := pmdb.LoadCredentialsProfile([]byte(pass), profile)
		if err != nil || store == nil {
			fmt.Fprintf(os.Stderr, "gateway clear: wrong master password or unreadable credential profile %q\n", profile)
			return 1
		}
		store.Remove(pmdb.GatewayCredentialKey)
		store.Profile = profile
		if err := pmdb.SaveCredentialsToProfile(store, []byte(pass), profile); err != nil {
			fmt.Fprintf(os.Stderr, "gateway clear: %v\n", err)
			return 1
		}
		store.UnlockSession([]byte(pass))
		pmdb.SetCredentialStore(store)
	}
	if err := pmdb.ClearGatewayBinding(); err != nil {
		fmt.Fprintf(os.Stderr, "gateway clear: %v\n", err)
		return 1
	}
	fmt.Println("✓ gateway binding and credential cleared")
	return 0
}
