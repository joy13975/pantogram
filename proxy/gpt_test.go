package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func terraFixture(t *testing.T) (*quotaBalancer, *helperRouter, *quotaVendor) {
	t.Helper()
	q, router, vendor := sdkFixture(t)
	q.policy.Prefixes["openai-sub"] = 97
	q.policy.Models["gpt-6.1-terra"] = autoModel{Subscriptions: []string{"openai-sub/gpt-6.1-terra"}, Fallback: "requesty-api/gpt-6.1-terra"}
	models := router.models()
	for _, prefix := range []string{"openai-sub", "requesty-api"} {
		provider := "codex"
		if prefix == "requesty-api" {
			provider = "requesty-api"
		}
		q.manager.RegisterExecutor(&vendorExecutor{vendor, provider})
		entry := &auth.Auth{ID: t.Name() + prefix, Prefix: prefix, Provider: provider, Status: auth.StatusActive, Metadata: map[string]any{"account_id": "fixture-account"}}
		if _, err := q.manager.Register(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
		id := prefix + "/gpt-6.1-terra"
		registry := cliproxy.GlobalModelRegistry()
		infos := append(registry.GetModelsForClient(entry.ID), &cliproxy.ModelInfo{ID: id, ContextLength: 500000, MaxContextLength: 500000, InputTokenLimit: 500000})
		registry.RegisterClient(entry.ID, provider, infos)
		t.Cleanup(func() { registry.UnregisterClient(entry.ID) })
		models = append(models, id)
	}
	models = append(models, autoPrefix+"gpt-6.1-terra")
	router.models = func() []string { return models }
	vendor.usage["openai-sub"] = 10
	return q, router, vendor
}

func TestTerraPollFallbackFailureRecoveryAndHelpers(t *testing.T) {
	q, r, v := terraFixture(t)
	q.schedule()
	waitQuotaPoll(t, q)
	if q.snapshots["openai-sub"].Error != "" || q.snapshots["openai-sub"].Windows["five_hour"] != 10 {
		t.Fatalf("Codex quota not read: %+v", q.snapshots["openai-sub"])
	}
	check := func(model, want string) {
		t.Helper()
		got, err := r.route("terra-session", model, "", "")
		if err != nil || got != want {
			t.Fatalf("%s -> %s %v; want %s", model, got, err, want)
		}
	}
	check(autoPrefix+"gpt-6.1-terra", "openai-sub/gpt-6.1-terra")
	check(helperPrefix+"haiku", "openai-sub/gpt-6.1-terra")
	q.mutex.Lock()
	snapshot := q.snapshots["openai-sub"]
	snapshot.Windows["seven_day"] = 97
	q.snapshots["openai-sub"] = snapshot
	q.mutex.Unlock()
	check(autoPrefix+"gpt-6.1-terra", "requesty-api/gpt-6.1-terra")
	check(helperPrefix+"sonnet", "requesty-api/gpt-6.1-terra")
	v.mutex.Lock()
	v.failure = 503
	v.mutex.Unlock()
	q.mutex.Lock()
	snapshot.NextCheck = time.Now().Add(-time.Second)
	q.snapshots["openai-sub"] = snapshot
	q.mutex.Unlock()
	q.schedule()
	waitQuotaPoll(t, q)
	if q.snapshots["openai-sub"].Error == "" || q.snapshots["openai-sub"].Windows["seven_day"] != 97 {
		t.Fatal("failed check discarded known exhausted quota")
	}
	check(helperPrefix+"fable", "requesty-api/gpt-6.1-terra")
	v.mutex.Lock()
	v.failure = 0
	v.mutex.Unlock()
	q.mutex.Lock()
	snapshot = q.snapshots["openai-sub"]
	snapshot.NextCheck = time.Now().Add(-time.Second)
	q.snapshots["openai-sub"] = snapshot
	q.mutex.Unlock()
	q.schedule()
	waitQuotaPoll(t, q)
	check(autoPrefix+"gpt-6.1-terra", "openai-sub/gpt-6.1-terra")
	check(helperPrefix+"haiku", "openai-sub/gpt-6.1-terra")
	if err := q.registerModels(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cliproxy.GlobalModelRegistry().UnregisterClient("pantogram-auto-fallback") })
}

func TestTerraPreOutputQuotaRejectionStaysInSameRequest(t *testing.T) {
	q, r, v := terraFixture(t)
	q.execute = func(model string, _ []byte, a *requestAttempt) attemptResult {
		if strings.HasPrefix(model, "openai-sub/") {
			return attemptResult{429, `{"error":{"type":"usage_limit_reached"}}`}
		}
		a.write([]byte(`{"content":[{"type":"text","text":"FALLBACK_OK"}]}`))
		return attemptResult{}
	}
	v.usage["openai-sub"] = 10
	request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/gpt-6.1-terra","messages":[{"role":"user","content":"continue"}]}`))
	request.Header.Set("X-Claude-Code-Session-Id", "terra-quota")
	response := httptest.NewRecorder()
	engine := gin.New()
	engine.Use(r.middleware)
	engine.POST("/v1/messages", func(c *gin.Context) { c.Status(599) })
	engine.ServeHTTP(response, request)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "FALLBACK_OK") || response.Header().Get("X-Pantogram-Routed-Model") != "requesty-api/gpt-6.1-terra" {
		t.Fatalf("quota reached client: %d %s", response.Code, response.Body.String())
	}
}

