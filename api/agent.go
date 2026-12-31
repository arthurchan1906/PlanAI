package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	pmdb "aipmc/db"
	"aipmc/proxy"
	"aipmc/u"
	"aipmc/web"
)

type agentSession struct {
	Agent     string `json:"agent"`
	StartedAt int64  `json:"started_at"`
}

func (s *Server) ensureSessionGC() {
	s.sessionsInit.Do(func() {
		go func() {
			for {
				time.Sleep(60 * time.Second)
				s.sessionsMu.Lock()
				cutoff := time.Now().Add(-24 * time.Hour).Unix()
				filtered := s.sessions[:0]
				for _, sess := range s.sessions {
					if sess.StartedAt >= cutoff {
						filtered = append(filtered, sess)
					}
				}
				s.sessions = filtered
				s.sessionsMu.Unlock()
			}
		}()
	})
}

// handleAgentLaunch starts an AI coding agent in a native terminal window.
// POST /pmai/agent/launch  {"agent": "claude"|"codex"|"gemini"}
func (s *Server) handleAgentLaunch(w http.ResponseWriter, body map[string]any) {
	agentName, _ := body["agent"].(string)
	if agentName == "" {
		web.SendError(w, 400, "缺少 'agent' 字段 (claude/codex/gemini/opencode)")
		return
	}
	agentName = strings.ToLower(agentName)

	gcfg := pmdb.LoadGlobalConfig()
	cfg := pmdb.LoadConfig()
	proxyPort := gcfg.ProxyPort
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", proxyPort)
	// Resolve effective agent config: global profile + project-level overrides
	rt, err := pmdb.ResolveAgentConfig(agentName, gcfg, cfg)
	if err != nil {
		web.SendError(w, 400, fmt.Sprintf("agent 配置错误: %v", err))
		return
	}

	// codex: write its proxy profile as a launch side effect (kept here, not in
	// buildAgentCmd, so the pure command builder stays side-effect-free).
	if agentName == "codex" || agentName == "openai-codex" {
		effort := rt.ReasoningEffort
		if effort == "" {
			effort = "medium"
		}
		if err := codexWriteProxyProfile(proxyURL, rt.Model, effort); err != nil {
			web.SendError(w, 500, fmt.Sprintf("Codex 配置失败: %v", err))
			return
		}
	}

	// Launch inside the web-served project, not the serve process cwd — when
	// multiple `aipmc serve` instances run, os.Getwd() alone lands agents in
	// the wrong directory.
	workDir := s.deps.ProjectPath
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	cmd, envOverrides, err := buildAgentCmd(agentName, proxyURL, rt, workDir)
	if err != nil {
		web.SendError(w, 400, err.Error())
		return
	}

	essential := essentialSystemEnv()
	// Apply only non-sensitive extra env vars. Long-term provider/device
	// credentials stay in the local proxy/credential store; an agent must not
	// inherit them through its environment or launch spec.
	envOverrides = append(envOverrides, agentSafeEnvOverrides(rt.ExtraEnv)...)
	cmd.Env = append(essential, envOverrides...)

	if err := launchInTerminal(cmd, envOverrides); err != nil {
		web.SendError(w, 500, fmt.Sprintf("启动失败: %v", err))
		return
	}

	s.ensureSessionGC()
	s.sessionsMu.Lock()
	s.sessions = append(s.sessions, agentSession{
		Agent:     agentName,
		StartedAt: time.Now().Unix(),
	})
	s.sessionsMu.Unlock()

	web.SendJSON(w, map[string]any{"ok": true, "agent": agentName})
}

// agentSafeEnvOverrides returns deterministic, non-sensitive ExtraEnv entries
// for launching an agent. Sensitive-looking keys and cred:// references are
// deliberately omitted; agents authenticate through the local proxy.
func agentSafeEnvOverrides(extra map[string]string) []string {
	if len(extra) == 0 {
		return nil
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		v := extra[k]
		if pmdb.IsSensitiveEnvKey(k) || strings.HasPrefix(v, pmdb.SensitiveEnvRefPrefix) {
			u.LogShared("AGENT", "skip sensitive extra_env %s for launch; agent must use local proxy", k)
			continue
		}
		out = append(out, k+"="+pmdb.ResolveEnvValue(v))
	}
	return out
}

