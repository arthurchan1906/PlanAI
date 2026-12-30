package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	pmdb "aipmc/db"
	"aipmc/store"
	syncpkg "aipmc/sync"
)

// syncCommand handles the M2a minimal command set: status | enable | disable | bind.
func syncCommand(args []string) int {
	if len(args) == 0 {
		fmt.Println("Usage: aipmc sync status | stats | audit | summaries list|publish|withdraw | enable [--server URL --yes] | disable [--abort-pending] | bind [--project-id ID] [--yes] [--discard-local] | conflicts | resolve <id> --keep-local|--accept-remote|--discard-local|--select field=local|remote,... | token status|set|clear")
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
	if args[0] == "summaries" {
		if err := syncSummariesCommand(dbPath, projectRoot, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "sync summaries:", err)
			return 1
		}
		return 0
	}
	if args[0] == "audit" {
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: aipmc sync audit")
			return 1
		}
		return syncAuditCommand(dbPath, projectRoot)
	}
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
		token := fs.String("token", "", "bearer token (default: encrypted credential store `aipmc sync token set`)")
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
		shared := 0
		for _, t := range slices.Sorted(maps.Keys(counts)) {
			shared += counts[t]
			fmt.Printf("  %-15s %d\n", t, counts[t])
		}
		fmt.Printf("  %-15s %d\n", "shared rows", shared)
		fmt.Printf("  %-15s %d\n", "all business rows", total)
		if !*yes {
			fmt.Println("Re-run with --yes to confirm and upload the shared rows as the baseline.")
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
		fs := flag.NewFlagSet("sync disable", flag.ContinueOnError)
		abortPending := fs.Bool("abort-pending", false, "cancel an in-flight sync enable that cannot be completed (keeps local data, clears the pending marker)")
		if err := fs.Parse(args[1:]); err != nil {
			return 1
		}
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "Usage: aipmc sync disable [--abort-pending]")
			return 1
		}
		db, err := pmdb.Open()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sync: %v\n", err)
			return 1
		}
		defer db.Close()
		if *abortPending {
			if err := syncpkg.AbortPendingEnable(db, projectRoot); err != nil {
				fmt.Fprintf(os.Stderr, "sync disable --abort-pending: %v\n", err)
				return 1
			}
			fmt.Println("Pending sync enable aborted (local data kept; capture disabled).")
			return 0
		}
		if err := syncpkg.DisableSync(db, projectRoot); err != nil {
			fmt.Fprintf(os.Stderr, "sync disable: %v\n", err)
			return 1
		}
		fmt.Println("Sync disabled (local data and pending outbox kept).")
		return 0

	case "bind":
		fs := flag.NewFlagSet("sync bind", flag.ContinueOnError)
		serverURL := fs.String("server", os.Getenv("AIPMC_SYNC_SERVER"), "aipmc-server base URL")
		token := fs.String("token", "", "bearer token (default: encrypted credential store `aipmc sync token set`)")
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
		if err := store.FlushDiscussionSpool(); err != nil {
			fmt.Fprintf(os.Stderr, "discussion spool flush warning: %v\n", err)
		}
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
		return "检测到 .pmai/sync.json 里旧的明文 token，已被忽略（不再用于认证）；请运行 `aipmc sync token set` 加密保存（或解锁凭据库）后重试"
	}
	return "--token is required (run `aipmc sync token set` to store it in the encrypted credential store)"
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
	fmt.Fprintln(os.Stderr, "⚠️ 同步 token 未落盘（禁止明文写入 sync.json）；请运行 `aipmc sync token set <token>` 加密保存，否则后台 worker 无法认证。")
}

// resolveSyncDeviceID returns the machine identity from --device-id, env
// AIPMC_DEVICE_ID, or ~/.aipmc/device_id (generated on first use).
func resolveSyncDeviceID(flagVal string) (string, error) {
	return syncpkg.ResolveDeviceID(flagVal)
}

