// Package web provides the HTTP server and API for AIPM.
package web

import (
	"encoding/json"
	"fmt"
	"html"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Server serves the AIPM web UI and API.
type Server struct {
	staticFS     fs.FS
	apiHandler   http.Handler
	host         string
	port         int
	proxyHandler http.Handler // proxy handler for /__proxy/* requests; nil = skip forwarding
	projectName  string       // used by /health endpoint
	projectPath  string       // full filesystem path of the managed project
	diagnostic   bool         // true = local full Web retired; serve diagnostic page only
}

// SetDiagnosticOnly retires the legacy full local Web UI (R6): "/" serves a
// minimal diagnostic page while /health, /pmai/* APIs and /__proxy/* debug
// endpoints stay available. Managed deployments use aipmc-server /admin/.
func (s *Server) SetDiagnosticOnly(v bool) { s.diagnostic = v }

// NewServer creates a Server. staticFS provides the React frontend files.
// apiHandler handles /pmai/ API requests. proxyHandler is the proxy's http.Handler
// for /__proxy/* inspection endpoints; pass nil to skip forwarding.
// projectName is displayed by /health for instance detection.
func NewServer(staticFS fs.FS, apiHandler http.Handler, host string, port int, proxyHandler http.Handler, projectName string, projectPath string) *Server {
	return &Server{
		staticFS:     staticFS,
		apiHandler:   apiHandler,
		host:         host,
		port:         port,
		proxyHandler: proxyHandler,
		projectName:  projectName,
		projectPath:  projectPath,
	}
}

// Listen starts the HTTP server and blocks until it exits.
func (s *Server) Listen() error {
	apiMux := http.NewServeMux()

	apiMux.HandleFunc("/pmai/", func(w http.ResponseWriter, r *http.Request) {
		CORSFor(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(204)
			return
		}
		s.apiHandler.ServeHTTP(w, r)
	})
	apiMux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		SendJSON(w, map[string]any{"status": "ok", "project": s.projectName, "path": s.projectPath})
	})

	fileServer := http.FileServer(http.FS(s.staticFS))

	// Forward /__proxy/* requests to the proxy handler (embedded or reverse proxy)
	proxyHandler := s.proxyHandler

	wrapper := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject DNS-rebinding / non-local Host and Origin/Referer headers
		// before routing to the API, proxy inspection endpoints or static UI.
		if !s.requestAllowed(r) {
			http.Error(w, "forbidden: host or origin not allowed", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/pmai/") || r.URL.Path == "/health" {
			CORSFor(w, r)
			if r.Method == http.MethodOptions {
				w.WriteHeader(204)
				return
			}
			apiMux.ServeHTTP(w, r)
			return
		}

		// Forward /__proxy/* requests to the proxy handler
		if proxyHandler != nil && (strings.HasPrefix(r.URL.Path, "/__proxy/") || r.URL.Path == "/proxy-usage") {
			CORSFor(w, r)
			if r.Method == http.MethodOptions {
				w.WriteHeader(204)
				return
			}
			proxyHandler.ServeHTTP(w, r)
			return
		}

		if r.Method != "GET" && r.Method != "HEAD" {
			http.NotFound(w, r)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}

		if s.diagnostic && (path == "index.html" || !strings.Contains(path, ".")) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>AIPMC 诊断页</title></head><body style="font-family:sans-serif;padding:2rem"><h1>AIPMC 本机诊断页</h1><p>本地完整 Web 已退役；项目管理请使用 aipmc-server 管理端 <code>/admin/</code>。</p><ul><li>项目: %s</li><li>路径: %s</li><li><a href="/proxy-usage">Proxy Token 用量</a></li><li><a href="/health">/health</a></li><li><a href="/__proxy/inspect">/__proxy/inspect</a>（需 proxy token）</li></ul></body></html>`, html.EscapeString(s.projectName), html.EscapeString(s.projectPath))
			return
		}

		if path == "index.html" {
			data, err := fs.ReadFile(s.staticFS, "index.html")
			if err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Write(data)
				return
			}
		}

		f, err := s.staticFS.Open(path)
		if err == nil {
			f.Close()
			fileServer.ServeHTTP(w, r)
			return
		}

		// SPA fallback
		data, err := fs.ReadFile(s.staticFS, "index.html")
		if err == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(data)
			return
		}

		http.NotFound(w, r)
	})

	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	fmt.Printf("AIPMC web server listening on http://%s\n", addr)
	if err := http.ListenAndServe(addr, wrapper); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
	return nil
}

// ── Host / Origin validation (DNS rebinding + CSRF hardening) ─────────

// LocalHostPolicy describes which Host / Origin / Referer values are
// legitimate for a locally served web/API endpoint. A browser tricked by DNS
// rebinding sends an attacker-controlled Host header (e.g. rebind.example)
// even though the TCP connection reached loopback; validating against local
// hostnames/IPs (and the configured bind host) blocks that class of attack.
type LocalHostPolicy struct {
	// BindHost is the configured listen address (default 127.0.0.1). An
	// explicit wildcard bind (0.0.0.0 or ::) preserves intentional LAN
	// exposure by accepting any syntactically valid host.
	BindHost string
	// BindPort, when > 0, requires a Host header that carries a port to use
	// this port. Host headers without a port are still accepted (reverse
	// proxies / default ports).
	BindPort int
	// ExtraHosts optionally allows additional hostnames (e.g. a configured
	// reverse-proxy/admin-BFF host).
	ExtraHosts []string
}

func normalizePolicyHost(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func isUnspecifiedBindHost(h string) bool {
	ip := net.ParseIP(normalizePolicyHost(h))
	return ip != nil && ip.IsUnspecified()
}

// parseHostHeader splits a Host header into hostname and optional port and
// rejects malformed values (control chars, userinfo, paths, invalid ports).
func parseHostHeader(raw string) (host, port string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/\\@") {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(raw); err == nil {
		host, port = h, p
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = raw[1 : len(raw)-1]
	} else if ip := net.ParseIP(raw); ip != nil {
		host = raw
	} else if !strings.Contains(raw, ":") {
		host = raw
	} else {
		return "", "", false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return "", "", false
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", "", false
		}
	}
	return host, port, true
}

func hostMatchesBind(hostname, bind string) bool {
	hostname = normalizePolicyHost(hostname)
	bind = normalizePolicyHost(bind)
	if hostname == "" || bind == "" {
		return false
	}
	if hip, bip := net.ParseIP(hostname), net.ParseIP(bind); hip != nil && bip != nil {
		return hip.Equal(bip)
	}
	return strings.EqualFold(hostname, bind)
}

func (p LocalHostPolicy) hostnameAllowed(hostname string) bool {
	if hostname == "" {
		return false
	}
	if strings.EqualFold(hostname, "localhost") || hostname == "localhost." {
		return true
	}
	if ip := net.ParseIP(hostname); ip != nil && ip.IsLoopback() {
		return true
	}
	bind := p.BindHost
	if strings.TrimSpace(bind) == "" {
		bind = "127.0.0.1"
	}
	if isUnspecifiedBindHost(bind) {
		// Explicit bind-all (0.0.0.0 / ::) intentionally exposes the server;
		// preserve access by LAN hostname/IP instead of breaking it.
		return true
	}
	if hostMatchesBind(hostname, bind) {
		return true
	}
	for _, extra := range p.ExtraHosts {
		if hostMatchesBind(hostname, extra) {
			return true
		}
	}
	return false
}

// AllowsHostHeader validates a Host/authority header against the policy.
// When enforcePort is true (actual listen boundary), a port in the header
// must match BindPort.
func (p LocalHostPolicy) AllowsHostHeader(rawHost string, enforcePort bool) bool {
	host, port, ok := parseHostHeader(rawHost)
	if !ok {
		return false
	}
	if enforcePort && p.BindPort > 0 && port != "" && port != strconv.Itoa(p.BindPort) {
		return false
	}
	return p.hostnameAllowed(host)
}

// AllowsURL validates an Origin/Referer URL against the allowed local hosts.
// The port is not required to match: local dev origins (vite etc.) and links
// from the web UI live on other loopback ports.
func (p LocalHostPolicy) AllowsURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return p.AllowsHostHeader(u.Host, false)
}

// AllowsRequest validates the Host header plus Origin/Referer when present.
func (p LocalHostPolicy) AllowsRequest(r *http.Request) bool {
	if r == nil || !p.AllowsHostHeader(r.Host, p.BindPort > 0) {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !p.AllowsURL(origin) {
			return false
		}
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		if !p.AllowsURL(ref) {
			return false
		}
	}
	return true
}

// requestAllowed applies the server's actual bind host/port policy.
func (s *Server) requestAllowed(r *http.Request) bool {
	return LocalHostPolicy{BindHost: s.host, BindPort: s.port}.AllowsRequest(r)
}

// ── HTTP helpers ──────────────────────────────────────────────────────

// CORSFor sets CORS headers on the response for loopback origins only. Local
// tooling (vite dev server, localhost ports) can call the API cross-origin, but
// arbitrary websites must not be able to read/write the local project data —
// especially now that X-AIPM-Project can select any registered project.
func CORSFor(w http.ResponseWriter, r *http.Request) {
	if r != nil {
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && isLoopbackOrigin(origin) {
			// /pmai/sync/* exposes local DB state and control actions (enable /
			// bind / rebaseline): never grant cross-origin access via CORS.
			// Same-origin requests don't need ACAO.
			if !strings.HasPrefix(r.URL.Path, "/pmai/sync/") || sameOriginForCORS(r, origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
			}
		}
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-AIPM-Project")
}

func sameOriginForCORS(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SendJSON writes v as a JSON response.
func SendJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// SendError writes a JSON error response.
func SendError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": detail})
}
