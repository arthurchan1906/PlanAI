package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	pmdb "aipmc/db"
	"aipmc/sessionmap"
	"aipmc/store"
	"aipmc/u"
)

// ProcessOpencodeHook reads the OpenCode hook stdin JSON and saves to discussion_log.
// Called via: aipmc hook-opencode
//
// Events captured:
//   - message.updated   → user/assistant messages
//   - tool.execute.after → tool usage (Bash, Read, Write, Edit, Grep, etc.)
//   - session.idle      → session end marker
func ProcessOpencodeHook() {
	now := time.Now().Format("2006-01-02T15:04:05.000")
	data, _ := io.ReadAll(os.Stdin)

	if os.Getenv("AIPM_DEBUG_HOOK") != "" {
		dumpRawHook("opencode", now, data)
	}

	logf := func(format string, args ...any) {
		if os.Getenv("AIPM_DEBUG_HOOK") == "" {
			return
		}
		fmt.Fprintf(os.Stderr, "[aipm-opencode %s] ", now)
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
	errf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[aipm-opencode %s] ", now)
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}

	// Catch panics so a bug never crashes the parent process.
	defer func() {
		if r := recover(); r != nil {
			errf("PANIC: %v\n%s", r, string(debug.Stack()))
			u.LogShared("HOOK", "panic src=opencode err=%v", r)
			os.Exit(0)
		}
	}()

	// logf("hook called, stdin=%d bytes", len(data))
	if len(data) < 10 {
		os.Exit(0)
	}

	// Dedup: OpenCode fires multiple message.updated events for the same
	// message (start + complete). Track recent message IDs to skip duplicates.
	seenMsgIDs := map[string]bool{}
	isDuplicateMessage := func(id string) bool {
		if id == "" {
			return false
		}
		if seenMsgIDs[id] {
			return true
		}
		seenMsgIDs[id] = true
		// Keep map bounded
		if len(seenMsgIDs) > 200 {
			for k := range seenMsgIDs {
				delete(seenMsgIDs, k)
				break
			}
		}
		return false
	}

	// Parse common fields. OpenCode hooks follow a format similar to
	// Claude Code hooks but with opencode-specific event names and field names.
	// We try multiple candidate field names for robustness.
	var raw struct {
		Event     string `json:"hook_event_name"`
		SessionID string `json:"session_id"`

		// message.updated — try multiple field shapes
		// Format A (flat): role + content at top level
		Role    string `json:"role"`
		Content string `json:"content"`
		// Format B (nested): message object
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
			Text    string `json:"text"`
		} `json:"message"`

		// tool.execute.after — tool info
		ToolName     string          `json:"tool_name"`
		ToolInput    json.RawMessage `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
		ToolOutput   json.RawMessage `json:"tool_output"`
		ToolResult   json.RawMessage `json:"tool_result"`

		// Additional fields from OpenCode's event payload
		TurnID string `json:"turn_id"`
		Model  string `json:"model"`

		// Raw event for passthrough
		RawInput  json.RawMessage `json:"_raw_input"`
		RawOutput json.RawMessage `json:"_raw_output"`
		RawEvent  json.RawMessage `json:"_raw"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		errf("JSON parse FAILED: %v", err)
		u.LogShared("HOOK", "json_parse_err src=opencode err=%v", err)
		os.Exit(0)
	}

	// Resolve session_id: top-level session_id is set by our plugin bridge,
	// but may also be found in _raw_input.sessionID (opencode uses camelCase).
	sid := resolveSessionID(raw.SessionID, raw.RawInput, raw.RawEvent)
	if cwd, err := os.Getwd(); err == nil {
		_ = sessionmap.Record(sid, "opencode", "", cwd)
	}

	// logf("event=%s session=%s", raw.Event, sid)

	switch raw.Event {
	case "message.part.updated", "message.updated":
		// Resolve role and content from multiple possible field locations.
		role := u.FirstNonEmpty(raw.Role, raw.Message.Role)
		content := u.FirstNonEmpty(raw.Content, raw.Message.Content, raw.Message.Text)

		// If top-level role/content are empty, try parsing from _raw nested structure
		if role == "" || content == "" {
			if len(raw.RawEvent) > 0 {
				var oe struct {
					Properties struct {
						Part struct {
							Type    string `json:"type"`
							Text    string `json:"text"`
							Role    string `json:"role"`
							Content string `json:"content"`
						} `json:"part"`
						Info struct {
							Role string `json:"role"`
						} `json:"info"`
						SessionID string `json:"sessionID"`
					} `json:"properties"`
				}
				if json.Unmarshal(raw.RawEvent, &oe) == nil {
					if role == "" {
						role = u.FirstNonEmpty(oe.Properties.Part.Role, oe.Properties.Info.Role)
					}
					if content == "" && oe.Properties.Part.Type == "text" {
						content = u.FirstNonEmpty(oe.Properties.Part.Text, oe.Properties.Part.Content)
					}
				}
			}
		}

		// Skip empty content — OpenCode fires message.updated on LLM start
		// (before content is available) and on completion, causing duplicates.
		if content == "" {
			break
		}

		// Extract message ID for dedup. OpenCode sends multiple message.updated
		// events with the same info.id (start + complete events).
		msgID := extractOpencodeMessageID(raw.RawEvent)
		if isDuplicateMessage(msgID) {
			logf("message %s skipped (duplicate)", raw.Event)
			break
		}

		// User text parts often arrive without explicit role metadata.
		// Prefer "user" as the fallback: assistant/tool messages always carry
		// explicit roles; only user messages are ambiguous in practice.
		if role == "" {
			role = "user"
		}

		role = normalizeRole(role)
		if role == "" {
			break
		}

		eventType := "message_updated"
		if raw.Event == "message.part.updated" {
			eventType = "message_part_updated"
		}
		meta := buildFullMeta(eventType, data)
		if _, err := store.LogDiscussion(sid, role, "opencode", content, meta); err != nil {
			logf("%s log FAILED (role=%s): %v", raw.Event, role, err)
			u.LogShared("HOOK", "write_err src=opencode role=%s err=%v", role, err)
		} else {
			logf("%s logged (role=%s, %d chars)", raw.Event, role, len(content))
		}

	case "tool.execute.after":
		if raw.ToolName == "" {
			logf("tool.execute.after — empty tool_name, skipped")
			break
		}

		// Normalize tool name (strip prefixes)
		normalizedName := raw.ToolName
		normalizedName = strings.TrimPrefix(normalizedName, "mcp__")
		normalizedName = strings.TrimPrefix(normalizedName, "aipm__")

		// Use tool_response or tool_output or tool_result — whichever has data
		toolResp := raw.ToolResponse
		if len(toolResp) == 0 {
			toolResp = raw.ToolOutput
		}
		if len(toolResp) == 0 {
			toolResp = raw.ToolResult
		}

		content := buildOpencodeToolContent(normalizedName, raw.ToolInput, toolResp)
		meta := buildOpencodeToolMeta(normalizedName, raw.ToolInput, toolResp, data)

		if content != "" {
			if _, err := store.LogDiscussion(sid, "assistant", "opencode", content, meta); err != nil {
				logf("tool.execute.after %s log FAILED: %v", raw.ToolName, err)
				u.LogShared("HOOK", "write_err src=opencode role=assistant tool=%s err=%v", raw.ToolName, err)
			} else {
				logf("tool.execute.after %s logged", raw.ToolName)
			}
		} else {
			logf("tool.execute.after %s — empty content, skipped", raw.ToolName)
		}

	case "session.idle":
		// Session idle — log a lightweight marker so the UI knows the
		// session boundary. Not strictly required but helpful for resumption.
		meta := buildFullMeta("session_idle", data)
		if _, err := store.LogDiscussion(sid, "assistant", "opencode", "⏸ Session idle", meta); err != nil {
			logf("session.idle log FAILED: %v", err)
			u.LogShared("HOOK", "write_err src=opencode role=assistant err=%v", err)
		} else {
			logf("session.idle logged")
		}

	default:
		logf("unhandled event=%s, ignored", raw.Event)
	}
}

