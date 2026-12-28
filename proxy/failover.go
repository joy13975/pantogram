package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	"github.com/tidwall/gjson"
)

type attemptResult struct {
	status  int
	message string
}
type requestAttempt struct {
	context    context.Context
	c          *gin.Context
	stream     bool
	started    bool
	writeError error
}

func (a *requestAttempt) write(data []byte) {
	if len(data) == 0 {
		return
	}
	if !a.started {
		a.started = true
		if a.stream {
			a.c.Header("Content-Type", "text/event-stream")
			a.c.Header("Cache-Control", "no-cache")
		} else {
			a.c.Header("Content-Type", "application/json")
		}
	}
	if _, err := a.c.Writer.Write(data); err != nil {
		a.writeError = err
		return
	}
	if a.stream {
		a.c.Writer.Flush()
	}
}

func sdkExecute(h *handlers.BaseAPIHandler) func(string, []byte, *requestAttempt) attemptResult {
	return func(model string, body []byte, a *requestAttempt) attemptResult {
		if a.c.Request.URL.Path == "/v1/responses" {
			return executeHandler(openai.NewOpenAIResponsesAPIHandler(h).Responses, body, a)
		}
		ctx, cancel := h.GetContextWithCancel(claude.NewClaudeCodeAPIHandler(h), a.c, a.context)
		defer cancel()
		if a.c.Request.URL.Path == "/v1/messages/count_tokens" {
			payload, _, failure := h.ExecuteCountWithAuthManager(ctx, "claude", model, body, "")
			if failure != nil {
				return attemptResult{failure.StatusCode, failure.Error.Error()}
			}
			a.write(payload)
			if a.writeError != nil {
				return attemptResult{499, a.writeError.Error()}
			}
			return attemptResult{}
		}
		req := handlers.ProtocolExecutionRequest{EntryProtocol: "claude", ExitProtocol: "claude", Model: model, Stream: a.stream, Body: body, Headers: a.c.Request.Header, Query: a.c.Request.URL.Query(), Path: "/v1/messages"}
		if !a.stream {
			response, failure := h.ExecuteProtocolWithAuthManager(ctx, req)
			if failure != nil {
				return attemptResult{failure.StatusCode, failure.Error.Error()}
			}
			a.write(response.Body)
			if a.writeError != nil {
				return attemptResult{499, a.writeError.Error()}
			}
			return attemptResult{}
		}
		response, failure := h.ExecuteProtocolStreamWithAuthManager(ctx, req)
		if failure != nil {
			return attemptResult{failure.StatusCode, failure.Error.Error()}
		}
		for {
			select {
			case <-ctx.Done():
				return attemptResult{499, ctx.Err().Error()}
			case chunk, ok := <-response.Chunks:
				if !ok {
					return attemptResult{}
				}
				if chunk.Err != nil {
					return attemptResult{chunk.Err.StatusCode, chunk.Err.Message}
				}
				a.write(chunk.Payload)
				if a.writeError != nil {
					return attemptResult{499, a.writeError.Error()}
				}
			}
		}
	}
}

func executeHandler(handler func(*gin.Context), body []byte, a *requestAttempt) attemptResult {
	writer := &attemptWriter{ResponseWriter: a.c.Writer, attempt: a, status: 200}
	c := a.c.Copy()
	c.Writer = writer
	c.Request = c.Request.Clone(a.context)
	replaceRequestBody(c, body)
	handler(c)
	if writer.status >= 400 {
		return attemptResult{writer.status, writer.failure.String()}
	}
	if a.writeError != nil {
		return attemptResult{499, a.writeError.Error()}
	}
	return attemptResult{}
}

// Keep the SDK's framing and capture errors before the response is committed.
type attemptWriter struct {
	gin.ResponseWriter
	attempt *requestAttempt
	status  int
	failure bytes.Buffer
}

func (w *attemptWriter) WriteHeader(status int) { w.status = status }
func (w *attemptWriter) WriteHeaderNow()        {}
func (w *attemptWriter) Status() int            { return w.status }
func (w *attemptWriter) Written() bool          { return w.attempt.started || w.failure.Len() > 0 }
func (w *attemptWriter) Size() int {
	if w.status >= 400 {
		return w.failure.Len()
	}
	return w.ResponseWriter.Size()
}
func (w *attemptWriter) Write(data []byte) (int, error) {
	if w.status >= 400 && !w.attempt.started {
		return w.failure.Write(data)
	}
	w.attempt.write(data)
	if w.attempt.writeError != nil {
		return 0, w.attempt.writeError
	}
	return len(data), nil
}
func (w *attemptWriter) WriteString(data string) (int, error) { return w.Write([]byte(data)) }
func (w *attemptWriter) Flush() {
	if w.attempt.started {
		w.ResponseWriter.Flush()
	}
}

