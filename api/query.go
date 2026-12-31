package api

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	pmdb "aipmc/db"
	"aipmc/mcp"
	"aipmc/proxy"
	"aipmc/store"
	"aipmc/u"
	"aipmc/web"
	"strings"
)

func (s *Server) handleQueryRoutes(w http.ResponseWriter, r *http.Request, method, path string, q url.Values) bool {
	if method != "GET" {
		return false
	}
	app := s.deps.App
	switch path {
	case "search":
		web.SendJSON(w, app.SearchProjectContext(q.Get("q"), 8))
	case "smart-search":
		web.SendJSON(w, app.SearchProjectContext(q.Get("q"), 8))
	case "dashboard":
		web.SendJSON(w, app.StatusSnapshot())
	case "context":
		web.SendJSON(w, app.ContextPack())
	case "next":
		web.SendJSON(w, app.NextActionPacket())
	case "inbox":
		web.SendJSON(w, app.InboxSummary())
	case "events":
		events, err := store.ListEvents(q.Get("filter"))
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"events": events})
	case "feedbacks":
		fbs, err := mcp.ListFeedbacks(q.Get("label"))
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"feedbacks": fbs})
	case "canon":
		c, err := store.GetCanon()
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, c)
	case "daily":
		d, err := store.GetDailyNote(q.Get("date"))
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, d)
	case "daily/history":
		d, err := store.ListDailyNotes()
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"daily_notes": d})
	case "docs/content":
		c, err := store.ReadDocContent(q.Get("path"))
		if err != nil {
			web.SendError(w, 404, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"content": c, "path": q.Get("path")})
	case "discussions":
		page := 1
		if p := q.Get("page"); p != "" {
			fmt.Sscanf(p, "%d", &page)
		}
		since, perr := discussionSearchSince(q.Get("since"), q.Get("days"), time.Now())
		if perr != nil {
			web.SendError(w, http.StatusBadRequest, perr.Error())
			return true
		}
		results, total, err := app.SearchDiscussions(q.Get("q"), q.Get("source"), q.Get("session_id"), q.Get("type"), q.Get("project_path"), since, page, 20)
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"discussions": results, "total": total, "page": page, "since": since})
	case "discussions/sources":
		sources, err := store.ListDiscussionSources()
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"sources": sources})
	case "config":
		s.handleGetConfig(w)
	case "credentials":
		profile := q.Get("profile")
		if profile == "" {
			profile = "default"
		}
		if err := pmdb.ValidateProfileName(profile); err != nil {
			web.SendError(w, 400, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{
			"keys":         credentialKeyList(),
			"exists":       pmdb.CredentialsExistForProfile(profile),
			"unlocked":     pmdb.IsUnlocked(),
			"profile":      profile,
			"all_profiles": pmdb.ListProfiles(),
		})
	case "proxy-status":
		proxyForward(w, "status")
	case "proxy-traffic":
		proxyForward(w, "traffic")
	case "proxy-inspect":
		// The inspector page used to be opened with ?token=<management token>
		// in the URL (leaking into history/Referer). Authenticate it with a
		// short-lived HttpOnly session cookie instead; the response only
		// contains a clean URL.
		if !allowMutationOriginWithPolicy(r, s.localHostPolicy()) {
			web.SendError(w, http.StatusForbidden, "cross-origin request rejected")
			return true
		}
		gcfg := pmdb.LoadGlobalConfig()
		host := proxyInspectHost(r, s.localHostPolicy())
		inspectURL := "http://" + net.JoinHostPort(host, strconv.Itoa(gcfg.ProxyPort)) + "/__proxy/inspect"
		if c := proxy.InspectSessionCookie(); c != nil {
			http.SetCookie(w, c)
		}
		w.Header().Set("Cache-Control", "no-store")
		web.SendJSON(w, map[string]any{"url": inspectURL})
	case "model":
		reg := pmdb.LoadModelRegistry()
		models := make([]map[string]string, 0, len(reg.Models))
		for _, vm := range reg.Models {
			providers := reg.ListModelProviders(vm.ID)
			models = append(models, map[string]string{
				"id":           vm.ID,
				"display_name": vm.DisplayName,
				"provider":     strings.Join(providers, ", "),
			})
		}
		web.SendJSON(w, map[string]any{
			"current": pmdb.LoadAllCurrentModels(),
			"models":  models,
		})
	case "agent/sessions":
		s.handleAgentSessions(w)
	case "web/agent/cmd":
		s.handleAgentCmd(w, q.Get("agent"))
	default:
		return false
	}
	return true
}

