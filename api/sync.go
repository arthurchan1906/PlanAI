package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
	"aipmc/web"
)

// handleSyncRoutes serves the Remote Sync (远程数据库同步) control panel API:
//
//	GET  /pmai/sync/status     当前设备同步状态 + 冲突列表
//	GET  /pmai/sync/conflicts  冲突列表
//	POST /pmai/sync/enable     主设备启用同步（无 yes 先返回预览）
//	POST /pmai/sync/bind       其他设备绑定基线（无 yes 先返回确认计数）
//	POST /pmai/sync/disable    停用同步
//	POST /pmai/sync/resolve    解决冲突
//	POST /pmai/sync/now        立即同步一次
//	POST /pmai/sync/token      保存/轮换本机同步 token（解锁凭据库时加密保存）
//	POST /pmai/sync/rebaseline 触发服务端 rebaseline（压缩 changes）
func (s *Server) handleSyncRoutes(w http.ResponseWriter, r *http.Request, method, path string, body map[string]any) bool {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	switch {
	case method == "GET" && path == "sync/status":
		s.syncAPIStatus(w, r)
	case method == "GET" && path == "sync/conflicts":
		s.syncAPIConflicts(w)
	case method == "POST" && path == "sync/enable":
		s.syncAPIEnable(w, r, body)
	case method == "POST" && path == "sync/bind":
		s.syncAPIBind(w, r, body)
	case method == "POST" && path == "sync/disable":
		s.syncAPIDisable(w)
	case method == "POST" && path == "sync/resolve":
		s.syncAPIResolve(w, body)
	case method == "POST" && path == "sync/now":
		s.syncAPINow(w, r)
	case method == "POST" && path == "sync/token":
		s.syncAPIToken(w, body)
	case method == "POST" && path == "sync/rebaseline":
		s.syncAPIRebaseline(w, r, body)
	default:
		return false
	}
	return true
}

// syncDBInfo resolves the project's database path and project root, honoring
// the API server's ProjectPath while still supporting PMAI_HOME env mode.
func (s *Server) syncDBInfo() (dbPath, projectRoot string, err error) {
	if s.deps.ProjectPath != "" {
		cand := filepath.Join(s.deps.ProjectPath, ".pmai", "data", "pmai.db")
		if _, statErr := os.Stat(cand); statErr == nil {
			return cand, s.deps.ProjectPath, nil
		}
	}
	dbPath, err = pmdb.FindPath()
	if err != nil {
		return "", "", err
	}
	return dbPath, pmdb.ProjectRoot(dbPath), nil
}

func resolveSyncTokenForAPI(bodyToken string, cfg syncpkg.Config) string {
	if t := strings.TrimSpace(bodyToken); t != "" {
		return t
	}
	return strings.TrimSpace(syncpkg.ResolveToken(cfg))
}

// tokenStoragePlan says how the sync token will be persisted without ever
// writing it to .pmai/sync.json in plaintext.
type tokenStoragePlan struct {
	source   string // "credential" (unlocked store) | "credential_master" | "env"
	password string
	profile  string
}

// planEncryptedToken validates — without saving anything — that the token can
// be stored encrypted once the remote operation succeeds:
//   - already-unlocked credential store → save there;
//   - master_password supplied → validate existing profile (or create later);
//   - AIPMC_SYNC_TOKEN env provides the token → nothing to store.
func (s *Server) planEncryptedToken(masterPassword string) (tokenStoragePlan, error) {
	if cs := pmdb.GetCredentialStore(); cs != nil && len(cs.SessionPassword()) > 0 {
		return tokenStoragePlan{source: "credential"}, nil
	}
	if mp := strings.TrimSpace(masterPassword); mp != "" {
		profile := strings.TrimSpace(os.Getenv("AIPMC_CREDENTIALS_PROFILE"))
		if profile == "" {
			profile = "default"
		}
		if pmdb.CredentialsExistForProfile(profile) {
			st, err := pmdb.LoadCredentialsProfile([]byte(mp), profile)
			if err != nil || st == nil {
				return tokenStoragePlan{}, errors.New("凭据库主密码不正确（profile " + profile + "）")
			}
		}
		return tokenStoragePlan{source: "credential_master", password: mp, profile: profile}, nil
	}
	if strings.TrimSpace(os.Getenv("AIPMC_SYNC_TOKEN")) != "" {
		return tokenStoragePlan{source: "env"}, nil
	}
	return tokenStoragePlan{}, errors.New("token 不允许明文保存：请在表单填写主密码（master_password）以加密存入凭据库，或先解锁凭据库（Settings）/ 设置 AIPMC_SYNC_TOKEN")
}

