package proxy

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	pmdb "aipmc/db"
	syncpkg "aipmc/sync"
)

// Route is the resolved destination for a virtual model request.
type Route struct {
	Provider  string // Provider.Name
	RealModel string // real model name for the target protocol
	BaseURL   string // provider's base URL for the target protocol
	APIKey    string // resolved API key
	Auth      string // explicit auth mode from the model route ("none" strips inbound auth)
	Route     string // explicit route class from the model route: "local" | "direct" | "gateway" | "" (legacy)

	// Gateway route (route=gateway, auth=device_session): the local proxy
	// forwards to aipmc-server's /device/v1/models/{GatewayModel}/invoke with
	// the device credential; provider keys never touch the local device.
	Gateway         bool
	GatewayModel    string
	GatewayServer   string
	GatewayProject  string
	GatewayToken    string
	GatewayServerID string
	GatewayGen      int64
}

// RouteUnavailableError reports that a registered virtual model matches a
// configured explicit route (gateway, or local/direct device_secret) that
// cannot be served by this local proxy right now. Callers must fail closed
// with an actionable error instead of falling back to the global upstream.
type RouteUnavailableError struct {
	Model    string
	Provider string
	Route    string
	Auth     string
	Reason   string
}

func (e *RouteUnavailableError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("model %q route %s/%s (provider %s) is unavailable: %s", e.Model, e.Route, e.Auth, e.Provider, e.Reason)
	}
	return fmt.Sprintf("model %q route %s/%s (provider %s) is unavailable", e.Model, e.Route, e.Auth, e.Provider)
}

// ModelRouter resolves virtual model names to provider destinations.
type ModelRouter struct {
	registry    *pmdb.ModelRegistry
	projectRoot string
	loadErr     error
	mu          sync.RWMutex
}

// NewModelRouter loads the model registry from disk and returns a router.
// Returns an inactive router when no models.json exists. A malformed registry
// is represented as an active fail-closed router rather than silently falling
// back to the legacy global upstream.
func NewModelRouter() *ModelRouter {
	reg, err := pmdb.LoadModelRegistryStrict()
	if err != nil {
		log.Printf("[PROXY] models.json load error: %v", err)
		return &ModelRouter{registry: &pmdb.ModelRegistry{}, loadErr: fmt.Errorf("invalid models.json: %w", err)}
	}
	if reg.IsActive() {
		if err := reg.Validate(); err != nil {
			log.Printf("[PROXY] models.json validation warning: %v", err)
		}
	}
	return &ModelRouter{registry: reg}
}

// ResolveModel resolves one registered virtual model using the same strict
// route/auth semantics as proxy requests. Other local consumers
// (summarization, embeddings) should use this instead of inventing their own
// credential/provider selection.
func ResolveModel(reg *pmdb.ModelRegistry, virtualModel, protocol string) (*Route, error) {
	return (&ModelRouter{registry: reg}).ResolveStrict(virtualModel, protocol)
}

// ResolveModelForProject resolves a model for a specific project root. Unlike
// ResolveModel, gateway binding validation uses that project's sync config
// instead of the process cwd.
func ResolveModelForProject(reg *pmdb.ModelRegistry, virtualModel, protocol, projectRoot string) (*Route, error) {
	return (&ModelRouter{registry: reg, projectRoot: projectRoot}).ResolveStrict(virtualModel, protocol)
}

// Reload re-reads models.json and swaps the registry atomically.
func (r *ModelRouter) Reload() error {
	reg, err := pmdb.LoadModelRegistryStrict()
	if err != nil {
		return err
	}
	if err := reg.Validate(); err != nil {
		return fmt.Errorf("invalid models.json: %w", err)
	}
	r.mu.Lock()
	r.registry = reg
	r.loadErr = nil
	r.mu.Unlock()
	return nil
}

// getRegistry returns the current registry snapshot.
func (r *ModelRouter) getRegistry() *pmdb.ModelRegistry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.registry
}

func (r *ModelRouter) loadError() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.loadErr
}

// IsActive returns true when virtual model routing is configured.
func (r *ModelRouter) IsActive() bool {
	if r == nil {
		return false
	}
	return r.loadError() != nil || r.getRegistry().IsActive()
}

