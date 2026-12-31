package api

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	pmdb "aipmc/db"
	"aipmc/proxy"
	"aipmc/u"
	"aipmc/web"
)

func (s *Server) handleGetConfig(w http.ResponseWriter) {
	cfg := pmdb.LoadConfig()
	gcfg := pmdb.LoadGlobalConfig()
	reg := pmdb.LoadModelRegistry()
	web.SendJSON(w, map[string]any{
		"ai_endpoint":           cfg.AIEndpoint,
		"ai_embedding_endpoint": cfg.AIEmbeddingEndpoint,
		"ai_model":              cfg.AIModel,
		"ai_chat_model":         cfg.AIChatModel,
		"ai_enabled":            cfg.AIEndpoint != "",
		"web_host":              cfg.WebHost,
		"web_port":              cfg.WebPort,
		"proxy_port":            gcfg.ProxyPort,
		"upstream_url":          gcfg.UpstreamURL,
		"proxy_model":           gcfg.ProxyModel,
		"proxy_log_dir":         gcfg.ProxyLogDir,
		"anthropic_url":         gcfg.AnthropicURL,
		"extra_env":             gcfg.ExtraEnv,
		"default_model":         gcfg.DefaultModel,
		"claude":                gcfg.Claude,
		"codex":                 gcfg.Codex,
		"gemini":                gcfg.Gemini,
		"opencode":              gcfg.OpenCode,
		"providers":             reg.Providers,
		"models":                reg.Models,
		"project_model":         cfg.Model,
		"agent_overrides":       cfg.AgentOverrides,
		"api_keys":              credentialKeyList(),
		"current_profile":       pmdb.CurrentProfile(),
		"all_profiles":          pmdb.ListProfiles(),
	})
}

// mapProfile round-trips a map[string]any through JSON to a typed struct.
func mapProfile[T any](m map[string]any) T {
	data, _ := json.Marshal(m)
	var p T
	json.Unmarshal(data, &p)
	return p
}

// validateExtraEnv restricts ExtraEnv keys to valid environment variable names
// and rejects control characters in values (NUL/CR/LF) that would corrupt the
// child environment or launcher data.
func validateExtraEnv(m map[string]string) error {
	for k, v := range m {
		if !validEnvKey(k) {
			return fmt.Errorf("invalid extra_env key %q", k)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("invalid extra_env value for %q: control characters are not allowed", k)
		}
	}
	return nil
}

func validEnvKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func (s *Server) handlePostConfig(w http.ResponseWriter, body map[string]any) {
	cfg := pmdb.LoadConfig()
	gcfg := pmdb.LoadGlobalConfig()
	if v := u.Str(body["ai_endpoint"]); v != "" {
		cfg.AIEndpoint = v
	}
	if v := u.Str(body["ai_embedding_endpoint"]); v != "" {
		cfg.AIEmbeddingEndpoint = v
	}
	if v := u.Str(body["ai_model"]); v != "" {
		cfg.AIModel = v
	}
	if v := u.Str(body["ai_chat_model"]); v != "" {
		cfg.AIChatModel = v
	}
	if v := u.Str(body["web_host"]); v != "" {
		cfg.WebHost = v
	}
	if v, ok := body["web_port"]; ok {
		if f, ok := v.(float64); ok {
			cfg.WebPort = int(f)
		}
	}
	if v, ok := body["proxy_port"]; ok {
		if f, ok := v.(float64); ok {
			gcfg.ProxyPort = int(f)
		}
	}
	if v := u.Str(body["upstream_url"]); v != "" {
		gcfg.UpstreamURL = v
	}
	// POST /pmai/config is a partial save: absent keys must preserve the
	// existing value. The web UI saves AI/model settings and proxy settings
	// independently, so unconditional assignment here would erase the other
	// group's configuration.
	if v, ok := body["proxy_model"]; ok {
		gcfg.ProxyModel = u.Str(v)
	}
	if v, ok := body["proxy_log_dir"]; ok {
		gcfg.ProxyLogDir = u.Str(v)
	}
	if v, ok := body["anthropic_url"]; ok {
		gcfg.AnthropicURL = u.Str(v)
	}

	// Parse per-agent profiles via json round-trip
	if v, ok := body["claude"].(map[string]any); ok {
		gcfg.Claude = mapProfile[pmdb.ClaudeProfile](v)
	}
	if v, ok := body["codex"].(map[string]any); ok {
		gcfg.Codex = mapProfile[pmdb.CodexProfile](v)
	}
	if v, ok := body["gemini"].(map[string]any); ok {
		gcfg.Gemini = mapProfile[pmdb.GeminiProfile](v)
	}
	if v, ok := body["opencode"].(map[string]any); ok {
		gcfg.OpenCode = mapProfile[pmdb.OpenCodeProfile](v)
	}

	if v, ok := body["extra_env"]; ok {
		if v == nil {
			gcfg.ExtraEnv = nil
		} else if m, ok := v.(map[string]any); ok {
			gcfg.ExtraEnv = make(map[string]string)
			for k, val := range m {
				if s, ok := val.(string); ok {
					gcfg.ExtraEnv[k] = s
				}
			}
		} else {
			web.SendError(w, 400, "extra_env must be a JSON object or null")
			return
		}
	}
	if err := validateExtraEnv(gcfg.ExtraEnv); err != nil {
		web.SendError(w, 400, err.Error())
		return
	}
	for _, m := range []map[string]string{gcfg.Claude.ExtraEnv, gcfg.Codex.ExtraEnv, gcfg.Gemini.ExtraEnv, gcfg.OpenCode.ExtraEnv} {
		if err := validateExtraEnv(m); err != nil {
			web.SendError(w, 400, err.Error())
			return
		}
	}
	// Handle new fields: default_model, project_model, agent_overrides
	if v := u.Str(body["project_model"]); v != "" {
		cfg.Model = v
	}
	if v := u.Str(body["default_model"]); v != "" {
		gcfg.DefaultModel = v
	}
	if v, ok := body["agent_overrides"]; ok {
		if raw, ok := v.(map[string]any); ok {
			cfg.AgentOverrides = map[string]pmdb.AgentOverride{}
			for k, val := range raw {
				if sub, ok := val.(map[string]any); ok {
					cfg.AgentOverrides[k] = pmdb.AgentOverride{
						Model:           u.Str(sub["model"]),
						EffortLevel:     u.Str(sub["effort_level"]),
						SubAgentModel:   u.Str(sub["sub_agent_model"]),
						OpusModel:       u.Str(sub["opus_model"]),
						SonnetModel:     u.Str(sub["sonnet_model"]),
						HaikuModel:      u.Str(sub["haiku_model"]),
						SmallFastModel:  u.Str(sub["small_fast_model"]),
						ReasoningEffort: u.Str(sub["reasoning_effort"]),
					}
				}
			}
		}
	}
	// Handle models.json as a partial registry patch. route/auth is preserved
	// for unchanged fields and validated before publication.
	if body["providers"] != nil || body["models"] != nil {
		existing, err := pmdb.LoadModelRegistryStrict()
		if err != nil {
			web.SendError(w, http.StatusConflict, "existing models.json is invalid; refusing partial save so it is not overwritten: "+err.Error())
			return
		}
		reg, changed, err := applyModelRegistryPatch(body, existing)
		if err != nil {
			web.SendError(w, 400, err.Error())
			return
		}
		if changed {
			if err := reg.Validate(); err != nil {
				web.SendError(w, 400, err.Error())
				return
			}
			if err := pmdb.SaveModelRegistry(reg); err != nil {
				web.SendError(w, 500, err.Error())
				return
			}
		}
	}

	if err := pmdb.SaveConfig(cfg); err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	if err := pmdb.SaveGlobalConfig(gcfg); err != nil {
		web.SendError(w, 500, err.Error())
		return
	}
	// Sync opencode.json provider models with the saved model list
	if cwd, err := os.Getwd(); err == nil {
		pmdb.SyncOpencodeModels(cwd, gcfg.OpenCode.Models)
	}
	s.deps.App.ReloadAI()

	// Update projects.json with the new web_port so serve can pick it up
	if cwd, err := os.Getwd(); err == nil {
		pmdb.SaveProject(pmdb.ProjectEntry{
			Path:      cwd,
			Name:      filepath.Base(cwd),
			WebPort:   cfg.WebPort,
			ProxyPort: gcfg.ProxyPort,
		})
	}

	// Reload proxy config if proxy is running (best-effort, ignore errors)
	go func() {
		req, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/__proxy/reload", gcfg.ProxyPort), nil)
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+proxy.LocalToken())
		req.Header.Set("Content-Type", "application/json")
		_, _ = http.DefaultClient.Do(req)
	}()

	web.SendJSON(w, map[string]any{"ok": true, "ai_enabled": cfg.AIEndpoint != ""})
}