// apply persists the token according to the plan. Call it only AFTER the
// remote enable/bind succeeded (or directly for token rotation), so a failed
// or rejected operation never overwrites the existing credential.
func (p tokenStoragePlan) apply(root, token string) (stored bool, err error) {
	switch p.source {
	case "credential":
		cs := pmdb.GetCredentialStore()
		cs.Set(syncpkg.SyncTokenKey, token)
		if err := cs.SaveToFile(); err != nil {
			return false, fmt.Errorf("保存加密 token 失败: %w", err)
		}
		return true, nil
	case "credential_master":
		if err := syncpkg.SetCredentialToken(root, p.profile, p.password, token); err != nil {
			return false, fmt.Errorf("保存加密 token 失败: %w", err)
		}
		return true, nil
	default:
		return false, nil
	}
}

func bodyBool(body map[string]any, key string) bool {
	if v, ok := body[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

func (s *Server) syncAPIStatus(w http.ResponseWriter, r *http.Request) {
	dbPath, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	defer db.Close()
	st, err := syncpkg.Status(r.Context(), db, root)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	out := map[string]any{
		"ok":           true,
		"project_root": root,
		"db_path":      dbPath,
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
	ts := syncpkg.InspectTokenSource(st.Config)
	out["token_source"] = ts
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
	if list, cerr := syncpkg.ListConflicts(db); cerr == nil {
		if list == nil {
			list = []syncpkg.Conflict{}
		}
		out["conflicts"] = list
	}
	web.SendJSON(w, out)
}

func (s *Server) syncAPIConflicts(w http.ResponseWriter) {
	dbPath, _, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	defer db.Close()
	list, err := syncpkg.ListConflicts(db)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	if list == nil {
		list = []syncpkg.Conflict{}
	}
	web.SendJSON(w, map[string]any{"ok": true, "conflicts": list})
}

func (s *Server) syncAPIEnable(w http.ResponseWriter, r *http.Request, body map[string]any) {
	dbPath, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	cfg, _ := syncpkg.LoadConfig(root)
	serverURL := strings.TrimSpace(pstr(body, "server_url", cfg.ServerURL))
	if serverURL == "" {
		web.SendError(w, 400, "server_url is required")
		return
	}
	token := resolveSyncTokenForAPI(pstr(body, "token", ""), cfg)
	if token == "" {
		web.SendError(w, 400, "sync token is required (enter it above or set AIPMC_SYNC_TOKEN)")
		return
	}
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	defer db.Close()

	if !bodyBool(body, "yes") {
		counts, pErr := syncpkg.PreviewCounts(db)
		if pErr != nil {
			web.SendError(w, 500, pErr.Error())
			return
		}
		_, total, tErr := syncpkg.BusinessCounts(db)
		if tErr != nil {
			web.SendError(w, 500, tErr.Error())
			return
		}
		web.SendJSON(w, map[string]any{
			"ok":               true,
			"requires_confirm": true,
			"preview":          map[string]any{"counts": counts, "total": total},
		})
		return
	}

	projectID := strings.TrimSpace(pstr(body, "project_id", ""))
	if projectID == "" {
		projectID, err = pmdb.EnsureProjectID(root)
		if err != nil {
			web.SendError(w, 500, err.Error())
			return
		}
	}
	dev, err := syncpkg.ResolveDeviceID(pstr(body, "device_id", ""))
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	// Plaintext tokens are never persisted: require encrypted storage (or an
	// env-provided token) before enabling so the background worker can auth.
	// Validate now, but only persist the token AFTER EnableSync succeeds.
	plan, terr := s.planEncryptedToken(pstr(body, "master_password", ""))
	if terr != nil {
		web.SendError(w, 400, terr.Error())
		return
	}
	name := pstr(body, "name", filepath.Base(root))
	res, err := syncpkg.EnableSync(r.Context(), syncpkg.EnableOptions{
		DB: db, DBPath: dbPath, ProjectRoot: root,
		ServerURL: serverURL, Token: token,
		ProjectID: projectID, DeviceID: dev, ProjectName: name,
	})
	if err != nil {
		web.SendError(w, 400, err.Error())
		return
	}
	storedToken, perr := plan.apply(root, token)
	if perr != nil {
		web.SendError(w, 500, perr.Error()+"（同步已启用，但 token 未能保存；请重新保存 token）")
		return
	}
	if s.deps.SyncStart != nil {
		s.deps.SyncStart()
	}
	out := map[string]any{"ok": true, "project_id": projectID, "result": res, "token_stored": storedToken}
	web.SendJSON(w, out)
}

func (s *Server) syncAPIBind(w http.ResponseWriter, r *http.Request, body map[string]any) {
	dbPath, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	cfg, _ := syncpkg.LoadConfig(root)
	serverURL := strings.TrimSpace(pstr(body, "server_url", cfg.ServerURL))
	projectID := strings.TrimSpace(pstr(body, "project_id", cfg.ProjectID))
	if serverURL == "" || projectID == "" {
		web.SendError(w, 400, "server_url and project_id are required")
		return
	}
	token := resolveSyncTokenForAPI(pstr(body, "token", ""), cfg)
	if token == "" {
		web.SendError(w, 400, "sync token is required (enter it above or set AIPMC_SYNC_TOKEN)")
		return
	}
	dev, err := syncpkg.ResolveDeviceID(pstr(body, "device_id", ""))
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	yes := bodyBool(body, "yes")
	discardLocal := bodyBool(body, "discard_local")

	// Plaintext tokens are never persisted (same rule as enable). Validate the
	// storage plan up front, but only persist the token after Bind succeeds so
	// a failed bind never overwrites an existing credential.
	plan, terr := s.planEncryptedToken(pstr(body, "master_password", ""))
	if terr != nil {
		web.SendError(w, 400, terr.Error())
		return
	}

	// bind replaces pmai.db on disk: stop the background worker and drop
	// cached/shared DB handles first — for every bind call, including the
	// no-confirm first-bind path where no local data exists.
	stopped := false
	if s.deps.SyncStop != nil {
		s.deps.SyncStop()
		stopped = true
		pmdb.ResetSharedForTest()
	}
	restart := func() {
		if stopped && s.deps.SyncStart != nil {
			s.deps.SyncStart()
		}
	}

	res, err := syncpkg.Bind(r.Context(), syncpkg.BindOptions{
		ProjectRoot: root, DBPath: dbPath,
		ServerURL: serverURL, Token: token, ProjectID: projectID, DeviceID: dev,
		AllowDiscard: yes, HardDiscard: discardLocal && yes,
	})
	if err != nil {
		var ce *syncpkg.ConfirmError
		if errors.As(err, &ce) {
			restart()
			web.SendJSON(w, map[string]any{
				"ok":               true,
				"requires_confirm": true,
				"confirm": map[string]any{
					"local_counts":    ce.Local,
					"baseline_counts": ce.Baseline,
					"local_total":     ce.LocalTotal,
					"baseline_total":  ce.BaselineTotal,
					"rebind":          ce.Rebind,
				},
			})
			return
		}
		restart()
		web.SendError(w, 400, err.Error())
		return
	}
	// Persist the token only after Bind succeeded; then start the worker
	// against the new database (even when no worker was previously running).
	storedToken, perr := plan.apply(root, token)
	if s.deps.SyncStart != nil {
		s.deps.SyncStart()
	}
	if perr != nil {
		web.SendError(w, 500, perr.Error()+"（已绑定，但 token 未能保存；请重新保存 token）")
		return
	}
	web.SendJSON(w, map[string]any{"ok": true, "result": res, "token_stored": storedToken})
}

func (s *Server) syncAPIDisable(w http.ResponseWriter) {
	dbPath, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	stopped := false
	if s.deps.SyncStop != nil {
		s.deps.SyncStop()
		stopped = true
	}
	ok := false
	defer func() {
		// Disable failed (e.g. DB error): restore the worker so sync isn't
		// silently dead until the next serve restart.
		if stopped && !ok && s.deps.SyncStart != nil {
			s.deps.SyncStart()
		}
	}()
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	defer db.Close()
	if err := syncpkg.DisableSync(db, root); err != nil {
		web.SendError(w, 400, err.Error())
		return
	}
	ok = true
	web.SendJSON(w, map[string]any{"ok": true})
}

func (s *Server) syncAPIResolve(w http.ResponseWriter, body map[string]any) {
	dbPath, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	_ = root
	id := strings.TrimSpace(pstr(body, "id", ""))
	if id == "" {
		web.SendError(w, 400, "id is required")
		return
	}
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	defer db.Close()

	mode := strings.TrimSpace(pstr(body, "mode", ""))
	switch mode {
	case "keep_local":
		err = syncpkg.ResolveConflict(db, id, syncpkg.ResolveKeepLocal)
	case "accept_remote":
		err = syncpkg.ResolveConflict(db, id, syncpkg.ResolveAcceptRemote)
	case "discard_local":
		err = syncpkg.ResolveConflict(db, id, syncpkg.ResolveDiscardLocal)
	case "select":
		choices := map[string]string{}
		if m, ok := body["fields"].(map[string]any); ok {
			for k, v := range m {
				if sv, ok := v.(string); ok {
					choices[k] = sv
				}
			}
		}
		if len(choices) == 0 {
			web.SendError(w, 400, "fields is required for select mode (field=local|remote)")
			return
		}
		err = syncpkg.ResolveConflictSelect(db, id, choices)
	default:
		web.SendError(w, 400, "mode must be keep_local | accept_remote | discard_local | select")
		return
	}
	if err != nil {
		web.SendError(w, 400, err.Error())
		return
	}
	web.SendJSON(w, map[string]any{"ok": true})
}

func (s *Server) syncAPINow(w http.ResponseWriter, r *http.Request) {
	dbPath, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	cfg, err := syncpkg.LoadConfig(root)
	if err != nil || !cfg.Enabled || cfg.ServerURL == "" || cfg.ProjectID == "" {
		web.SendError(w, 400, "sync is not enabled for this project")
		return
	}
	token := strings.TrimSpace(syncpkg.ResolveToken(cfg))
	if token == "" {
		web.SendError(w, 400, "sync token is missing (set AIPMC_SYNC_TOKEN or save a token)")
		return
	}
	// Pause the background worker for the duration of the manual cycle so the
	// two don't interleave (worker restarts right after).
	if s.deps.SyncStop != nil {
		s.deps.SyncStop()
	}
	defer func() {
		if s.deps.SyncStart != nil {
			s.deps.SyncStart()
		}
	}()
	// SyncStop only stops this serve process. Exclude a separate daemon
	// for the entire cycle, releasing before the deferred worker restart.
	lock, err := pmdb.AcquireProcessLock(filepath.Join(root, ".pmai", "sync", "daemon.lock"))
	if errors.Is(err, pmdb.ErrLockHeld) {
		web.SendError(w, http.StatusConflict, "another process owns project sync")
		return
	}
	if err != nil {
		web.SendError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer lock.Release()
	db, err := pmdb.OpenPath(dbPath)
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	defer db.Close()
	client := syncpkg.NewDynamicClient(cfg.ServerURL, root)
	stats, err := syncpkg.SyncOnce(r.Context(), syncpkg.WorkerOptions{
		DB: db, ProjectID: cfg.ProjectID, Client: client, BaselineEpoch: cfg.BaselineEpoch,
	})
	if err != nil {
		web.SendError(w, 400, err.Error())
		return
	}
	web.SendJSON(w, map[string]any{"ok": true, "stats": stats})
}

// syncAPIToken saves (or rotates) the local sync bearer token without
// re-enabling/re-binding. When the credential store is unlocked in this
// process the token is stored encrypted (aipmc-sync) and removed from
// .pmai/sync.json; otherwise it falls back to the 0600 .pmai/sync.json field.
func (s *Server) syncAPIToken(w http.ResponseWriter, body map[string]any) {
	_, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	token := strings.TrimSpace(pstr(body, "token", ""))
	if token == "" {
		web.SendError(w, 400, "token is required")
		return
	}
	plan, terr := s.planEncryptedToken(pstr(body, "master_password", ""))
	if terr != nil {
		web.SendError(w, 400, terr.Error())
		return
	}
	stored, perr := plan.apply(root, token)
	if perr != nil {
		web.SendError(w, 500, perr.Error())
		return
	}
	// Clear any legacy plaintext token left in sync.json from older versions.
	if cfg, cerr := syncpkg.LoadConfig(root); cerr == nil && cfg.Token != "" {
		cfg.Token = ""
		if err := syncpkg.SaveConfig(root, cfg); err != nil {
			web.SendError(w, 500, err.Error())
			return
		}
	}
	// Restart the worker so it picks up the new token immediately (the
	// dynamic client would also pick it up on the next request).
	if s.deps.SyncStop != nil {
		s.deps.SyncStop()
	}
	if s.deps.SyncStart != nil {
		s.deps.SyncStart()
	}
	storage := "credential"
	if !stored {
		storage = "env" // AIPMC_SYNC_TOKEN covers the worker; nothing stored
	}
	web.SendJSON(w, map[string]any{"ok": true, "storage": storage})
}

func (s *Server) syncAPIRebaseline(w http.ResponseWriter, r *http.Request, body map[string]any) {
	_, root, err := s.syncDBInfo()
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	cfg, err := syncpkg.LoadConfig(root)
	if err != nil || cfg.ServerURL == "" || cfg.ProjectID == "" {
		web.SendError(w, 400, "sync is not configured for this project")
		return
	}
	if !bodyBool(body, "confirm") {
		web.SendError(w, 400, "confirm is required (this forces every device to re-bind)")
		return
	}
	token := resolveSyncTokenForAPI(pstr(body, "token", ""), cfg)
	if token == "" {
		web.SendError(w, 400, "sync token is missing")
		return
	}
	endpoint := strings.TrimRight(cfg.ServerURL, "/") + "/api/v1/projects/" + url.PathEscape(cfg.ProjectID) + "/sync/rebaseline"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, strings.NewReader(`{"confirm":true}`))
	if err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
	if err != nil {
		web.SendError(w, 502, err.Error())
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		web.SendError(w, resp.StatusCode, strings.TrimSpace(string(raw)))
		return
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		web.SendError(w, 502, "invalid rebaseline response: "+err.Error())
		return
	}
	out["ok"] = true
	web.SendJSON(w, out)
}