// buildAgentCmd constructs the exec.Cmd (and env overrides) that launches an AI
// coding agent. projectDir is the working directory the agent runs in. It has
// no side effects (no profile/file writes) so it is unit-testable.
func buildAgentCmd(agentName, proxyURL string, rt pmdb.AgentRuntime, projectDir string) (*exec.Cmd, []string, error) {
	var cmd *exec.Cmd
	var envOverrides []string
	switch agentName {
	case "claude", "claude-code":
		cmd = exec.Command("claude")
		envOverrides = []string{
			"ANTHROPIC_BASE_URL=" + proxyURL,
			"ANTHROPIC_AUTH_TOKEN=local",
		}
		if rt.Model != "" {
			envOverrides = append(envOverrides, "ANTHROPIC_MODEL="+pmdb.LoadModelRegistry().ResolveModelForProtocol(rt.Model, "anthropic"))
		}
		if rt.SubAgentModel != "" {
			envOverrides = append(envOverrides, "CLAUDE_CODE_SUBAGENT_MODEL="+rt.SubAgentModel)
		}
		if rt.OpusModel != "" {
			envOverrides = append(envOverrides, "ANTHROPIC_DEFAULT_OPUS_MODEL="+rt.OpusModel)
		}
		if rt.SonnetModel != "" {
			envOverrides = append(envOverrides, "ANTHROPIC_DEFAULT_SONNET_MODEL="+rt.SonnetModel)
		}
		if rt.HaikuModel != "" {
			envOverrides = append(envOverrides, "ANTHROPIC_DEFAULT_HAIKU_MODEL="+rt.HaikuModel)
		}
		if rt.SmallFastModel != "" {
			envOverrides = append(envOverrides, "ANTHROPIC_SMALL_FAST_MODEL="+rt.SmallFastModel)
		}
		if rt.EffortLevel != "" {
			envOverrides = append(envOverrides, "CLAUDE_CODE_EFFORT_LEVEL="+rt.EffortLevel)
		}
	case "codex", "openai-codex":
		cmd = exec.Command("codex", "-p", "proxy")
		envOverrides = []string{
			"OPENAI_API_KEY=local",
		}
	case "gemini", "gemini-cli":
		cmd = exec.Command("gemini")
		envOverrides = []string{
			"GEMINI_API_KEY=local",
			"GOOGLE_API_KEY=local",
			"GEMINI_API_BASE=" + proxyURL,
			"GOOGLE_API_BASE=" + proxyURL,
			"GOOGLE_GEMINI_BASE_URL=" + proxyURL,
		}
	case "opencode", "oc":
		if rt.Model != "" {
			cmd = exec.Command("opencode", "--model", "aipm/"+rt.Model)
		} else {
			cmd = exec.Command("opencode")
		}
		envOverrides = nil
	default:
		return nil, nil, fmt.Errorf("未知 agent: %s (支持 claude/codex/gemini/opencode)", agentName)
	}
	cmd.Dir = projectDir
	return cmd, envOverrides, nil
}

// handleAgentCmd returns the shell command to launch an agent so users can
// copy and run it manually (useful on Windows where auto-launch may not work).
// GET /pmai/web/agent/cmd?agent=claude
func (s *Server) handleAgentCmd(w http.ResponseWriter, agentName string) {
	agentName = strings.ToLower(agentName)
	if agentName == "" {
		web.SendError(w, 400, "缺少 'agent' 参数")
		return
	}

	gcfg := pmdb.LoadGlobalConfig()
	cfg := pmdb.LoadConfig()
	proxyPort := gcfg.ProxyPort
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", proxyPort)
	rt, err := pmdb.ResolveAgentConfig(agentName, gcfg, cfg)
	if err != nil {
		web.SendError(w, 400, fmt.Sprintf("agent 配置错误: %v", err))
		return
	}

	var envs []string
	var cmdLine string
	switch agentName {
	case "claude", "claude-code":
		envs = append(envs, "ANTHROPIC_BASE_URL="+proxyURL, "ANTHROPIC_AUTH_TOKEN=local")
		if rt.Model != "" {
			envs = append(envs, "ANTHROPIC_MODEL="+pmdb.LoadModelRegistry().ResolveModelForProtocol(rt.Model, "anthropic"))
		}
		cmdLine = "claude"
	case "codex", "openai-codex":
		cmdLine = "codex -p proxy"
		envs = append(envs, "OPENAI_API_KEY=local")
	case "gemini", "gemini-cli":
		envs = append(envs,
			"GEMINI_API_KEY=local", "GOOGLE_API_KEY=local",
			"GEMINI_API_BASE="+proxyURL, "GOOGLE_API_BASE="+proxyURL, "GOOGLE_GEMINI_BASE_URL="+proxyURL,
		)
		cmdLine = "gemini"
	case "opencode", "oc":
		if rt.Model != "" {
			cmdLine = "opencode --model aipm/" + rt.Model
		} else {
			cmdLine = "opencode"
		}
	default:
		web.SendError(w, 400, "未知 agent: "+agentName)
		return
	}

	// Build Unix and Windows command strings
	unixCmd := strings.Join(envs, " ") + " " + cmdLine
	winCmd := strings.Join(envs, " && set ") + " && " + cmdLine
	if len(envs) > 0 {
		winCmd = "set " + winCmd
	}

	web.SendJSON(w, map[string]any{
		"agent":   agentName,
		"unix":    unixCmd,
		"win":     winCmd,
		"cmdline": cmdLine,
		"envs":    envs,
	})
}

