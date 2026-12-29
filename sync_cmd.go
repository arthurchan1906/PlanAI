package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

// syncCommand handles the M2a minimal command set: status | enable | disable | bind.
func syncCommand(args []string) int {
	if len(args) == 0 {
		fmt.Println("Usage: aipmc sync status | stats | enable [--server URL --yes] | disable | bind [--project-id ID] [--yes] [--discard-local] | conflicts | resolve <id> --keep-local|--accept-remote|--discard-local|--select field=local|remote,... | token status|set|clear")
		return 1
	}
	if profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE")); profile != "" {
		unlockCredentialsFromEnv(profile)
	} else {
		unlockCredentialsFromEnv("default")
	}
	dbPath, err := pmdb.FindPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync: %v\n", err)
		return 1
	}
	projectRoot := pmdb.ProjectRoot(dbPath) // single source of truth (handles PMAI_HOME too)
	if syncpkg.AdoptLegacyPlaintextToken(projectRoot) {
		fmt.Fprintln(os.Stderr, "提示: 已将 .pmai/sync.json 中的明文 token 迁移到加密凭据库并清除明文")
	}

	switch args[0] {
	case "token":
		return syncTokenCommand(args[1:])
	case "status":
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		st, err := syncpkg.Status(context.Background(), db, projectRoot)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync status: %v\n", err)
			return 1
		}
		out := map[string]any{
			"config": map[string]any{
				"server_url":     st.Config.ServerURL,
				"project_id":     st.Config.ProjectID,
				"device_id":      st.Config.DeviceID,
				"baseline_seq":   st.Config.BaselineSeq,
				"baseline_epoch": st.Config.BaselineEpoch,
				"enabled":        st.Config.Enabled,
				"token_set":      syncpkg.ResolveToken(st.Config) != "",
			},
			"local":           st.State,
			"remote_check":    st.RemoteCheck,
			"rebind_required": st.RebindRequired,
		}
		if st.RemoteCheckReason != "" {
			out["remote_check_reason"] = st.RemoteCheckReason
		}
		if st.RebindRequired {
			out["rebind_reason"] = st.RebindReason
			out["rebind_hint"] = st.RebindHint
		}
		if st.Remote != nil {
			out["remote"] = st.Remote
		}
		if st.Err != "" {
			out["remote_error"] = st.Err
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return 0

	case "stats":
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		rep, err := syncpkg.DataStats(db)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync stats: %v\n", err)
			return 1
		}
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(b))
		return 0

	case "enable":
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		fs := flag.NewFlagSet("sync enable", flag.ContinueOnError)
		serverURL := fs.String("server", os.Getenv("AIPMC_SYNC_SERVER"), "aipmc-server base URL")
		token := fs.String("token", os.Getenv("AIPMC_SYNC_TOKEN"), "bearer token (or AIPMC_SYNC_TOKEN)")
		projectID := fs.String("project-id", "", "project id (default: db.EnsureProjectID)")
		deviceID := fs.String("device-id", "", "device id (default: ~/.aipmc/device_id)")
		name := fs.String("name", filepath.Base(projectRoot), "project name")
		yes := fs.Bool("yes", false, "confirm preview counts and enable sync")
		if err := fs.Parse(args[1:]); err != nil {
			return 1
		}
		if strings.TrimSpace(*token) == "" {
			*token = syncpkg.CredentialToken()
		}
		counts, err := syncpkg.PreviewCounts(db)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync preview: %v\n", err)
			return 1
		}
		_, total, err := syncpkg.BusinessCounts(db)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync preview: %v\n", err)
			return 1
		}
		fmt.Println("Sync preview (this device becomes the single baseline source):")
		for _, t := range []string{"tasks", "task_notes", "discussion_log", "commits", "commit_tasks", "links"} {
			fmt.Printf("  %-15s %d\n", t, counts[t])
		}
		fmt.Printf("  %-15s %d\n", "all business rows", total)
		if !*yes {
			fmt.Println("Re-run with --yes to confirm and upload this database as the baseline.")
			return 1
		}
		if *projectID == "" {
			pid, perr := pmdb.EnsureProjectID(projectRoot)
			if perr != nil {
				fmt.Fprintf(os.Stderr, "sync: resolve project_id: %v\n", perr)
				return 1
			}
			*projectID = pid
		}
		dev, derr := resolveSyncDeviceID(*deviceID)
		if derr != nil {
			fmt.Fprintf(os.Stderr, "sync: device id: %v\n", derr)
			return 1
		}
		res, err := syncpkg.EnableSync(context.Background(), syncpkg.EnableOptions{
			DB: db, DBPath: dbPath, ProjectRoot: projectRoot,
			ServerURL: *serverURL, Token: *token,
			ProjectID: *projectID, DeviceID: dev, ProjectName: *name,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync enable: %v\n", err)
			return 1
		}
		reportTokenPersistence(*token)
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return 0

	case "disable":
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		if err := syncpkg.DisableSync(db, projectRoot); err != nil {
			fmt.Fprintf(os.Stderr, "sync disable: %v\n", err)
			return 1
		}
		fmt.Println("Sync disabled (local data and pending outbox kept).")
		return 0

	case "bind":
		fs := flag.NewFlagSet("sync bind", flag.ContinueOnError)
		serverURL := fs.String("server", os.Getenv("AIPMC_SYNC_SERVER"), "aipmc-server base URL")
		token := fs.String("token", os.Getenv("AIPMC_SYNC_TOKEN"), "bearer token (or AIPMC_SYNC_TOKEN)")
		projectID := fs.String("project-id", "", "master project id (default: local .pmai/sync.json project_id)")
		deviceID := fs.String("device-id", "", "device id (default: ~/.aipmc/device_id)")
		yes := fs.Bool("yes", false, "confirm archiving the existing local database and installing the remote baseline")
		discardLocal := fs.Bool("discard-local", false, "hard-delete the existing local database instead of archiving")
		if err := fs.Parse(args[1:]); err != nil {
			return 1
		}
		if strings.TrimSpace(*serverURL) == "" || strings.TrimSpace(*token) == "" || strings.TrimSpace(*projectID) == "" {
			cfg, _ := syncpkg.LoadConfig(projectRoot)
			*serverURL, *token, *projectID = resolveBindFlags(cfg, *serverURL, *token, *projectID)
			if strings.TrimSpace(*token) == "" {
				fmt.Fprintf(os.Stderr, "sync bind: %s\n", bindTokenMissingMessage(cfg))
				return 1
			}
		}
		if *projectID == "" {
			fmt.Fprintln(os.Stderr, "sync bind: --project-id is required")
			return 1
		}
		dev, derr := resolveSyncDeviceID(*deviceID)
		if derr != nil {
			fmt.Fprintf(os.Stderr, "sync bind: device id: %v\n", derr)
			return 1
		}
		res, err := syncpkg.Bind(context.Background(), syncpkg.BindOptions{
			ProjectRoot: projectRoot, DBPath: dbPath,
			ServerURL: *serverURL, Token: *token,
			ProjectID: *projectID, DeviceID: dev,
			AllowDiscard: *yes, HardDiscard: *discardLocal && *yes,
		})
		if err != nil {
			var ce *syncpkg.ConfirmError
			if errors.As(err, &ce) {
				if ce.Rebind {
					fmt.Println("Local database will be archived and its local-only data + pending changes preserved/replayed onto the new baseline:")
				} else {
					fmt.Println("Local database has data that will be discarded:")
				}
				fmt.Printf("  local:    %d rows (tasks=%d discussion_log=%d commits=%d links=%d)\n",
					ce.LocalTotal, ce.Local["tasks"], ce.Local["discussion_log"], ce.Local["commits"], ce.Local["links"])
				fmt.Printf("  baseline: %d rows (tasks=%d discussion_log=%d commits=%d links=%d)\n",
					ce.BaselineTotal, ce.Baseline["tasks"], ce.Baseline["discussion_log"], ce.Baseline["commits"], ce.Baseline["links"])
				fmt.Println("Re-run with --yes to archive the local database and install the remote baseline (or --yes --discard-local to delete it).")
				return 1
			}
			fmt.Fprintf(os.Stderr, "sync bind: %v\n", err)
			return 1
		}
		reportTokenPersistence(*token)
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return 0

	case "conflicts":
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		list, err := syncpkg.ListConflicts(db)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync conflicts: %v\n", err)
			return 1
		}
		if len(list) == 0 {
			fmt.Println("No sync conflicts.")
			return 0
		}
		b, _ := json.MarshalIndent(list, "", "  ")
		fmt.Println(string(b))
		return 0

	case "resolve":
		fs := flag.NewFlagSet("sync resolve", flag.ContinueOnError)
		keep := fs.Bool("keep-local", false, "keep the local value and re-base it for the next push")
		accept := fs.Bool("accept-remote", false, "apply the remote value and drop the local pending change")
		discard := fs.Bool("discard-local", false, "drop a poison/error conflict and its pending op")
		selectFields := fs.String("select", "", "comma-separated field=local|remote choices (field3 conflicts)")
		var pos, flagArgs []string
		raw := args[1:]
		for i := 0; i < len(raw); i++ {
			a := raw[i]
			if !strings.HasPrefix(a, "-") {
				pos = append(pos, a)
				continue
			}
			flagArgs = append(flagArgs, a)
			if (a == "--select" || a == "-select") && i+1 < len(raw) {
				i++
				flagArgs = append(flagArgs, raw[i])
			}
		}
		if err := fs.Parse(flagArgs); err != nil {
			return 1
		}
		chosen := 0
		for _, v := range []bool{*keep, *accept, *discard, strings.TrimSpace(*selectFields) != ""} {
			if v {
				chosen++
			}
		}
		if len(pos) != 1 || chosen != 1 {
			fmt.Fprintln(os.Stderr, "Usage: aipmc sync resolve <conflict-id> --keep-local | --accept-remote | --discard-local | --select field=local|remote,...")
			return 1
		}
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		if strings.TrimSpace(*selectFields) != "" {
			choices := map[string]string{}
			for _, part := range strings.Split(*selectFields, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				kv := strings.SplitN(part, "=", 2)
				if len(kv) != 2 {
					fmt.Fprintf(os.Stderr, "sync resolve: bad --select entry %q (want field=local|remote)\n", part)
					return 1
				}
				choices[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
			}
			if err := syncpkg.ResolveConflictSelect(db, pos[0], choices); err != nil {
				fmt.Fprintf(os.Stderr, "sync resolve: %v\n", err)
				return 1
			}
			fmt.Printf("Resolved %s (field_select).\n", pos[0])
			return 0
		}
		resolution := syncpkg.ResolveKeepLocal
		switch {
		case *accept:
			resolution = syncpkg.ResolveAcceptRemote
		case *discard:
			resolution = syncpkg.ResolveDiscardLocal
		}
		if err := syncpkg.ResolveConflict(db, pos[0], resolution); err != nil {
			fmt.Fprintf(os.Stderr, "sync resolve: %v\n", err)
			return 1
		}
		fmt.Printf("Resolved %s (%s).\n", pos[0], resolution)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "unknown sync command %q\n", args[0])
		return 1
	}
}