func TestCodexQuotaWeeklyOnlyNullResetAndInvalidResponses(t *testing.T) {
	for _, test := range []struct {
		body  string
		valid bool
		used  float64
		reset int64
	}{
		{`{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":41,"limit_window_seconds":604800,"reset_after_seconds":254700,"reset_at":1793842474},"secondary_window":null}}`, true, 41, 1793842474},
		{`{"rate_limit":{"primary_window":{"used_percent":97,"limit_window_seconds":604800,"reset_at":null},"secondary_window":null}}`, true, 97, 0},
		{`{"rate_limit":{"primary_window":null,"secondary_window":null}}`, false, 0, 0},
		{`{"rate_limit":{"primary_window":{"used_percent":101,"limit_window_seconds":18000}}}`, false, 0, 0},
	} {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(test.body), &raw); err != nil {
			t.Fatal(err)
		}
		windows, resets, err := parseCodexQuota(raw)
		if (err == nil) != test.valid {
			t.Fatalf("unexpected parse result: %v", err)
		}
		if test.valid {
			if windows["seven_day"] != test.used {
				t.Fatalf("wrong weekly usage: %v", windows)
			}
			if test.reset == 0 && len(resets) != 0 {
				t.Fatalf("invented reset: %v", resets)
			}
			if test.reset != 0 && resets["seven_day"].Unix() != test.reset {
				t.Fatalf("wrong weekly reset: %v", resets)
			}
		}
	}
}

func TestTerraPoolDoesNotResetClaudeRotationAndSwitchesPreferredPool(t *testing.T) {
	q, r, _ := terraFixture(t)
	first, err := r.route("claude-first", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"terra-one", "terra-two"} {
		if _, err := r.route(session, autoPrefix+"gpt-6.1-terra", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	second, err := r.route("claude-second", autoPrefix+"claude-sonnet-5-5", "", "")
	if err != nil || prefixOfModel(first) == prefixOfModel(second) {
		t.Fatalf("Terra reset Claude rotation: %s %s %v", first, second, err)
	}
	if _, err := r.route("claude-first", autoPrefix+"gpt-6.1-terra", "", ""); err != nil {
		t.Fatal(err)
	}
	state, err := q.readState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions["claude-first"].Preferred != "openai-sub" {
		t.Fatal("model switch retained a preferred channel outside the new pool")
	}
}

func TestRequestySearchResolvesModelsAcrossProtocols(t *testing.T) {
	q, r, _ := terraFixture(t)
	captured := make(chan map[string]json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/messages" || req.Header.Get("X-Api-Key") != "fixture-key" {
			t.Error("wrong Requesty endpoint/credential")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"SEARCH_OK"}]}`))
	}))
	defer server.Close()
	cfg := map[string]any{"config-version": 8, "api-keys": map[string]any{"openai-compatibility": []any{map[string]any{"name": "requesty-api", "prefix": "requesty-api", "base-url": server.URL + "/v1", "models": []any{map[string]any{"name": "policy/gpt-6.1-terra", "alias": "gpt-6.1-terra"}}, "keys": []any{map[string]string{"api-key": "fixture-key"}}}}}}
	cfg["api-keys"].(map[string]any)["claude"] = []any{map[string]any{
		"prefix": "requesty-api", "base-url": server.URL,
		"models": []any{map[string]any{"name": "policy/claude-haiku-5-5"}},
		"keys":   []any{map[string]string{"api-key": "fixture-key"}},
	}}
	data, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "proxy.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	r.search = &requestySearch{configPath: path}
	q.snapshots["openai-sub"] = quotaSnapshot{Windows: map[string]float64{"seven_day": 97}}
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/gpt-6.1-terra","tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"search"}]}`))
	req.Header.Set("X-App", "cli")
	req.Header.Set("X-Claude-Code-Session-Id", "terra-search")
	req.Header.Set("X-Pantogram-Initial-Model", autoPrefix+"gpt-6.1-terra")
	result := httptest.NewRecorder()
	engine := gin.New()
	engine.Use(r.middleware)
	engine.POST("/v1/messages", func(c *gin.Context) { c.Status(599) })
	engine.ServeHTTP(result, req)
	if result.Code != 200 || !strings.Contains(result.Body.String(), "SEARCH_OK") {
		t.Fatalf("search failed: %d %s", result.Code, result.Body.String())
	}
	body := <-captured
	if string(body["model"]) != `"policy/gpt-6.1-terra"` || !strings.Contains(string(body["tools"]), "requesty:web_search") {
		t.Fatalf("wrong Requesty alias/tool: %s %s", body["model"], body["tools"])
	}

	if _, err := r.route("claude-search", "requesty-api/claude-opus-5-5", "", ""); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"requesty-api/claude-opus-5-5","tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"search"}]}`))
	req.Header.Set("X-App", "cli")
	req.Header.Set("X-Claude-Code-Session-Id", "claude-search")
	result = httptest.NewRecorder()
	engine.ServeHTTP(result, req)
	if result.Code != 200 || !strings.Contains(result.Body.String(), "SEARCH_OK") {
		t.Fatalf("Claude search failed: %d %s", result.Code, result.Body.String())
	}
	body = <-captured
	if string(body["model"]) != `"policy/claude-haiku-5-5"` || !strings.Contains(string(body["tools"]), "requesty:web_search") {
		t.Fatalf("wrong Requesty Claude model/tool: %s %s", body["model"], body["tools"])
	}
}