func (s *Server) handleAgentSessions(w http.ResponseWriter) {
	s.ensureSessionGC()
	s.sessionsMu.Lock()
	list := make([]agentSession, len(s.sessions))
	copy(list, s.sessions)
	s.sessionsMu.Unlock()
	if list == nil {
		list = []agentSession{}
	}
	web.SendJSON(w, map[string]any{"sessions": list})
}

// SyncCodexProxyProfile refreshes only the proxy profile, leaving the user's
// default config, hooks and credentials alone.
func SyncCodexProxyProfile() error {
	g := pmdb.LoadGlobalConfig()
	// An empty base config is valid during setup. The writer checks the
	// current routing override before falling back to the default model.
	rt, _ := pmdb.ResolveAgentConfig("codex", g, pmdb.LoadConfig())
	return WriteCodexProxyProfile(fmt.Sprintf("http://127.0.0.1:%d", g.ProxyPort), rt.Model, rt.ReasoningEffort)
}

// SwitchAgentModel updates the routing override. Existing Codex sessions
// retain their client-side context budgets until restarted.
func SwitchAgentModel(agent, model string) error {
	if err := pmdb.SaveCurrentModel(agent, model); err != nil {
		return err
	}
	if agent == "codex" {
		if err := SyncCodexProxyProfile(); err != nil {
			return fmt.Errorf("模型已切换，Codex 代理配置同步失败: %w", err)
		}
	}
	return nil
}

func codexWriteProxyProfile(proxyURL, model, reasoningEffort string) error {
	return WriteCodexProxyProfile(proxyURL, model, reasoningEffort)
}

// CodexHome follows the CLI's profile discovery rules.
func CodexHome() (string, error) {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

// WriteCodexProxyProfile updates ~/.codex/proxy.config.toml (the `codex -p proxy`
// profile) in place, preserving codex-managed state instead of overwriting the
// whole file on every launch. It refreshes only the model/endpoint fields and
// guarantees the [mcp_servers.aipm] root table exists.
//
// Why: codex treats this profile file as a writable config layer and persists
// hook trust records ([hooks.state]) and MCP tool overrides
// ([mcp_servers.aipm.tools.*]) into it. An overwrite loses hook trust — codex
// then prompts "Hooks need review" on every start. Worse, if a tools sub-table
// survives without the root table, codex rejects the profile with
// "invalid transport in mcp_servers.aipm" when writing trust, so the trust can
// never persist.
func WriteCodexProxyProfile(proxyURL, model, reasoningEffort string) error {
	codexDir, err := CodexHome()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(codexDir, 0755); err != nil {
		return err
	}
	if override := pmdb.LoadCurrentModel("codex"); override != "" {
		model = override
	}
	if model == "" {
		model = "gpt-5.1"
	}
	if reasoningEffort == "" {
		reasoningEffort = "medium"
	}

	profilePath := filepath.Join(codexDir, "proxy.config.toml")
	existing, err := os.ReadFile(profilePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	deepseek := proxy.DeepSeekCodexModel(model)
	if deepseek != nil && reasoningEffort == "medium" {
		reasoningEffort = "high"
	}
	merged := mergeCodexProxyProfile(string(existing), model, reasoningEffort, proxyURL)
	merged = configureAlphaSearch(merged, deepseek != nil)
	merged, err = configureCodexCatalog(merged, codexDir, deepseek)
	if err != nil {
		return err
	}
	if merged == string(existing) {
		return nil
	}
	return os.WriteFile(profilePath, []byte(merged), 0644)
}

// Preserve explicit user choices, including web_search = "disabled".
// Only remove our own marked defaults when switching away from DeepSeek.
func configureAlphaSearch(profile string, enabled bool) string {
	const suffix = " = true # aipmc:alpha"
	for _, field := range []struct{ section, key string }{
		{"[model_providers.custom]", "supports_standalone_web_search"},
		{"[features]", "standalone_web_search"},
	} {
		lines := strings.Split(profile, "\n")
		section := ""
		at := -1
		found := false
		for i, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				section, _, _ = strings.Cut(line, "#")
				section = strings.TrimSpace(section)
				if section == field.section {
					at = i + 1
				}
			}
			key, _, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key = strings.TrimSpace(key)
			if section == "" && (key == strings.Trim(field.section, "[]")+"."+field.key || key == strings.Trim(field.section, "[]")) {
				found = true
			}
			if section == field.section && key == field.key {
				found = true
				if !enabled && line == field.key+suffix {
					lines = append(lines[:i], lines[i+1:]...)
				}
				break
			}
		}
		if enabled && !found {
			if at < 0 {
				lines = append(lines, field.section, field.key+suffix, "")
			} else {
				lines = insertLines(lines, at, []string{field.key + suffix})
			}
		}
		profile = strings.Join(lines, "\n")
	}
	return profile
}

