package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

func TestAutomaticChannelsAtExhaustionAndRecovery(t *testing.T) {
	q, err := loadBalancer("../config/routing.example.json")
	if err != nil {
		t.Fatal(err)
	}
	q.statePath = filepath.Join(t.TempDir(), "balancing.state.json")
	for name := range q.policy.Models {
		t.Run(name, func(t *testing.T) {
			for _, used := range []float64{0, 100, 0} {
				for prefix := range q.policy.Prefixes {
					q.snapshots[prefix] = quotaSnapshot{Windows: map[string]float64{"seven_day": used}}
				}
				got, err := q.route(t.Name(), autoPrefix+name, "", false)
				if (name == "claude-fable-5-2" || name == "claude-opus-5-6") && used == 100 {
					if err == nil || !strings.Contains(err.Error(), "no API fallback") {
						t.Fatalf("model has no Requesty equivalent, got %s, %v", got, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if name == "claude-sonnet-5-6" && used == 100 && got != "requesty-api/policy/claude-sonnet-5-6" {
					t.Fatalf("wrong Sonnet fallback: %s", got)
				}
				if used == 100 || name == "gemini-4-neon" {
					if !isRequestyModel(got) {
						t.Fatalf("at %.0f%% expected Requesty, got %s", used, got)
					}
				} else if !strings.HasPrefix(got, "openai-sub/") && !strings.HasPrefix(got, "claude-sub-") {
					t.Fatalf("expected subscription at %.0f%%, got %s", used, got)
				}
			}
		})
	}
}

func TestAutomaticSonnetHelperPrefersSubscription(t *testing.T) {
	q, err := loadBalancer("../config/routing.example.json")
	if err != nil {
		t.Fatal(err)
	}
	q.statePath = filepath.Join(t.TempDir(), "balancing.state.json")
	r := &helperRouter{directory: t.TempDir(), models: func() []string { return nil }, quotas: q}
	for _, version := range []string{"5-5", "5-6"} {
		if _, err = r.route("s", autoPrefix+"claude-opus-"+version, "", ""); err != nil {
			t.Fatal(err)
		}
		got, err := r.route("s", helperPrefix+"sonnet", "", "")
		if err != nil || !strings.HasPrefix(got, "claude-sub-") || !strings.HasSuffix(got, "/claude-sonnet-"+version) {
			t.Fatalf("Sonnet helper for %s got %s, %v", version, got, err)
		}
	}
}

func TestNativeManualAPIReserves(t *testing.T) {
	repo, _ := filepath.Abs("..")
	binary, err := filepath.EvalSymlinks(filepath.Join(os.Getenv("HOME"), ".local/bin/claude-original"))
	if err != nil {
		t.Fatal(err)
	}
	opencode := filepath.Join(os.Getenv("HOME"), ".opencode/bin/opencode")
	home := t.TempDir()
	root := filepath.Join(home, ".local/share/pantogram")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	var mutex sync.Mutex
	var calls []string
	reject := false
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model := gjson.GetBytes(body, "model").String()
		channel := "claude-reserve"
		key := r.Header.Get("X-Api-Key")
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		if strings.HasPrefix(r.URL.Path, "/openai/") {
			channel = "openai-reserve"
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if r.URL.Path != "/openai/responses" {
				t.Errorf("OpenAI reserve bypassed native Responses: %s", r.URL.Path)
			}
		}
		if key != "fixture-"+channel {
			t.Errorf("wrong reserve credential for %s", channel)
		}
		mutex.Lock()
		calls = append(calls, channel+"/"+model)
		denied := reject
		mutex.Unlock()
		if denied {
			w.WriteHeader(429)
			w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"reserve exhausted"}}`))
			return
		}
		payload := nativeStream(map[string]any{"type": "text", "text": "RESERVE_OK"}, "end_turn")
		if channel == "openai-reserve" {
			payload = codexStream(payload, model)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "application/json")
			payload = []byte(fmt.Sprintf(`{"id":"msg_reserve","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"RESERVE_OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, model))
		}
		w.Write(payload)
	}))
	defer vendor.Close()
	data, _ := os.ReadFile(filepath.Join(repo, "config/proxy.example.json"))
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	server, port := fixtureServer(t)
	raw["server"] = server
	raw["access"] = map[string]any{"api-keys": []string{"fixture-local"}}
	raw["oauth"].(map[string]any)["auth-dir"] = filepath.Join(home, "auth")
	delete(raw, "management")
	keys := raw["api-keys"].(map[string]any)
	delete(keys, "openai-compatibility")
	for kind, channel := range map[string]string{"claude": "claude", "codex": "openai"} {
		prefix := channel + "-reserve"
		groups := keys[kind].([]any)
		var selected []any
		for _, candidate := range groups {
			group := candidate.(map[string]any)
			if group["prefix"] != prefix {
				continue
			}
			group["base-url"] = vendor.URL + "/" + channel
			group["keys"].([]any)[0].(map[string]any)["api-key"] = "fixture-" + prefix
			selected = append(selected, group)
		}
		if len(selected) != 1 {
			t.Fatalf("expected one configured group for %s, found %d", prefix, len(selected))
		}
		keys[kind] = selected
	}
	_, ctx, request := serveFixture(t, root, raw, `{"manual-only-prefixes":["claude-reserve","openai-reserve"],"threshold-used-percent":{},"models":{}}`, port)
	deadline := time.Now().Add(10 * time.Second)
	expected := []string{"claude-reserve/claude-sonnet-5-6", "claude-reserve/claude-opus-5-6", "claude-reserve/claude-fable-5-2", "claude-reserve/claude-opus-5-5", "claude-reserve/claude-sonnet-5-5", "claude-reserve/claude-haiku-5-5", "openai-reserve/gpt-6.2-sol", "openai-reserve/gpt-6.1-terra", "openai-reserve/gpt-6-luna", "openai-reserve/gpt-6.3-astra"}
	var catalog []byte
	for {
		_, catalog = request("/v1/models", nil)
		if gjson.GetBytes(catalog, "data.#").Int() == int64(len(expected)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reserve catalog incomplete: %s", catalog)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, route := range expected {
		if !strings.Contains(string(catalog), `"`+route+`"`) {
			t.Errorf("requested route missing: %s", route)
		}
		for _, endpoint := range []string{"/v1/messages", "/v1/responses"} {
			body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":64,"stream":true,"messages":[{"role":"user","content":"Reply RESERVE_OK"}],"input":"Reply RESERVE_OK"}`, route))
			code, out := request(endpoint, body)
			if code != 200 || !bytes.Contains(out, []byte("RESERVE_OK")) {
				t.Fatalf("explicit %s via %s failed: %d %s", route, endpoint, code, out)
			}
		}
	}
	mutex.Lock()
	count := len(calls)
	mutex.Unlock()
	code, _ := request("/v1/messages", []byte(`{"model":"claude-sonnet-5-5","max_tokens":8,"messages":[{"role":"user","content":"No implicit reserve"}]}`))
	mutex.Lock()
	after := len(calls)
	mutex.Unlock()
	if code < 400 || after != count {
		t.Fatal("unprefixed request consumed a manual reserve")
	}
	for _, route := range []string{"claude-reserve/claude-sonnet-5-5", "openai-reserve/gpt-6.2-sol"} {
		body := func(model string) []byte {
			return []byte(fmt.Sprintf(`{"model":%q,"max_tokens":64,"stream":true,"messages":[{"role":"user","content":"helper"}]}`, model))
		}
		request("/v1/messages", body(route))
		code, _ := request("/v1/messages", body("pantogram-helper/haiku"))
		want := route
		if strings.HasPrefix(route, "claude-") {
			want = "claude-reserve/claude-haiku-5-5"
		}
		mutex.Lock()
		got := calls[len(calls)-1]
		mutex.Unlock()
		if code != 200 || got != want {
			t.Fatalf("reserve helper escaped: %d %s; want %s", code, got, want)
		}
	}
	commands := installClientFixture(t, home, repo, binary, "claude-reserve/claude-sonnet-5-5", port)
	for _, harness := range []string{"Claude Code", "OpenCode"} {
		for _, route := range []string{"claude-reserve/claude-sonnet-5-5", "openai-reserve/gpt-6.2-sol"} {
			t.Run(harness+"/"+route, func(t *testing.T) {
				commandCtx, stop := context.WithTimeout(ctx, 30*time.Second)
				defer stop()
				cmd := exec.CommandContext(commandCtx, filepath.Join(repo, "bin/pantogram-claude"), "-p", "Reply RESERVE_OK", "--model", route, "--setting-sources", "", "--tools", "", "--output-format", "json")
				if harness == "OpenCode" {
					cmd = exec.CommandContext(commandCtx, opencode, "run", "--standalone", "--auto", "--format", "json", "--model", route+"#low", "Reply RESERVE_OK")
				}
				cmd.Dir = home
				for _, entry := range os.Environ() {
					if !strings.HasPrefix(entry, "HOME=") && !strings.HasPrefix(entry, "ANTHROPIC_") && !strings.HasPrefix(entry, "PANTOGRAM_") && !strings.HasPrefix(entry, "CLAUDE_") && !strings.HasPrefix(entry, "OPENCODE_") {
						cmd.Env = append(cmd.Env, entry)
					}
				}
				cmd.Env = append(cmd.Env, "HOME="+home, "PATH="+commands+":"+os.Getenv("PATH"), "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
				if harness == "OpenCode" {
					plugin, _ := json.Marshal(map[string]any{"plugins": []string{filepath.Join(repo, "opencode")}})
					cmd.Env = append(cmd.Env, "OPENCODE_CONFIG_CONTENT="+string(plugin))
				}
				out, err := cmd.CombinedOutput()
				if err != nil || !bytes.Contains(out, []byte("RESERVE_OK")) {
					t.Fatalf("native reserve selection failed: %v %s", err, out)
				}
			})
		}
	}
	for _, route := range []string{"claude-reserve/claude-opus-5-5", "openai-reserve/gpt-6.3-astra"} {
		mutex.Lock()
		reject = true
		mutex.Unlock()
		body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":64,"stream":true,"messages":[{"role":"user","content":"reserve exhausted"}]}`, route))
		code, _ := request("/v1/messages", body)
		mutex.Lock()
		reject = false
		got := calls[len(calls)-1]
		mutex.Unlock()
		if code != 429 || got != route {
			t.Fatalf("exhausted reserve switched channels: %d %s", code, got)
		}
	}

}

// serveFixture runs the complete proxy service on the given configuration until the test ends.
func serveFixture(t *testing.T, root string, raw map[string]any, routing string, port int) (string, context.Context, func(string, []byte) (int, []byte)) {
	t.Helper()
	data, _ := json.Marshal(raw)
	path := filepath.Join(root, "proxy.json")
	os.WriteFile(path, data, 0600)
	os.WriteFile(filepath.Join(root, "routing.json"), []byte(routing), 0600)
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	builder, quotas, err := proxyBuilder(ctx, cfg, path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := builder.Build()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- service.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("proxy fixture did not stop")
		}
		for _, entry := range quotas.manager.List() {
			cliproxy.GlobalModelRegistry().UnregisterClient(entry.ID)
		}
		cliproxy.SetGlobalModelRegistryHook(nil)
	})
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	request := func(endpoint string, body []byte) (int, []byte) {
		t.Helper()
		r, _ := http.NewRequest("GET", base+endpoint, nil)
		if body != nil {
			r.Method = "POST"
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Opencode-Session-Id", "ses_reserve_probe")
		}
		r.Header.Set("Authorization", "Bearer fixture-local")
		r.Header.Set("Anthropic-Version", "2023-06-01")
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		out, _ := io.ReadAll(response.Body)
		return response.StatusCode, out
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := http.Get(base + "/health")
		if err == nil {
			r.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("proxy startup timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return base, ctx, request
}

// fixtureServer returns the production server settings on a free local port.
func fixtureServer(t *testing.T) (map[string]any, int) {
	t.Helper()
	data, err := os.ReadFile("../config/proxy.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var production struct {
		Server map[string]any `json:"server"`
	}
	if err = json.Unmarshal(data, &production); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	production.Server["port"] = port
	return production.Server, port
}

// installClientFixture gives home the layout make install and Claude Code settings produce, and returns its commands directory.
func installClientFixture(t *testing.T, home, repo, native, model string, port int) string {
	t.Helper()
	commands := filepath.Join(home, "commands")
	private := filepath.Join(home, ".local/share/pantogram/bin")
	for _, directory := range []string{commands, private, filepath.Join(home, ".claude")} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	settings, err := json.Marshal(map[string]any{"model": model, "env": map[string]string{
		"ANTHROPIC_BASE_URL": fmt.Sprintf("http://127.0.0.1:%d", port), "ANTHROPIC_DEFAULT_MODEL": model,
		"ANTHROPIC_DEFAULT_SONNET_MODEL": helperPrefix + "sonnet", "ANTHROPIC_DEFAULT_HAIKU_MODEL": helperPrefix + "haiku",
		"CLAUDE_CODE_MAX_CONTEXT_TOKENS": "500000", "ENABLE_TOOL_SEARCH": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, ".claude/settings.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(filepath.Dir(private), "auth.plist"), []byte(`<plist><dict><key>Label</key><string>test.pantogram.auth</string></dict></plist>`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(commands, "launchctl"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{filepath.Join(commands, "claude-original"): native, filepath.Join(private, "claude"): filepath.Join(repo, "bin/pantogram-claude")} {
		if err = os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	return commands
}