func (s *Server) handleMutateRoutes(w http.ResponseWriter, method, path string, q url.Values, body map[string]any) bool {
	app := s.deps.App
	switch {
	case method == "POST" && path == "feedbacks":
		fb, err := mcp.AddFeedback(u.Str(body["label"]), u.Str(body["content"]))
		if err != nil {
			web.SendJSON(w, map[string]any{"status": "stored_locally", "detail": err.Error()})
			return true
		}
		web.SendJSON(w, fb)
	case method == "POST" && path == "events":
		evt, err := store.CreateEvent(u.Str(body["type"]), u.Str(body["entity_type"]), u.Str(body["entity_id"]), u.Str(body["summary"]))
		if err != nil {
			web.SendError(w, http.StatusInternalServerError, err.Error())
			return true
		}
		web.SendJSON(w, evt)
	case method == "POST" && path == "daily":
		d, err := store.AppendDailyNote(q.Get("date"), dailyPayload(body))
		if err != nil {
			web.SendError(w, 500, err.Error())
			return true
		}
		web.SendJSON(w, d)
	case method == "PUT" && path == "daily":
		d, err := store.ReplaceDailyNote(q.Get("date"), dailyPayload(body))
		if err != nil {
			web.SendError(w, 500, err.Error())
			return true
		}
		web.SendJSON(w, d)
	case method == "POST" && path == "discussions":
		d, err := store.LogDiscussion(u.Str(body["session_id"]), u.Str(body["role"]), u.Str(body["source"]), u.Str(body["content"]), "")
		if err != nil {
			web.SendError(w, 400, err.Error())
			return true
		}
		web.SendJSON(w, d)
	case method == "POST" && path == "discussions/embed":
		count, err := app.EmbedDiscussions(100)
		if err != nil {
			web.SendError(w, 500, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"ok": true, "embedded": count})
	case method == "POST" && path == "ai-test":
		s.handleAITest(w)
	case method == "POST" && path == "agent/launch":
		s.handleAgentLaunch(w, body)
	case method == "POST" && path == "proxy/stop":
		s.handleProxyStop(w, body)
	case method == "POST" && path == "proxy/restart":
		s.handleProxyRestart(w, body)
	case method == "POST" && path == "config":
		s.handlePostConfig(w, body)
	case method == "POST" && path == "model/switch":
		model := u.Str(body["model"])
		agent := u.Str(body["agent"])
		if agent == "" {
			web.SendError(w, 400, "agent is required (claude, codex, opencode, gemini, cursor)")
			return true
		}
		if err := SwitchAgentModel(agent, model); err != nil {
			web.SendError(w, 400, err.Error())
			return true
		}
		web.SendJSON(w, map[string]any{"ok": true, "current": model, "agent": agent})
	case method == "POST" && path == "credentials":
		s.handleCredentials(w, body)
	case method == "DELETE" && path == "proxy-traffic":
		proxyForwardDelete(w, "traffic")
	default:
		return false
	}
	return true
}

func (s *Server) handleAITest(w http.ResponseWriter) {
	client := s.deps.App.AI()
	if client == nil || !client.EmbeddingEnabled() {
		web.SendJSON(w, map[string]any{"ok": false, "error": "AI 未配置"})
		return
	}
	_, err := client.Embed([]string{"test"})
	if err != nil {
		web.SendJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	web.SendJSON(w, map[string]any{"ok": true, "message": "AI 连接正常"})
}

// proxyInspectHost picks the hostname for the inspector URL. Reusing the
// validated request host keeps the inspector-session cookie host-compatible
// (e.g. localhost:8720 -> localhost:19530); anything unexpected falls back to
// loopback.
func proxyInspectHost(r *http.Request, policy web.LocalHostPolicy) string {
	host := ""
	if r != nil {
		host = strings.TrimSpace(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	if host != "" && !strings.EqualFold(host, "example.com") {
		p := policy
		p.BindPort = 0
		if p.AllowsHostHeader(host, false) {
			return host
		}
	}
	bind := strings.Trim(strings.TrimSpace(policy.BindHost), "[]")
	if bind != "" && bind != "0.0.0.0" && bind != "::" {
		return bind
	}
	return "127.0.0.1"
}

func proxyForward(w http.ResponseWriter, endpoint string) {
	gcfg := pmdb.LoadGlobalConfig()
	url := fmt.Sprintf("http://127.0.0.1:%d/__proxy/%s", gcfg.ProxyPort, endpoint)
	req, err := http.NewRequest("GET", url, nil)
	if err == nil {
		req.Header.Set("Authorization", "Bearer "+proxy.LocalToken())
	}
	var resp *http.Response
	if err == nil {
		resp, err = http.DefaultClient.Do(req)
	}
	if err != nil {
		web.SendJSON(w, map[string]any{"running": false, "error": err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(body)
}

func proxyForwardDelete(w http.ResponseWriter, endpoint string) {
	gcfg := pmdb.LoadGlobalConfig()
	url := fmt.Sprintf("http://127.0.0.1:%d/__proxy/%s", gcfg.ProxyPort, endpoint)
	req, err := http.NewRequest("DELETE", url, nil)
	if err == nil {
		req.Header.Set("Authorization", "Bearer "+proxy.LocalToken())
	}
	var resp *http.Response
	if err == nil {
		resp, err = http.DefaultClient.Do(req)
	}
	if err != nil {
		web.SendJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(body)
}

// dailyPayload converts a decoded JSON body into the payload shape
// AppendDailyNote/ReplaceDailyNote expect. The frontend posts
// {completed:[], problems:[], risks:[], next:[]}.
func dailyPayload(body map[string]any) map[string][]string {
	out := map[string][]string{}
	for _, key := range []string{"completed", "problems", "risks", "next"} {
		var items []string
		if raw, ok := body[key].([]any); ok {
			for _, v := range raw {
				if s := u.Str(v); s != "" {
					items = append(items, s)
				}
			}
		}
		out[key] = items
	}
	return out
}
