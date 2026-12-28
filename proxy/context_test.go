package main

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
)

func TestCodexContextsUseAdvertisedMaximum(t *testing.T) {
	models := []*cliproxy.ModelInfo{
		{ID: "openai-sub/new-model", ContextLength: 272000, InputTokenLimit: 272000},
		{ID: "openai-sub/small-model", ContextLength: 272000},
		{ID: "openai-sub/unlisted-model", ContextLength: 272000},
		{ID: "openai-sub/large-model", ContextLength: 640000},
	}
	catalog := []map[string]any{
		{"slug": "openai-sub/new-model", "max_context_window": float64(872000)},
		{"slug": "openai-sub/small-model", "max_context_window": float64(300000)},
		{"slug": "openai-sub/large-model", "max_context_window": float64(872000)},
	}
	registry := cliproxy.GlobalModelRegistry()
	registry.RegisterClient(t.Name(), "codex", models)
	t.Cleanup(func() { registry.UnregisterClient(t.Name()) })
	models, epoch := registry.GetModelsAndEpochForClient(t.Name())
	if !applyCodexContexts(models, catalog) || !replaceModels(t.Name(), "codex", epoch, models) {
		t.Fatal("context update failed")
	}
	want := map[string]int{
		"openai-sub/new-model": 500000, "openai-sub/small-model": 272000,
		"openai-sub/unlisted-model": 272000, "openai-sub/large-model": 640000,
	}
	for _, model := range registry.GetAvailableModels("claude") {
		id := model["id"].(string)
		if size, ok := want[id]; ok {
			if model["max_input_tokens"] != size {
				t.Errorf("%s: expected %d, got %v", id, size, model["max_input_tokens"])
			}
			delete(want, id)
		}
	}
	if len(want) != 0 {
		t.Fatal("missing published models", want)
	}
}

func TestSubscriptionCatalogBeforeSDKUpdate(t *testing.T) {
	q, _, _ := sdkFixture(t)
	policy, err := loadBalancer("../config/routing.example.json")
	if err != nil {
		t.Fatal(err)
	}
	q.policy = policy.policy
	registry := cliproxy.GlobalModelRegistry()
	for _, entry := range q.manager.List() {
		if entry.Prefix != "claude-a" {
			continue
		}
		entry.Prefix = "claude-sub-a"
		entry.Metadata = map[string]any{"type": "claude", "email": "test@example.com", "access_token": "fixture"}
		if _, err = q.manager.Update(q.context, entry); err != nil {
			t.Fatal(err)
		}
		old := entry.Prefix + "/claude-opus-5-5"
		current := entry.Prefix + "/claude-opus-5-6"
		registry.RegisterClient(entry.ID, "claude", []*cliproxy.ModelInfo{{ID: old, ContextLength: 1000000}})
		q.syncSubscriptionModels()
		for _, id := range []string{old, current, entry.Prefix + "/claude-sonnet-5-6"} {
			if !registry.ClientSupportsModel(entry.ID, id) {
				t.Errorf("missing %s", id)
			}
		}
	}
}