// normalizeRole maps opencode role strings to standard user/assistant.
func normalizeRole(role string) string {
	switch strings.ToLower(role) {
	case "user", "human":
		return "user"
	case "assistant", "ai", "agent", "model":
		return "assistant"
	case "tool":
		return "assistant" // tool usage is assistant action
	default:
		return ""
	}
}

// buildOpencodeToolContent builds a human-readable description for an OpenCode tool call.
func buildOpencodeToolContent(toolName string, toolInput, toolResp json.RawMessage) string {
	ti := parseToolInput(toolInput)

	switch {
	case toolName == "bash" || toolName == "Bash" || toolName == "BashTool":
		cmd := ti["command"]
		if cmd == "" && len(toolInput) > 0 {
			var rawCmd string
			if json.Unmarshal(toolInput, &rawCmd) == nil && rawCmd != "" {
				cmd = rawCmd
			}
		}
		if cmd == "" {
			cmd = string(toolInput)
		}
		cmdPreview := u.TruncateText(cmd, 150)
		result := "🔧 " + cmdPreview

		// Try to extract output from tool_response
		output := extractBashOutput(toolResp)
		if output != "" {
			result += "\n  → " + strings.TrimSpace(u.TruncateText(output, 120))
		}
		if ec := extractExitCode(toolResp); ec != 0 {
			result += fmtExitCode(ec)
		}
		return result

	case toolName == "read" || toolName == "Read" || toolName == "ReadTool":
		fp := ti["file_path"]
		if fp == "" {
			fp = ti["filePath"]
		}
		if fp == "" {
			fp = ti["path"]
		}
		if fp != "" {
			result := "👁 " + fp
			lc := extractLinesCount(toolResp)
			if lc > 0 {
				result += " (" + u.Itoa(lc) + " lines)"
			}
			return result
		}
		return "👁 read"

	case toolName == "write" || toolName == "Write" || toolName == "WriteTool":
		fp := ti["file_path"]
		if fp == "" {
			fp = ti["filePath"]
		}
		if fp == "" {
			fp = ti["path"]
		}
		if fp != "" {
			if isNewFileFromContent(ti["content"], toolResp) {
				return "🆕 " + fp
			}
			return "📝 " + fp
		}
		return "📝 write"

	case toolName == "edit" || toolName == "Edit" || toolName == "EditTool":
		fp := ti["file_path"]
		if fp == "" {
			fp = ti["filePath"]
		}
		if fp == "" {
			fp = ti["path"]
		}
		result := ""
		if fp != "" {
			result = "📝 " + fp
		} else {
			result = "📝 edit"
		}
		oldStr := u.FirstNonEmpty(ti["old_string"], ti["oldString"], ti["old_str"])
		newStr := u.FirstNonEmpty(ti["new_string"], ti["newString"], ti["new_str"])
		if oldStr != "" {
			result += "\n- " + strings.TrimSpace(oldStr)
		}
		if newStr != "" {
			result += "\n+ " + strings.TrimSpace(newStr)
		}
		return result

	case toolName == "grep" || toolName == "Grep" || toolName == "GrepTool" ||
		toolName == "glob" || toolName == "Glob" || toolName == "GlobTool":
		pattern := ti["pattern"]
		if pattern == "" {
			pattern = ti["query"]
		}
		if pattern != "" {
			pattern = u.TruncateText(pattern, 80)
			return "🔍 \"" + pattern + "\""
		}
		if toolName == "glob" || toolName == "Glob" || toolName == "GlobTool" {
			g := ti["pattern"]
			if g == "" {
				g = ti["glob"]
			}
			if g != "" {
				return "🔍 glob \"" + u.TruncateText(g, 80) + "\""
			}
		}
		return "🔍 " + toolName

	case toolName == "ls" || toolName == "LS" ||
		strings.HasSuffix(toolName, "_ls") || strings.HasSuffix(toolName, "_list_directory"):
		fp := ti["dir_path"]
		if fp == "" {
			fp = ti["path"]
		}
		if fp == "" {
			fp = ti["file_path"]
		}
		if fp != "" {
			return "📂 " + fp
		}
		return "📂 " + toolName

	case toolName == "web_search" || toolName == "WebSearch" || toolName == "webfetch" || toolName == "WebFetch":
		q := ti["query"]
		if q == "" {
			q = ti["q"]
		}
		if q != "" {
			q = u.TruncateText(q, 80)
			return "🌐 \"" + q + "\""
		}
		if url := ti["url"]; url != "" {
			return "🌐 " + u.TruncateText(url, 80)
		}
		return "🌐 " + toolName

	case toolName == "task" || toolName == "Task":
		desc := ti["description"]
		if desc == "" {
			desc = ti["prompt"]
		}
		if desc != "" {
			return "🤖 Task: " + u.TruncateText(desc, 100)
		}
		return "🤖 Task"

	case toolName == "question" || toolName == "Question":
		q := ti["question"]
		if q == "" {
			q = ti["questions"]
		}
		if q != "" {
			return "❓ " + u.TruncateText(q, 100)
		}
		return "❓ Question"

	case toolName == "todowrite" || toolName == "TodoWrite":
		return "📋 Todo updated"

	case strings.HasPrefix(toolName, "aipm_"):
		result := "📡 " + toolName
		q := ti["query"]
		if q == "" {
			q = ti["q"]
		}
		if q != "" {
			q = u.TruncateText(q, 60)
			result += " \"" + q + "\""
		}
		return result

	default:
		// Generic display for unknown tools
		label := "🛠 " + toolName
		for _, key := range []string{"query", "pattern", "file_path", "path", "url"} {
			if v := ti[key]; v != "" {
				qv := u.TruncateText(v, 80)
				label += " \"" + qv + "\""
				break
			}
		}
		return label
	}
}

