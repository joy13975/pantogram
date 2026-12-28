package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexResetCanRecoverWithoutErasingIndependentFailures(t *testing.T) {
	ctx := context.Background()
	manager := auth.NewManager(nil, nil, nil)
	manager.SetResultPolicy(auth.ResultPolicyFunc(subscriptionQuotaPolicy))
	credential := &auth.Auth{ID: t.Name(), Provider: "codex"}
	registry := cliproxy.GlobalModelRegistry()
	registry.RegisterClient(credential.ID, credential.Provider, []*cliproxy.ModelInfo{{ID: "gpt-6-astra"}, {ID: "gpt-6.1-sol"}, {ID: "independent"}})
	t.Cleanup(func() { registry.UnregisterClient(credential.ID) })
	if _, err := manager.Register(ctx, credential); err != nil {
		t.Fatal(err)
	}
	manager.MarkResult(ctx, auth.Result{AuthID: credential.ID, Provider: credential.Provider, Model: "independent", Error: &auth.Error{HTTPStatus: http.StatusNotFound, Message: "model not supported"}})
	before, _ := manager.GetByID(credential.ID)
	independentDeadline := before.ModelStates["independent"].NextRetryAfter
	oldWeeklyRetry := 486175 * time.Second
	start := time.Now()
	manager.MarkResult(ctx, auth.Result{AuthID: credential.ID, Provider: credential.Provider, Model: "gpt-6-astra", CredentialScope: true, RetryAfter: &oldWeeklyRetry,
		Error: &auth.Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"prolite","resets_at":1793601879,"limit_window_minutes":10080,"resets_in_seconds":486175}}`}})
	updated, _ := manager.GetByID(credential.ID)
	if !updated.Quota.Exceeded || updated.Quota.NextRecoverAt.Before(start) {
		t.Fatal("real quota exhaustion must still cool the credential")
	}
	if remaining := time.Until(updated.Quota.NextRecoverAt); remaining > time.Minute {
		t.Fatalf("external usage reset remains hidden behind stale local cooldown: %s", remaining)
	}
	if _, err := manager.Selector().Pick(ctx, "codex", "gpt-6.1-sol", executor.Options{}, []*auth.Auth{updated}); err == nil {
		t.Fatal("quota block must apply until its local cache expires")
	}
	// Replay the scheduler's state after expiry without sleeping through the cache lifetime.
	expired := time.Now().Add(-time.Second)
	updated.Quota.NextRecoverAt, updated.NextRetryAfter = expired, expired
	for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
		if state := updated.ModelStates[model]; state != nil {
			state.Quota.NextRecoverAt, state.NextRetryAfter = expired, expired
		}
	}
	if _, err := manager.Selector().Pick(ctx, "codex", "gpt-6.1-sol", executor.Options{}, []*auth.Auth{updated}); err != nil {
		t.Fatalf("Sol cannot retry upstream after local expiry: %v", err)
	}
	if _, err := manager.Selector().Pick(ctx, "codex", "independent", executor.Options{}, []*auth.Auth{updated}); err == nil || !updated.ModelStates["independent"].NextRetryAfter.Equal(independentDeadline) {
		t.Fatal("quota expiry erased an independent model failure")
	}
}

func TestQuotaPolicyPreservesOtherFailuresAndShorterRetry(t *testing.T) {
	for _, test := range []struct {
		name, provider, kind string
		status               int
		retry                time.Duration
	}{
		{"short-quota", "codex", "usage_limit_reached", http.StatusTooManyRequests, 10 * time.Second},
		{"other-provider", "claude", "usage_limit_reached", http.StatusTooManyRequests, time.Hour},
		{"other-limit", "codex", "rate_limit_error", http.StatusTooManyRequests, time.Hour},
		{"authorization", "codex", "usage_limit_reached", http.StatusUnauthorized, time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := auth.Result{Provider: test.provider, RetryAfter: &test.retry,
				Error: &auth.Error{HTTPStatus: test.status, Message: `{"error":{"type":"` + test.kind + `"}}`}}
			updated := subscriptionQuotaPolicy(context.Background(), result)
			if *updated.RetryAfter != test.retry || updated.CredentialScope != result.CredentialScope || updated.Error != result.Error {
				t.Fatal("unrelated or shorter retry changed")
			}
		})
	}
}

func TestClaudeQuotaResetIsNotHiddenBehindSDKWeeklyCooldown(t *testing.T) {
	manager := auth.NewManager(nil, nil, nil)
	manager.SetResultPolicy(auth.ResultPolicyFunc(subscriptionQuotaPolicy))
	credential := &auth.Auth{ID: t.Name(), Provider: "claude"}
	if _, err := manager.Register(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
	retry := 7 * 24 * time.Hour
	manager.MarkResult(context.Background(), auth.Result{AuthID: credential.ID, Provider: credential.Provider, Model: "claude-sonnet-5-5", CredentialScope: true, RetryAfter: &retry, Error: &auth.Error{HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit"}}`}})
	updated, _ := manager.GetByID(credential.ID)
	if wait := time.Until(updated.NextRetryAfter); wait > time.Minute {
		t.Fatalf("successful quota recheck cannot promote subscription for %s", wait)
	}
}
