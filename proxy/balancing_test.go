package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func fixtureBalancer(t *testing.T) (*quotaBalancer, []string) {
	t.Helper()
	models := []string{"claude-a/claude-sonnet-5-5", "claude-b/claude-sonnet-5-5", "requesty-api/claude-sonnet-5-5", "claude-a/claude-haiku-5-5", "claude-b/claude-haiku-5-5", "requesty-api/policy/claude-haiku-5-5", "claude-a/claude-opus-5-5", "claude-b/claude-opus-5-5", "requesty-api/claude-opus-5-5"}
	q := &quotaBalancer{policy: balancePolicy{Prefixes: map[string]float64{"claude-a": 97, "claude-b": 97}, Models: map[string]autoModel{}}, statePath: t.TempDir() + "/allocation.json", snapshots: map[string]quotaSnapshot{}, blocked: map[string]time.Time{}, context: context.Background()}
	for i := 0; i < len(models); i += 3 {
		_, native, _ := strings.Cut(models[i], "/")
		q.policy.Models[native] = autoModel{Subscriptions: models[i : i+2], Fallback: models[i+2]}
		models = append(models, autoPrefix+native)
		if i == 6 {
			break
		}
	}
	for prefix := range q.policy.Prefixes {
		q.snapshots[prefix] = quotaSnapshot{Checked: time.Now(), NextCheck: time.Now().Add(time.Minute), Windows: map[string]float64{"five_hour": 10, "seven_day": 50}}
	}
	return q, models
}

func fixtureEngine(r *helperRouter) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(r.middleware)
	engine.POST("/v1/messages", func(c *gin.Context) { c.String(200, "pinned") })
	return engine
}

func TestManualReservesCannotEnterAutomaticPolicy(t *testing.T) {
	for _, position := range []string{"none", "subscription", "fallback", "threshold"} {
		t.Run(position, func(t *testing.T) {
			policy := map[string]any{"manual-only-prefixes": []string{"claude-reserve"}, "threshold-used-percent": map[string]float64{"claude-a": 97}, "models": map[string]any{"claude-sonnet-5-5": map[string]any{"subscriptions": []string{"claude-a/claude-sonnet-5-5"}, "fallback": "requesty-api/claude-sonnet-5-5"}}}
			model := policy["models"].(map[string]any)["claude-sonnet-5-5"].(map[string]any)
			if position == "subscription" {
				model["subscriptions"] = []string{"claude-reserve/claude-sonnet-5-5"}
				policy["threshold-used-percent"].(map[string]float64)["claude-reserve"] = 97
			} else if position == "fallback" {
				model["fallback"] = "claude-reserve/claude-sonnet-5-5"
			} else if position == "threshold" {
				policy["threshold-used-percent"].(map[string]float64)["claude-reserve"] = 97
			}
			path := filepath.Join(t.TempDir(), "routing.json")
			data, _ := json.Marshal(policy)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := loadBalancer(path)
			if position == "none" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "manual-only") {
				t.Fatalf("manual reserve accepted by automatic policy: %v", err)
			}
		})
	}
}

func TestQuotaRoutingSkipsExhaustedWindowsAndKeepsHelpersTogether(t *testing.T) {
	q, models := fixtureBalancer(t)
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 10, "seven_day": 97}}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	main, err := r.route("parent", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil || main != models[1] {
		t.Fatalf("exhausted weekly quota was not bypassed: %s %v", main, err)
	}
	helper, err := r.route("parent", helperPrefix+"haiku", "", "")
	if err != nil || helper != models[4] {
		t.Fatalf("helper did not follow subscription: %s %v", helper, err)
	}
	q.snapshots["claude-b"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 97, "seven_day": 50}}
	main, err = r.route("parent", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil || main != models[2] {
		t.Fatalf("both subscriptions exhausted: %s %v", main, err)
	}
	helper, err = r.route("child", helperPrefix+"haiku", "parent", "")
	if err != nil || helper != models[5] {
		t.Fatalf("nested helper did not follow Requesty: %s %v", helper, err)
	}
	// A vendor/global reset promotes the original assigned subscription on the next request.
	q.snapshots["claude-b"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 0, "seven_day": 0}}
	main, err = r.route("parent", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil || main != models[1] {
		t.Fatalf("replenished subscription was not restored: %s %v", main, err)
	}
	helper, err = r.route("child", helperPrefix+"haiku", "parent", "")
	if err != nil || helper != models[4] {
		t.Fatalf("child did not follow promotion: %s %v", helper, err)
	}
}