// Resolve maps a virtual model + target protocol to a Route.
//
// Routes with an explicit Route/Auth pair (R4 route/auth separation) are
// chosen by their declared transport class instead of by "which provider has
// a key in the credential store":
//   - local/none         always selectable; no key attached; inbound auth stripped
//   - local/device_secret needs the local encrypted credential (locked = unavailable)
//   - direct/device_secret needs the local encrypted credential
//   - gateway/device_session is served by aipmc-server, never resolved locally
//
// Legacy routes (Route and Auth both empty) keep the credential-driven
// selection: first provider with a credential-store key, else first route with
// an env key.
//
// Return values:
//   - (nil, nil): router inactive or the model is not a registered virtual
//     model — the caller keeps its legacy upstream path.
//   - (route, nil): destination resolved.
//   - (nil, *RouteUnavailableError): the model has an explicit route/auth
//     configuration that cannot be served locally right now (gateway route,
//     or a device_secret credential that is locked/missing). Callers must
//     fail closed instead of silently sending the request to the global
//     upstream.
func (r *ModelRouter) Resolve(virtualModel string, protocol string) (*Route, error) {
	return r.resolve(virtualModel, protocol, r.projectRoot)
}

func (r *ModelRouter) resolve(virtualModel string, protocol, projectRoot string) (*Route, error) {
	if r == nil {
		return nil, nil
	}
	if err := r.loadError(); err != nil {
		return nil, err
	}
	if !r.IsActive() {
		return nil, nil
	}
	reg := r.getRegistry()
	store := pmdb.GetCredentialStore()

	vm := reg.FindModel(virtualModel)
	if vm == nil {
		return nil, nil
	}

	unavailable := func(rt *pmdb.ModelRoute, reason string) *RouteUnavailableError {
		return &RouteUnavailableError{
			Model: virtualModel, Provider: rt.Provider, Route: rt.Route, Auth: rt.Auth, Reason: reason,
		}
	}
	var explicitErr *RouteUnavailableError
	resolveRoute := func(rt *pmdb.ModelRoute, apiKey string) (*Route, error) {
		route := r.buildRoute(reg, rt, protocol, apiKey)
		if route == nil {
			if explicitErr == nil {
				explicitErr = unavailable(rt, "provider is not configured")
			}
			return nil, nil
		}
		// Explicit local routes may only target loopback endpoints (design
		// §13). Validate() rejects such configs on load, but hand-edited or
		// unvalidated registries must fail closed here too — immediately, so
		// a rejected local route can never fall through to a remote route.
		if rt.Route == "local" && !pmdb.IsLoopbackURL(route.BaseURL) {
			return nil, unavailable(rt, "local route must target a loopback address")
		}
		return route, nil
	}

	// A model with any explicit route/auth entry is resolved only by its
	// explicit routes: it never falls back to legacy credential-driven
	// selection, and never crosses transport classes (local never
	// auto-forwards to a remote model and vice versa — design §13
	// "永不自动将同一请求转发至远程模型，反向也一样").
	hasExplicit := false
	for i := range vm.Routes {
		if vm.Routes[i].Route != "" || vm.Routes[i].Auth != "" {
			hasExplicit = true
			break
		}
	}
	var explicitClass string
	var firstLegacy *pmdb.ModelRoute
	for i := range vm.Routes {
		rt := &vm.Routes[i]
		if rt.Route != "" || rt.Auth != "" {
			cls := rt.Route
			if cls == "" {
				cls = "invalid"
			}
			if explicitClass == "" {
				explicitClass = cls
			} else if cls != explicitClass {
				// Different transport class: no automatic fallback across
				// classes (local <-> direct <-> gateway).
				continue
			}
			switch rt.Route {
			case "gateway":
				// Served by aipmc-server: local proxy forwards to
				// /device/v1/models/{id}/invoke with the device credential.
				// Never falls back to a local provider or the global upstream.
				if rt.Auth != "device_session" {
					if explicitErr == nil {
						explicitErr = unavailable(rt, "unsupported auth mode")
					}
					continue
				}
				binding, berr := pmdb.LoadGatewayBinding()
				if berr != nil || binding == nil || strings.TrimSpace(binding.ServerURL) == "" || strings.TrimSpace(binding.ProjectID) == "" {
					if explicitErr == nil {
						explicitErr = unavailable(rt, "gateway binding missing — run `aipmc gateway setup`")
					}
					continue
				}
				if strings.TrimSpace(projectRoot) == "" {
					if explicitErr == nil {
						explicitErr = unavailable(rt, "gateway route requires project attribution from the requesting session")
					}
					continue
				}
				if err := validateGatewayBindingForRoot(binding, projectRoot); err != nil {
					if explicitErr == nil {
						explicitErr = unavailable(rt, err.Error())
					}
					continue
				}
				token := ""
				if store != nil {
					token = strings.TrimSpace(store.Get(pmdb.GatewayCredentialKey))
				}
				if token == "" {
					// A running proxy loaded the credential store at startup;
					// re-read the profile with the current session password so a
					// `aipmc gateway setup` done while the proxy runs takes
					// effect without restarting it.
					if reloaded := reloadCredentialStoreBestEffort(); reloaded != nil {
						store = reloaded
						token = strings.TrimSpace(store.Get(pmdb.GatewayCredentialKey))
					}
				}
				if token == "" {
					if explicitErr == nil {
						explicitErr = unavailable(rt, "gateway device credential is locked or missing — unlock credentials or run `aipmc gateway setup`")
					}
					continue
				}
				gm := rt.ModelOpenAI
				if gm == "" {
					gm = vm.ID
				}
				return &Route{
					Provider:        rt.Provider,
					RealModel:       gm,
					Auth:            rt.Auth,
					Route:           rt.Route,
					Gateway:         true,
					GatewayModel:    gm,
					GatewayServer:   strings.TrimRight(strings.TrimSpace(binding.ServerURL), "/"),
					GatewayProject:  strings.TrimSpace(binding.ProjectID),
					GatewayToken:    token,
					GatewayServerID: binding.ServerID,
					GatewayGen:      binding.InstanceGeneration,
				}, nil
			case "local":
				switch rt.Auth {
				case "none":
					if route, err := resolveRoute(rt, ""); err != nil || route != nil {
						return route, err
					}
				case "device_secret":
					if store != nil {
						if k := store.Get(rt.Provider); k != "" {
							if route, err := resolveRoute(rt, k); err != nil || route != nil {
								return route, err
							}
							continue
						}
					}
					if explicitErr == nil {
						explicitErr = unavailable(rt, fmt.Sprintf("credential for provider %q is locked or missing", rt.Provider))
					}
				default:
					if explicitErr == nil {
						explicitErr = unavailable(rt, "unsupported auth mode")
					}
				}
			case "direct":
				if rt.Auth == "device_secret" {
					if store != nil {
						if k := store.Get(rt.Provider); k != "" {
							if route, err := resolveRoute(rt, k); err != nil || route != nil {
								return route, err
							}
							continue
						}
					}
					if explicitErr == nil {
						explicitErr = unavailable(rt, fmt.Sprintf("credential for provider %q is locked or missing", rt.Provider))
					}
				} else if explicitErr == nil {
					explicitErr = unavailable(rt, "unsupported auth mode")
				}
			default:
				if explicitErr == nil {
					explicitErr = unavailable(rt, "unsupported route")
				}
			}
			continue
		}
		if hasExplicit {
			// Explicit routes are authoritative; legacy credential-driven
			// routes are ignored for this model.
			continue
		}
		if firstLegacy == nil {
			firstLegacy = rt
		}
		// Check if the current credential profile has a key for this provider.
		if store != nil && store.Get(rt.Provider) != "" {
			return r.buildRoute(reg, rt, protocol, store.Get(rt.Provider)), nil
		}
	}

	if !hasExplicit {
		// Legacy behavior: no legacy route had a store key; fall back to the first
		// legacy route with an env key, or the very first one when the store is
		// locked/unavailable (preserves pre-R4 keyless local usage).
		if firstLegacy != nil {
			apiKey := reg.ResolveAPIKey(firstLegacy.Provider)
			if apiKey != "" || store == nil {
				if route := r.buildRoute(reg, firstLegacy, protocol, apiKey); route != nil {
					return route, nil
				}
			}
		}

		// Legacy fallback: model still has old Provider field set.
		if vm.Provider != "" {
			prov := reg.FindProvider(vm.Provider)
			if prov != nil {
				if route := r.buildLegacyRoute(reg, vm, prov, protocol); route != nil {
					return route, nil
				}
			}
		}
	}

	if explicitErr != nil {
		return nil, explicitErr
	}
	return nil, nil
}

