package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

// Syntactically valid sample from CLIProxyAPI’s preserved-thinking tests.
const boundProbeSignature = "CAISqwIKiAEIEBgCKkBHRlRBsNiptQUWfPoOhuQKwi5LnncZVO9bB5jqOs76D7uBtgktML0zqJtNmLHXHHcgD6lk4MQu4QBXzFd1lbC3Mg5jbGF1ZGUtZmFibGUtNTgBQgh0aGlua2luZ1okZDk3NDM5NzUtNGJiMC00OTM2LTllMjgtZDViMGQyMWJkYzQ4EgxCGh+XVFFFeySAjtAaDL/A1LltGu6MMJ+eXSIwsN0oBpDrqLv22UBfkMnTotnIbkvkOyb9xZHgigG6OZVHaI3gThm+maLKmgO5PrFLKlDFYp+YZksy/wKwszJlnLTPzAK+NUlfzagOE1ymtZTXhAYK260XyFYmg/te/C231+Fr/hoX+EJoUBnrn0gD7hqMISOT+TaFEuOXYsN517GfaxgB"

func nativeStream(content map[string]any, stop string) []byte {
	var output bytes.Buffer
	event := func(name string, value any) {
		data, _ := json.Marshal(value)
		fmt.Fprintf(&output, "event: %s\ndata: %s\n\n", name, data)
	}
	event("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_runtime", "type": "message", "role": "assistant", "model": "claude-sonnet-5-5", "content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
	start := map[string]any{}
	for key, value := range content {
		start[key] = value
	}
	delta := map[string]any{}
	if content["type"] == "tool_use" {
		start["input"] = map[string]any{}
		input, _ := json.Marshal(content["input"])
		delta = map[string]any{"type": "input_json_delta", "partial_json": string(input)}
	} else {
		start["text"] = ""
		delta = map[string]any{"type": "text_delta", "text": content["text"]}
	}
	event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": start})
	event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": delta})

	event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 1}})
	event("message_stop", map[string]string{"type": "message_stop"})
	return output.Bytes()
}

func TestNativeClaudeContinuesToolsAcrossFallbackAndTimedRevert(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-5", "gpt-6.1-terra", "gpt-6.2-sol"} {
		t.Run(model, func(t *testing.T) { nativeQuotaE2E(t, model, false, false) })
	}
}

func TestNativeOpenCodeContinuesToolsAcrossFallbackAndTimedRevert(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-5", "gpt-6.2-sol"} {
		t.Run(model, func(t *testing.T) { nativeQuotaE2E(t, model, true, false) })
	}
}

func TestNativeOpenCodeContinuesAfterExtraUsageRejection(t *testing.T) {
	nativeQuotaE2E(t, "claude-sonnet-5-5", true, true)
}

