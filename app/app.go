package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"aipmc/ai"
	pmdb "aipmc/db"
	"aipmc/discussion"
	"aipmc/mcp"
	"aipmc/project"
	"aipmc/proxy"
	"aipmc/search"
	"aipmc/u"
)

// App holds runtime services shared by CLI, web API, and MCP.
type App struct {
	mu      sync.RWMutex
	ai      *ai.Client
	aiKey   string
	aiReady bool
}

// New creates an application instance.
func New() *App {
	return &App{}
}

// AI returns the current AI client in a thread-safe manner.
func (a *App) AI() *ai.Client {
	key := a.aiCacheKey()
	a.mu.RLock()
	if a.aiReady && a.aiKey == key {
		client := a.ai
		a.mu.RUnlock()
		return client
	}
	a.mu.RUnlock()
	a.ReloadAI()
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ai
}

// ReloadAI reads config and (re)initializes the AI client.
func (a *App) ReloadAI() {
	if _, err := pmdb.ReloadCredentialStoreFromDisk(); err != nil {
		u.LogShared("AI", "credential store refresh failed: %v", err)
		// Never publish a client built from the old in-memory credential store
		// under the new file digest; leave the cache invalid so the next call
		// retries and fails closed until credentials can be reloaded.
		a.mu.Lock()
		a.ai = nil
		a.aiKey = ""
		a.aiReady = false
		a.mu.Unlock()
		return
	}
	cfg := pmdb.LoadConfig()
	projectRoot := ""
	if dbPath, err := pmdb.FindPath(); err == nil {
		projectRoot = pmdb.ProjectRoot(dbPath)
	}
	client := resolveAIClient(projectRoot, cfg, true, "aipmc")
	key := a.aiCacheKey()
	a.mu.Lock()
	a.ai = client
	a.aiKey = key
	a.aiReady = true
	a.mu.Unlock()
}