// resolveBindFlags fills empty --server/--token/--project-id values from the
// local .pmai/sync.json (project_id/server_url and ResolveToken), so a rebind
// can be done as `aipmc sync bind --yes`. Explicit flags/env still win.
func resolveBindFlags(cfg syncpkg.Config, serverURL, token, projectID string) (string, string, string) {
	if strings.TrimSpace(serverURL) == "" {
		serverURL = cfg.ServerURL
	}
	if strings.TrimSpace(projectID) == "" {
		projectID = cfg.ProjectID
	}
	if strings.TrimSpace(token) == "" {
		token = syncpkg.ResolveToken(cfg)
	}
	return serverURL, token, projectID
}

// bindTokenMissingMessage explains why `sync bind` has no usable token.
// Legacy plaintext tokens in sync.json are never used for auth, so point the
// user at the encrypted credential store instead.
func bindTokenMissingMessage(cfg syncpkg.Config) string {
	if strings.TrimSpace(cfg.Token) != "" {
		return "检测到 .pmai/sync.json 里旧的明文 token，已被忽略（不再用于认证）；请运行 `aipmc sync token set` 加密保存（或设置 AIPMC_SYNC_TOKEN / 解锁凭据库）后重试"
	}
	return "--token is required (or set AIPMC_SYNC_TOKEN / run `aipmc sync token set`)"
}