// Keep the catalog scoped to -p proxy. A top-level model_context_window
// would also apply to smaller models selected via /model.
func configureCodexCatalog(profile, dir string, selected map[string]any) (string, error) {
	path := filepath.Join(dir, "aipmc.models.json")
	entry := fmt.Sprintf("model_catalog_json = %q", filepath.ToSlash(path))
	lines := strings.Split(profile, "\n")
	idx := len(lines)
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			idx = i
			break
		}
		key, _, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(key) == "model_catalog_json" {
			if line != entry {
				return profile, nil
			} // user-owned catalog
			lines = append(lines[:i], lines[i+1:]...)
			idx = i
			break
		}
	}
	if selected == nil {
		return strings.Join(lines, "\n"), nil
	}
	models := proxy.NewModelRouter().ListCodexModels()
	found := false
	for _, m := range models {
		if m["slug"] == selected["slug"] {
			found = true
			break
		}
	}
	if !found {
		models = append(models, selected)
	}
	data, err := json.MarshalIndent(map[string]any{"models": models}, "", "  ")
	if err != nil {
		return "", err
	}
	if old, err := os.ReadFile(path); err != nil || string(old) != string(data) {
		if err := os.WriteFile(path, data, 0600); err != nil {
			return "", err
		}
	}
	return strings.Join(insertLines(lines, idx, []string{entry}), "\n"), nil
}

const codexProfileHeader = `# Codex proxy profile — auto-generated by AIPM Agent Launcher
# Usage: codex -p proxy exec "prompt"
`

