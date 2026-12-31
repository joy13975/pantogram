package main

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestClaudeBlocksSurviveProviderSwitch(t *testing.T) {
	const tool = `"id":"toolu_bdrk_test","name":"echo","input":{"index":7,"thinking":"arg","text":"hello","citations":null},"caller":{"type":"direct"}`
	const dirty = `[{"type":"thinking","index":0,"thinking":"why","signature":"signed","text":"","citations":null},{"type":"text","index":1,"text":"see","thinking":"","citations":[{"type":"page_location","document_index":0}]},{"type":"tool_use","index":2,"text":"","thinking":"","citations":null,` + tool + `}]`
	const clean = `[{"type":"thinking","thinking":"why","signature":"signed"},{"type":"text","text":"see","citations":[{"type":"page_location","document_index":0}]},{"type":"tool_use",` + tool + `}]`
	check := func(got, want string) {
		t.Helper()
		var actual, expected any
		if json.Unmarshal([]byte(got), &actual) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(actual, expected) {
			t.Errorf("got %s, want %s", got, want)
		}
	}

	engine := gin.New()
	router := &helperRouter{}
	engine.Use(auditModelResponse, router.middleware)
	engine.POST("/v1/messages", func(c *gin.Context) {
		if c.Query("stream") == "" {
			c.Data(200, "application/json", []byte(`{"type":"message","content":`+dirty+`,"stop_reason":"tool_use"}`))
			return
		}
		c.Header("Content-Type", "text/event-stream")
		events := "event: content_block_start\ndata: " + `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","index":0,"text":"","thinking":"","citations":null,` + tool + "}}\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}}` + "\n\n"
		if c.Query("stream") == "crlf" {
			events = strings.ReplaceAll(events, "\n", "\r\n")
		}
		for _, chunk := range []string{events[:70], events[70:]} {
			_, _ = io.WriteString(c.Writer, chunk)
			c.Writer.Flush()
		}
	})
	for _, stream := range []string{"", "lf", "crlf"} {
		out := httptest.NewRecorder()
		engine.ServeHTTP(out, httptest.NewRequest("POST", "/v1/messages?stream="+stream, strings.NewReader(`{"model":"requesty-api/claude-opus-5-5"}`)))
		if stream == "" {
			check(out.Body.String(), `{"type":"message","content":`+clean+`,"stop_reason":"tool_use"}`)
			continue
		}
		lines := strings.Split(out.Body.String(), "\n")
		if len(lines) != 7 {
			t.Fatalf("bad stream framing: %q", lines)
		}
		check(strings.TrimPrefix(lines[1], "data: "), `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use",`+tool+`}}`)
		check(strings.TrimPrefix(lines[4], "data: "), `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
	}

	history := func(blocks string) string {
		return `{"model":"claude-sub/claude-opus-5-6","messages":[{"role":"assistant","content":` + blocks + `},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_bdrk_test","content":"ok"}]}]}`
	}
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", path, strings.NewReader(history(dirty)))
		router.middleware(c)
		got, err := io.ReadAll(c.Request.Body)
		if err != nil {
			t.Fatal(err)
		}
		check(string(got), history(clean))
	}
}