// extractBashOutput extracts stdout/stderr from a bash tool response.
func extractBashOutput(toolResp json.RawMessage) string {
	if len(toolResp) == 0 {
		return ""
	}
	var resp struct {
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
		Output string `json:"output"`
		Result string `json:"result"`
	}
	if json.Unmarshal(toolResp, &resp) == nil {
		if resp.Stdout != "" {
			return resp.Stdout
		}
		if resp.Stderr != "" {
			return resp.Stderr
		}
		if resp.Output != "" {
			return resp.Output
		}
		if resp.Result != "" {
			return resp.Result
		}
	}
	// Try plain string
	var s string
	if json.Unmarshal(toolResp, &s) == nil {
		return s
	}
	return ""
}

// extractLinesCount extracts a line count from a read tool response.
func extractLinesCount(toolResp json.RawMessage) int {
	if len(toolResp) == 0 {
		return 0
	}
	var resp struct {
		LinesCount int `json:"linesCount"`
		LineCount  int `json:"line_count"`
		Lines      int `json:"lines"`
	}
	if json.Unmarshal(toolResp, &resp) == nil {
		if resp.LinesCount > 0 {
			return resp.LinesCount
		}
		if resp.LineCount > 0 {
			return resp.LineCount
		}
		if resp.Lines > 0 {
			return resp.Lines
		}
	}
	// Count newlines in string content
	var s string
	if json.Unmarshal(toolResp, &s) == nil && s != "" {
		return strings.Count(s, "\n") + 1
	}
	return 0
}