// mergeCodexProxyProfile merges aipm's model fields into an existing codex
// proxy profile. Unknown sections (hooks.state, mcp_servers, tui.*, ...) are
// kept byte-for-byte.
func mergeCodexProxyProfile(existing, model, reasoningEffort, proxyURL string) string {
	if strings.TrimSpace(existing) == "" {
		return fmt.Sprintf(`%smodel = %q
model_provider = "custom"
model_reasoning_effort = %q

[model_providers.custom]
name = "AIPMC Proxy"
base_url = "%s/v1"
env_key_instructions = "not needed for local proxy"

[mcp_servers.aipm]
command = "aipmc"
args = ["mcp"]
`, codexProfileHeader, model, reasoningEffort, proxyURL)
	}

	lines := strings.Split(existing, "\n")
	out := make([]string, 0, len(lines))
	inCustom := false
	topLevel := true
	sawModel, sawProvider, sawEffort, sawCustom, sawMcpRoot := false, false, false, false, false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			topLevel = false
		}
		if trimmed == "[model_providers.custom]" {
			inCustom = true
			sawCustom = true
			out = append(out, line)
			continue
		}
		if trimmed == "[mcp_servers.aipm]" {
			sawMcpRoot = true
		}
		if inCustom {
			if strings.HasPrefix(trimmed, "base_url") {
				out = append(out, fmt.Sprintf("base_url = %q", proxyURL+"/v1"))
				continue
			}
			if trimmed == "" || strings.HasPrefix(trimmed, "[") {
				inCustom = false
			}
		} else if topLevel {
			key, _, _ := strings.Cut(trimmed, "=")
			switch strings.TrimSpace(key) {
			case "model_provider":
				out = append(out, `model_provider = "custom"`)
				sawProvider = true
				continue
			case "model_reasoning_effort":
				out = append(out, fmt.Sprintf("model_reasoning_effort = %q", reasoningEffort))
				sawEffort = true
				continue
			case "model":
				out = append(out, fmt.Sprintf("model = %q", model))
				sawModel = true
				continue
			}
		}
		out = append(out, line)
	}

	// Top-level scalars must be inserted before the first table header so they
	// never land inside a table such as [hooks.state].
	var missing []string
	if !sawModel {
		missing = append(missing, fmt.Sprintf("model = %q", model))
	}
	if !sawProvider {
		missing = append(missing, `model_provider = "custom"`)
	}
	if !sawEffort {
		missing = append(missing, fmt.Sprintf("model_reasoning_effort = %q", reasoningEffort))
	}
	if len(missing) > 0 {
		idx := 0
		for i, l := range out {
			if strings.HasPrefix(strings.TrimSpace(l), "[") {
				idx = i
				break
			}
		}
		out = insertLines(out, idx, missing)
	}

	if !sawCustom {
		out = append(out, "", "[model_providers.custom]",
			`name = "AIPMC Proxy"`,
			fmt.Sprintf("base_url = %q", proxyURL+"/v1"),
			`env_key_instructions = "not needed for local proxy"`)
	}

	// Guarantee the mcp_servers.aipm root table exists. Codex writes tool
	// overrides as [mcp_servers.aipm.tools.*] sub-tables; without the root
	// table the profile fails codex validation with "invalid transport".
	if !sawMcpRoot {
		block := []string{"", "[mcp_servers.aipm]", `command = "aipmc"`, `args = ["mcp"]`}
		idx := -1
		for i, l := range out {
			if strings.HasPrefix(strings.TrimSpace(l), "[mcp_servers.") {
				idx = i
				break
			}
		}
		if idx < 0 {
			out = append(out, block...)
		} else {
			out = insertLines(out, idx, block)
		}
	}
	return strings.Join(out, "\n")
}

func insertLines(out []string, idx int, block []string) []string {
	if idx >= len(out) {
		return append(out, block...)
	}
	res := make([]string, 0, len(out)+len(block))
	res = append(res, out[:idx]...)
	res = append(res, block...)
	res = append(res, out[idx:]...)
	return res
}

func essentialSystemEnv() []string {
	keep := map[string]bool{
		"PATH": true, "PATHEXT": true,
		"HOME": true, "USERPROFILE": true,
		"APPDATA": true, "LOCALAPPDATA": true,
		"TEMP": true, "TMP": true,
		"SYSTEMROOT": true, "SYSTEMDRIVE": true,
		"HOMEDRIVE": true, "HOMEPATH": true,
		"ComSpec": true, "USERNAME": true, "COMPUTERNAME": true,
		"ProgramFiles": true, "ProgramFiles(x86)": true,
		"ProgramData": true, "ALLUSERSPROFILE": true,
	}
	var out []string
	for _, e := range os.Environ() {
		key := e
		if idx := strings.Index(e, "="); idx >= 0 {
			key = e[:idx]
		}
		if keep[key] {
			out = append(out, e)
		}
	}
	return out
}

