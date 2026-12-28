package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type quotaVendor struct {
	accessReject bool
	stream       func(string, []byte) []byte
	recoverAt    time.Time
	failure      int
	quotaCalls   int
	mutex        sync.Mutex
	usage        map[string]float64
	reset        time.Time
	calls        []string
	reject       string
	wait         <-chan struct{}
	entered      chan<- struct{}
}
type vendorExecutor struct {
	vendor   *quotaVendor
	provider string
}

func (e *vendorExecutor) Identifier() string                                          { return e.provider }
func (e *vendorExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) { return a, nil }
func (e *vendorExecutor) CountTokens(_ context.Context, entry *auth.Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	if entry.Prefix == e.vendor.reject {
		return executor.Response{}, &auth.Error{HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error","message":"This request would exceed your account rate limit"}}`}
	}
	return executor.Response{Payload: []byte(`{"input_tokens":10}`)}, nil
}
func (e *vendorExecutor) HttpRequest(ctx context.Context, a *auth.Auth, req *http.Request) (*http.Response, error) {
	if e.vendor.entered != nil {
		select {
		case e.vendor.entered <- struct{}{}:
		default:
		}
	}
	if e.vendor.wait != nil {
		select {
		case <-e.vendor.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	e.vendor.mutex.Lock()
	defer e.vendor.mutex.Unlock()
	e.vendor.quotaCalls++
	if e.vendor.failure != 0 {
		return &http.Response{StatusCode: e.vendor.failure, Body: io.NopCloser(strings.NewReader("temporarily unavailable"))}, nil
	}
	used := e.vendor.usage[a.Prefix]
	if (a.Prefix == "claude-a" || a.Prefix == "openai-sub") && !e.vendor.recoverAt.IsZero() && time.Now().After(e.vendor.recoverAt) {
		used = 0
		e.vendor.reject = ""
	}
	body, _ := json.Marshal(map[string]any{"five_hour": map[string]any{"utilization": used, "resets_at": e.vendor.reset}, "seven_day": map[string]any{"utilization": 25, "resets_at": e.vendor.reset}})
	if a.Provider == "codex" {
		if req.URL.String() != "https://chatgpt.com/backend-api/wham/usage" || req.Header.Get("Chatgpt-Account-Id") != "fixture-account" {
			return nil, fmt.Errorf("wrong OpenAI quota endpoint/account header")
		}
		body, _ = json.Marshal(map[string]any{"rate_limit": map[string]any{"allowed": used < 100, "limit_reached": used >= 100, "primary_window": map[string]any{"used_percent": used, "reset_at": e.vendor.reset.Unix(), "limit_window_seconds": 18000}, "secondary_window": map[string]any{"used_percent": 25, "reset_at": e.vendor.reset.Unix(), "limit_window_seconds": 604800}}})
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}
func (e *vendorExecutor) Execute(_ context.Context, a *auth.Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	return executor.Response{Payload: []byte(`{"id":"msg_fixture","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}],"model":"claude-sonnet-5-5","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":1}}`)}, nil
}
func (e *vendorExecutor) ExecuteStream(_ context.Context, a *auth.Auth, req executor.Request, _ executor.Options) (*executor.StreamResult, error) {
	e.vendor.mutex.Lock()
	e.vendor.calls = append(e.vendor.calls, a.Prefix)
	rejected := a.Prefix == e.vendor.reject
	e.vendor.mutex.Unlock()
	if rejected {
		return nil, &auth.Error{HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`}
	}
	if e.vendor.stream != nil {
		payload := e.vendor.stream(a.Prefix, req.Payload)
		chunks := make(chan executor.StreamChunk, 1)
		chunks <- executor.StreamChunk{Payload: payload}
		close(chunks)
		return &executor.StreamResult{Chunks: chunks}, nil
	}
	chunks := make(chan executor.StreamChunk, 5)
	for _, payload := range []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ROUTED_OK"}}

`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`,
	} {
		chunks <- executor.StreamChunk{Payload: []byte(payload)}
	}
	close(chunks)
	return &executor.StreamResult{Chunks: chunks}, nil
}

func sdkFixture(t *testing.T) (*quotaBalancer, *helperRouter, *quotaVendor) {
	t.Helper()
	q, models := fixtureBalancer(t)
	vendor := &quotaVendor{usage: map[string]float64{"claude-a": 10, "claude-b": 15}, reset: time.Now().Add(time.Hour)}
	manager := auth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	registry := cliproxy.GlobalModelRegistry()
	for _, prefix := range []string{"claude-a", "claude-b", "requesty-api"} {
		provider := "claude"
		if prefix == "requesty-api" {
			provider = "requesty-api"
		}
		manager.RegisterExecutor(&vendorExecutor{vendor, provider})
		entry := &auth.Auth{ID: t.Name() + prefix, Prefix: prefix, Provider: provider, Status: auth.StatusActive}
		if _, err := manager.Register(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
		var infos []*cliproxy.ModelInfo
		for _, model := range models {
			if strings.HasPrefix(model, prefix+"/") {
				infos = append(infos, &cliproxy.ModelInfo{ID: model, Type: "claude", ContextLength: 1000000, InputTokenLimit: 1000000, MaxCompletionTokens: 64000})
			}
		}
		registry.RegisterClient(entry.ID, provider, infos)
		t.Cleanup(func() { registry.UnregisterClient(entry.ID) })
	}
	q.manager = manager
	q.execute = sdkExecute(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, manager))
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }, quotas: q}
	ctx, cancel := context.WithCancel(q.context)
	q.context = ctx
	t.Cleanup(func() { cancel(); q.poll.Lock(); q.poll.Unlock() })
	return q, r, vendor
}

func TestTransientFailureReturnsToCatalogWithoutAnotherRequest(t *testing.T) {
	for _, status := range []int{408, 502, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			q, _, _ := sdkFixture(t)
			registry := cliproxy.GlobalModelRegistry()
			model := "requesty-api/claude-sonnet-5-5"
			listed := func() bool {
				for _, item := range registry.GetAvailableModels("claude") {
					if item["id"] == model {
						return true
					}
				}
				return false
			}
			if !listed() {
				t.Fatal("configured model absent before failure")
			}
			retry := 100 * time.Millisecond
			q.manager.MarkResult(q.context, auth.Result{
				AuthID: t.Name() + "requesty-api", Provider: "requesty-api",
				Model: "claude-sonnet-5-5", RouteModel: model, RetryAfter: &retry,
				Error: &auth.Error{HTTPStatus: status, Message: "upstream stream closed before [DONE]"},
			})
			if listed() {
				t.Fatal("model ignored its active failure cooldown")
			}
			time.Sleep(2 * retry)
			if !listed() {
				t.Fatal("expired transient failure still hides configured model; launcher cannot start")
			}
		})
	}
}

func TestSDKQuotaRejectionContinuesOnOtherSubscription(t *testing.T) {
	_, router, vendor := sdkFixture(t)
	vendor.reject = "claude-a"
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
	req.Header.Set("X-Claude-Code-Session-Id", "sdk-session")
	response := httptest.NewRecorder()
	fixtureEngine(router).ServeHTTP(response, req)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "ROUTED_OK") || strings.Contains(response.Body.String(), "rate_limit") {
		t.Fatalf("SDK quota reached client: %d %s", response.Code, response.Body.String())
	}
	if got := fmt.Sprint(vendor.calls); got != "[claude-a claude-b]" {
		t.Fatal(got)
	}
}

func TestAsyncQuotaCheckNeverBlocksInferenceAndCoalesces(t *testing.T) {
	q, router, vendor := sdkFixture(t)
	released := make(chan struct{})
	entered := make(chan struct{}, 1)
	vendor.wait = released
	vendor.entered = entered
	t.Cleanup(func() { close(released); q.poll.Lock(); q.poll.Unlock() })
	q.snapshots = map[string]quotaSnapshot{}
	q.schedule()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("quota check did not start")
	}
	start := time.Now()
	for range 5 {
		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
		req.Header.Set("X-Claude-Code-Session-Id", "nonblocking")
		res := httptest.NewRecorder()
		fixtureEngine(router).ServeHTTP(res, req)
		if res.Code != 200 || !strings.Contains(res.Body.String(), "ROUTED_OK") {
			t.Fatalf("inference stalled behind quota: %d %s", res.Code, res.Body.String())
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("quota check blocked inference for %s", elapsed)
	}
}

func TestAutoTokenCountingUsesAnActualCredential(t *testing.T) {
	for _, test := range []struct {
		model    string
		rejected bool
		status   int
	}{{autoPrefix + "claude-sonnet-5-5", false, 200}, {autoPrefix + "claude-sonnet-5-5", true, 200}, {"claude-a/claude-sonnet-5-5", true, 429}} {
		t.Run(fmt.Sprintf("%s/%v", test.model, test.rejected), func(t *testing.T) {
			q, router, vendor := sdkFixture(t)
			if test.rejected {
				vendor.reject = "claude-a"
			}
			if err := q.registerModels(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cliproxy.GlobalModelRegistry().UnregisterClient("pantogram-auto-fallback") })
			engine := fixtureEngine(router)
			engine.POST("/v1/messages/count_tokens", claude.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, q.manager)).ClaudeCountTokens)
			req := httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(`{"model":"`+test.model+`","messages":[{"role":"user","content":"count"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`))
			req.Header.Set("X-Claude-Code-Session-Id", "counter")
			req.Header.Set("X-App", "cli")
			res := httptest.NewRecorder()
			engine.ServeHTTP(res, req)
			if res.Code != test.status || (test.status == 200 && gjson.Get(res.Body.String(), "input_tokens").Int() <= 0) {
				t.Fatalf("token counting mode violated: %d %s", res.Code, res.Body.String())
			}
		})
	}
}

func waitQuotaPoll(t *testing.T, q *quotaBalancer) {
	t.Helper()
	done := make(chan struct{})
	go func() { q.poll.Lock(); q.poll.Unlock(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("quota poll did not finish")
	}
}

// observe records response headers the way the SDK does after an upstream reply.
func observe(t *testing.T, q *quotaBalancer, prefix string, at time.Time, signals map[string]string) {
	t.Helper()
	for _, entry := range q.manager.List() {
		if entry.Prefix != prefix {
			continue
		}
		headers := http.Header{}
		for key, value := range signals {
			headers.Set(key, value)
		}
		if !entry.Quota.ObserveResponseHeadersForProvider(entry.Provider, headers, at) {
			t.Fatal("SDK ignored the quota headers")
		}
		if _, err := q.manager.Update(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBusySubscriptionTakesUsageFromResponsesWithoutPolling(t *testing.T) {
	for _, used := range []float64{10, 85, 96} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			q, _, vendor := sdkFixture(t)
			reset := time.Now().Add(time.Hour).Truncate(time.Second)
			q.mutex.Lock()
			for prefix := range q.snapshots {
				q.snapshots[prefix] = quotaSnapshot{Updated: time.Now().Add(-time.Minute), Checked: time.Now().Add(-time.Minute), NextCheck: time.Now().Add(4 * time.Minute), Windows: map[string]float64{"five_hour": used, "seven_day": 10, "seven_day_opus": 40}}
			}
			q.mutex.Unlock()
			for i := range 20 {
				observe(t, q, "claude-a", time.Now(), map[string]string{
					"Anthropic-Ratelimit-Unified-5h-Utilization": fmt.Sprintf("%.2f", used/100), "Anthropic-Ratelimit-Unified-5h-Reset": fmt.Sprint(reset.Unix()),
					"Anthropic-Ratelimit-Unified-7d-Utilization": fmt.Sprintf("0.%d", 29+i),
				})
				q.schedule()
			}
			waitQuotaPoll(t, q)
			if vendor.quotaCalls != 0 {
				t.Fatalf("busy subscription polled the rate-limited quota endpoint %d times", vendor.quotaCalls)
			}
			state, err := q.readState()
			if err != nil {
				t.Fatal(err)
			}
			snapshot := state.Quotas["claude-a"]
			if want := map[string]float64{"five_hour": used, "seven_day": 48, "seven_day_opus": 40}; !maps.Equal(snapshot.Windows, want) {
				t.Fatalf("recorded usage %v, want %v", snapshot.Windows, want)
			}
			if !snapshot.Resets["five_hour"].Equal(reset) {
				t.Fatalf("recorded reset %s, want %s", snapshot.Resets["five_hour"], reset)
			}
		})
	}
}

func TestResponseUsageReplacesFailedChecksButKeepsRejectionsAndNewerData(t *testing.T) {
	q, _, _ := sdkFixture(t)
	model := "claude-a/claude-sonnet-5-5"
	now := time.Now()
	q.snapshots["claude-a"] = quotaSnapshot{Updated: now.Add(-time.Minute), Checked: now, NextCheck: now.Add(30 * time.Second), Failures: 1, Error: "quota endpoint HTTP 429", Windows: map[string]float64{"five_hour": 10, "seven_day": 10}}
	observe(t, q, "claude-a", now.Add(-2*time.Minute), map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0.99"})
	q.schedule()
	if snapshot := q.snapshots["claude-a"]; snapshot.Windows["seven_day"] != 10 || snapshot.Error == "" {
		t.Fatalf("a response older than the last check replaced it: %+v", snapshot)
	}
	if err := q.reject(model); err != nil {
		t.Fatal(err)
	}
	observe(t, q, "claude-a", now, map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0.12"})
	q.schedule()
	snapshot := q.snapshots["claude-a"]
	if snapshot.Error != "" || snapshot.Failures != 0 || snapshot.Windows["seven_day"] != 12 {
		t.Fatalf("live usage left the failed check in place: %+v", snapshot)
	}
	if healthy, reason := q.healthy(model); healthy {
		t.Fatalf("response headers cleared an actual quota rejection: %s", reason)
	}
}

func TestQuotaHeadersRejectUnusableValues(t *testing.T) {
	reset := time.Unix(1799023976, 0)
	for name, test := range map[string]struct {
		provider string
		signals  map[string]string
		windows  map[string]float64
		resets   map[string]time.Time
	}{
		"claude without a five-hour limit": {"claude", map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0.29", "Anthropic-Ratelimit-Unified-7d-Reset": "1799023976"}, map[string]float64{"seven_day": 29}, map[string]time.Time{"seven_day": reset}},
		"claude over the limit":            {"claude", map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "1.02"}, map[string]float64{"five_hour": 100}, map[string]time.Time{}},
		"claude garbage":                   {"claude", map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "NaN", "Anthropic-Ratelimit-Unified-7d-Utilization": "-1", "Retry-After": "0"}, map[string]float64{}, map[string]time.Time{}},
		"codex weekly plan":                {"codex", map[string]string{"X-Codex-Primary-Used-Percent": "8", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": "1799023976", "X-Codex-Secondary-Used-Percent": "0", "X-Codex-Secondary-Window-Minutes": "0"}, map[string]float64{"seven_day": 8}, map[string]time.Time{"seven_day": reset}},
		"codex both windows":               {"codex", map[string]string{"X-Codex-Primary-Used-Percent": "50", "X-Codex-Primary-Window-Minutes": "300", "X-Codex-Secondary-Used-Percent": "9", "X-Codex-Secondary-Window-Minutes": "10080"}, map[string]float64{"five_hour": 50, "seven_day": 9}, map[string]time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			windows, resets := parseQuotaHeaders(test.provider, test.signals)
			if !maps.Equal(windows, test.windows) || !maps.EqualFunc(resets, test.resets, time.Time.Equal) {
				t.Fatalf("got %v %v, want %v %v", windows, resets, test.windows, test.resets)
			}
		})
	}
}

func TestResetTimerAndGlobalResetPromoteWithoutUserQuotaRequests(t *testing.T) {
	q, r, vendor := sdkFixture(t)
	vendor.usage["claude-a"] = 100
	vendor.usage["claude-b"] = 100
	vendor.reset = time.Now().Add(2 * time.Minute)
	q.snapshots = map[string]quotaSnapshot{}
	q.schedule()
	waitQuotaPoll(t, q)
	q.mutex.Lock()
	snapshot := q.snapshots["claude-a"]
	q.mutex.Unlock()
	if !snapshot.NextCheck.Equal(vendor.reset.Add(time.Minute)) {
		t.Fatalf("reset+1m not scheduled: %s vs %s", snapshot.NextCheck, vendor.reset)
	}
	first, err := q.route("idle-reset", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || !strings.HasPrefix(first, "requesty-api/") {
		t.Fatalf("expected paid fallback: %s %v", first, err)
	}
	// Advance the scheduled deadline as if ten minutes elapsed; the real worker must poll without an inference request.
	vendor.mutex.Lock()
	vendor.usage["claude-a"] = 0
	vendor.mutex.Unlock()
	q.mutex.Lock()
	snapshot = q.snapshots["claude-a"]
	snapshot.NextCheck = time.Now().Add(50 * time.Millisecond)
	q.snapshots["claude-a"] = snapshot
	q.mutex.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.run(ctx)
	deadline := time.Now().Add(2 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		q.mutex.Lock()
		recovered = q.snapshots["claude-a"].Windows["five_hour"] == 0
		q.mutex.Unlock()
		if recovered {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !recovered {
		t.Fatal("idle reset timer did not recheck quota")
	}
	rec := httptest.NewRecorder()
	ctxPreview, _ := gin.CreateTestContext(rec)
	ctxPreview.Request = httptest.NewRequest(http.MethodPost, "/pantogram/session-routes", strings.NewReader(`{"idle-reset":{}}`))
	r.middleware(ctxPreview)
	preview := gjson.Get(rec.Body.String(), "idle-reset").String()
	if rec.Code != http.StatusOK || preview != "claude-a/claude-sonnet-5-5" {
		t.Fatalf("idle session still appears on fallback after recovery: %d %s", rec.Code, rec.Body)
	}
	state, err := q.readState()
	if err != nil || state.Sessions["idle-reset"].Target != first {
		t.Fatalf("preview changed recorded routing: %v %v", state.Sessions["idle-reset"], err)
	}

	next, err := q.route("idle-reset", autoPrefix+"claude-sonnet-5-5", "", false)
	if err != nil || next != preview {
		t.Fatalf("did not promote recovered subscription: %s %v", next, err)
	}
	pinned := "requesty-api/claude-opus-5-5"
	if err := q.recordPinned("opencode:switched", pinned); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	ctxPreview, _ = gin.CreateTestContext(rec)
	ctxPreview.Request = httptest.NewRequest(http.MethodPost, "/pantogram/session-routes", strings.NewReader(`{"opencode:switched":{"model":"auto-fallback/claude-sonnet-5-5"}}`))
	r.middleware(ctxPreview)
	preview = gjson.Get(rec.Body.String(), "opencode:switched").String()
	state, err = q.readState()
	if err != nil || state.Sessions["opencode:switched"].Target != pinned {
		t.Fatalf("preview overwrote the previous pin: %v %v", state.Sessions["opencode:switched"], err)
	}
	if next, err = q.route("opencode:switched", autoPrefix+"claude-sonnet-5-5", "", false); err != nil || next != preview {
		t.Fatalf("new selection preview %q (%d) differs from inference route %q: %v", preview, rec.Code, next, err)
	}
}

func TestFailedQuotaChecksRetainKnownDataAndRequireSuccessToClearRejection(t *testing.T) {
	q, _, vendor := sdkFixture(t)
	model := autoPrefix + "claude-sonnet-5-5"
	original, err := q.route("failure", model, "", false)
	if err != nil {
		t.Fatal(err)
	}
	q.reject(original)
	switched, err := q.route("failure", model, "", false)
	if err != nil || original == switched {
		t.Fatalf("did not switch: %s %s %v", original, switched, err)
	}
	vendor.failure = 503
	for _, expected := range []time.Duration{30 * time.Second, time.Minute} {
		q.mutex.Lock()
		snapshot := q.snapshots["claude-a"]
		snapshot.NextCheck = time.Now().Add(-time.Second)
		q.snapshots["claude-a"] = snapshot
		q.mutex.Unlock()
		q.schedule()
		waitQuotaPoll(t, q)
		q.mutex.Lock()
		snapshot = q.snapshots["claude-a"]
		q.mutex.Unlock()
		if snapshot.Error == "" || snapshot.Windows["five_hour"] != 10 {
			t.Fatalf("failed poll lost known quota: %+v", snapshot)
		}
		if wait := time.Until(snapshot.NextCheck); wait < expected-time.Second || wait > expected {
			t.Fatalf("wrong failed-check backoff: %s", wait)
		}
		kept, err := q.route("failure", model, "", false)
		if err != nil || kept != switched {
			t.Fatalf("failed quota check falsely promoted rejected subscription: %s %v", kept, err)
		}
	}
	vendor.mutex.Lock()
	vendor.failure = 0
	vendor.mutex.Unlock()
	q.mutex.Lock()
	snapshot := q.snapshots["claude-a"]
	snapshot.NextCheck = time.Now().Add(-time.Second)
	q.snapshots["claude-a"] = snapshot
	q.mutex.Unlock()
	q.schedule()
	waitQuotaPoll(t, q)
	restored, err := q.route("failure", model, "", false)
	if err != nil || restored != original {
		t.Fatalf("successful quota check failed to promote: %s %v", restored, err)
	}
}

func TestRateLimitedQuotaCheckWaitsOutTheLimit(t *testing.T) {
	q, _, vendor := sdkFixture(t)
	vendor.failure = http.StatusTooManyRequests
	for range 2 {
		q.mutex.Lock()
		snapshot := q.snapshots["claude-a"]
		snapshot.NextCheck = time.Now().Add(-time.Second)
		q.snapshots["claude-a"] = snapshot
		q.mutex.Unlock()
		q.schedule()
		waitQuotaPoll(t, q)
		q.mutex.Lock()
		wait := time.Until(q.snapshots["claude-a"].NextCheck)
		q.mutex.Unlock()
		// Calls made during the limit prolong it: every 30 seconds never recovered, two quiet minutes did.
		if wait < 2*time.Minute {
			t.Fatalf("retried a rate-limited quota check after %s", wait)
		}
	}
}

func TestDisabledSubscriptionCannotStopAutomaticSession(t *testing.T) {
	q, router, vendor := sdkFixture(t)
	if _, err := q.route("disabled", autoPrefix+"claude-sonnet-5-5", "", false); err != nil {
		t.Fatal(err)
	}
	for _, entry := range q.manager.List() {
		if entry.Prefix == "claude-a" {
			entry.Disabled = true
			if _, err := q.manager.Update(context.Background(), entry); err != nil {
				t.Fatal(err)
			}
		}
	}
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
	req.Header.Set("X-Claude-Code-Session-Id", "disabled")
	response := httptest.NewRecorder()
	fixtureEngine(router).ServeHTTP(response, req)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "ROUTED_OK") || fmt.Sprint(vendor.calls) != "[claude-b]" {
		t.Fatalf("disabled credential stopped session: %d %s %v", response.Code, response.Body.String(), vendor.calls)
	}
}

func TestUnavailableSubscriptionsFallbackAndRenewedCredentialsPromote(t *testing.T) {
	for _, problem := range []string{"expired", "unauthorized", "credential_cooldown", "model_cooldown"} {
		t.Run(problem, func(t *testing.T) {
			q, router, vendor := sdkFixture(t)
			const model = autoPrefix + "claude-sonnet-5-5"
			if _, err := q.route("auth-renewal", model, "", false); err != nil {
				t.Fatal(err)
			}
			for _, entry := range q.manager.List() {
				if entry.Provider != "claude" {
					continue
				}
				switch problem {
				case "expired":
					entry.Metadata = map[string]any{"access_token": "fixture-expired", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339)}
					entry.StatusMessage = "invalid grant (retrying)"
				case "unauthorized":
					entry.LastError = &auth.Error{HTTPStatus: 401, Message: "unauthorized"}
					entry.Status, entry.Unavailable = auth.StatusError, true
				case "credential_cooldown":
					entry.Unavailable = true
					entry.NextRetryAfter = time.Now().Add(time.Minute)
				case "model_cooldown":
					entry.ModelStates = map[string]*auth.ModelState{"claude-sonnet-5-5": {Unavailable: true, NextRetryAfter: time.Now().Add(time.Minute)}}
				}
				if _, err := q.manager.Update(context.Background(), entry); err != nil {
					t.Fatal(err)
				}
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"auto-fallback/claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"continue"}]}`))
			request.Header.Set("X-Claude-Code-Session-Id", "auth-renewal")
			response := httptest.NewRecorder()
			fixtureEngine(router).ServeHTTP(response, request)
			if response.Code != 200 || !strings.Contains(response.Body.String(), "ROUTED_OK") || fmt.Sprint(vendor.calls) != "[requesty-api]" {
				t.Fatalf("unavailable subscriptions stopped fallback: %d %s calls=%v", response.Code, response.Body, vendor.calls)
			}
			for _, entry := range q.manager.List() {
				if entry.Prefix != "claude-a" {
					continue
				}
				entry.Metadata = map[string]any{"access_token": "fixture-renewed", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)}
				entry.LastError, entry.ModelStates = nil, nil
				entry.Status = auth.StatusActive
				entry.Unavailable, entry.NextRetryAfter = false, time.Time{}
				if _, err := q.manager.Update(context.Background(), entry); err != nil {
					t.Fatal(err)
				}
				if problem == "model_cooldown" {
					q.manager.MarkResult(context.Background(), auth.Result{AuthID: entry.ID, Provider: entry.Provider, Model: "claude-sonnet-5-5", AccessToken: "fixture-renewed", Success: true})
				}
			}
			if target, err := q.route("auth-renewal", model, "", false); err != nil || target != "claude-a/claude-sonnet-5-5" {
				_, reason := q.healthy("claude-a/claude-sonnet-5-5")
				t.Fatalf("renewed subscription not promoted: %s %v (%s)", target, err, reason)
			}
		})
	}
}

func TestCredentialsExpireBetweenRouteSelectionAndExecution(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			q, router, _ := sdkFixture(t)
			execute := q.execute
			first := true
			q.execute = func(model string, body []byte, attempt *requestAttempt) attemptResult {
				if first {
					first = false
					for _, entry := range q.manager.List() {
						if entry.Provider == "claude" {
							entry.Metadata = map[string]any{"access_token": "fixture-expired", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339)}
							if _, err := q.manager.Update(context.Background(), entry); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				return execute(model, body, attempt)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":"auto-fallback/claude-sonnet-5-5","stream":%t,"messages":[{"role":"user","content":"continue"}]}`, stream)))
			request.Header.Set("X-Claude-Code-Session-Id", "expired-mid-request")
			response := httptest.NewRecorder()
			fixtureEngine(router).ServeHTTP(response, request)
			if response.Code != 200 || !strings.Contains(response.Body.String(), "OK") || response.Header().Get("X-Pantogram-Routed-Model") != "requesty-api/claude-sonnet-5-5" {
				t.Fatalf("credential expiry reached the client instead of falling back: %d %s", response.Code, response.Body)
			}
		})
	}
}

func TestFreshQuotaCannotPromoteBeforeSDKCooldownExpires(t *testing.T) {
	q, _, _ := sdkFixture(t)
	model := autoPrefix + "claude-sonnet-5-5"
	original, err := q.route("cached-quota", model, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range q.manager.List() {
		if entry.Prefix == "claude-a" {
			retry := 20 * time.Second
			q.manager.MarkResult(context.Background(), auth.Result{AuthID: entry.ID, Provider: entry.Provider, Model: "claude-sonnet-5-5", RetryAfter: &retry, Error: &auth.Error{HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error"}}`}})
		}
	}
	q.snapshots["claude-a"] = quotaSnapshot{Checked: time.Now(), Windows: map[string]float64{"five_hour": 0, "seven_day": 0}}
	next, err := q.route("cached-quota", model, "", false)
	if err != nil || next == original {
		t.Fatalf("fresh quota promoted into SDK cooldown: %s %v", next, err)
	}
}

func TestQuotaTimeoutKeepsInferenceAndCachedUsageWorking(t *testing.T) {
	q, _, vendor := sdkFixture(t)
	vendor.wait = make(chan struct{})
	q.mutex.Lock()
	snapshot := q.snapshots["claude-a"]
	snapshot.NextCheck = time.Now().Add(-time.Second)
	q.snapshots["claude-a"] = snapshot
	q.mutex.Unlock()
	q.schedule()
	started := time.Now()
	if _, err := q.route("timeout", autoPrefix+"claude-sonnet-5-5", "", false); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("quota timeout blocked routing")
	}
	done := make(chan struct{})
	go func() { q.poll.Lock(); q.poll.Unlock(); close(done) }()
	select {
	case <-done:
	case <-time.After(12 * time.Second):
		t.Fatal("quota request exceeded timeout")
	}
	q.mutex.Lock()
	snapshot = q.snapshots["claude-a"]
	q.mutex.Unlock()
	if !strings.Contains(snapshot.Error, context.DeadlineExceeded.Error()) || snapshot.Windows["five_hour"] != 10 {
		t.Fatalf("timeout lost known usage or was hidden: %+v", snapshot)
	}
}

func TestCanceledQuotaPollDoesNotOverwriteKnownUsage(t *testing.T) {
	q, _, vendor := sdkFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.context = ctx
	vendor.wait = make(chan struct{})
	entered := make(chan struct{}, 1)
	vendor.entered = entered
	q.mutex.Lock()
	before := q.snapshots["claude-a"]
	before.NextCheck = time.Now().Add(-time.Second)
	q.snapshots["claude-a"] = before
	q.mutex.Unlock()
	q.schedule()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("quota request did not start")
	}
	cancel()
	waitQuotaPoll(t, q)
	q.mutex.Lock()
	after := q.snapshots["claude-a"]
	q.mutex.Unlock()
	if after.Error != "" || !after.Checked.Equal(before.Checked) {
		t.Fatalf("shutdown replaced known quota with cancellation: %+v", after)
	}
}