// validateGatewayBindingForRoot checks that the global gateway binding belongs
// to the attributed local project and to the same pinned server instance.
// Missing attribution or an unbound project must fail closed: in a shared
// proxy, the process cwd is not a trustworthy substitute for per-request
// project identity.
func validateGatewayBindingForRoot(binding *pmdb.GatewayBinding, root string) error {
	root = strings.TrimSpace(root)
	if root == "" {
		return fmt.Errorf("gateway route requires project attribution from the requesting session")
	}
	if binding == nil {
		return fmt.Errorf("gateway binding is missing — run `aipmc gateway setup`")
	}
	cfg, err := syncpkg.LoadConfig(root)
	if err != nil {
		return fmt.Errorf("read project sync config: %w", err)
	}
	projectID := strings.TrimSpace(cfg.ProjectID)
	if projectID == "" {
		return fmt.Errorf("project %s is not bound to a managed project", root)
	}
	bindingProject := strings.TrimSpace(binding.ProjectID)
	if bindingProject != projectID {
		return fmt.Errorf("gateway binding is for project %s, current project is %s", bindingProject, projectID)
	}
	if cfgServer := strings.TrimSpace(cfg.ServerID); cfgServer != "" {
		if bindingServer := strings.TrimSpace(binding.ServerID); bindingServer != "" && bindingServer != cfgServer {
			return fmt.Errorf("gateway binding server %s does not match project server %s", bindingServer, cfgServer)
		}
	}
	if cfg.InstanceGeneration > 0 && binding.InstanceGeneration > 0 && cfg.InstanceGeneration != binding.InstanceGeneration {
		return fmt.Errorf("gateway binding generation %d does not match project generation %d", binding.InstanceGeneration, cfg.InstanceGeneration)
	}
	if strings.TrimSpace(cfg.ServerID) == "" && strings.TrimSpace(binding.ServerID) == "" {
		cfgURL := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
		bindingURL := strings.TrimRight(strings.TrimSpace(binding.ServerURL), "/")
		if cfgURL != "" && bindingURL != "" && cfgURL != bindingURL {
			return fmt.Errorf("gateway binding server URL does not match project server URL")
		}
	}
	if cfgDevice := strings.TrimSpace(cfg.DeviceID); cfgDevice != "" {
		if bindingDevice := strings.TrimSpace(binding.DeviceID); bindingDevice != "" && bindingDevice != cfgDevice {
			return fmt.Errorf("gateway binding device %s does not match project device %s", bindingDevice, cfgDevice)
		}
	}
	return nil
}