// reportTokenPersistence stores the token into the already-unlocked
// credential store (encrypted) and warns when it cannot be stored — plaintext
// tokens are never written to .pmai/sync.json.
func reportTokenPersistence(token string) {
	token = strings.TrimSpace(token)
	if token == "" {
		return
	}
	if cs := pmdb.GetCredentialStore(); cs != nil && len(cs.SessionPassword()) > 0 {
		cs.Set(syncpkg.SyncTokenKey, token)
		if err := cs.SaveToFile(); err == nil {
			fmt.Fprintln(os.Stderr, "✓ sync token 已加密保存到凭据库（aipmc-sync）")
			return
		}
	}
	if strings.TrimSpace(os.Getenv("AIPMC_SYNC_TOKEN")) != "" {
		return // env token is used by the worker; nothing needs to be stored
	}
	fmt.Fprintln(os.Stderr, "⚠️ 同步 token 未落盘（禁止明文写入 sync.json）；请运行 `aipmc sync token set <token>` 加密保存，否则后台 worker 需要 AIPMC_SYNC_TOKEN。")
}

// resolveSyncDeviceID returns the machine identity from --device-id, env
// AIPMC_DEVICE_ID, or ~/.aipmc/device_id (generated on first use).
func resolveSyncDeviceID(flagVal string) (string, error) {
	return syncpkg.ResolveDeviceID(flagVal)
}
