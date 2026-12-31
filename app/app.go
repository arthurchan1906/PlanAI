package app

import (
	"net/url"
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
	mu sync.RWMutex
	ai *ai.Client
}

// New creates an application instance.
func New() *App {
	return &App{}
}

// AI returns the current AI client in a thread-safe manner.
func (a *App) AI() *ai.Client {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ai
}

// ReloadAI reads config and (re)initializes the AI client.
func (a *App) ReloadAI() {
	cfg := pmdb.LoadConfig()
	projectRoot := ""
	if dbPath, err := pmdb.FindPath(); err == nil {
		projectRoot = pmdb.ProjectRoot(dbPath)
	}
	client := resolveAIClient(projectRoot, cfg, true, "aipmc")
	a.mu.Lock()
	a.ai = client
	a.mu.Unlock()
}

// SummarizerFor builds an AI summarizer from the given project's own
// .pmai/config.json, so the pipeline uses the model configured for that
// project rather than the serve instance's home project. Returns nil when no
// usable resolved model or legacy endpoint is configured (L2 is then skipped).
func (a *App) SummarizerFor(projectPath string) ai.Summarizer {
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
	return mcp.NewServer(a.AI(),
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