// launchSpecJSON is the 0600 JSON spec consumed by the hidden `aipmc __run`
// helper (main package). It carries cwd, argv and the full child environment,
// so environment values (possibly decrypted credentials) and arguments never
// appear inside shell/AppleScript/batch command text, argv, or process lists.
type launchSpecJSON struct {
	Dir  string   `json:"dir"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

// writeLaunchSpec writes the agent launch spec to a 0700 temp dir as 0600 JSON
// and returns its path.
func writeLaunchSpec(dir string, args, env []string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "aipmc-launch-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	raw, err := json.Marshal(launchSpecJSON{Dir: dir, Args: args, Env: env})
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	specPath := filepath.Join(tmpDir, "spec.json")
	if err := os.WriteFile(specPath, raw, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return specPath, nil
}

// shellQuote quotes a single shell word for POSIX sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// appleScriptQuote escapes a string for use inside an AppleScript string
// literal (double-quoted). Backslashes and double quotes are escaped; CR/LF
// are dropped (they cannot appear in a single-line shell command safely).
func appleScriptQuote(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// batchEscape escapes a path for a quoted Windows batch argument: percent
// signs are doubled. Double quotes/CR/LF in paths are rejected by the caller.
func batchEscape(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

func batchSafeTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "agent"
	}
	return b.String()
}

// CleanupStaleLaunchSpecs removes leftover aipmc-launch-* temp directories
// older than maxAge (e.g. serve crashed before the helper consumed the spec).
// Called best-effort at process startup; TTL-only cleanup in a long-running
// process cannot cover restarts.
func CleanupStaleLaunchSpecs(maxAge time.Duration) {
	dir := os.TempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "aipmc-launch-") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func launchInTerminal(cmd *exec.Cmd, envOverrides []string) error {
	workDir := cmd.Dir
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	env := cmd.Env
	if len(env) == 0 {
		env = append(essentialSystemEnv(), envOverrides...)
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve aipmc executable: %w", err)
	}
	specPath, err := writeLaunchSpec(workDir, cmd.Args, env)
	if err != nil {
		return fmt.Errorf("write launch spec: %w", err)
	}
	// Best-effort TTL cleanup: if the terminal never executes the helper, the
	// 0600 spec must not linger in the temp directory indefinitely.
	time.AfterFunc(10*time.Minute, func() { _ = os.RemoveAll(filepath.Dir(specPath)) })
	fail := func(err error) error {
		_ = os.RemoveAll(filepath.Dir(specPath))
		return err
	}
	name := batchSafeTitle(filepath.Base(cmd.Args[0]))
	agentLabel := batchSafeTitle(cmd.Args[0])

	switch runtime.GOOS {
	case "windows":
		if strings.ContainsAny(self+specPath, "\"\r\n") {
			return fail(errors.New("unsupported characters in launch path"))
		}
		var sb strings.Builder
		sb.WriteString("@echo off\r\n")
		sb.WriteString("chcp 65001 >nul 2>&1\r\n")
		sb.WriteString("title AIPM Agent - " + agentLabel + "\r\n")
		sb.WriteString(`"` + batchEscape(self) + `" __run "` + batchEscape(specPath) + "\"\r\n")
		sb.WriteString("if %ERRORLEVEL% NEQ 0 (\r\n")
		sb.WriteString("  echo.\r\n")
		sb.WriteString("  echo Error: AIPM Agent exited with code %ERRORLEVEL%\r\n")
		sb.WriteString("  pause\r\n")
		sb.WriteString(")\r\n")
		sb.WriteString("del \"%~f0\"\r\n")

		tmpFile, err := os.CreateTemp("", "aipmc-launch-*.bat")
		if err != nil {
			return fail(err)
		}
		tmpPath := tmpFile.Name()
		if _, err := tmpFile.WriteString(sb.String()); err != nil {
			tmpFile.Close()
			_ = os.Remove(tmpPath)
			return fail(err)
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return fail(err)
		}
		if err := exec.Command("cmd", "/c", "start",
			"AIPM Agent - "+name, "cmd", "/c", tmpPath).Start(); err != nil {
			_ = os.Remove(tmpPath)
			return fail(err)
		}
		return nil
	case "darwin":
		command := "clear && printf '\\033[3J' && exec " + shellQuote(self) + " __run " + shellQuote(specPath)
		script := `tell app "Terminal" to do script "` + appleScriptQuote(command) + `"`
		if err := exec.Command("osascript", "-e", script).Start(); err != nil {
			return fail(err)
		}
		return nil
	default:
		fullCmd := "exec " + shellQuote(self) + " __run " + shellQuote(specPath)
		terms := []string{"x-terminal-emulator", "gnome-terminal", "konsole", "xfce4-terminal"}
		for _, term := range terms {
			if _, err := exec.LookPath(term); err == nil {
				if err := exec.Command(term, "-e", fullCmd).Start(); err != nil {
					return fail(err)
				}
				return nil
			}
		}
		if err := exec.Command(self, "__run", specPath).Start(); err != nil {
			return fail(err)
		}
		return nil
	}
}
