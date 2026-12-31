package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// ProjectHeader selects the project context for an API request.
const ProjectHeader = "X-AIPM-Project"

type handler struct {
	selfPath string
	local    http.Handler
	manager  *Manager
}

// NewHandler wraps the local (self-project) API handler with project-context
// routing. GET /pmai/projects is served by the gateway itself.
func NewHandler(selfPath string, local http.Handler, manager *Manager) http.Handler {
	if local == nil {
		local = http.NotFoundHandler()
	}
	return &handler{
		selfPath: cleanPath(selfPath),
		local:    local,
		manager:  manager,
	}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/pmai/projects" && r.Method == http.MethodGet {
		health := h.manager.Health
		projects := ListProjects(h.selfPath, health)
		writeJSON(w, http.StatusOK, map[string]any{
			"current":  h.selfPath,
			"projects": projects,
		})
		return
	}

	raw := decodeProjectHeader(r.Header.Get(ProjectHeader))
	target := cleanPath(raw)
	if target == "" || samePath(target, h.selfPath) {
		h.local.ServeHTTP(w, r)
		return
	}

	if _, ok := findEntry(target); !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": fmt.Sprintf("项目上下文未注册: %s", raw)})
		return
	}
	port, err := h.manager.Ensure(target)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("无法启动项目后端: %v", err)})
		return
	}

	backendURL := &url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("127.0.0.1:%d", port),
	}
	proxy := httputil.NewSingleHostReverseProxy(backendURL)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		// The worker validates Host against its own listen port, so use the
		// backend authority rather than the browser-facing gateway authority.
		req.Host = backendURL.Host
	}
	// Flush immediately so Chat SSE streams are not buffered until completion.
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
		writeJSON(rw, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("项目后端请求失败: %v", err)})
	}
	proxy.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// decodeProjectHeader decodes the "enc:" + percent-encoded form used by the
// browser (HTTP header values must be ByteString; non-ASCII paths like
// /项目/加密软件 would make fetch throw). Plain paths stay supported for
// older clients/tests.
func decodeProjectHeader(raw string) string {
	raw = strings.TrimSpace(raw)
	const prefix = "enc:"
	if strings.HasPrefix(raw, prefix) {
		rest := strings.TrimPrefix(raw, prefix)
		if dec, err := url.PathUnescape(rest); err == nil {
			return dec
		}
		return rest
	}
	return raw
}