func TestParallelSessionsAlternateStickAndSurviveProxyRestart(t *testing.T) {
	q, models := fixtureBalancer(t)
	var wg sync.WaitGroup
	chosen := make(chan string, 20)
	for i := range 20 {
		wg.Go(func() {
			model, err := q.route(fmt.Sprint(i), autoPrefix+"claude-sonnet-5-5", "", false)
			if err != nil {
				t.Error(err)
				return
			}
			chosen <- model
		})
	}
	wg.Wait()
	close(chosen)
	counts := map[string]int{}
	for model := range chosen {
		counts[model]++
	}
	if counts[models[0]] != 10 || counts[models[1]] != 10 {
		t.Fatal(counts)
	}
	first, err := q.route("odd", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil {
		t.Fatal(err)
	}
	restarted, _ := fixtureBalancer(t)
	restarted.statePath = q.statePath
	same, err := restarted.route("odd", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || same != first {
		t.Fatalf("lost existing assignment: %s %s %v", first, same, err)
	}
	next, err := restarted.route("next", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || next == first {
		t.Fatalf("rotation reset: %s %s %v", first, next, err)
	}
}

func TestQuotaParsingAndFamilyLimits(t *testing.T) {
	q, models := fixtureBalancer(t)
	var raw map[string]json.RawMessage
	err := json.Unmarshal([]byte(`{"five_hour":{"utilization":0,"resets_at":null},"seven_day":{"utilization":58},"seven_day_sonnet":{"utilization":100},"seven_day_opus":null,"seven_day_breakdown":{"percent":100}}`), &raw)
	if err != nil {
		t.Fatal(err)
	}
	windows, _, err := parseQuota(raw)
	if err != nil {
		t.Fatal(err)
	}
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: windows}
	if model, err := q.route("opus", autoPrefix+"claude-opus-5-5", "", false); err != nil || model != models[6] {
		t.Fatalf("Sonnet limit blocked Opus: %s %v", model, err)
	}
	if model, err := q.route("sonnet", autoPrefix+"claude-sonnet-5-5", "", false); err != nil || model != models[1] {
		t.Fatalf("Sonnet-only quota ignored: %s %v", model, err)
	}
}

func TestClaudeWeeklyQuotaAppliesWhenFiveHourWindowIsNull(t *testing.T) {
	q, models := fixtureBalancer(t)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"five_hour":null,"seven_day":{"utilization":97,"resets_at":"2026-11-16T22:00:00Z"}}`), &raw); err != nil {
		t.Fatal(err)
	}
	windows, resets, err := parseQuota(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := windows["five_hour"]; ok || resets["seven_day"].IsZero() {
		t.Fatalf("unexpected weekly-only snapshot: %v %v", windows, resets)
	}
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: windows}
	if got, err := q.route("weekly-only", autoPrefix+"claude-sonnet-5-5", "", false); err != nil || got != models[1] {
		t.Fatalf("weekly quota did not route away from the exhausted subscription: %s %v", got, err)
	}
}

func TestQuotaErrorsHiddenBeforeOutputWithoutReplayingPartialWork(t *testing.T) {
	for _, status := range []int{429, 403, 400, 401} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/partial=%v", status, partial), func(t *testing.T) {
				q, models := fixtureBalancer(t)
				calls := []string{}
				q.execute = func(model string, body []byte, a *requestAttempt) attemptResult {
					calls = append(calls, model)
					if model == models[0] {
						if partial {
							a.write([]byte("event: content_block_delta\ndata: {\"partial\":true}\n\n"))
						}
						return attemptResult{status, `{"error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit"}}`}
					}
					a.write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
					return attemptResult{}
				}
				r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
				engine := fixtureEngine(r)
				req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
				req.Header.Set("X-Claude-Code-Session-Id", "same-session")
				res := httptest.NewRecorder()
				engine.ServeHTTP(res, req)
				if !partial && status == 429 {
					if len(calls) != 2 || calls[1] != models[1] || res.Code != 200 || strings.Contains(res.Body.String(), "rate_limit") {
						t.Fatalf("quota escaped: %v %d %s", calls, res.Code, res.Body.String())
					}
				} else if len(calls) != 1 || (partial && !strings.Contains(res.Body.String(), "event: error")) || (!partial && res.Code != status) {
					t.Fatalf("unrelated error hidden or partial replayed: %v %d %s", calls, res.Code, res.Body.String())
				}
			})
		}
	}
}

func TestExplicitPrefixStaysPinnedEvenAtFullQuota(t *testing.T) {
	q, models := fixtureBalancer(t)
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 100, "seven_day": 100}}
	q.execute = func(string, []byte, *requestAttempt) attemptResult {
		t.Fatal("pinned request was intercepted")
		return attemptResult{}
	}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+models[0]+`"}`))
	req.Header.Set("X-Claude-Code-Session-Id", "pinned")
	res := httptest.NewRecorder()
	fixtureEngine(r).ServeHTTP(res, req)
	if res.Code != 200 || res.Body.String() != "pinned" {
		t.Fatalf("explicit route changed: %d %s", res.Code, res.Body.String())
	}
	helper, err := r.route("pinned", helperPrefix+"haiku", "", "")
	if err != nil || helper != models[3] {
		t.Fatalf("explicit helper changed: %s %v", helper, err)
	}
}