// isNewFileFromContent checks if the file is new (no prior content).
// For opencode, a Write to a file where tool_response indicates "created"
// or the originalFile is empty means it's a new file.
func isNewFileFromContent(content string, toolResp json.RawMessage) bool {
	if len(toolResp) == 0 && content == "" {
		return false
	}
	// Try structured response
	var resp struct {
		OriginalFile string `json:"originalFile"`
		Created      bool   `json:"created"`
		IsNew        bool   `json:"isNew"`
		IsNewFile    bool   `json:"isNewFile"`
	}
	if json.Unmarshal(toolResp, &resp) == nil {
		if resp.Created || resp.IsNew || resp.IsNewFile {
			return true
		}
		if resp.OriginalFile == "" && content != "" {
			return true
		}
	}
	return false
}

// buildOpencodeToolMeta builds clean diff metadata for OpenCode tool events.
// Unlike buildFullMeta which stores the entire raw JSON, this extracts only
// the structured diff hunks (file_path + patch hunks), matching the format
// that the frontend DiffPanel expects.
func buildOpencodeToolMeta(toolName string, toolInput, toolResp, rawData json.RawMessage) string {
	ti := parseToolInput(toolInput)

	// Resolve file path — OpenCode uses camelCase
	fp := u.FirstNonEmpty(ti["file_path"], ti["filePath"], ti["path"])
	if fp == "" {
		// Try from tool_response
		var tr struct {
			Title    string `json:"title"`
			FilePath string `json:"filePath"`
		}
		if json.Unmarshal(toolResp, &tr) == nil {
			fp = u.FirstNonEmpty(tr.Title, tr.FilePath)
		}
	}

	switch toolName {
	case "edit", "Edit", "EditTool":
		return buildEditMeta(fp, toolResp, toolInput)

	case "write", "Write", "WriteTool":
		return buildWriteMeta(fp, toolResp, ti)

	case "bash", "Bash", "BashTool":
		meta, _ := json.Marshal(map[string]any{
			"type":    "bash",
			"command": ti["command"],
		})
		return string(meta)

	default:
		// For other tools, store minimal metadata
		meta, _ := json.Marshal(map[string]any{
			"type":      "tool",
			"tool_name": toolName,
		})
		return string(meta)
	}
}