func nativeQuotaE2E(t *testing.T, logical string, opencode, accessReject bool) {
	codex := strings.HasPrefix(logical, "gpt-")
	nativeOpenCode := filepath.Join(os.Getenv("HOME"), ".opencode/bin/opencode")
	nativePi := filepath.Join(os.Getenv("HOME"), ".pi/agent/bin/pi")
	native := filepath.Join(os.Getenv("HOME"), ".local/bin/claude-original")
	resolved, err := filepath.EvalSymlinks(native)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".local/share/pantogram")
	if err = os.MkdirAll(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	server, port := fixtureServer(t)
	primary, fallback, first := "claude-a", "requesty-api", "claude-b"
	if codex {
		primary, fallback, first = "openai-sub", "requesty-api", "openai-sub"
	}
	policy, _ := fixtureBalancer(t)
	var data []byte
	cfgPath := filepath.Join(root, "proxy.json")
	cfgJSON := map[string]any{"config-version": 8, "server": server, "access": map[string]any{"api-keys": []string{"fixture-local"}}, "oauth": map[string]any{"auth-dir": filepath.Join(root, "auth")}, "routing": map[string]any{"force-model-prefix": true, "retry": map[string]int{"request-retry": 0}}}

	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(repo, "config/proxy.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var production map[string]any
	if err = json.Unmarshal(source, &production); err != nil {
		t.Fatal(err)
	}
	cfgJSON["upstream"] = production["upstream"]
	cfgJSON["oauth"].(map[string]any)["excluded-models"] = production["oauth"].(map[string]any)["excluded-models"]
	expectedRequesty := logical
	if codex {
		expectedRequesty = "policy/" + logical
	}
	apiKeys := map[string]any{}
	for kind, entries := range production["api-keys"].(map[string]any) {
		for _, entry := range entries.([]any) {
			provider := entry.(map[string]any)
			if provider["prefix"] != "requesty-api" {
				continue
			}
			provider["base-url"] = "http://127.0.0.1:1" + strings.TrimPrefix(provider["base-url"].(string), "https://router.requesty.ai")
			provider["keys"] = []any{map[string]string{"api-key": "fixture-requesty"}}
			apiKeys[kind] = []any{provider}
		}
	}
	cfgJSON["api-keys"] = apiKeys
	if codex {
		cfgJSON["oauth"].(map[string]any)["settings"] = production["oauth"].(map[string]any)["settings"]
		if rules, ok := production["oauth"].(map[string]any)["request-scoped-errors"]; ok {
			cfgJSON["oauth"].(map[string]any)["request-scoped-errors"] = rules
		}
		source, err := os.ReadFile(filepath.Join(repo, "config/routing.example.json"))
		if err != nil {
			t.Fatal(err)
		}
		var configured balancePolicy
		if err = json.Unmarshal(source, &configured); err != nil {
			t.Fatal(err)
		}
		model, ok := configured.Models[logical]
		if !ok {
			t.Fatalf("missing configured automatic route %s", logical)
		}
		policy.policy = balancePolicy{Prefixes: map[string]float64{primary: configured.Prefixes[primary]}, Models: map[string]autoModel{logical: model}}
	}
	data, _ = json.Marshal(policy.policy)
	if err = os.WriteFile(filepath.Join(root, "routing.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	authDir := filepath.Join(root, "auth")
	if err = os.MkdirAll(authDir, 0700); err != nil {
		t.Fatal(err)
	}
	prefixes := []string{"claude-a", "claude-b"}
	if codex {
		prefixes = []string{primary}
	}
	for _, prefix := range prefixes {
		record := map[string]any{"type": "claude", "prefix": prefix, "access_token": "sk-ant-oat-fixture-" + strings.TrimPrefix(prefix, "claude-"), "account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "claude_device_ids": []string{strings.Repeat("a", 64)}, "refresh_token": "fixture-refresh", "expired": time.Now().Add(24 * time.Hour).Format(time.RFC3339), "email": prefix + "@example.invalid"}
		if codex {
			record = map[string]any{"type": "codex", "prefix": primary, "last_refresh": time.Now().Format(time.RFC3339), "access_token": "fixture-codex", "account_id": "fixture-account", "refresh_token": "fixture-refresh", "expired": time.Now().Add(auth.CodexOuterRefreshLead + 24*time.Hour).Format(time.RFC3339), "email": "fixture@example.invalid", "websockets": false}
		}
		data, _ := json.Marshal(record)
		if err = os.WriteFile(filepath.Join(authDir, prefix+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, _ = json.Marshal(cfgJSON)
	if err = os.WriteFile(cfgPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	builder, q, err := proxyBuilder(ctx, cfg, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	vendor := &quotaVendor{usage: map[string]float64{"claude-a": 10, "claude-b": 20}, reset: time.Now().Add(time.Hour), reject: "claude-a", accessReject: accessReject}
	if codex {
		vendor.usage = map[string]float64{primary: 10}
		vendor.reject = ""
		if opencode {
			vendor.reject = primary
		}
	}
	var piRequests atomic.Int32
	started := make(chan error, 1)
	transport := vendorTransport{vendor: vendor, requestyModel: expectedRequesty, opencode: opencode, piRequests: &piRequests}
	builder.WithHooks(cliproxy.Hooks{OnBeforeStart: func(_ *config.Config) {
		q.manager.SetRoundTripperProvider(transport)
		q.context = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(transport))
	}, OnAfterStart: func(service *cliproxy.Service) { q.afterStart(service); started <- nil }})

	service, err := builder.Build()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- service.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		q.poll.Lock()
		q.poll.Unlock()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("mock proxy did not shut down")
		}
		if q.manager != nil {
			for _, entry := range q.manager.List() {
				cliproxy.GlobalModelRegistry().UnregisterClient(entry.ID)
			}
		}
		cliproxy.GlobalModelRegistry().UnregisterClient("pantogram-auto-fallback")
		cliproxy.SetGlobalModelRegistryHook(nil)
	})
	select {
	case err = <-started:
		if err != nil {
			t.Fatal(err)
		}
	case err = <-done:
		t.Fatalf("mock proxy stopped: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("mock proxy startup timeout")
	}
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/v1/models", port), nil)
	req.Header.Set("Authorization", "Bearer fixture-local")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	deadline := time.Now().Add(5 * time.Second)
	for {
		catalog, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		catalogBody, _ := io.ReadAll(catalog.Body)
		catalog.Body.Close()
		if strings.Contains(string(catalogBody), autoPrefix+logical) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("OAuth catalog never became ready: %s", catalogBody)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if logical == "gpt-6.2-sol" && !opencode {
		t.Run("PiRetriesGatewayBufferOverflow", func(t *testing.T) {
			const model = "openai-sub/gpt-6.2-sol"
			agentDir := t.TempDir()
			extension := filepath.Join(agentDir, "pantogram-probe.ts")
			source := fmt.Sprintf(`import { createExtension } from %q;
export default createExtension(async () => ({
  base_url: "http://127.0.0.1:%d", key: "fixture-local", minimum: 500000,
  models: [{id: %q, max_input_tokens: 500000, max_tokens: 64000, supported_reasoning_levels: [{effort: "low"}]}]
}));`, filepath.Join(repo, "pi/index.ts"), port, model)
			if err := os.WriteFile(extension, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(`{"retry":{"enabled":true,"maxRetries":1,"baseDelayMs":25}}`), 0600); err != nil {
				t.Fatal(err)
			}
			probe, stop := context.WithTimeout(ctx, 25*time.Second)
			defer stop()
			cmd := exec.CommandContext(probe, nativePi, "--no-extensions", "-e", extension, "--no-session", "--no-tools", "--model", "pantogram/"+model, "--thinking", "low", "-p", "Probe Codex gateway retry buffer")
			cmd.Dir = agentDir
			cmd.Env = append(os.Environ(), "PI_CODING_AGENT_DIR="+agentDir, "PI_OFFLINE=1")
			out, err := cmd.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte("PI_BUFFER_RETRY_OK")) || piRequests.Load() != 2 {
				t.Fatalf("Pi did not recover on the same subscription after one 507 (upstream attempts: %d): %v\n%s", piRequests.Load(), err, out)
			}
		})
	}

	if !opencode && !codex {
		post := func(body string) (*http.Response, []byte, error) {
			probe, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/messages", port), strings.NewReader(body))
			probe.Header.Set("Authorization", "Bearer fixture-local")
			probe.Header.Set("Content-Type", "application/json")
			probe.Header.Set("Anthropic-Version", "2023-06-01")
			response, err := http.DefaultClient.Do(probe)
			if err != nil {
				t.Fatal(err)
			}
			result, err := io.ReadAll(response.Body)
			response.Body.Close()
			return response, result, err
		}
		for _, stream := range []bool{false, true} {
			response, result, err := post(fmt.Sprintf(`{"model":"requesty-api/claude-sonnet-5-5","max_tokens":12,"stream":%t,"system":[{"type":"text","text":"Pantogram cache write regression","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"Reply OK"}]}`, stream))
			if err != nil || response.StatusCode != 200 || !bytes.Contains(result, []byte(`"cache_creation_input_tokens":4096`)) {
				t.Fatalf("cache write was lost (stream=%t): %d %s %v", stream, response.StatusCode, result, err)
			}
		}
		for _, model := range []string{"requesty-api/claude-sonnet-5-5", "requesty-api/policy/gemini-4-neon"} {
			for _, attempt := range []struct {
				marker string
				status int
			}{{"REJECT", 403}, {"ACCEPT", 200}} {
				response, result, err := post(fmt.Sprintf(`{"model":%q,"max_tokens":12,"messages":[{"role":"user","content":"Requesty provider rejection %s"}]}`, model, attempt.marker))
				if err != nil || response.StatusCode != attempt.status {
					t.Fatalf("one Requesty provider rejection blocked %s: %s got %d %s %v", model, attempt.marker, response.StatusCode, result, err)
				}
			}
		}
	}

	// Avoid a cold-cache timing choice; this is a mocked completed provider check, never a paid inference.
	waitQuotaPoll(t, q)
	phase := make(chan struct{}, 1)
	toolName := "Bash"
	toolInput := func(command, description string) map[string]string {
		if opencode {
			return map[string]string{"command": command, "workdir": home}
		}
		return map[string]string{"command": command, "description": description}
	}
	if opencode {
		toolName = "shell"
	}
	vendor.stream = func(prefix string, request []byte) []byte {
		if opencode {
			expected := "low"
			if codex || bytes.Contains(request, []byte("VERIFY_SWITCH")) || bytes.Contains(request, []byte("VERIFY_RESUME")) {
				expected = "high"
			}
			effort := gjson.GetBytes(request, "output_config.effort").String()
			if codex {
				effort = gjson.GetBytes(request, "reasoning.effort").String()
			}
			if prefix == fallback && codex {
				effort = gjson.GetBytes(request, "reasoning_effort").String()
			}
			if effort != expected {
				t.Errorf("OpenCode effort did not reach %s: got %q, want %q", prefix, effort, expected)
			}
		}
		if opencode && (bytes.Contains(request, []byte("VERIFY_SWITCH")) || bytes.Contains(request, []byte("VERIFY_RESUME"))) {
			return nativeStream(map[string]any{"type": "text", "text": "ROUTED_OK"}, "end_turn")
		}
		switch {
		case prefix == first || (opencode && codex && prefix == fallback && !successfulToolResult(request, "FALLBACK_TOOL_OK")):
			if codex && successfulToolResult(request, "REVERT_TOOL_OK") {
				return nativeStream(map[string]any{"type": "text", "text": "ROUTED_OK"}, "end_turn")
			}
			vendor.mutex.Lock()
			vendor.usage["claude-a"] = 100
			vendor.usage["claude-b"] = 100
			if codex {
				vendor.usage[primary] = 100
			}
			vendor.reset = time.Now().Add(-59 * time.Second)
			if codex {
				vendor.reset = vendor.reset.Truncate(time.Second)
			}
			vendor.recoverAt = vendor.reset.Add(time.Minute)
			vendor.mutex.Unlock()
			q.mutex.Lock()
			for name, snapshot := range q.snapshots {
				snapshot.NextCheck = time.Now().Add(-time.Second)
				q.snapshots[name] = snapshot
			}
			q.mutex.Unlock()
			q.schedule()
			q.poll.Lock()
			q.poll.Unlock()
			return nativeStream(map[string]any{"type": "tool_use", "id": "tool_first", "name": toolName, "input": toolInput("printf FALLBACK_TOOL_OK", "Check tool continuation")}, "tool_use")
		case prefix == fallback:
			if !successfulToolResult(request, "FALLBACK_TOOL_OK") {
				t.Errorf("first Bash result missing or failed: %s", request)
			}
			select {
			case phase <- struct{}{}:
			default:
			}
			deadline := time.Now()
			for _, entry := range q.manager.List() {
				if entry.Prefix == primary {
					if entry.NextRetryAfter.After(deadline) {
						deadline = entry.NextRetryAfter
					}
					for _, state := range entry.ModelStates {
						if state.NextRetryAfter.After(deadline) {
							deadline = state.NextRetryAfter
						}
					}
				}
			}
			select {
			case <-time.After(time.Until(deadline) + time.Second):
			case <-ctx.Done():
				return nativeStream(map[string]any{"type": "text", "text": "cancelled"}, "end_turn")
			}
			if accessReject {
				q.mutex.Lock()
				state, err := q.readState()
				if err == nil {
					for prefix := range state.ClientBlocked["opencode"] {
						state.ClientBlocked["opencode"][prefix] = time.Now().Add(-time.Second)
					}
					err = q.persist(state)
				}
				q.mutex.Unlock()
				if err != nil {
					t.Errorf("advance client rejection expiry: %v", err)
				}
			}
			if codex {
				deadline := time.Now().Add(10 * time.Second)
				for {
					q.mutex.Lock()
					healthy, _ := q.healthy(primary + "/" + logical)
					q.mutex.Unlock()
					if healthy {
						break
					}
					if time.Now().After(deadline) {
						t.Error("background quota timer did not recover OpenAI subscription")
						return nativeStream(map[string]any{"type": "text", "text": "timer failed"}, "end_turn")
					}
					select {
					case <-time.After(20 * time.Millisecond):
					case <-ctx.Done():
						return nil
					}
				}
			}
			if opencode {
				code := fmt.Sprintf("const models = await tools.opencode.models({provider: 'auto-fallback'}); if (!JSON.stringify(models).includes('%s')) throw Error('Catalog missing'); return 'REVERT_TOOL_OK';", logical)
				return nativeStream(map[string]any{"type": "tool_use", "id": "tool_wait", "name": "execute", "input": map[string]string{"code": code}}, "tool_use")
			}
			tool := map[string]any{"type": "tool_use", "id": "tool_wait", "name": toolName, "input": toolInput("printf REVERT_TOOL_OK", "Check tool continuation after quota recovery")}
			if !codex {
				tool["index"], tool["text"], tool["thinking"], tool["citations"] = 0, "", "", nil
			}
			return nativeStream(tool, "tool_use")
		default:
			for _, message := range gjson.GetBytes(request, "messages").Array() {
				for _, block := range message.Get("content").Array() {
					if block.Get("type").String() == "tool_use" && block.Get("index").Exists() {
						t.Errorf("subscription rejected tool_use.index: Extra inputs are not permitted")
					}
				}
			}
			if !successfulToolResult(request, "REVERT_TOOL_OK") {
				t.Errorf("second Bash result missing or failed: %s", request)
			}
			return nativeStream(map[string]any{"type": "text", "text": "ROUTED_OK"}, "end_turn")
		}
	}
	repo, err = filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	commands := installClientFixture(t, home, repo, resolved, autoPrefix+logical, port)
	session := "91af13b8-cb1f-4e65-a83c-3142a51320c7"
	commandCtx, stop := context.WithTimeout(context.Background(), 100*time.Second)
	defer stop()
	command := exec.CommandContext(commandCtx, filepath.Join(repo, "bin/pantogram-claude"), "-p", "Exercise the supplied tools and finish.", "--session-id", session, "--setting-sources", "", "--tools", "Bash", "--permission-mode", "bypassPermissions", "--max-turns", "4", "--output-format", "json")
	if opencode {
		session = "opencode:ses_abcdefabcdefABCDEFGHIJKLMN"
		command = exec.CommandContext(commandCtx, nativeOpenCode, "run", "--standalone", "--print-logs", "--log-level", "debug", "--auto", "--format", "json", "--model", autoPrefix+logical+"#high", "--session", strings.TrimPrefix(session, "opencode:"), "Exercise the supplied tools and finish.")
	}
	if opencode && !codex {
		command = exec.CommandContext(commandCtx, "python3", filepath.Join(repo, "tests/opencode_terminal.py"), nativeOpenCode, autoPrefix+logical, fallback+"/"+logical)
	}
	command.Dir = home
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "HOME=") && !strings.HasPrefix(entry, "PWD=") && !strings.HasPrefix(entry, "PATH=") && !strings.HasPrefix(entry, "ANTHROPIC_") && !strings.HasPrefix(entry, "CLAUDE_") && !strings.HasPrefix(entry, "PANTOGRAM_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "HOME="+home, "PWD="+home, "PATH="+commands+string(os.PathListSeparator)+os.Getenv("PATH"), "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	if opencode {
		pluginConfig, _ := json.Marshal(map[string]any{"plugins": []string{filepath.Join(repo, "opencode")}, "agents": map[string]any{"general": map[string]any{"permissions": map[string]string{"*": "allow"}}}})
		command.Env = append(command.Env, "OPENCODE_CONFIG_CONTENT="+string(pluginConfig))
	}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- command.Wait() }()
	select {
	case <-phase:
	case err = <-finished:
		t.Fatalf("Claude stopped before fallback tool: %v\n%s\n%s", err, stdout.String(), stderr.String())
	case <-time.After(40 * time.Second):
		stop()
		<-finished
		t.Fatalf("Claude did not reach fallback: %s %s", stdout.String(), stderr.String())
	}
	q.mutex.Lock()
	during, _ := q.readState()
	q.mutex.Unlock()
	if during.Sessions[session].Prefix != fallback {
		t.Fatalf("stats did not reflect fallback: %+v", during.Sessions[session])
	}
	select {
	case err = <-finished:
	case <-commandCtx.Done():
		<-finished
		t.Fatal("native session did not complete")
	}
	if err != nil || !strings.Contains(stdout.String(), "ROUTED_OK") {
		t.Fatalf("native Claude failed: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	vendor.mutex.Lock()
	calls := fmt.Sprint(vendor.calls)
	vendor.mutex.Unlock()
	wantCalls := "[claude-a claude-b requesty-api claude-a]"
	if codex {
		wantCalls = "[openai-sub requesty-api openai-sub]"
		if opencode {
			wantCalls = "[openai-sub requesty-api requesty-api openai-sub]"
		}
	} else if opencode {
		reverted := 3
		for reverted < len(vendor.calls) && vendor.calls[reverted] == fallback {
			reverted++
		}
		if !strings.HasPrefix(calls, "[claude-a claude-b requesty-api ") || reverted == len(vendor.calls) || vendor.calls[reverted] != primary {
			t.Fatalf("unexpected automatic channel sequence: %s", calls)
		}
		for _, call := range vendor.calls[reverted+1:] {
			if call != fallback {
				t.Fatalf("pinned channel changed after compaction/resume: %s", calls)
			}
		}
		wantCalls = calls
	}
	if calls != wantCalls {
		t.Fatalf("unexpected channel sequence: %s", calls)
	}
	q.mutex.Lock()
	after, _ := q.readState()
	q.mutex.Unlock()
	expectedFinal := primary
	if opencode && !codex {
		expectedFinal = fallback
	}
	if after.Sessions[session].Prefix != expectedFinal {
		t.Fatalf("did not revert: %+v", after.Sessions[session])
	}
	if !opencode && !codex {
		for _, probe := range []struct {
			model, header string
			stream        bool
		}{
			{"requesty-api/claude-sonnet-5-5", "X-Claude-Code-Session-Id", true},
			{"requesty-api/claude-opus-5-5", "", false},
			{"requesty-api/policy/claude-haiku-5-5", "X-Opencode-Session-Id", true},
			{"claude-a/claude-fable-5-2", "X-Claude-Code-Session-Id", false},
			{"auto-fallback/claude-sonnet-5-5", "X-Opencode-Session-Id", true},
		} {
			body := fmt.Sprintf(`{"model":%q,"max_tokens":512,"stream":%t,"thinking":{"type":"adaptive"},"tools":[{"name":"fixture_echo","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"probe bound history"},{"role":"assistant","content":[{"type":"thinking","thinking":"old reasoning","signature":%q},{"type":"text","text":"keep assistant text"},{"type":"tool_use","id":"toolu_keep","name":"fixture_echo","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_keep","content":"keep tool result"},{"type":"text","text":"keep user text"}]}]}`, probe.model, probe.stream, boundProbeSignature)
			request, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/messages?beta=true", port), strings.NewReader(body))
			request.Header.Set("Authorization", "Bearer fixture-local")
			request.Header.Set("Content-Type", "application/json")
			if probe.header != "" {
				request.Header.Set(probe.header, "bound-thinking-fixture")
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != 200 || !bytes.Contains(raw, []byte("BOUND_HISTORY_OK")) {
				t.Fatalf("%s did not recover bound history: HTTP %d %s %v", probe.model, response.StatusCode, raw, err)
			}
		}
	}
	t.Logf("native client completed actual tools in one turn; channels %s; fallback and revert recorded for %s", calls, session)
}

type vendorTransport struct {
	vendor        *quotaVendor
	prefix        string
	requestyModel string
	opencode      bool
	piRequests    *atomic.Int32
}

func (m vendorTransport) RoundTripperFor(a *auth.Auth) http.RoundTripper {
	m.prefix = a.Prefix
	return m
}
func (m vendorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	prefix := m.prefix
	if prefix == "" {
		key := req.Header.Get("X-Api-Key")
		if key == "" {
			key = strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		}
		switch key {
		case "fixture-a", "sk-ant-oat-fixture-a":
			prefix = "claude-a"
		case "fixture-b", "sk-ant-oat-fixture-b":
			prefix = "claude-b"
		case "fixture-requesty":
			prefix = "requesty-api"
		case "fixture-codex":
			prefix = "openai-sub"
		default:
			return nil, fmt.Errorf("unexpected credentials in fully mocked transport")
		}
	}
	if strings.Contains(req.URL.Path, "/oauth/usage") || strings.Contains(req.URL.Path, "/wham/usage") {
		provider := "claude"
		if prefix == "openai-sub" {
			provider = "codex"
		}
		return (&vendorExecutor{m.vendor, provider}).HttpRequest(req.Context(), &auth.Auth{Prefix: prefix, Provider: provider}, req)
	}
	if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/models") {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-6.1-terra","context_window":500000},{"slug":"gpt-6.2-sol","context_window":500000},{"slug":"gpt-6.2-astra","context_window":272000,"max_context_window":872000}]}`))}, nil
	}
	requestyChat := prefix == "requesty-api" && strings.HasSuffix(req.URL.Path, "/chat/completions")
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	if prefix != "requesty-api" && gjson.GetBytes(body, "model").String() == "claude-fable-5-2" {
		var major, minor, patch int
		billing := gjson.GetBytes(body, "system.0.text").String()
		_, err := fmt.Sscanf(billing, "x-anthropic-billing-header: cc_version=%d.%d.%d", &major, &minor, &patch)
		if err != nil || major < 2 || (major == 2 && (minor < 1 || (minor == 1 && patch < 290))) {
			return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"invalid_request_error","message":"Claude Code 2.1.290 or newer is required for Fable"}}`))}, nil
		}
	}
	if bytes.Contains(body, []byte("Probe Codex gateway retry buffer")) {
		model := gjson.GetBytes(body, "model").String()
		if prefix != "openai-sub" || model != "gpt-6.2-sol" {
			return nil, fmt.Errorf("Pi gateway retry went to %s/%s", prefix, model)
		}
		if m.piRequests.Add(1) == 1 {
			return &http.Response{StatusCode: 507, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("exceeded request buffer limit while retrying upstream"))}, nil
		}
		payload := codexStream(nativeStream(map[string]any{"type": "text", "text": "PI_BUFFER_RETRY_OK"}, "end_turn"), model)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(payload))}, nil
	}
	if bytes.Contains(body, []byte("probe bound history")) {
		if bytes.Contains(body, []byte(boundProbeSignature)) {
			inner, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": "messages.1.content.10: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set thinking.block_binding.prefix_mismatch_behavior to \"drop_block\"."}})
			outer, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": string(inner)}})
			return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(outer))}, nil
		}
		if !bytes.Contains(body, []byte("keep assistant text")) || !bytes.Contains(body, []byte("keep user text")) ||
			!bytes.Contains(body, []byte("keep tool result")) || !bytes.Contains(body, []byte("toolu_keep")) {
			return nil, fmt.Errorf("bound history recovery removed visible content")
		}
		if gjson.GetBytes(body, "stream").Bool() {
			payload := nativeStream(map[string]any{"type": "text", "text": "BOUND_HISTORY_OK"}, "end_turn")
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(payload))}, nil
		}
		payload := `{"id":"msg_probe","type":"message","role":"assistant","content":[{"type":"text","text":"BOUND_HISTORY_OK"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}, nil
	}
	if prefix == "requesty-api" && bytes.Contains(body, []byte("Requesty provider rejection REJECT")) {
		return &http.Response{StatusCode: 403, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"origin":"provider","message":"Access requires an eligible paid billing account in a supported region, subject to our terms and policies."}}`))}, nil
	}
	if prefix == "requesty-api" && bytes.Contains(body, []byte("Pantogram cache write regression")) {
		headers := http.Header{"Content-Type": []string{"application/json"}}
		payload := `{"id":"chatcmpl_probe","object":"chat.completion","model":"claude-sonnet-5-5","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4109,"completion_tokens":1,"prompt_tokens_details":{"caching_tokens":4096,"cached_tokens":0}}}`
		if strings.HasSuffix(req.URL.Path, "/messages") {
			if gjson.GetBytes(body, "system.0.cache_control.ttl").String() != "1h" {
				return nil, fmt.Errorf("cache breakpoint did not reach Requesty")
			}
			payload = `{"id":"msg_probe","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":13,"output_tokens":1,"cache_creation_input_tokens":4096,"cache_creation":{"ephemeral_1h_input_tokens":4096}}}`
			if gjson.GetBytes(body, "stream").Bool() {
				headers.Set("Content-Type", "text/event-stream")
				stream := nativeStream(map[string]any{"type": "text", "text": "OK"}, "end_turn")
				payload = strings.Replace(string(stream), `"input_tokens":10`, `"input_tokens":13,"cache_creation_input_tokens":4096,"cache_creation":{"ephemeral_1h_input_tokens":4096}`, 1)
			}
		}
		return &http.Response{StatusCode: 200, Header: headers, Body: io.NopCloser(strings.NewReader(payload))}, nil
	}

	if gjson.GetBytes(body, "stream").Bool() {
		if m.opencode && len(gjson.GetBytes(body, "tools.#.name").Array())+len(gjson.GetBytes(body, "tools.#.function.name").Array()) == 0 {
			payload := nativeStream(map[string]any{"type": "text", "text": "SUMMARY_OK"}, "end_turn")
			if requestyChat {
				payload = openAIStream(payload, gjson.GetBytes(body, "model").String())
			} else if prefix == "openai-sub" {
				payload = codexStream(payload, gjson.GetBytes(body, "model").String())
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(payload))}, nil
		}
		m.vendor.mutex.Lock()
		m.vendor.calls = append(m.vendor.calls, prefix)
		rejected := m.vendor.reject == prefix
		m.vendor.mutex.Unlock()
		if rejected {
			if m.vendor.accessReject {
				return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(extraUsageRejection))}, nil
			}
			kind := "rate_limit_error"
			message := "This request would exceed your account's rate limit"
			if prefix == "openai-sub" {
				kind = "usage_limit_reached"
				message = "The usage limit has been reached"
			}
			failure, _ := json.Marshal(map[string]any{"error": map[string]string{"type": kind, "message": message}})
			return &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"2"}}, Body: io.NopCloser(bytes.NewReader(failure))}, nil
		}
		payload := m.vendor.stream(prefix, body)
		if requestyChat {
			if strings.Contains(gjson.GetBytes(body, "model").String(), "gpt-") && gjson.GetBytes(body, "model").String() != m.requestyModel {
				return nil, fmt.Errorf("Requesty upstream alias was not resolved")
			}
			payload = openAIStream(payload, gjson.GetBytes(body, "model").String())
		} else if prefix == "openai-sub" {
			payload = codexStream(payload, gjson.GetBytes(body, "model").String())
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(payload))}, nil
	}
	payload := `{"id":"msg_title","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":1}}`
	if requestyChat {
		payload = `{"id":"chatcmpl_title","object":"chat.completion","model":"claude-sonnet-5-5","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}, nil
}

func nativeContent(native []byte) (gjson.Result, string, string) {
	var content gjson.Result
	var argument, text strings.Builder
	for _, line := range strings.Split(string(native), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		switch gjson.Get(data, "type").String() {
		case "content_block_start":
			content = gjson.Get(data, "content_block")
		case "content_block_delta":
			argument.WriteString(gjson.Get(data, "delta.partial_json").String())
			text.WriteString(gjson.Get(data, "delta.text").String())
		}
	}
	return content, argument.String(), text.String()
}

func openAIStream(native []byte, model string) []byte {
	content, argument, text := nativeContent(native)
	var output bytes.Buffer
	delta := map[string]any{"role": "assistant"}
	finish := "stop"
	if content.Get("type").String() == "tool_use" {
		finish = "tool_calls"
		delta["tool_calls"] = []any{map[string]any{"index": 0, "id": content.Get("id").String(), "type": "function", "function": map[string]string{"name": content.Get("name").String(), "arguments": argument}}}
	} else {
		delta["content"] = text
	}
	for _, choice := range []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}, {"index": 0, "delta": map[string]any{}, "finish_reason": finish}} {
		chunk, _ := json.Marshal(map[string]any{"id": "chatcmpl_runtime", "object": "chat.completion.chunk", "created": 1, "model": model, "choices": []any{choice}})
		fmt.Fprintf(&output, "data: %s\n\n", chunk)
	}
	output.WriteString("data: [DONE]\n\n")
	return output.Bytes()
}

func codexStream(native []byte, model string) []byte {
	content, argument, text := nativeContent(native)
	var output bytes.Buffer
	event := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, _ := json.Marshal(fields)
		fmt.Fprintf(&output, "event: %s\ndata: %s\n\n", kind, data)
	}
	response := map[string]any{"id": "resp_mock", "model": model, "status": "in_progress", "output": []any{}}
	event("response.created", map[string]any{"response": response})
	item := map[string]any{"id": "msg_mock", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
	if content.Get("type").String() == "tool_use" {
		item = map[string]any{"id": "fc_mock", "type": "function_call", "call_id": content.Get("id").String(), "name": content.Get("name").String(), "arguments": argument, "status": "completed"}
		item["arguments"] = ""
		event("response.output_item.added", map[string]any{"output_index": 0, "item": item})
		item["arguments"] = argument
		event("response.function_call_arguments.delta", map[string]any{"output_index": 0, "item_id": "fc_mock", "delta": argument})
		event("response.function_call_arguments.done", map[string]any{"output_index": 0, "item_id": "fc_mock", "arguments": argument})
	} else {
		event("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"id": "msg_mock", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}})
		event("response.content_part.added", map[string]any{"output_index": 0, "item_id": "msg_mock", "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		event("response.output_text.delta", map[string]any{"output_index": 0, "item_id": "msg_mock", "content_index": 0, "delta": text})
		event("response.output_text.done", map[string]any{"output_index": 0, "item_id": "msg_mock", "content_index": 0, "text": text})
	}
	event("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	response["status"] = "completed"
	response["output"] = []any{item}
	response["usage"] = map[string]any{"input_tokens": 10, "output_tokens": 1, "total_tokens": 11}
	event("response.completed", map[string]any{"response": response})
	return output.Bytes()
}

func successfulToolResult(body []byte, marker string) bool {
	for _, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() == "function_call_output" && strings.Contains(item.Get("output").String(), marker) && !strings.Contains(item.Get("output").String(), "tool_use_error") {
			return true
		}
	}
	for _, message := range gjson.GetBytes(body, "messages").Array() {
		if message.Get("role").String() == "tool" {
			value := message.Get("content").String()
			if strings.Contains(value, marker) && !strings.Contains(value, "tool_use_error") {
				return true
			}
		}
		if message.Get("role").String() == "user" {
			for _, block := range message.Get("content").Array() {
				if block.Get("type").String() == "tool_result" && !block.Get("is_error").Bool() && strings.Contains(block.Get("content").Raw, marker) {
					return true
				}
			}
		}
	}
	return false
}