// ResolveStrict is the request-path resolver used by proxy handlers. When
// virtual routing is active, it never returns (nil, nil): an unknown model or
// a registered model with no usable route is an error, so callers cannot
// silently fall back to the legacy global upstream.
func (r *ModelRouter) ResolveStrict(virtualModel string, protocol string) (*Route, error) {
	return r.resolveStrict(virtualModel, protocol, r.projectRoot)
}

// ResolveStrictForProject resolves a request for an explicitly attributed
// project. The proxy uses this per request so a shared proxy process cannot
// leak one project's gateway binding into another project's request.
func (r *ModelRouter) ResolveStrictForProject(virtualModel, protocol, projectRoot string) (*Route, error) {
	return r.resolveStrict(virtualModel, protocol, projectRoot)
}

func (r *ModelRouter) resolveStrict(virtualModel, protocol, projectRoot string) (*Route, error) {
	if r == nil {
		return nil, nil
	}
	if err := r.loadError(); err != nil {
		return nil, err
	}
	if !r.IsActive() {
		return nil, nil
	}
	model := strings.TrimSpace(virtualModel)
	if model == "" {
		return nil, &RouteUnavailableError{Model: virtualModel, Reason: "model is required while virtual routing is active"}
	}
	route, err := r.resolve(model, protocol, projectRoot)
	if err != nil {
		return nil, err
	}
	if route == nil {
		return nil, &RouteUnavailableError{Model: model, Reason: "model is not registered or has no available route"}
	}
	return route, nil
}