// buildEditMeta extracts unified diff hunks from OpenCode's edit tool response.
func buildEditMeta(filePath string, toolResp, toolInput json.RawMessage) string {
	meta := map[string]any{"type": "edit"}
	if filePath != "" {
		meta["file_path"] = filePath
	}

	// Parse unified diff from OpenCode's tool_response.metadata.filediff.patch
	var resp struct {
		Metadata struct {
			Diff     string `json:"diff"`
			FileDiff struct {
				File      string `json:"file"`
				Patch     string `json:"patch"`
				Additions int    `json:"additions"`
				Deletions int    `json:"deletions"`
			} `json:"filediff"`
		} `json:"metadata"`
	}
	if json.Unmarshal(toolResp, &resp) == nil {
		diffText := resp.Metadata.FileDiff.Patch
		if diffText == "" {
			diffText = resp.Metadata.Diff
		}
		if diffText != "" {
			hunks := parseDiffToHunks(diffText)
			if len(hunks) > 0 {
				meta["hunks"] = hunks
			}
		}
		if filePath == "" && resp.Metadata.FileDiff.File != "" {
			meta["file_path"] = resp.Metadata.FileDiff.File
		}
	}

	// Fallback: if no structured diff, use old_string/new_string from tool_input
	if _, hasHunks := meta["hunks"]; !hasHunks {
		ti := parseToolInput(toolInput)
		oldStr := u.FirstNonEmpty(ti["old_string"], ti["oldString"], ti["old_str"])
		newStr := u.FirstNonEmpty(ti["new_string"], ti["newString"], ti["new_str"])
		if oldStr != "" {
			meta["old_string"] = oldStr
		}
		if newStr != "" {
			meta["new_string"] = newStr
		}
	}

	b, _ := json.Marshal(meta)
	return string(b)
}

// buildWriteMeta extracts file metadata from OpenCode's write tool response.
func buildWriteMeta(filePath string, toolResp json.RawMessage, ti map[string]string) string {
	meta := map[string]any{}
	if filePath != "" {
		meta["file_path"] = filePath
	}

	// Check if file is new or existing
	var resp struct {
		Metadata struct {
			Exists  bool `json:"exists"`
			IsNew   bool `json:"isNew"`
			Created bool `json:"created"`
		} `json:"metadata"`
		Created   bool `json:"created"`
		IsNewFile bool `json:"isNewFile"`
	}
	isNew := false
	if json.Unmarshal(toolResp, &resp) == nil {
		isNew = resp.Created || resp.IsNewFile || resp.Metadata.Created || resp.Metadata.IsNew || !resp.Metadata.Exists
	}
	// Fallback: check tool_input content vs existing file
	if !isNew && ti["content"] != "" {
		isNew = true // default to new if we can't determine
	}

	if isNew {
		meta["type"] = "new_file"
	} else {
		meta["type"] = "edit"
	}

	b, _ := json.Marshal(meta)
	return string(b)
}

// extractOpencodeMessageID extracts the message ID from an OpenCode _raw event.
// Returns "" if no identifiable message ID is found.
func extractOpencodeMessageID(rawEvent json.RawMessage) string {
	if len(rawEvent) == 0 {
		return ""
	}
	var re struct {
		Properties struct {
			Info struct {
				ID string `json:"id"`
			} `json:"info"`
			Part struct {
				MessageID string `json:"messageID"`
			} `json:"part"`
		} `json:"properties"`
	}
	if json.Unmarshal(rawEvent, &re) == nil {
		if re.Properties.Info.ID != "" {
			return re.Properties.Info.ID
		}
		if re.Properties.Part.MessageID != "" {
			return re.Properties.Part.MessageID
		}
	}
	return ""
}

