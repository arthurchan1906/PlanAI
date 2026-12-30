package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"

	"golang.org/x/term"
)

// syncTokenCommand implements `aipmc sync token set|clear|status`.
//
//	set [token]   encrypt the sync token into the credential store (AES-256-GCM
//	              with the master password), clearing any plaintext token in
//	              .pmai/sync.json; prompts for the token/master password when
//	              omitted (or AIPMC_MASTER_PASSWORD env for automation)
//	clear         remove the stored token (credential store + sync.json)
//	status        print which token source is configured (never the value)
func syncTokenCommand(args []string) int {
	if len(args) == 0 {
		fmt.Println("Usage: aipmc sync token status | set [<token>] | clear")
		return 1
	}
	dbPath, err := pmdb.FindPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync token: %v\n", err)
		return 1
	}
	root := pmdb.ProjectRoot(dbPath)
	profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
	if profile == "" {
		profile = "default"
	}

	switch args[0] {
	case "status":
		unlockCredentialsFromEnv(profile)
		if syncpkg.AdoptLegacyPlaintextToken(root) {
			fmt.Fprintln(os.Stderr, "提示: 已将 .pmai/sync.json 中的明文 token 迁移到加密凭据库并清除明文")
		}
		cfg, _ := syncpkg.LoadConfig(root)
		ts := syncpkg.InspectTokenSource(cfg)
		profileExists := pmdb.CredentialsExistForProfile(profile)
		out := map[string]any{
			"credential_token":       ts.Credential,
			"legacy_plaintext_token": ts.LegacyPlaintext,
			"effective_source":       ts.Effective,
			"profile":                profile,
			"profile_exists":         profileExists,
			"credential_locked":      profileExists && !ts.Credential,
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		if ts.LegacyPlaintext {
			fmt.Fprintln(os.Stderr, "⚠️ 检测到 .pmai/sync.json 中的明文 token（已忽略，不会用于认证）；请运行 `aipmc sync token set` 迁移到加密凭据库并清除明文。")
		}
		if profileExists && !ts.Credential {
			fmt.Fprintln(os.Stderr, "提示: 凭据库 profile 存在但当前进程未解锁（token 可能已加密保存）；`aipmc serve` 启动时会提示主密码，或设置 AIPMC_MASTER_PASSWORD 后重跑。")
		}
		return 0

	case "set":
		token := ""
		if len(args) > 1 {
			token = strings.TrimSpace(args[1])
		}
		if token == "" {
			fmt.Print("Sync token: ")
			pw, perr := pmdb.PromptPassword()
			fmt.Println()
			if perr != nil {
				fmt.Fprintf(os.Stderr, "sync token: read token: %v\n", perr)
				return 1
			}
			token = strings.TrimSpace(string(pw))
		}
		if token == "" {
			fmt.Fprintln(os.Stderr, "sync token: token is empty")
			return 1
		}
		pass, perr := syncMasterPassword(profile, true)
		if perr != nil {
			fmt.Fprintf(os.Stderr, "sync token: %v\n", perr)
			return 1
		}
		if err := syncpkg.SetCredentialToken(root, profile, pass, token); err != nil {
			fmt.Fprintf(os.Stderr, "sync token: %v\n", err)
			return 1
		}
		fmt.Printf("✓ sync token 已加密保存到凭据库（profile=%s, key=%s）；已清除 .pmai/sync.json 中的明文 token\n", profile, syncpkg.SyncTokenKey)
		fmt.Println("  提示：`aipmc serve` 启动时会提示一次主密码（或读 AIPMC_MASTER_PASSWORD）来解锁；也可在 Web UI 的 Settings 中解锁凭据库。")
		return 0

	case "clear":
		pass := ""
		if pmdb.CredentialsExistForProfile(profile) {
			p, perr := syncMasterPassword(profile, false)
			if perr != nil {
				fmt.Fprintf(os.Stderr, "sync token: %v\n", perr)
				return 1
			}
			pass = p
		}
		if err := syncpkg.ClearCredentialToken(root, profile, pass); err != nil {
			fmt.Fprintf(os.Stderr, "sync token: %v\n", err)
			return 1
		}
		fmt.Println("✓ sync token 已清除（凭据库 + .pmai/sync.json）")
		return 0

	default:
		fmt.Fprintln(os.Stderr, "Usage: aipmc sync token status | set [<token>] | clear")
		return 1
	}
}

// unlockCredentialsFromEnv unlocks the named credential profile when
// AIPMC_MASTER_PASSWORD is set (non-interactive CLI/systemd use). Without the
// env var the store stays locked; callers need an unlocked credential store.
func unlockCredentialsFromEnv(profile string) {
	_ = unlockCredentials(profile, false)
}

// unlockCredentialsInteractive unlocks the profile from AIPMC_MASTER_PASSWORD
// or, in an interactive terminal, prompts for the master password once. It
// returns a clear error when the store is locked and cannot be unlocked
// non-interactively.
func unlockCredentialsInteractive(profile string) error {
	return unlockCredentials(profile, true)
}

func unlockCredentials(profile string, allowPrompt bool) error {
	if profile == "" {
		profile = "default"
	}
	if pmdb.IsUnlocked() || !pmdb.CredentialsExistForProfile(profile) {
		return nil
	}
	pw := os.Getenv("AIPMC_MASTER_PASSWORD")
	if pw == "" {
		if !allowPrompt {
			return nil
		}
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return fmt.Errorf("credential store profile %q is locked: set AIPMC_MASTER_PASSWORD or run in an interactive terminal (or pass --token)", profile)
		}
		fmt.Fprintf(os.Stderr, "Master password for credentials (%s): ", profile)
		b, err := pmdb.PromptPassword()
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return fmt.Errorf("read master password: %w", err)
		}
		pw = string(b)
	}
	st, err := pmdb.LoadCredentialsProfile([]byte(pw), profile)
	if err != nil {
		return fmt.Errorf("unlock credentials: %w", err)
	}
	if st == nil {
		return fmt.Errorf("credential store profile %q could not be unlocked", profile)
	}
	st.UnlockSession([]byte(pw))
	pmdb.SetCredentialStore(st)
	return nil
}

// syncMasterPassword resolves the master password for the credential store:
// AIPMC_MASTER_PASSWORD env → interactive prompt (with confirm when creating a
// new profile).
func syncMasterPassword(profile string, createIfMissing bool) (string, error) {
	if pw := os.Getenv("AIPMC_MASTER_PASSWORD"); pw != "" {
		return pw, nil
	}
	if createIfMissing && !pmdb.CredentialsExistForProfile(profile) {
		fmt.Print("Set master password for credentials: ")
		p1, err := pmdb.PromptPassword()
		fmt.Println()
		if err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		fmt.Print("Confirm master password: ")
		p2, err := pmdb.PromptPassword()
		fmt.Println()
		if err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		if string(p1) != string(p2) {
			return "", fmt.Errorf("passwords do not match")
		}
		if len(p1) == 0 {
			return "", fmt.Errorf("empty master password")
		}
		return string(p1), nil
	}
	fmt.Print("Master password: ")
	pw, err := pmdb.PromptPassword()
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	return string(pw), nil
}
