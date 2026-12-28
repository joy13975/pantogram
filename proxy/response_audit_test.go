package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestEmptyResponseReportsUpstreamIdentityAcrossProtocols(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(path+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
				var logs bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(previous)
				engine := gin.New()
				engine.Use(auditModelResponse)
				engine.POST(path, func(c *gin.Context) {
					if !stream {
						if path == "/v1/messages" {
							c.Data(200, "application/json", []byte(`{"id":"vendor-empty-id","type":"message","content":[],"stop_reason":"end_turn","usage":{"output_tokens":2736}}`))
						} else {
							c.Data(200, "application/json", []byte(`{"id":"vendor-empty-id","status":"completed","output":[],"usage":{"output_tokens":2736}}`))
						}
						return
					}
					c.Header("Content-Type", "text/event-stream")
					frames := []string{
						"event: message_start\ndata: " + `{"type":"message_start","message":{"id":"vendor-empty-id","content":[]}}` + "\n\n",
						"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2736}}` + "\n\n",
						"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
					}
					if path == "/v1/responses" {
						frames = []string{"event: response.created\ndata: " + `{"type":"response.created","response":{"id":"vendor-empty-id","output":[]}}` + "\n\n",
							"event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"vendor-empty-id","output":[],"usage":{"output_tokens":2736}}}` + "\n\n"}
					}
					for _, frame := range frames {
						for i := range frame {
							_, _ = io.WriteString(c.Writer, frame[i:i+1])
							c.Writer.Flush()
						}
					}
				})
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"requesty-api/policy/gemini-4-neon"}`))
				request.Header.Set("X-Opencode-Session-Id", "ses_failure")
				engine.ServeHTTP(recorder, request)
				if !strings.Contains(recorder.Body.String(), "empty_response") || !strings.Contains(recorder.Body.String(), "vendor-empty-id") {
					t.Fatalf("empty response still succeeded: HTTP %d %s", recorder.Code, recorder.Body.String())
				}
				if !stream && recorder.Code != 502 {
					t.Fatalf("empty JSON response returned HTTP %d", recorder.Code)
				}
				if path == "/v1/messages" {
					for _, line := range strings.Split(recorder.Body.String(), "\n") {
						if stream && !strings.HasPrefix(line, "data:") {
							continue
						}
						// Messages reserves the top-level message field for a message object.
						var event struct {
							Message *struct {
								ID string `json:"id"`
							} `json:"message"`
						}
						if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event); err != nil {
							t.Fatalf("invalid Anthropic Messages event: %v", err)
						}
					}
				}
				for _, value := range []string{"vendor-empty-id", "ses_failure", "2736", "empty_response"} {
					if !strings.Contains(logs.String(), value) {
						t.Errorf("missing %s from diagnostic log: %s", value, &logs)
					}
				}
			})
		}
	}
}

func TestResponseAuditPreservesRefusals(t *testing.T) {
	const body = `{"id":"refusal-id","status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"I cannot help with that request."}]}]}`
	for _, stream := range []bool{false, true} {
		reply := body
		contentType := "application/json"
		if stream {
			contentType = "text/event-stream"
			reply = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"refusal-id","output":[]}}` + "\n\n" +
				"event: response.refusal.delta\ndata: " + `{"type":"response.refusal.delta","delta":"I cannot help with that request."}` + "\n\n" +
				"event: response.completed\ndata: " + `{"type":"response.completed","response":` + body + "}\n\n"
		}
		engine := gin.New()
		engine.Use(auditModelResponse)
		engine.POST("/v1/responses", func(c *gin.Context) { c.Data(200, contentType, []byte(reply)) })
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fixture"}`))
		engine.ServeHTTP(recorder, request)
		if recorder.Code != 200 || recorder.Body.String() != reply {
			t.Fatalf("refusal was replaced (stream=%t): HTTP %d %s", stream, recorder.Code, recorder.Body.String())
		}
	}
}

// Claude Code's /model check asks for one token, which Anthropic can answer with no content.
func TestResponseAuditPreservesTokenLimitStops(t *testing.T) {
	for _, stream := range []bool{false, true} {
		reply := `{"id":"msg_011CiFxPECMFdu5ZjCYaSrGc","type":"message","content":[],"stop_reason":"max_tokens","usage":{"output_tokens":1}}`
		contentType := "application/json"
		if stream {
			contentType = "text/event-stream"
			reply = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_011CiFxPECMFdu5ZjCYaSrGc","content":[]}}` + "\n\n" +
				"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":1}}` + "\n\n" +
				"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
		}
		engine := gin.New()
		engine.Use(auditModelResponse)
		engine.POST("/v1/messages", func(c *gin.Context) { c.Data(200, contentType, []byte(reply)) })
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"fixture","max_tokens":1}`))
		engine.ServeHTTP(recorder, request)
		if recorder.Code != 200 || recorder.Body.String() != reply {
			t.Fatalf("token-limit stop was replaced (stream=%t): HTTP %d %s", stream, recorder.Code, recorder.Body.String())
		}
	}
}

// Go's client asks for gzip, as Claude Code does. The check must still see the events the SDK sends.
func TestEmptyResponseIsCaughtForClientsAcceptingCompression(t *testing.T) {
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"vendor-empty-id","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`+"\n\n"+
			"event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`+"\n\n"+
			"event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n")
	}))
	defer vendor.Close()
	root := t.TempDir()
	server, port := fixtureServer(t)
	raw := map[string]any{"config-version": 8, "server": server, "access": map[string]any{"api-keys": []string{"fixture-local"}}, "oauth": map[string]any{"auth-dir": filepath.Join(root, "auth")}, "routing": map[string]any{"force-model-prefix": true}, "upstream": map[string]any{"claude": map[string]any{"disable-cloaking-model-list": true}},
		"api-keys": map[string]any{"claude": []any{map[string]any{"prefix": "fixture", "base-url": vendor.URL, "models": []any{map[string]any{"name": "claude-opus-5-5", "max-context-length": 1000000}}, "keys": []any{map[string]string{"api-key": "fixture"}}}}}}
	_, _, request := serveFixture(t, root, raw, `{"threshold-used-percent":{},"models":{}}`, port)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, catalog := request("/v1/models", nil)
		if bytes.Contains(catalog, []byte("fixture/claude-opus-5-5")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("catalog incomplete: %s", catalog)
		}
	}
	_, out := request("/v1/messages", []byte(`{"model":"fixture/claude-opus-5-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if !bytes.Contains(out, []byte("empty_response")) {
		t.Fatalf("empty response reached the client as a success: %s", out)
	}
}
