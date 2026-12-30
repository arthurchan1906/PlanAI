package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"aipmc/web"
)

// maxAPIBodyBytes bounds /pmai/* request bodies so a local caller cannot
// force an unbounded in-memory read.
const maxAPIBodyBytes = 8 << 20

// Server is the HTTP API handler for /pmai/* routes.
type Server struct {
	deps         Deps
	sessions     []agentSession
	sessionsMu   sync.Mutex
	sessionsInit sync.Once
	syncMu       sync.Mutex // serializes /pmai/sync/* control operations
}

// New creates an API server with the given dependencies.
func New(deps Deps) *Server {
	return &Server{deps: deps}
}

// Handler returns the server as an http.Handler.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.ServeHTTP)
}

// ServeHTTP dispatches requests to domain-specific handlers.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiPath(r)

	defer func() {
		if rec := recover(); rec != nil {
			web.SendError(w, 500, fmt.Sprintf("%v", rec))
		}
	}()

	policy := s.localHostPolicy()
	if !s.requestAllowed(r) {
		web.SendError(w, http.StatusForbidden, "host or origin not allowed")
		return
	}

	method := r.Method
	if !isSafeMethod(method) && !allowMutationOriginWithPolicy(r, policy) {
		web.SendError(w, http.StatusForbidden, "cross-origin mutation rejected")
		return
	}
	q := r.URL.Query()
	rawBody, rerr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAPIBodyBytes))
	if rerr != nil {
		var mbe *http.MaxBytesError
		if errors.As(rerr, &mbe) {
			web.SendError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			web.SendError(w, http.StatusBadRequest, "read request body failed")
		}
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(rawBody)) // rewind for readBody (single copy)
	body := readBody(r)

	if s.handleChatRoutes(w, r, method, path, q, body) {
		return
	}
	if s.handleSyncRoutes(w, r, method, path, body) {
		return
	}
	if s.handleWebRoutes(w, method, path, rawBody) {
		return
	}
	if s.handleQueryRoutes(w, r, method, path, q) {
		return
	}
	if s.handleMutateRoutes(w, method, path, q, body) {
		return
	}
	if s.handleListRoutes(w, method, path, q) {
		return
	}
	if s.handleCreateRoutes(w, method, path, body) {
		return
	}
	if s.handleNestedPostRoutes(w, method, path, body) {
		return
	}
	if s.handleDeleteRoutes(w, method, path) {
		return
	}
	if s.handlePatchRoutes(w, method, path, body) {
		return
	}
	if s.handleGetByID(w, method, path) {
		return
	}

	web.SendError(w, 404, fmt.Sprintf("not found: %s %s", method, path))
}