// Exit 2 means the comparison completed and found drift. Exit 1 means there
// was no trustworthy result. Avoid normal Open() migrations and token adoption.
func syncAuditCommand(dbPath, root string) int {
	d, err := pmdb.OpenProjectSQL(dbPath, "?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		fmt.Fprintln(os.Stderr, "sync audit:", err)
		return 1
	}
	defer d.Close()
	var version int
	if err := d.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		fmt.Fprintln(os.Stderr, "sync audit:", err)
		return 1
	}
	if version != syncpkg.SchemaVersion {
		fmt.Fprintf(os.Stderr, "sync audit: expected local schema v%d, got v%d (run another aipmc command such as `aipmc sync status` once to migrate the local database first)\n", syncpkg.SchemaVersion, version)
		return 1
	}
	cfg, err := syncpkg.LoadConfig(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sync audit:", err)
		return 1
	}
	if err := syncpkg.ValidateServerURL(cfg.ServerURL); err != nil {
		fmt.Fprintln(os.Stderr, "sync audit:", err)
		return 1
	}
	token := syncpkg.ResolveToken(cfg)
	if token == "" {
		if strings.TrimSpace(cfg.Token) != "" {
			fmt.Fprintln(os.Stderr, "sync audit: 检测到 .pmai/sync.json 中的旧明文 token（已不再用于认证）；请先运行 `aipmc sync token set` 加密保存，或运行其它 sync 命令完成迁移")
		} else {
			fmt.Fprintln(os.Stderr, "sync audit: missing sync token")
		}
		return 1
	}
	client := syncpkg.NewClient(cfg.ServerURL, token)
	client.SetExpectedInstance(cfg.ServerID, cfg.InstanceGeneration)
	rep, err := syncpkg.Audit(context.Background(), d, client, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sync audit:", err)
		return 1
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		fmt.Fprintln(os.Stderr, "sync audit:", err)
		return 1
	}
	if !rep.Match {
		return 2
	}
	return 0
}

func syncSummariesCommand(path, root string, args []string) error {
	usage := errors.New("usage: aipmc sync summaries list [--session-id ID] | publish (--all | --session-id ID) [--yes] | withdraw --session-id ID --yes")
	if len(args) == 0 {
		return usage
	}
	fs := flag.NewFlagSet("sync summaries", flag.ContinueOnError)
	id := fs.String("session-id", "", "session ID")
	all := fs.Bool("all", false, "publish new summaries")
	yes := fs.Bool("yes", false, "confirm")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	idSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "session-id" {
			idSet = true
		}
	})
	if fs.NArg() != 0 || *id != strings.TrimSpace(*id) || (idSet && *id == "") {
		return usage
	}
	switch args[0] {
	case "list":
		if *all || *yes {
			return usage
		}
	case "publish":
		if *all == (*id != "") {
			return usage
		}
	case "withdraw":
		if *id == "" || *all || !*yes {
			return usage
		}
	default:
		return usage
	}
	db, err := pmdb.OpenPath(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if !*yes {
		enc := json.NewEncoder(os.Stdout)
		count := 0
		err := syncpkg.VisitSummaries(db, *id, args[0] == "publish", func(session, source, summary, created string) error {
			count++
			return enc.Encode(map[string]string{"session_id": session, "source": source, "summary": summary, "created_at": created})
		})
		if err != nil {
			return err
		}
		if args[0] == "publish" {
			fmt.Fprintf(os.Stderr, "待发布 %d 条。正文按原文共享，请检查敏感信息。加 --yes 确认执行时符合条件的记录。\n", count)
		}
		return nil
	}
	cfg, err := syncpkg.LoadConfig(root)
	if err != nil {
		return err
	}
	if !cfg.Enabled || cfg.PendingEnable || cfg.ProjectID == "" {
		return errors.New("请先完成同步绑定")
	}
	if args[0] == "withdraw" {
		if err := syncpkg.WithdrawSummary(db, *id); err != nil {
			return err
		}
		fmt.Println("撤回已排队。原始复盘和服务端历史仍保留。")
		return nil
	}
	n, err := syncpkg.PublishSummaries(db, *id, true)
	if err != nil {
		return err
	}
	fmt.Printf("已加入同步队列 %d 条总结。\n", n)
	return nil
}
