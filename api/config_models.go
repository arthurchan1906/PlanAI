package api

import (
	"fmt"

	pmdb "aipmc/db"
	"aipmc/u"
)

// applyModelRegistryPatch applies the providers/models portion of
// POST /pmai/config on top of the current registry.
//
// The HTTP endpoint is a partial config save: omitted registry sections stay
// unchanged. Model and route fields that are omitted keep their existing
// values, so an older editor that does not know about route/auth cannot
// silently downgrade an explicit local/gateway route to the legacy path.
func applyModelRegistryPatch(body map[string]any, existing *pmdb.ModelRegistry) (*pmdb.ModelRegistry, bool, error) {
	if existing == nil {
		existing = &pmdb.ModelRegistry{}
	}
	reg := &pmdb.ModelRegistry{
		Version:   existing.Version,
		Providers: append([]pmdb.Provider(nil), existing.Providers...),
		Models:    cloneVirtualModels(existing.Models),
	}
	changed := false

	if raw, ok := body["providers"]; ok && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, false, fmt.Errorf("providers must be a JSON array")
		}
		if len(items) == 0 {
			return nil, false, fmt.Errorf("providers cannot be an empty array — send null or omit the field to keep existing providers")
		}
		providers := make([]pmdb.Provider, 0, len(items))
		for _, rawProvider := range items {
			pm, ok := rawProvider.(map[string]any)
			if !ok {
				return nil, false, fmt.Errorf("provider entries must be JSON objects")
			}
			providers = append(providers, pmdb.Provider{
				Name:         u.Str(pm["name"]),
				OpenAIURL:    u.Str(pm["openai_url"]),
				AnthropicURL: u.Str(pm["anthropic_url"]),
				ResponsesURL: u.Str(pm["responses_url"]),
			})
		}
		reg.Providers = providers
		changed = true
	}

	if raw, ok := body["models"]; ok && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, false, fmt.Errorf("models must be a JSON array")
		}
		if len(items) == 0 {
			return nil, false, fmt.Errorf("models cannot be an empty array — send null or omit the field to keep existing models")
		}
		existingByID := make(map[string]*pmdb.VirtualModel, len(existing.Models))
		for i := range existing.Models {
			m := existing.Models[i]
			existingByID[m.ID] = &m
		}
		models := make([]pmdb.VirtualModel, 0, len(items))
		for _, rawModel := range items {
			mm, ok := rawModel.(map[string]any)
			if !ok {
				return nil, false, fmt.Errorf("model entries must be JSON objects")
			}
			vm, err := parseVirtualModelPatch(mm, existingByID[u.Str(mm["id"])])
			if err != nil {
				return nil, false, err
			}
			models = append(models, vm)
		}
		reg.Models = models
		changed = true
	}

	if changed {
		reg.Version = 1
	}
	return reg, changed, nil
}

func cloneVirtualModels(src []pmdb.VirtualModel) []pmdb.VirtualModel {
	out := make([]pmdb.VirtualModel, len(src))
	for i, m := range src {
		out[i] = m
		out[i].Routes = append([]pmdb.ModelRoute(nil), m.Routes...)
		out[i].Tags = append([]string(nil), m.Tags...)
	}
	return out
}

func parseVirtualModelPatch(mm map[string]any, existing *pmdb.VirtualModel) (pmdb.VirtualModel, error) {
	vm := pmdb.VirtualModel{}
	if existing != nil {
		vm = *existing
		vm.Routes = append([]pmdb.ModelRoute(nil), existing.Routes...)
		vm.Tags = append([]string(nil), existing.Tags...)
	}
	vm.ID = u.Str(mm["id"])
	if v, ok := mm["display_name"]; ok {
		vm.DisplayName = u.Str(v)
	}
	if v, ok := mm["visible_to"]; ok {
		vm.VisibleTo = u.Str(v)
	}
	if v, ok := mm["tags"]; ok {
		vm.Tags = stringSlice(v)
	}
	if v, ok := mm["priority"]; ok {
		vm.Priority = intValue(v)
	}

	if rawRoutes, present := mm["routes"]; present {
		items, ok := rawRoutes.([]any)
		if !ok && rawRoutes != nil {
			return vm, fmt.Errorf("model %s routes must be a JSON array", vm.ID)
		}
		if len(items) > 0 {
			routes := make([]pmdb.ModelRoute, 0, len(items))
			for i, rawRoute := range items {
				rm, ok := rawRoute.(map[string]any)
				if !ok {
					return vm, fmt.Errorf("model %s route entries must be JSON objects", vm.ID)
				}
				routes = append(routes, parseModelRoutePatch(rm, existingRouteAt(existing, u.Str(rm["provider"]), i)))
			}
			vm.Routes = routes
		} else if provider := u.Str(mm["provider"]); provider != "" {
			// Backward-compatible flat route format.
			rt, err := parseFlatModelRoute(mm, existing, provider)
			if err != nil {
				return vm, err
			}
			vm.Routes = []pmdb.ModelRoute{rt}
		} else {
			vm.Routes = nil
		}
	} else if provider := u.Str(mm["provider"]); provider != "" {
		// Backward-compatible flat route format when routes is omitted.
		rt, err := parseFlatModelRoute(mm, existing, provider)
		if err != nil {
			return vm, err
		}
		vm.Routes = []pmdb.ModelRoute{rt}
	}
	return vm, nil
}

// parseFlatModelRoute handles the pre-routes flat model shape without
// silently discarding an explicit route/auth contract on the existing model.
func parseFlatModelRoute(mm map[string]any, existing *pmdb.VirtualModel, provider string) (pmdb.ModelRoute, error) {
	rt := pmdb.ModelRoute{
		Provider:       provider,
		ModelAnthropic: u.Str(mm["anthropic"]),
		ModelOpenAI:    u.Str(mm["openai"]),
	}
	if existing == nil {
		return rt, nil
	}
	if old := existingRouteAt(existing, provider, 0); old != nil {
		rt.Route = old.Route
		rt.Auth = old.Auth
		return rt, nil
	}
	for _, old := range existing.Routes {
		if old.Route != "" || old.Auth != "" {
			return rt, fmt.Errorf("model %s flat provider %q would discard explicit route/auth from provider %q; send routes explicitly", existing.ID, provider, old.Provider)
		}
	}
	return rt, nil
}

func parseModelRoutePatch(rm map[string]any, existing *pmdb.ModelRoute) pmdb.ModelRoute {
	rt := pmdb.ModelRoute{
		Provider:       u.Str(rm["provider"]),
		ModelOpenAI:    u.Str(rm["model_openai"]),
		ModelAnthropic: u.Str(rm["model_anthropic"]),
		ModelResponses: u.Str(rm["model_responses"]),
	}
	if v, ok := rm["route"]; ok {
		rt.Route = u.Str(v)
	} else if existing != nil {
		rt.Route = existing.Route
	}
	if v, ok := rm["auth"]; ok {
		rt.Auth = u.Str(v)
	} else if existing != nil {
		rt.Auth = existing.Auth
	}
	return rt
}

func existingRouteAt(existing *pmdb.VirtualModel, provider string, index int) *pmdb.ModelRoute {
	if existing == nil {
		return nil
	}
	if provider != "" {
		for i := range existing.Routes {
			if existing.Routes[i].Provider == provider {
				return &existing.Routes[i]
			}
		}
	}
	if index >= 0 && index < len(existing.Routes) && existing.Routes[index].Provider == provider {
		return &existing.Routes[index]
	}
	return nil
}

func stringSlice(v any) []string {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func intValue(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}