func (r *helperRouter) isAutomatic(session string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(r.directory, sessionFile(session)))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var model string
	if err = json.Unmarshal(data, &model); err != nil {
		return false, err
	}
	return strings.HasPrefix(model, autoPrefix), nil
}

func quotaFailure(result attemptResult) bool {
	if result.status != 429 && result.status != 403 {
		return false
	}
	kind := gjson.Get(result.message, "error.type").String()
	if result.status == 429 && (kind == "rate_limit_error" || kind == "usage_limit_reached" || strings.Contains(result.message, "cooling down")) {
		return true
	}
	return kind == "usage_limit_reached" || kind == "quota_exceeded"
}

func clientAccessFailure(result attemptResult) bool {
	return result.status == http.StatusBadRequest &&
		gjson.Get(result.message, "error.type").String() == "invalid_request_error" &&
		strings.HasPrefix(gjson.Get(result.message, "error.message").String(), "Third-party apps now draw from your extra usage, not your plan limits.")
}

func (r *helperRouter) serveAuto(c *gin.Context, payload map[string]json.RawMessage, logical, routed string, search bool) {
	c.Abort()
	q := r.quotas
	var stream bool
	_ = json.Unmarshal(payload["stream"], &stream)
	attempt := &requestAttempt{context: c.Request.Context(), c: c, stream: stream}
	for tries := 0; tries <= len(q.policy.Prefixes); tries++ {
		c.Header("X-Pantogram-Routed-Model", routed)
		payload["model"], _ = json.Marshal(routed)
		if search && isRequestyModel(routed) {
			var tools []struct {
				Allowed []string `json:"allowed_domains"`
				Blocked []string `json:"blocked_domains"`
			}
			_ = json.Unmarshal(payload["tools"], &tools)
			for _, tool := range tools {
				if len(tool.Allowed) > 0 || len(tool.Blocked) > 0 {
					c.JSON(400, gin.H{"error": gin.H{"type": "invalid_request_error", "message": "Requesty server search does not support native domain restrictions"}})
					return
				}
			}
			if r.search == nil {
				c.JSON(500, gin.H{"error": gin.H{"type": "api_error", "message": "Requesty native search endpoint is not configured"}})
				return
			}
			payload["tools"] = json.RawMessage(`[{"type":"requesty:web_search"}]`)
			body, err := json.Marshal(payload)
			if err != nil {
				panic(err)
			}
			r.serveSearchThinking(c, routed, body)
			return
		}
		body, err := json.Marshal(payload)
		if err != nil {
			panic(err)
		}
		failure := r.recoverThinking(routed, body, attempt, func(body []byte) attemptResult {
			return q.execute(routed, body, attempt)
		})
		if failure.status == 0 {
			return
		}
		prefix, _, _ := strings.Cut(routed, "/")
		_, subscription := q.policy.Prefixes[prefix]
		accessRejected := clientAccessFailure(failure)
		unavailable := false
		if subscription && !attempt.started && failure.status == http.StatusServiceUnavailable {
			q.mutex.Lock()
			healthy, _ := q.healthy(routed)
			q.mutex.Unlock()
			unavailable = !healthy
		}
		if subscription && (accessRejected || quotaFailure(failure) || unavailable) {
			session, parent := conversation(c)
			var err error
			if accessRejected {
				err = q.rejectClient(session, routed)
			} else if !unavailable {
				err = q.reject(routed)
			}
			if err != nil {
				failure = attemptResult{500, err.Error()}
			} else if !attempt.started {
				routed, err = r.route(session, logical, parent, c.GetHeader("X-Pantogram-Initial-Model"))
				if err != nil {
					failure = attemptResult{500, err.Error()}
				} else {
					continue
				}
			}
		}
		errorBody := gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": failure.message}}
		if attempt.started {
			data, _ := json.Marshal(errorBody)
			attempt.write([]byte("event: error\ndata: " + string(data) + "\n\n"))
		} else {
			c.JSON(failure.status, errorBody)
		}
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"type": "api_error", "message": fmt.Sprintf("auto-fallback exhausted routes for %s", logical)}})
}
