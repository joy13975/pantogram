package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const bedrockOpus = "arn:aws:bedrock:ap-northeast-1:000000000000:application-inference-profile/example-opus"

func TestDailyBudgetCapsEveryClientOfTheChannel(t *testing.T) {
	var calls atomic.Int32
	var cut atomic.Bool
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "metadata").Exists() {
			// Bedrock rejects the user_id Claude Code puts there.
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Request metadata"}}`, http.StatusBadRequest)
			return
		}
		if model := gjson.GetBytes(body, "model").String(); model != bedrockOpus {
			t.Errorf("upstream model %s", model)
		}
		usage := `"input_tokens":1000,"cache_creation_input_tokens":3000,"cache_read_input_tokens":10000,"cache_creation":{"ephemeral_5m_input_tokens":2000,"ephemeral_1h_input_tokens":1000}`
		if !gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{%s,"output_tokens":500}}`, usage)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{%s,"output_tokens":1}}}`, usage),
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":500}}`,
			`{"type":"message_stop"}`,
		}
		if cut.Load() {
			events = events[:3]
		}
		for _, event := range events {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjson.Get(event, "type"), event)
		}
	}))
	defer vendor.Close()

	var raw, routing map[string]any
	for path, target := range map[string]*map[string]any{"../config/proxy.example.json": &raw, "../config/routing.example.json": &routing} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(data, target); err != nil {
			t.Fatal(err)
		}
	}
	server, port := fixtureServer(t)
	root := t.TempDir()
	raw["server"] = server
	raw["access"] = map[string]any{"api-keys": []string{"fixture-local"}}
	raw["oauth"].(map[string]any)["auth-dir"] = filepath.Join(root, "auth")
	delete(raw, "management")
	var group map[string]any
	for _, candidate := range raw["api-keys"].(map[string]any)["claude"].([]any) {
		if entry := candidate.(map[string]any); entry["prefix"] == "claude-aws" {
			group = entry
		}
	}
	if group == nil {
		t.Fatal("claude-aws is not configured")
	}
	group["base-url"] = vendor.URL
	group["keys"].([]any)[0].(map[string]any)["api-key"] = "fixture-aws"
	raw["api-keys"] = map[string]any{"claude": []any{group}}
	routing["threshold-used-percent"], routing["models"] = map[string]any{}, map[string]any{}
	policy, _ := json.Marshal(routing)
	_, _, request := serveFixture(t, root, raw, string(policy), port)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, catalog := request("/v1/models", nil); strings.Contains(string(catalog), `"claude-aws/claude-opus-5-5"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("catalog incomplete")
		}
		time.Sleep(20 * time.Millisecond)
	}

	state := filepath.Join(root, "spend.state.json")
	spent := func() float64 {
		data, err := os.ReadFile(state)
		if err != nil {
			t.Fatal(err)
		}
		return gjson.GetBytes(data, "claude-aws.usd").Float()
	}
	// The proxy settles when it closes the upstream body, which can follow the client's response.
	settles := func(label string, want float64) {
		t.Helper()
		for end := time.Now().Add(2 * time.Second); math.Abs(spent()-want) > 1e-9; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s recorded $%f, want $%f", label, spent(), want)
			}
		}
	}
	today := func(usd float64) {
		tokyo, err := time.LoadLocation("Asia/Tokyo")
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(state, []byte(fmt.Sprintf(`{"claude-aws":{"day":%q,"usd":%f}}`, time.Now().In(tokyo).Format(time.DateOnly), usd)), 0600)
	}
	send := func(endpoint string, stream bool) (int, []byte) {
		return request(endpoint, []byte(fmt.Sprintf(`{"model":"claude-aws/claude-opus-5-5","max_tokens":1000,"stream":%t,"metadata":{"user_id":"{\\"device_id\\":\\"d\\"}"},"messages":[{"role":"user","content":"hi"}],"input":"hi"}`, stream)))
	}
	// 1000 input, 2000 5m write, 1000 1h write, 10000 cache read, 500 output at the Tokyo regional rates.
	const turn = (1000*4.4 + 2000*5.5 + 1000*8.8 + 10000*0.22 + 500*22) / 1e6
	total := 0.0
	for _, client := range []struct {
		endpoint string
		stream   bool
	}{{"/v1/messages", true}, {"/v1/messages", false}, {"/v1/responses", true}} {
		if code, out := send(client.endpoint, client.stream); code != 200 {
			t.Fatalf("%v: %d %s", client, code, out)
		}
		total += turn
		settles(client.endpoint, total)
	}

	// $0.01 left cannot cover 1000 output tokens ($0.022), so the request never leaves the proxy.
	for _, used := range []float64{99.99, 100} {
		today(used)
		before := calls.Load()
		code, out := send("/v1/messages", true)
		if code != 400 || gjson.GetBytes(out, "error.type").String() != "invalid_request_error" || calls.Load() != before || spent() != used {
			t.Fatalf("at $%.2f: %d %s, upstream calls %d, recorded %f", used, code, out, calls.Load()-before, spent())
		}
	}

	os.WriteFile(state, []byte(`{"claude-aws":{"day":"2000-01-01","usd":100}}`), 0600)
	if code, out := send("/v1/messages", true); code != 200 {
		t.Fatalf("a new day must reopen the channel: %d %s", code, out)
	}
	settles("new day", turn)

	// A stream that ends before its final usage is charged the full output allowance.
	cut.Store(true)
	today(0)
	send("/v1/messages", true)
	settles("cut stream", turn+500*22/1e6)

	// Last, because the refused transport also cools the credential down.
	os.WriteFile(state, []byte(`not json`), 0600)
	before := calls.Load()
	if code, _ := send("/v1/messages", true); code < 400 || calls.Load() != before {
		t.Fatalf("unreadable spend state must block the channel: %d", code)
	}
}
