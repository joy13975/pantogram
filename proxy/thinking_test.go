package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBoundThinkingRecoveryKeepsNewReasoningAndNeverReplaysOutput(t *testing.T) {
	const model = "claude-reserve/claude-opus-5-5"
	dir := filepath.Join(t.TempDir(), "session-routing")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", nil)
	c.Request.Header.Set("X-Claude-Code-Session-Id", "recovery-test")
	failure := attemptResult{400, "{\"error\":{\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation.\"}}"}
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"old-redacted"},{"type":"thinking","signature":"old-signature"},{"type":"text","text":"keep visible answer"}]}]}`)
	run := func(router *helperRouter, raw []byte, started bool, provider func([]byte) attemptResult) attemptResult {
		return router.recoverThinking(model, raw, &requestAttempt{context: c.Request.Context(), c: c, started: started}, provider)
	}
	calls := 0
	result := run(&helperRouter{directory: dir}, body, false, func(raw []byte) attemptResult {
		calls++
		if bytes.Contains(raw, []byte("old-signature")) {
			return failure
		}
		if bytes.Contains(raw, []byte("old-redacted")) || !bytes.Contains(raw, []byte("keep visible answer")) {
			t.Fatalf("incorrect retry history: %s", raw)
		}
		return attemptResult{}
	})
	if calls != 2 || result.status != 0 {
		t.Fatalf("expected exactly one retry, got %d calls and %+v", calls, result)
	}
	newTurn := bytes.Replace(body, []byte(`{"type":"text"`), []byte(`{"type":"thinking","signature":"fresh-signature"},{"type":"text"`), 1)
	for _, check := range []struct {
		started bool
		reply   attemptResult
	}{
		{true, failure},
		{false, attemptResult{400, `{"error":{"message":"invalid tool schema"}}`}},
	} {
		calls := 0
		result := run(&helperRouter{directory: dir}, newTurn, check.started, func(raw []byte) attemptResult {
			calls++
			if bytes.Contains(raw, []byte("old-signature")) || !bytes.Contains(raw, []byte("fresh-signature")) {
				t.Fatalf("saved exclusions did not preserve new thinking: %s", raw)
			}
			return check.reply
		})
		if calls != 1 || result != check.reply {
			t.Fatalf("unexpected retry or error replacement: calls=%d result=%+v", calls, result)
		}
	}
}