// buildRoute constructs a Route from a ModelRoute entry.
func (r *ModelRouter) buildRoute(reg *pmdb.ModelRegistry, rt *pmdb.ModelRoute, protocol, apiKey string) *Route {
	prov := reg.FindProvider(rt.Provider)
	if prov == nil {
		return nil
	}

	realModel := rt.ModelOpenAI
	baseURL := prov.OpenAIURL
	if protocol == "anthropic" {
		if rt.ModelAnthropic != "" {
			realModel = rt.ModelAnthropic
		}
		if prov.AnthropicURL != "" {
			baseURL = prov.AnthropicURL
		}
	} else if protocol == "responses" {
		if rt.ModelResponses != "" {
			realModel = rt.ModelResponses
		}
		if prov.ResponsesURL != "" {
			baseURL = prov.ResponsesURL
		}
	}
	if realModel == "" {
		realModel = rt.ModelOpenAI // fallback
	}

	return &Route{
		Provider:  rt.Provider,
		RealModel: realModel,
		BaseURL:   baseURL,
		APIKey:    apiKey,
		Auth:      rt.Auth,
		Route:     rt.Route,
	}
}

// buildLegacyRoute handles the old single-provider format during migration.
func (r *ModelRouter) buildLegacyRoute(reg *pmdb.ModelRegistry, vm *pmdb.VirtualModel, prov *pmdb.Provider, protocol string) *Route {
	realModel := reg.ResolveModelForProtocol(vm.ID, protocol)
	baseURL := prov.OpenAIURL
	if protocol == "anthropic" && prov.AnthropicURL != "" {
		baseURL = prov.AnthropicURL
	}
	if baseURL == "" {
		return nil
	}
	return &Route{
		Provider:  vm.Provider,
		RealModel: realModel,
		BaseURL:   baseURL,
		APIKey:    reg.ResolveAPIKey(vm.Provider),
	}
}

// maskKeyStr returns a masked key string for logging.
func maskKeyStr(key string) string {
	if key == "" {
		return "(empty)"
	}
	if len(key) <= 10 {
		return key[:2] + "***"
	}
	return key[:6] + "..." + key[len(key)-4:]
}

// reloadCredentialStoreBestEffort re-reads the current credential profile
// from disk using the session password of the unlocked store, so newly
// written credentials (e.g. `aipmc gateway setup`) are picked up without a
// proxy restart. Returns the current/refreshed store or nil.
func reloadCredentialStoreBestEffort() *pmdb.CredentialStore {
	cur := pmdb.GetCredentialStore()
	if cur == nil {
		return nil
	}
	pw := cur.SessionPassword()
	if len(pw) == 0 {
		return cur
	}
	profile := cur.Profile
	st, err := pmdb.LoadCredentialsProfile(pw, profile)
	if err != nil || st == nil {
		return cur
	}
	st.UnlockSession(pw)
	pmdb.SetCredentialStore(st)
	return st
}

// ShouldPassthrough checks whether a virtual model supports Anthropic protocol
// natively (i.e., at least one route has a provider with anthropic_url and the
// route has a ModelAnthropic name). Used by the handler to decide whether to
// route /v1/messages through Anthropic passthrough or through the translation pipeline.
func (r *ModelRouter) ShouldPassthrough(virtualModel string) bool {
	if !r.IsActive() {
		return false
	}
	reg := r.getRegistry()
	vm := reg.FindModel(virtualModel)
	if vm == nil {
		return false
	}
	// Gateway-routed models always go through the unified conversion pipeline
	// (the server gateway speaks OpenAI chat); never native passthrough.
	for _, rt := range vm.Routes {
		if rt.Route == "gateway" {
			return false
		}
	}
	// Check routes first.
	for _, rt := range vm.Routes {
		prov := reg.FindProvider(rt.Provider)
		if prov != nil && prov.AnthropicURL != "" && rt.ModelAnthropic != "" {
			return true
		}
	}
	// Legacy fallback.
	if vm.Provider != "" {
		prov := reg.FindProvider(vm.Provider)
		return prov != nil && prov.AnthropicURL != "" && vm.Anthropic != ""
	}
	return false
}

// ShouldPassthroughResponses checks whether a virtual model supports the
// OpenAI Responses API natively (i.e., at least one route has a provider with
// responses_url and the route has a ModelResponses name). Used by the handler
// to decide whether to route /v1/responses through native passthrough or
// through the translation pipeline.
func (r *ModelRouter) ShouldPassthroughResponses(virtualModel string) bool {
	if !r.IsActive() {
		return false
	}
	reg := r.getRegistry()
	vm := reg.FindModel(virtualModel)
	if vm == nil {
		return false
	}
	for _, rt := range vm.Routes {
		if rt.Route == "gateway" {
			return false
		}
	}
	for _, rt := range vm.Routes {
		prov := reg.FindProvider(rt.Provider)
		if prov != nil && prov.ResponsesURL != "" && rt.ModelResponses != "" {
			return true
		}
	}
	return false
}

