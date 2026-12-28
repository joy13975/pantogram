package main

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCodexResponsesUsesAutomaticRouting(t *testing.T) {
	q, router, _ := terraFixture(t)
	q.schedule()
	waitQuotaPoll(t, q)
	const target = "openai-sub/gpt-6.1-terra"
	q.execute = func(model string, _ []byte, a *requestAttempt) attemptResult {
		if model != target {
			t.Fatalf("Codex request used %s, want %s", model, target)
		}
		a.write([]byte("routed"))
		return attemptResult{}
	}
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"auto-fallback/gpt-6.1-terra","input":"continue"}`))
	req.Header.Set("Session-Id", "0199b8c0-0000-7000-8000-000000000001")
	req.Header.Set("Thread-Id", req.Header.Get("Session-Id"))
	response := httptest.NewRecorder()
	engine := fixtureEngine(router)
	engine.POST("/v1/responses", func(c *gin.Context) { c.String(200, "bypassed") })
	engine.ServeHTTP(response, req)
	if response.Code != 200 || response.Body.String() != "routed" || response.Header().Get("X-Pantogram-Routed-Model") != target {
		t.Fatalf("Codex bypassed automatic routing: HTTP %d %s", response.Code, response.Body.String())
	}
}

func TestLegacyRequestyIdentifiersKeepPinnedRequestsAndHelpersWorking(t *testing.T) {
	model := "requesty-api/gpt-6.1-terra"
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return []string{model} }}
	if got, err := r.route("main", "requesty/gpt-6.1-terra", "", ""); err != nil || got != model {
		t.Fatalf("legacy selection did not reach canonical route: %s %v", got, err)
	}
	if _, err := r.remember(r.directory+"/"+sessionFile("old-session"), "requesty/gpt-6.1-terra"); err != nil {
		t.Fatal(err)
	}
	if got, err := r.route("old-session", helperPrefix+"haiku", "", ""); err != nil || got != model {
		t.Fatalf("saved legacy session lost its helper: %s %v", got, err)
	}
	engine := gin.New()
	engine.Use(r.middleware)
	engine.POST("/v1/responses", func(c *gin.Context) {
		var payload map[string]any
		if err := c.ShouldBindJSON(&payload); err != nil {
			t.Fatal(err)
		}
		c.JSON(200, payload)
	})
	request := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"requesty/gpt-6.1-terra","input":"preserve history"}`))
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || payload["model"] != model || payload["input"] != "preserve history" {
		t.Fatalf("legacy HTTP request changed identity or history: %s %v", response.Body.String(), err)
	}
}

func TestHelperFollowsSelectedProviderAndSurvivesRestart(t *testing.T) {
	models := []string{"requesty-api/claude-opus-5-5", "requesty-api/policy/claude-haiku-5-5", "claude-sub-a/claude-opus-5-5", "claude-sub-a/claude-haiku-5-5", "claude-sub-b/claude-opus-5-5", "claude-sub-b/claude-haiku-5-5", "openai-sub/gpt-6.1-sol"}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }}
	check := func(session, model, want string) {
		t.Helper()
		got, err := r.route(session, model, "", "")
		if err != nil || got != want {
			t.Fatalf("route(%q,%q)=%q,%v; want %q", session, model, got, err, want)
		}
	}
	for _, main := range []string{models[2], models[0], models[4], models[6]} {
		check("conversation-a", main, main)
		check("conversation-b", models[2], models[2])
		want := map[string]string{models[2]: models[3], models[0]: models[1], models[4]: models[5], models[6]: models[6]}[main]
		check("conversation-a", helperPrefix+"haiku-5-5", want)
		check("conversation-a", helperPrefix+"claude-haiku-5-5", want)
		check("conversation-b", helperPrefix+"haiku-5-5", models[3])
		r = &helperRouter{directory: r.directory, models: r.models}
		check("conversation-a", helperPrefix+"haiku-5-5", want)
		check("conversation-a", helperPrefix+"claude-haiku-5-5", want)
	}
}