func TestHelperCannotPromoteIntoExhaustedMainModelFamily(t *testing.T) {
	q, models := fixtureBalancer(t)
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 10, "seven_day": 10, "seven_day_sonnet": 100}}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	main, err := r.route("mixed", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil || main != models[1] {
		t.Fatalf("wrong main: %s %v", main, err)
	}
	// Preserve the exhausted original preference to exercise helper promotion.
	q.mutex.Lock()
	state, _ := q.readState()
	binding := state.Sessions["mixed"]
	binding.Preferred = "claude-a"
	state.Sessions["mixed"] = binding
	if err = q.persist(state); err != nil {
		t.Fatal(err)
	}
	q.mutex.Unlock()
	helper, err := r.route("mixed", helperPrefix+"haiku", "", "")
	if err != nil || helper != models[4] {
		t.Fatalf("Haiku moved channel despite exhausted parent Sonnet: %s %v", helper, err)
	}
}

func TestFallbackPromotesAnyRecoveredSubscription(t *testing.T) {
	q, models := fixtureBalancer(t)
	for prefix := range q.snapshots {
		q.snapshots[prefix] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 100, "seven_day": 100}}
	}
	first, err := q.route("both-full", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || first != models[2] {
		t.Fatalf("expected Requesty: %s %v", first, err)
	}
	q.snapshots["claude-b"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 0, "seven_day": 0}}
	next, err := q.route("both-full", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || next != models[1] {
		t.Fatalf("healthy non-preferred subscription ignored: %s %v", next, err)
	}
}

func TestPinningParentDoesNotLetExistingAutoChildOverwriteIt(t *testing.T) {
	q, models := fixtureBalancer(t)
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	if _, err := r.route("parent-pin", autoPrefix+"claude-sonnet-5-5", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.route("old-child", helperPrefix+"haiku", "parent-pin", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.route("parent-pin", models[1], "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.route("old-child", helperPrefix+"haiku", "parent-pin", ""); err != nil {
		t.Fatal(err)
	}
	state, err := q.readState()
	if err != nil {
		t.Fatal(err)
	}
	if parent := state.Sessions["parent-pin"]; parent.Automatic || parent.Prefix != "claude-b" || parent.Model != models[1] {
		t.Fatalf("child rewrote pinned parent: %+v", parent)
	}
}

func TestMainStaysWithChannelChosenForExhaustedHelper(t *testing.T) {
	q, models := fixtureBalancer(t)
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 10, "seven_day": 10, "seven_day_haiku": 97}}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	if main, err := r.route("helper-limit", autoPrefix+"claude-sonnet-5-5", "", ""); err != nil || main != models[0] {
		t.Fatalf("bad initial: %s %v", main, err)
	}
	if helper, err := r.route("helper-limit", helperPrefix+"haiku", "", ""); err != nil || helper != models[4] {
		t.Fatalf("bad helper switch: %s %v", helper, err)
	}
	if main, err := r.route("helper-limit", autoPrefix+"claude-sonnet-5-5", "", ""); err != nil || main != models[1] {
		t.Fatalf("main oscillated into exhausted helper channel: %s %v", main, err)
	}
}

