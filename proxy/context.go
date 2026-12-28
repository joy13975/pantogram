package main

import (
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const minimumContext = 500_000

func (q *quotaBalancer) syncSubscriptionModels() {
	registry := cliproxy.GlobalModelRegistry()
	for _, entry := range q.manager.List() {
		if entry.AuthKind() != auth.AuthKindOAuth || entry.Disabled || entry.Status == auth.StatusDisabled {
			continue
		}
		models, epoch := registry.GetModelsAndEpochForClient(entry.ID)
		if len(models) == 0 {
			continue
		}
		switch entry.Provider {
		case "claude":
			original := len(models)
			for name, route := range q.policy.Models {
				id := entry.Prefix + "/" + name
				if route.Metadata == nil || !slices.Contains(route.Subscriptions, id) || slices.ContainsFunc(models, func(m *cliproxy.ModelInfo) bool { return m.ID == id }) {
					continue
				}
				info := *route.Metadata
				info.ID, info.Name, info.DisplayName = id, id, id
				info.Type, info.Object, info.OwnedBy = "claude", "model", "anthropic"
				info.InputTokenLimit = info.ContextLength
				models = append(models, &info)
			}
			if len(models) == original {
				continue
			}
		case "codex":
			if !updateCodexContexts(models) {
				continue
			}
		default:
			continue
		}
		if q.manager.PublishIfRegistrationCurrent(entry.ID, entry.RegistrationEpoch, entry.Prefix, entry.Provider, false, entry.AuthKind(), entry.Attributes, func() bool {
			return replaceModels(entry.ID, entry.Provider, epoch, models)
		}) {
			q.manager.ReconcileRegistryModelStates(q.context, entry.ID)
			q.manager.RefreshSchedulerEntry(entry.ID)
		}
	}
}

func updateCodexContexts(models []*cliproxy.ModelInfo) bool {
	var candidates []map[string]any
	for _, model := range models {
		if model.MaxContextLength == 0 && model.ContextLength > 0 && model.ContextLength < minimumContext {
			// The SDK resolves the exact native model's template. For an unknown ID it uses the registered context.
			candidates = append(candidates, map[string]any{"id": model.ID, "context_length": model.ContextLength})
		}
	}
	if len(candidates) == 0 {
		return false
	}
	catalog, _ := openai.CodexClientModelsResponse(candidates)["models"].([]map[string]any)
	return applyCodexContexts(models, catalog)
}

func applyCodexContexts(models []*cliproxy.ModelInfo, catalog []map[string]any) bool {
	eligible := make(map[string]bool, len(catalog))
	for _, item := range catalog {
		id, _ := item["slug"].(string)
		// Synthesized entries use int for their registered context. Only exact catalog templates carry this decoded maximum.
		maximum, _ := item["max_context_window"].(float64)
		eligible[id] = maximum >= minimumContext
	}
	changed := false
	for _, model := range models {
		if eligible[model.ID] && model.MaxContextLength == 0 && model.ContextLength < minimumContext {
			model.ContextLength = minimumContext
			model.MaxContextLength = minimumContext
			model.InputTokenLimit = minimumContext
			changed = true
		}
	}
	return changed
}

func replaceModels(clientID, provider string, epoch uint64, models []*cliproxy.ModelInfo) bool {
	// Replacing metadata preserves the credential's active cooldown and its scheduler projection.
	registry := cliproxy.GlobalModelRegistry().(interface {
		ReplaceClientModels(string, string, uint64, []*cliproxy.ModelInfo) (uint64, bool)
	})
	_, applied := registry.ReplaceClientModels(clientID, provider, epoch, models)
	return applied
}