func TestUninitializedHelperAndMissingFamilyFail(t *testing.T) {
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return []string{"requesty-api/claude-opus-5-5"} }}
	if _, err := r.route("", helperPrefix+"haiku-5-5", "", ""); err == nil {
		t.Fatal("missing identity accepted")
	}
	if _, err := r.route("new", helperPrefix+"haiku-5-5", "", ""); err == nil {
		t.Fatal("missing parent accepted")
	}
	if _, err := r.route("known", "requesty-api/claude-opus-5-5", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.route("known", helperPrefix+"haiku-5-5", "", ""); err == nil {
		t.Fatal("unavailable family accepted")
	}
}

func TestNestedAliasUsesParentAndNewSessionUsesInitialModel(t *testing.T) {
	models := []string{"requesty-api/claude-opus-5-5", "requesty-api/claude-sonnet-5-5", "requesty-api/policy/claude-haiku-5-5", "claude-sub-a/claude-opus-5-5", "claude-sub-a/claude-haiku-5-5"}
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return models }}
	if _, err := r.route("parent", models[0], "", ""); err != nil {
		t.Fatal(err)
	}
	got, err := r.route("child", helperPrefix+"sonnet-5-5", "parent", models[3])
	if err != nil || got != models[1] {
		t.Fatalf("nested sonnet=%s,%v", got, err)
	}
	if _, err := r.route("parent", models[3], "", ""); err != nil {
		t.Fatal(err)
	}
	got, err = r.route("child", helperPrefix+"haiku-5-5", "parent", models[3])
	if err != nil || got != models[2] {
		t.Fatalf("child changed with parent=%s,%v", got, err)
	}
	got, err = r.route("fresh", helperPrefix+"haiku-5-5", "", models[0])
	if err != nil || got != models[2] {
		t.Fatalf("initial model=%s,%v", got, err)
	}
}

func TestRequestySearchDoesNotSilentlyDropDomainRestrictions(t *testing.T) {
	models := []string{"requesty-api/claude-opus-5-5", "requesty-api/policy/claude-haiku-5-5"}
	router := &helperRouter{directory: t.TempDir(), models: func() []string { return models }}
	if _, err := router.route("session", models[0], "", ""); err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	engine.Use(router.middleware)
	engine.POST("/v1/messages", func(c *gin.Context) { c.Status(200) })
	request := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sub-a/claude-haiku-5-5","tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["example.com"]}]}`))
	request.Header.Set("X-App", "cli")
	request.Header.Set("X-Claude-Code-Session-Id", "session")
	result := httptest.NewRecorder()
	engine.ServeHTTP(result, request)
	if result.Code != 400 || !strings.Contains(result.Body.String(), "domain restrictions") {
		t.Fatalf("domain filter was dropped: %d %s", result.Code, result.Body.String())
	}
}

func TestExplicitContextSuffixStillInitializesProvider(t *testing.T) {
	models := []string{"requesty-api/claude-opus-5-5", "requesty-api/policy/claude-haiku-5-5"}
	router := &helperRouter{directory: t.TempDir(), models: func() []string { return models }}
	main := models[0] + "[1m]"
	if got, err := router.route("session", main, "", main); err != nil || got != main {
		t.Fatalf("main=%s,%v", got, err)
	}
	if got, err := router.route("session", helperPrefix+"haiku-5-5", "", main); err != nil || got != models[1] {
		t.Fatalf("helper=%s,%v", got, err)
	}
	if got, err := router.route("session", helperPrefix+"haiku[1m]", "", main); err != nil || got != models[1] {
		t.Fatalf("short suffix helper=%s,%v", got, err)
	}
}

func TestPinnedHelperWithMultipleVersions(t *testing.T) {
	old := "requesty-api/claude-sonnet-5-5"
	current := "requesty-api/policy/claude-sonnet-5-6"
	opus := "requesty-api/claude-opus-5-5"
	haiku := "requesty-api/policy/claude-haiku-5-5"
	fable := "claude-sub/claude-fable-5-2"
	latest := "claude-sub/claude-sonnet-5-10"
	r := &helperRouter{directory: t.TempDir(), models: func() []string {
		return []string{current, old, opus, haiku, fable, latest, "claude-sub/claude-sonnet-5-6"}
	}}
	for parent, want := range map[string]string{old: old, current: current, opus: old, haiku: old, fable: latest} {
		got, err := r.route(parent, helperPrefix+"sonnet", "", parent)
		if err != nil || got != want {
			t.Errorf("%s got %s, %v want %s", parent, got, err, want)
		}
	}
}