// joinedProviders returns a comma-separated list of provider names from the model's routes.
func joinedProviders(vm *pmdb.VirtualModel) string {
	if len(vm.Routes) == 0 {
		if vm.Provider != "" {
			return vm.Provider
		}
		return "unknown"
	}
	names := make([]string, 0, len(vm.Routes))
	for _, rt := range vm.Routes {
		names = append(names, rt.Provider)
	}
	return strings.Join(names, ", ")
}

// ListOpenAIModels returns the virtual model list in OpenAI /v1/models format.
func (r *ModelRouter) ListOpenAIModels() map[string]any {
	reg := r.getRegistry()
	models := make([]map[string]any, 0, len(reg.Models))
	for _, vm := range reg.Models {
		ownedBy := joinedProviders(&vm)
		models = append(models, map[string]any{
			"id":       vm.ID,
			"object":   "model",
			"owned_by": ownedBy,
		})
	}
	return map[string]any{
		"object": "list",
		"data":   models,
	}
}

// ListCodexModels returns the virtual model list in Codex CLI's extended format.
func (r *ModelRouter) ListCodexModels() []map[string]any {
	reg := r.getRegistry()
	models := make([]map[string]any, 0, len(reg.Models))

	// Sort by priority
	sorted := make([]pmdb.VirtualModel, len(reg.Models))
	copy(sorted, reg.Models)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Priority < sorted[j].Priority
	})

	for _, vm := range sorted {
		maxTokens := 131072
		slug := vm.ID
		display := vm.DisplayName
		if display == "" {
			display = slug
		}
		if model := DeepSeekCodexModel(slug); model != nil {
			model["display_name"] = display
			model["priority"] = vm.Priority
			models = append(models, model)
			continue
		}
		shellType := "local"

		reasonLevels := []map[string]string{}
		if vm.Tags != nil {
			for _, t := range vm.Tags {
				if t == "reasoning" {
					reasonLevels = []map[string]string{
						{"effort": "low", "description": "Low effort"},
						{"effort": "medium", "description": "Medium effort"},
						{"effort": "high", "description": "High effort"},
					}
					break
				}
			}
		}

		var defReasonLevel *string
		if len(reasonLevels) > 0 {
			s := "medium"
			defReasonLevel = &s
		}

		providers := joinedProviders(&vm)

		models = append(models, map[string]any{
			"slug":                         slug,
			"display_name":                 display,
			"description":                  fmt.Sprintf("Virtual model via %s", providers),
			"shell_type":                   shellType,
			"visibility":                   "list",
			"supported_in_api":             true,
			"priority":                     vm.Priority,
			"base_instructions":            "",
			"supports_reasoning_summaries": len(reasonLevels) > 0,
			"default_reasoning_summary":    "none",
			"default_reasoning_level":      defReasonLevel,
			"supported_reasoning_levels":   reasonLevels,
			"support_verbosity":            false,
			"truncation_policy": map[string]any{
				"mode":  "tokens",
				"limit": maxTokens,
			},
			"supports_parallel_tool_calls": true,
			"supports_search_tool":         false,
			"web_search_tool_type":         "text",
			"experimental_supported_tools": []string{},
		})
	}
	return models
}

// peekModel reads the model field from a JSON request body without fully
// parsing the entire payload. Returns the model name and the body bytes.
func peekModel(body []byte) string {
	var peek struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &peek) == nil {
		return peek.Model
	}
	return ""
}

// replaceModelInBody replaces the "model" field in a JSON body with a new value.
// Uses json.Unmarshal → modify → json.Marshal for correctness with nested keys.
// When the model field is not found, the body is returned unchanged.
func replaceModelInBody(bodyJSON []byte, newModel string) []byte {
	if newModel == "" {
		return bodyJSON
	}
	// Try to unmarshal, replace, and re-marshal for correctness
	var raw map[string]any
	if json.Unmarshal(bodyJSON, &raw) != nil {
		return bodyJSON
	}
	raw["model"] = newModel
	out, err := json.Marshal(raw)
	if err != nil {
		return bodyJSON
	}
	return out
}
