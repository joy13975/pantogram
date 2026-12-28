package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

const extraUsageRejection = `{"type":"error","error":{"type":"invalid_request_error","message":"Third-party apps now draw from your extra usage, not your plan limits. Add more at claude.ai/admin-settings/usage and keep going."},"request_id":"req_fixture"}`

func TestOpenCodeExtraUsageRejectionFallsBackWithoutBlockingClaudeCode(t *testing.T) {
	q, models := fixtureBalancer(t)
	var calls []string
	q.execute = func(model string, body []byte, attempt *requestAttempt) attemptResult {
		calls = append(calls, model)
		if model != models[2] {
			return attemptResult{400, extraUsageRejection}
		}
		attempt.write([]byte("REQUESTY_CONTINUED"))
		return attemptResult{}
	}
	router := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	request := func(session string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
		req.Header.Set("X-Opencode-Session-Id", session)
		response := httptest.NewRecorder()
		fixtureEngine(router).ServeHTTP(response, req)
		return response
	}
	response := request("ses_extra_usage")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "REQUESTY_CONTINUED") || strings.Join(calls, ",") != strings.Join(models[:3], ",") {
		t.Fatalf("access rejection reached OpenCode instead of Requesty: %d %s %v", response.Code, response.Body.String(), calls)
	}
	calls = nil
	response = request("ses_new")
	if response.Code != 200 || len(calls) != 1 || calls[0] != models[2] {
		t.Fatalf("new OpenCode session retried known client-ineligible subscriptions: %v", calls)
	}
	claude, err := q.route("claude-code-session", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || claude == models[2] {
		t.Fatalf("OpenCode access rejection blocked Claude Code: %s %v", claude, err)
	}
	state, err := q.readState()
	if err != nil {
		t.Fatal(err)
	}
	restarted := &quotaBalancer{policy: q.policy, statePath: q.statePath, snapshots: q.snapshots}
	kept, err := restarted.route("opencode:ses_after_restart", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || kept != models[2] {
		t.Fatalf("restart erased client rejection: %s %v", kept, err)
	}
	for prefix := range state.ClientBlocked["opencode"] {
		state.ClientBlocked["opencode"][prefix] = time.Now().Add(-time.Second)
	}
	if err = q.persist(state); err != nil {
		t.Fatal(err)
	}
	restored, err := q.route("opencode:ses_extra_usage", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || restored == models[2] {
		t.Fatalf("expired client rejection prevented a subscription retry: %s %v", restored, err)
	}
}

func TestClientAccessErrorsDoNotReplayOutputOrHideOtherInvalidRequests(t *testing.T) {
	for _, partial := range []bool{false, true} {
		q, models := fixtureBalancer(t)
		calls := 0
		q.execute = func(_ string, _ []byte, a *requestAttempt) attemptResult {
			calls++
			if partial {
				a.write([]byte("event: content_block_delta\ndata: {\"partial\":true}\n\n"))
				return attemptResult{400, extraUsageRejection}
			}
			return attemptResult{400, `{"error":{"type":"invalid_request_error","message":"messages: invalid tool result"}}`}
		}
		router := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true}`))
		req.Header.Set("X-Opencode-Session-Id", "ses_error")
		response := httptest.NewRecorder()
		fixtureEngine(router).ServeHTTP(response, req)
		if calls != 1 || (partial && !strings.Contains(response.Body.String(), "event: error")) || (!partial && response.Code != 400) {
			t.Fatalf("unrelated error hidden or partial output replayed: partial=%v calls=%d response=%d %s", partial, calls, response.Code, response.Body.String())
		}
	}
}

func TestOpenCodeMessagesPreserveSessionAllocationAndParent(t *testing.T) {
	q, router, vendor := sdkFixture(t)
	vendor.reject = "claude-a"
	request := func(id, parent, model string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
		req.Header.Set("X-Opencode-Session-Id", id)
		req.Header.Set("X-Opencode-Parent-Session-Id", parent)
		response := httptest.NewRecorder()
		fixtureEngine(router).ServeHTTP(response, req)
		return response
	}
	for _, id := range []string{"ses_parent", "ses_other"} {
		response := request(id, "", "auto-fallback/claude-sonnet-5-5")
		if response.Code != 200 || !strings.Contains(response.Body.String(), "ROUTED_OK") {
			t.Fatalf("OpenCode request bypassed automatic routing: %d %s", response.Code, response.Body.String())
		}
	}
	response := request("ses_child", "ses_parent", "auto-fallback/claude-sonnet-5-5")
	state, err := q.readState()
	if err != nil || response.Code != 200 || state.Sessions["opencode:ses_child"].Owner != "opencode:ses_parent" {
		t.Fatalf("child lost parent assignment: %d %+v %v", response.Code, state, err)
	}
}

func TestOpenCodeResponsesFallbackUsesResponsesProtocolAndKeepsInput(t *testing.T) {
	q, router, vendor := terraFixture(t)
	var calls []string
	q.execute = func(model string, body []byte, attempt *requestAttempt) attemptResult {
		calls = append(calls, model)
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil || payload["input"] != "TOOLS_AND_HISTORY" || payload["model"] != model || attempt.c.Request.URL.Path != "/v1/responses" {
			t.Fatalf("lost native Responses input: %s %v", body, err)
		}
		if strings.HasPrefix(model, "openai-sub/") {
			vendor.mutex.Lock()
			vendor.usage["openai-sub"] = 100
			vendor.mutex.Unlock()
			return attemptResult{429, `{"error":{"type":"usage_limit_reached"}}`}
		}
		attempt.write([]byte(`{"id":"resp_ok","object":"response","status":"completed","output":[]}`))
		return attemptResult{}
	}
	engine := gin.New()
	engine.Use(router.middleware)
	engine.POST("/v1/responses", func(c *gin.Context) { c.Status(599) })
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"auto-fallback/gpt-6.1-terra","input":"TOOLS_AND_HISTORY"}`))
	req.Header.Set("X-Opencode-Session-Id", "ses_gpt")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, req)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "resp_ok") || strings.Join(calls, ",") != "openai-sub/gpt-6.1-terra,requesty-api/gpt-6.1-terra" {
		t.Fatalf("Responses fallback failed: %d %s %v", response.Code, response.Body.String(), calls)
	}
}

func TestInFlightQuotaCheckCannotClearNewerRejection(t *testing.T) {
	q, _, vendor := sdkFixture(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	vendor.wait, vendor.entered = release, entered
	q.policy.Prefixes = map[string]float64{"claude-a": 97}
	q.snapshots = map[string]quotaSnapshot{}
	q.schedule()
	<-entered
	if err := q.reject("claude-a/claude-sonnet-5-5"); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitQuotaPoll(t, q)
	q.mutex.Lock()
	defer q.mutex.Unlock()
	if healthy, _ := q.healthy("claude-a/claude-sonnet-5-5"); healthy {
		t.Fatal("stale in-flight quota result erased a newer upstream rejection")
	}
}