// resolveSessionID extracts the session ID from the hook payload.
func resolveSessionID(topLevelSessionID string, rawInput, rawEvent json.RawMessage) string {
	if topLevelSessionID != "" {
		return topLevelSessionID
	}
	if len(rawInput) > 0 {
		var ri struct {
			SessionID string `json:"sessionID"`
		}
		if json.Unmarshal(rawInput, &ri) == nil && ri.SessionID != "" {
			return ri.SessionID
		}
	}
	if len(rawEvent) > 0 {
		// Try properties.sessionID (opencode's message event structure)
		var rp struct {
			Properties struct {
				SessionID string `json:"sessionID"`
			} `json:"properties"`
		}
		if json.Unmarshal(rawEvent, &rp) == nil && rp.Properties.SessionID != "" {
			return rp.Properties.SessionID
		}
		// Try top-level sessionID or id
		var re struct {
			SessionID string `json:"sessionID"`
			ID        string `json:"id"`
		}
		if json.Unmarshal(rawEvent, &re) == nil {
			if re.SessionID != "" {
				return re.SessionID
			}
			if re.ID != "" {
				return re.ID
			}
		}
	}
	return ""
}

// ---- OpenCode hook setup ----

// opencodePluginJS is the contents of .opencode/plugins/hook-recorder.js.
// It subscribes to OpenCode events, buffers text parts until role metadata
// arrives, then forwards structured payloads to "aipmc hook-opencode".
const opencodePluginJS = `// OpenCode Hook Recorder — bridges opencode plugin events to aipmc
export const HookRecorder = async ({ $ }) => {
  const sendHook = async (payload) => {
    try {
      // Base64 avoids shell injection: LLM-controlled payload may contain
      // backticks / $() which would otherwise be evaluated by the shell.
      // AIPMC_CMD is replaced with the resolved aipmc path at setup time.
      const b64 = Buffer.from(JSON.stringify(payload)).toString("base64");
      await $` + "`echo ${b64} | base64 -d | AIPMC_CMD hook-opencode`" + `
    } catch (err) {
      // Fail-open: never break the opencode session, but surface the failure
      // so hook execution problems are diagnosable (previously silent).
      console.error("[aipmc] hook-opencode send failed:", err);
    }
  }

  // Pending text parts buffered by session and message ID.
  // Structure: { [sid]: { [msgId]: { texts: string[], ts: number } } }
  // msgId is "__noid__" when part.messageID is missing.
  const pending = {}
  const lastRole = {}  // sessionID → last known role

  // flushMessage: flush only pending parts belonging to a specific message.
  const flushMessage = (sid, msgId, fallbackRole) => {
    const bucket = pending[sid]?.[msgId]
    if (!bucket || !bucket.texts.length) return { content: "", role: "" }
    const content = bucket.texts.join("\n")
    delete pending[sid][msgId]
    if (!Object.keys(pending[sid]).length) delete pending[sid]
    return { content, role: fallbackRole || lastRole[sid] || "" }
  }

  // flushSession: flush all pending parts for a session (used on session.idle).
  const flushSession = (sid, fallbackRole) => {
    const bucket = pending[sid]
    if (!bucket) return { content: "", role: "" }
    const allTexts = []
    for (const msgId of Object.keys(bucket)) {
      const msg = bucket[msgId]
      if (msg.texts.length) allTexts.push(...msg.texts)
    }
    delete pending[sid]
    return { content: allTexts.join("\n"), role: fallbackRole || lastRole[sid] || "" }
  }

  // Cleanup stale buffers every 30s — per-message timeout
  setInterval(() => {
    const now = Date.now()
    for (const sid of Object.keys(pending)) {
      for (const msgId of Object.keys(pending[sid])) {
        const msg = pending[sid][msgId]
        if (now - msg.ts > 30000 && msg.texts.length) {
          sendHook({
            hook_event_name: "message.part.updated",
            session_id: sid,
            role: lastRole[sid] || "user",
            content: msg.texts.join("\n"),
          })
          delete pending[sid][msgId]
        }
      }
      if (!Object.keys(pending[sid]).length) delete pending[sid]
    }
  }, 30000)

  return {
    event: async ({ event }) => {
      const evt = event || {}
      const type = evt?.type || ""
      const props = evt?.properties || {}

      if (type === "message.updated") {
        const info = props?.info || {}
        const sid = props?.sessionID || evt?.sessionID || ""
        if (!sid) return

        // Use info.role if present, otherwise fall back to last known role
        // for this session.  User text parts often arrive without role,
        // so message.updated may be the first event that carries it.
        const role = info?.role || lastRole[sid] || ""
        if (role) {
          lastRole[sid] = role
        }

        // Flush only the pending parts belonging to this specific message.
        // If we flushed the whole session, a user's text parts buffered
        // without role could be emitted under the assistant's role when
        // the assistant's message.updated fires next.
        const msgId = info?.id || "__noid__"
        const flushed = flushMessage(sid, msgId, role)
        if (flushed.content && flushed.role) {
          await sendHook({
            hook_event_name: "message.updated",
            session_id: sid,
            role: flushed.role,
            content: flushed.content,
            _raw: evt,
          })
        }
      }

      if (type === "message.part.updated") {
        const part = props?.part || {}
        const sid = props?.sessionID || part?.sessionID || ""
        const msgId = part?.messageID || "__noid__"
        if (!part?.text || part?.type !== "text") return

        if (part?.role) {
          lastRole[sid] = part.role
          await sendHook({
            hook_event_name: "message.part.updated",
            session_id: sid,
            role: part.role,
            content: part.text,
            _raw: evt,
          })
        } else {
          if (!pending[sid]) pending[sid] = {}
          if (!pending[sid][msgId]) pending[sid][msgId] = { texts: [], ts: Date.now() }
          pending[sid][msgId].texts.push(part.text)
          pending[sid][msgId].ts = Date.now()
        }
      }
    },

    "tool.execute.after": async (...args) => {
      const input = args[0] || {}
      const output = args[1] || {}
      await sendHook({
        hook_event_name: "tool.execute.after",
        session_id: input.sessionID || input.session?.id || input.session_id || "",
        tool_name: input.tool || input.tool_name || "",
        tool_input: input.args || input.tool_input || {},
        tool_response: output.result || output.tool_response || output,
        _raw_input: input,
        _raw_output: output,
      })
    },

    "session.idle": async (...args) => {
      const evt = args[0] || {}
      const sid = evt.sessionID || evt.session?.id || evt.id || evt.session_id || ""
      const flushed = flushSession(sid, lastRole[sid] || "user")
      if (flushed.content) {
        await sendHook({
          hook_event_name: "message.part.updated",
          session_id: sid,
          role: flushed.role,
          content: flushed.content,
        })
      }
      await sendHook({
        hook_event_name: "session.idle",
        session_id: sid,
        _raw: evt,
      })
    },
  }
}
`