// ── Credentials API ────────────────────────────────────────────────────

// credentialKeyList reports which providers have a credential configured
// (provider → true). It never returns key material or fragments of it.
func credentialKeyList() map[string]bool {
	store := pmdb.GetCredentialStore()
	if store == nil {
		return nil
	}
	out := map[string]bool{}
	for _, name := range store.List() {
		if store.Get(name) != "" {
			out[name] = true
		}
	}
	return out
}

// handleCredentials handles POST /pmai/credentials.
// Actions: unlock, lock, init, set, delete, passwd, list-profiles, create-profile, delete-profile
func (s *Server) handleCredentials(w http.ResponseWriter, body map[string]any) {
	action, _ := body["action"].(string)
	rawProfile, _ := body["profile"].(string)
	profile := rawProfile
	if profile == "" {
		profile = "default"
	}
	// Profile names are used in credentials.d filenames: validate at the API
	// boundary too so traversal attempts get a clear 400 instead of touching
	// arbitrary files (the store layer also validates centrally).
	switch action {
	case "create-profile", "delete-profile", "list-profiles":
		// These actions read the profile name separately below.
	default:
		if err := pmdb.ValidateProfileName(profile); err != nil {
			web.SendError(w, 400, err.Error())
			return
		}
	}

	switch action {
	case "unlock":
		password, _ := body["password"].(string)
		if password == "" {
			web.SendError(w, 400, "password required")
			return
		}
		store, err := pmdb.LoadCredentialsProfile([]byte(password), profile)
		if err != nil || store == nil {
			web.SendError(w, 401, "wrong password")
			return
		}
		store.UnlockSession([]byte(password))
		if old := pmdb.GetCredentialStore(); old != nil && old != store {
			old.Lock()
		}
		pmdb.SetCredentialStore(store)
		pmdb.MigrateSensitiveExtraEnv()
		web.SendJSON(w, map[string]any{"ok": true, "unlocked": len(store.List()), "timeout": 1800, "profile": profile})

	case "lock":
		pmdb.Lock()
		web.SendJSON(w, map[string]any{"ok": true})

	case "init":
		password, _ := body["password"].(string)
		if password == "" {
			web.SendError(w, 400, "password required")
			return
		}
		if pmdb.CredentialsExistForProfile(profile) {
			web.SendError(w, 409, "credentials already exist for profile "+profile)
			return
		}
		store := &pmdb.CredentialStore{Keys: map[string]string{}, Profile: profile}
		if err := pmdb.SaveCredentialsToProfile(store, []byte(password), profile); err != nil {
			web.SendError(w, 500, err.Error())
			return
		}
		web.SendJSON(w, map[string]any{"ok": true, "profile": profile})

	case "set":
		provider, _ := body["provider"].(string)
		key, _ := body["key"].(string)
		if provider == "" || key == "" {
			web.SendError(w, 400, "provider and key required")
			return
		}
		// password 为空时允许使用已解锁会话的会话密钥保存（UI 在解锁状态下不提示密码）
		password, _ := body["password"].(string)
		if password == "" {
			cs := pmdb.GetCredentialStore()
			if cs == nil {
				web.SendError(w, 401, "credential session locked or expired — unlock first or provide password")
				return
			}
			if cs.Profile != profile {
				web.SendError(w, 400, "profile mismatch: the unlocked session is for profile "+cs.Profile+"; provide the password for profile "+profile)
				return
			}
			cs.Set(provider, key)
			if err := cs.SaveToFile(); err != nil {
				web.SendError(w, 500, err.Error())
				return
			}
			log.Printf("[CRED] set key provider=%q keyPrefix=%s profile=%s (session)", provider, key[:min(8, len(key))], profile)
			web.SendJSON(w, map[string]any{"ok": true})
			return
		}
		store, err := pmdb.LoadCredentialsProfile([]byte(password), profile)
		if err != nil || store == nil {
			web.SendError(w, 401, "wrong password")
			return
		}
		store.Set(provider, key)
		store.Profile = profile
		if err := pmdb.SaveCredentialsToProfile(store, []byte(password), profile); err != nil {
			web.SendError(w, 500, err.Error())
			return
		}
		if old := pmdb.GetCredentialStore(); old != nil && old != store {
			old.Lock()
		}
		pmdb.SetCredentialStore(store)
		log.Printf("[CRED] set key provider=%q keyPrefix=%s profile=%s", provider, key[:min(8, len(key))], profile)
		web.SendJSON(w, map[string]any{"ok": true})

	case "delete":
		provider, _ := body["provider"].(string)
		if provider == "" {
			web.SendError(w, 400, "provider required")
			return
		}
		// password 为空时允许使用已解锁会话的会话密钥保存（UI 在解锁状态下不提示密码）
		password, _ := body["password"].(string)
		if password == "" {
			cs := pmdb.GetCredentialStore()
			if cs == nil {
				web.SendError(w, 401, "credential session locked or expired — unlock first or provide password")
				return
			}
			if cs.Profile != profile {
				web.SendError(w, 400, "profile mismatch: the unlocked session is for profile "+cs.Profile+"; provide the password for profile "+profile)
				return
			}
			cs.Remove(provider)
			if err := cs.SaveToFile(); err != nil {
				web.SendError(w, 500, err.Error())
				return
			}
			web.SendJSON(w, map[string]any{"ok": true})
			return
		}
		store, err := pmdb.LoadCredentialsProfile([]byte(password), profile)
		if err != nil || store == nil {
			web.SendError(w, 401, "wrong password")
			return
		}
		store.Remove(provider)
		store.Profile = profile
		if err := pmdb.SaveCredentialsToProfile(store, []byte(password), profile); err != nil {
			web.SendError(w, 500, err.Error())
			return
		}
		if old := pmdb.GetCredentialStore(); old != nil && old != store {
			old.Lock()
		}
		pmdb.SetCredentialStore(store)
		web.SendJSON(w, map[string]any{"ok": true})

	case "passwd":
		oldPass, _ := body["old_password"].(string)
		newPass, _ := body["new_password"].(string)
		if oldPass == "" || newPass == "" {
			web.SendError(w, 400, "old_password and new_password required")
			return
		}
		if err := pmdb.ChangePasswordForProfile([]byte(oldPass), []byte(newPass), profile); err != nil {
			web.SendError(w, 401, err.Error())
			return
		}
		// Invalidate any in-memory session for this profile: its cached
		// sessionKey still holds the OLD password and a later SaveToFile would
		// re-encrypt (and effectively revert) the profile with it.
		if cur := pmdb.GetCredentialStore(); cur != nil && cur.Profile == profile {
			pmdb.Lock()
		}
		web.SendJSON(w, map[string]any{"ok": true})

	case "list-profiles":
		web.SendJSON(w, map[string]any{
			"profiles": pmdb.ListProfiles(),
		})

	case "create-profile":
		name, _ := body["profile"].(string)
		password, _ := body["password"].(string)
		if name == "" || password == "" {
			web.SendError(w, 400, "profile name and password required")
			return
		}
		if err := pmdb.ValidateProfileName(name); err != nil {
			web.SendError(w, 400, err.Error())
			return
		}
		if err := pmdb.CreateProfile(name, password); err != nil {
			web.SendError(w, 409, err.Error())
			return
		}
		web.SendJSON(w, map[string]any{"ok": true, "profile": name})

	case "delete-profile":
		name, _ := body["profile"].(string)
		if name == "" {
			web.SendError(w, 400, "profile name required")
			return
		}
		if err := pmdb.ValidateProfileName(name); err != nil {
			web.SendError(w, 400, err.Error())
			return
		}
		if err := pmdb.DeleteProfile(name); err != nil {
			web.SendError(w, 400, err.Error())
			return
		}
		// Drop any in-memory session for the deleted profile so stale keys /
		// session password cannot be reused.
		if cur := pmdb.GetCredentialStore(); cur != nil && cur.Profile == name {
			pmdb.Lock()
		}
		web.SendJSON(w, map[string]any{"ok": true})

	default:
		web.SendError(w, 400, "unknown action: "+action)
	}
}