// aiCacheKey captures every local input that can invalidate a resolved AI
// client: the credential-session identity, encrypted profile contents, model
// registry, project config, gateway binding, and project sync binding.
func (a *App) aiCacheKey() string {
	cwd, _ := os.Getwd()
	runtimeDir, _ := pmdb.RuntimeDir()
	projectRoot := ""
	if dbPath, err := pmdb.FindPath(); err == nil {
		projectRoot = pmdb.ProjectRoot(dbPath)
	}
	store := pmdb.GetCredentialStore()
	profile := os.Getenv("AIPMC_CREDENTIALS_PROFILE")
	if store != nil && strings.TrimSpace(store.Profile) != "" {
		profile = store.Profile
	}
	if strings.TrimSpace(profile) == "" {
		profile = "default"
	}
	credPath := ""
	if path, err := pmdb.CredentialStorePath(profile); err == nil {
		credPath = path
	}
	home, _ := os.UserHomeDir()

	paths := []string{
		filepath.Join(runtimeDir, "config.json"),
		filepath.Join(projectRoot, ".pmai", "sync.json"),
		filepath.Join(home, ".aipmc", "models.json"),
		filepath.Join(home, ".aipmc", "gateway.json"),
		credPath,
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cwd=%s\x00store=%p\x00", cwd, store)
	for _, path := range paths {
		b.WriteString(path)
		b.WriteByte('=')
		b.WriteString(fileDigest(path))
		b.WriteByte(0)
	}
	return b.String()
}

func fileDigest(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing"
		}
		return "error:" + err.Error()
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SummarizerFor builds an AI summarizer from the given project's own
// .pmai/config.json, so the pipeline uses the model configured for that
// project rather than the serve instance's home project. Returns nil when no
// usable resolved model or legacy endpoint is configured (L2 is then skipped).
func (a *App) SummarizerFor(projectPath string) ai.Summarizer {
	// Summarization runs in long-lived daemon/serve processes independent of
	// App.AI(). Refresh the profile so a key removed or rotated on disk cannot
	// keep producing a client from the stale in-memory credential store.
	if _, err := pmdb.ReloadCredentialStoreFromDisk(); err != nil {
		u.LogShared("PIPELINE", "summarizer credential refresh failed project=%s: %v", projectPath, err)
		return nil
	}
	cfg := pmdb.LoadConfigFor(projectPath)
	client := resolveAIClient(projectPath, cfg, false, "summarizer")
	if client == nil || !client.Enabled() {
		u.LogShared("PIPELINE", "summarizer project=%s none", projectPath)
		return nil
	}
	u.LogShared("PIPELINE", "summarizer project=%s ready", projectPath)
	return client
}

// resolveAIClient builds an AI client using the same strict model resolver as
// the proxy. When virtual routing is active, a configured but unregistered or
// unavailable model fails closed instead of falling back to legacy ai_endpoint.
func resolveAIClient(projectRoot string, cfg pmdb.Config, includeEmbedding bool, agent string) *ai.Client {
	reg, err := pmdb.LoadModelRegistryStrict()
	if err != nil {
		u.LogShared("AI", "model registry invalid; failing closed: %v", err)
		return nil
	}
	if !reg.IsActive() {
		if strings.TrimSpace(cfg.AIEndpoint) == "" {
			return nil
		}
		return ai.NewClient(cfg.AIEndpoint, cfg.AIEmbeddingEndpoint, cfg.AIModel, cfg.AIChatModel, cfg.AIApiKey)
	}

	chat := resolveAIBackend(reg, cfg.AIChatModel, projectRoot, "chat", agent)
	var embedding *ai.Backend
	if includeEmbedding {
		embedding = resolveAIBackend(reg, cfg.AIModel, projectRoot, "embedding", agent)
	}
	if chat == nil && embedding == nil {
		return nil
	}
	return ai.NewClientWithBackends(chat, embedding)
}

func resolveAIBackend(reg *pmdb.ModelRegistry, model, projectRoot, kind, agent string) *ai.Backend {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	route, err := proxy.ResolveModelForProject(reg, model, "openai", projectRoot)
	if err != nil {
		u.LogShared("AI", "resolve %s project=%s model=%s failed: %v", kind, projectRoot, model, err)
		return nil
	}
	if route == nil {
		u.LogShared("AI", "resolve %s project=%s model=%s failed: model is not registered", kind, projectRoot, model)
		return nil
	}
	httpClient := proxy.HTTPClientForRoute(route)

	if kind == "embedding" {
		if route.Gateway {
			u.LogShared("AI", "resolve embedding project=%s model=%s failed: gateway embedding route unsupported", projectRoot, model)
			return nil
		}
		if strings.TrimSpace(route.BaseURL) == "" || strings.TrimSpace(route.RealModel) == "" {
			u.LogShared("AI", "resolve embedding project=%s model=%s failed: incomplete route", projectRoot, model)
			return nil
		}
		return &ai.Backend{
			Endpoint:   strings.TrimRight(route.BaseURL, "/") + "/embeddings",
			Model:      route.RealModel,
			APIKey:     route.APIKey,
			HTTPClient: httpClient,
		}
	}

	if route.Gateway {
		if strings.TrimSpace(route.GatewayServer) == "" ||
			strings.TrimSpace(route.GatewayProject) == "" ||
			strings.TrimSpace(route.GatewayToken) == "" ||
			strings.TrimSpace(route.GatewayModel) == "" {
			u.LogShared("AI", "resolve chat project=%s model=%s failed: incomplete gateway route", projectRoot, model)
			return nil
		}
		headers := map[string]string{
			"X-Aipmc-Project-Id": route.GatewayProject,
			"X-Aipmc-Agent":      agent,
		}
		if route.GatewayServerID != "" {
			headers["X-Aipmc-Expected-Server-Id"] = route.GatewayServerID
		}
		if route.GatewayGen > 0 {
			headers["X-Aipmc-Expected-Instance-Generation"] = strconv.FormatInt(route.GatewayGen, 10)
		}
		return &ai.Backend{
			Endpoint:   strings.TrimRight(route.GatewayServer, "/") + "/device/v1/models/" + url.PathEscape(route.GatewayModel) + "/invoke",
			Model:      route.GatewayModel,
			APIKey:     route.GatewayToken,
			Headers:    headers,
			HTTPClient: httpClient,
		}
	}

	if strings.TrimSpace(route.BaseURL) == "" || strings.TrimSpace(route.RealModel) == "" {
		u.LogShared("AI", "resolve chat project=%s model=%s failed: incomplete route", projectRoot, model)
		return nil
	}
	return &ai.Backend{
		Endpoint:   strings.TrimRight(route.BaseURL, "/") + "/chat/completions",
		Model:      route.RealModel,
		APIKey:     route.APIKey,
		HTTPClient: httpClient,
	}
}

// RunMCP starts the MCP stdio server with project services wired in.
func (a *App) RunMCP() error {
	return mcp.NewServer(a.AI,
		func(q string, l int) map[string]any {
			result := search.ProjectContext(q, l)
			if hits, ok := result["results"].([]search.Hit); ok {
				result["results"] = search.HitsToMaps(hits)
			}
			return result
		},
		func(q string, l int) interface{} {
			hits := search.FTS5(q, l)
			if hits == nil {
				return nil
			}
			return search.HitsToMaps(hits)
		},
		func(q string) interface{} {
			return search.HitsToMaps(search.Linear(q))
		},
		func(q string, l int, hits interface{}) interface{} {
			if raw, ok := hits.([]map[string]interface{}); ok {
				reranked := search.RerankWithAI(a.AI(), q, l, search.HitsFromMaps(raw))
				return search.HitsToMaps(reranked)
			}
			return nil
		},
		func(query, source, sessionID, typeFilter, projectPath, since string, page, pageSize int) ([]map[string]any, int, error) {
			return discussion.Search(a.AI(), query, source, sessionID, typeFilter, projectPath, since, page, pageSize)
		},
	).Run()
}

func (a *App) SearchProjectContext(query string, limit int) map[string]any {
	return search.ProjectContext(query, limit)
}

func (a *App) SearchDiscussions(query, source, sessionID, typeFilter, projectPath, since string, page, pageSize int) ([]map[string]any, int, error) {
	return discussion.Search(a.AI(), query, source, sessionID, typeFilter, projectPath, since, page, pageSize)
}

func (a *App) EmbedDiscussions(batchSize int) (int, error) {
	return discussion.Embed(a.AI(), batchSize)
}

func (a *App) StatusSnapshot() map[string]any   { return project.StatusSnapshot() }
func (a *App) ContextPack() map[string]any      { return project.ContextPack() }
func (a *App) NextActionPacket() map[string]any { return project.NextActionPacket() }
func (a *App) AgentStartPacket() map[string]any { return project.AgentStartPacket(a.AI()) }
func (a *App) InboxSummary() map[string]any     { return project.InboxSummary() }