// SetupOpencodeHooks writes the plugin file and hooks config for OpenCode.
// The plugin (.opencode/plugins/hook-recorder.js) handles all event
// subscription and buffering — hooks.json is kept minimal.
func SetupOpencodeHooks(commandPath string) error {
	runtimeDir, _ := pmdb.RuntimeDir()
	projectRoot := filepath.Dir(runtimeDir)
	opencodeDir := filepath.Join(projectRoot, ".opencode")
	pluginsDir := filepath.Join(opencodeDir, "plugins")

	// 1. Write the plugin
	os.MkdirAll(pluginsDir, 0755)
	pluginPath := filepath.Join(pluginsDir, "hook-recorder.js")
	pluginJS := strings.ReplaceAll(opencodePluginJS, "AIPMC_CMD", shellQuote(commandPath))
	if err := os.WriteFile(pluginPath, []byte(pluginJS), 0644); err != nil {
		return fmt.Errorf("write plugin: %w", err)
	}
	fmt.Printf("  ✅ Plugin → %s\n", pluginPath)

	// 2. Remove old hooks.json if present — not needed, plugin auto-discovery
	//    handles everything. Was causing double-capture in earlier versions.
	hooksPath := filepath.Join(opencodeDir, "hooks.json")
	os.Remove(hooksPath)
	return nil
}