func TestFableUsesOpusOnRequestyAndStatsKeepActualModel(t *testing.T) {
	q, models := fixtureBalancer(t)
	logical := autoPrefix + "claude-fable-5-1"
	q.policy.Models["claude-fable-5-1"] = autoModel{Subscriptions: []string{"claude-a/claude-fable-5-1", "claude-b/claude-fable-5-1"}, Fallback: models[8]}
	for prefix := range q.snapshots {
		q.snapshots[prefix] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 100, "seven_day": 100}}
	}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	if got, err := r.route("fable", logical, "", ""); err != nil || got != models[8] {
		t.Fatalf("Fable fallback: %s %v", got, err)
	}
	if _, err := r.route("fable", helperPrefix+"haiku", "", ""); err != nil {
		t.Fatal(err)
	}
	state, err := q.readState()
	if err != nil {
		t.Fatal(err)
	}
	if entry := state.Sessions["fable"]; entry.Model != logical || entry.Target != models[8] {
		t.Fatalf("stats confuse Fable selection with actual model: %+v", entry)
	}
}

func TestSubscriptionOnlyModelLoadsAndHelperFollowsSessionChannel(t *testing.T) {
	policy := `{"threshold-used-percent":{"claude-a":97},"models":{"claude-fable-5-2":{"subscriptions":["claude-a/claude-fable-5-2"]}}}`
	path := filepath.Join(t.TempDir(), "routing.json")
	if err := os.WriteFile(path, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadBalancer(path); err != nil {
		t.Fatalf("subscription-only model rejected: %v", err)
	}
	q, models := fixtureBalancer(t)
	q.policy.Models["claude-fable-5-2"] = autoModel{Subscriptions: []string{"claude-a/claude-fable-5-2", "claude-b/claude-fable-5-2"}}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	main, err := r.route("fable-helper", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil || main != models[0] {
		t.Fatalf("bad initial: %s %v", main, err)
	}
	if helper, err := r.route("fable-helper", helperPrefix+"fable", "", ""); err != nil || helper != "claude-a/claude-fable-5-2" {
		t.Fatalf("fable helper did not follow the session channel: %s %v", helper, err)
	}
}

func TestSubscriptionOnlyModelFailsLoudWhenEverySubscriptionIsExhausted(t *testing.T) {
	q, models := fixtureBalancer(t)
	q.policy.Models["claude-fable-5-2"] = autoModel{Subscriptions: []string{"claude-a/claude-fable-5-2", "claude-b/claude-fable-5-2"}}
	for prefix := range q.snapshots {
		q.snapshots[prefix] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 100, "seven_day": 100}}
	}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	if got, err := r.route("fable-exhausted", autoPrefix+"claude-fable-5-2", "", ""); err == nil {
		t.Fatalf("exhausted subscription-only model routed to %q", got)
	}
}

const neonRoute = "requesty-api/policy/gemini-4-neon"

func neonBalancer(t *testing.T) (*quotaBalancer, []string) {
	t.Helper()
	q, models := fixtureBalancer(t)
	q.policy.Models["gemini-4-neon"] = autoModel{Fallback: neonRoute}
	return q, append(models, neonRoute, autoPrefix+"gemini-4-neon")
}

func TestPinnedParentKeepsSonnetHelperOnItsChannel(t *testing.T) {
	q, models := neonBalancer(t)
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	if _, err := r.route("pinned", models[1], "", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := r.route("pinned", helperPrefix+"sonnet", "", ""); err != nil || got != models[1] {
		t.Fatalf("pinned parent's sonnet helper left its channel: %s %v", got, err)
	}
}

func TestAutoFallbackNeonRoutesMainSession(t *testing.T) {
	q, models := neonBalancer(t)
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	if got, err := r.route("main", autoPrefix+"gemini-4-neon", "", ""); err != nil || got != neonRoute {
		t.Fatalf("auto-fallback/gemini-4-neon=%s %v", got, err)
	}
	if got, err := r.route("main", helperPrefix+"sonnet", "", ""); err != nil || got != neonRoute {
		t.Fatalf("helper of a Neon session=%s %v", got, err)
	}
}

func TestUnknownAutoModelCannotPoisonSessionHelperIntent(t *testing.T) {
	q, models := fixtureBalancer(t)
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	session := "invalid-model"
	if _, err := r.route(session, autoPrefix+"claude-sonnet-5-5", "", ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.directory, sessionFile(session))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.route(session, autoPrefix+"unknown-model", "", ""); err == nil {
		t.Fatal("unknown model accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("invalid model changed helper intent: %s -> %s", before, after)
	}
}
