package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func auditModelResponse(c *gin.Context) {
	if c.Request.Method != http.MethodPost || (c.Request.URL.Path != "/v1/messages" && c.Request.URL.Path != "/v1/responses") {
		c.Next()
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.AbortWithStatusJSON(400, gin.H{"error": gin.H{"message": err.Error()}})
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	writer := &responseAudit{ResponseWriter: c.Writer, status: 200, responses: c.Request.URL.Path == "/v1/responses"}
	c.Writer = writer
	defer func() { c.Writer = writer.ResponseWriter }()
	c.Next()
	writer.finish()
	if writer.problem == "stream_closed_without_terminal" && c.Request.Context().Err() != nil {
		writer.problem = "request_cancelled"
	}
	session, _ := conversation(c)
	log.Printf("pantogram: response model=%q session=%q response_id=%q trace_id=%q status=%d reason=%q stop=%q output_tokens=%d",
		gjson.GetBytes(body, "model").String(), session, writer.id, writer.Header().Get("X-Cpa-Trace-Id"), writer.status, writer.problem, writer.stop, writer.tokens)
}

type responseAudit struct {
	gin.ResponseWriter
	status    int
	pending   []byte
	id        string
	stop      string
	tokens    int64
	content   bool
	ended     bool
	rejected  bool
	problem   string
	responses bool
}

func (w *responseAudit) WriteHeader(status int)               { w.status = status }
func (w *responseAudit) WriteHeaderNow()                      {}
func (w *responseAudit) Status() int                          { return w.status }
func (w *responseAudit) WriteString(data string) (int, error) { return w.Write([]byte(data)) }
func (w *responseAudit) Flush() {
	if w.ResponseWriter.Written() {
		w.ResponseWriter.Flush()
	}
}

func (w *responseAudit) write(data []byte) error {
	w.ResponseWriter.WriteHeader(w.status)
	_, err := w.ResponseWriter.Write(data)
	return err
}

func (w *responseAudit) Write(data []byte) (int, error) {
	if w.rejected {
		return len(data), nil
	}
	w.pending = append(w.pending, data...)
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		for {
			end, width := bytes.Index(w.pending, []byte("\n\n")), 2
			if crlf := bytes.Index(w.pending, []byte("\r\n\r\n")); crlf >= 0 && (end < 0 || crlf < end) {
				end, width = crlf, 4
			}
			if end < 0 {
				break
			}
			frame := w.pending[:end+width]
			for _, line := range bytes.Split(frame, []byte("\n")) {
				if bytes.HasPrefix(line, []byte("data:")) {
					data := bytes.TrimSpace(line[5:])
					if clean := w.observe(data); len(clean) != len(data) {
						frame = bytes.Replace(frame, data, clean, 1)
					}
				}
			}
			if w.empty() && w.problem == "" {
				w.problem = "empty_response"
				w.rejected = true
				frame = append([]byte("event: error\ndata: "), w.errorBody()...)
				frame = append(frame, '\n', '\n')
			}
			if err := w.write(frame); err != nil {
				w.problem = "downstream_write_error"
				return 0, err
			}
			w.pending = w.pending[end+width:]
			if w.rejected {
				w.pending = nil
				break
			}
		}
	}
	return len(data), nil
}

func (w *responseAudit) observe(data []byte) []byte {
	value := gjson.ParseBytes(data)
	for _, path := range []string{"message.id", "response.id", "id", "request_id", "error.request_id"} {
		if id := value.Get(path).String(); id != "" {
			w.id = id
			break
		}
	}
	if tokens := value.Get("usage.output_tokens"); tokens.Exists() {
		w.tokens = tokens.Int()
	}
	if tokens := value.Get("response.usage.output_tokens"); tokens.Exists() {
		w.tokens = tokens.Int()
	}
	switch value.Get("type").String() {
	case "content_block_start":
		kind := value.Get("content_block.type").String()
		w.content = w.content || (kind != "text" && kind != "thinking" && kind != "redacted_thinking")
	case "content_block_delta":
		w.content = w.content || strings.TrimSpace(value.Get("delta.text").String()) != ""
	case "response.output_item.added", "response.output_item.done":
		kind := value.Get("item.type").String()
		w.content = w.content || (kind != "message" && kind != "reasoning" && kind != "")
	case "response.output_text.delta", "response.refusal.delta":
		w.content = w.content || strings.TrimSpace(value.Get("delta").String()) != ""
	case "message_delta":
		if stop := value.Get("delta.stop_reason").String(); stop != "" {
			w.stop, w.ended = stop, true
		}
	case "response.completed", "response.incomplete", "response.failed":
		w.stop, w.ended = value.Get("type").String(), true
		if w.stop != "response.completed" {
			w.problem = w.stop
		}
	case "error":
		w.problem, w.ended = "upstream_error", true
	}
	for _, path := range []string{"content", "message.content", "output", "response.output", "item.content"} {
		for _, block := range value.Get(path).Array() {
			kind := block.Get("type").String()
			w.content = w.content || strings.TrimSpace(block.Get("text").String()) != "" ||
				(kind != "" && kind != "text" && kind != "output_text" && kind != "message" && kind != "reasoning" && kind != "thinking" && kind != "redacted_thinking")
			for _, part := range block.Get("content").Array() {
				w.content = w.content || strings.TrimSpace(part.Get("text").String()) != "" || strings.TrimSpace(part.Get("refusal").String()) != ""
			}
		}
	}
	if value.Get("stop_reason").Exists() || value.Get("status").String() == "completed" {
		w.stop, w.ended = value.Get("stop_reason").String(), true
	}
	if !w.responses && w.status >= 200 && w.status < 300 {
		return normalizeClaudeBlocks(data, value)
	}
	return data
}

// A token-limit stop is a truthful reply even before any content: the caller set the limit.
func (w *responseAudit) empty() bool { return w.ended && !w.content && w.stop != "max_tokens" }

func (w *responseAudit) errorBody() []byte {
	message := fmt.Sprintf("Pantogram received an empty model response. Upstream response ID: %s", w.id)
	event := gin.H{"type": "error", "error": gin.H{"type": "api_error", "code": "empty_response", "message": message}}
	if w.responses && strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		event = gin.H{"type": "error", "code": "empty_response", "message": message}
	}
	body, _ := json.Marshal(event)
	return body
}

func (w *responseAudit) finish() {
	if w.rejected {
		return
	}
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		if !w.ended && w.problem == "" {
			w.problem = "stream_closed_without_terminal"
		}
	} else {
		if clean := w.observe(w.pending); len(clean) != len(w.pending) {
			w.Header().Del("Content-Length")
			w.pending = clean
		}
		if w.status >= 200 && w.status < 300 && w.empty() {
			w.problem, w.status = "empty_response", 502
			w.Header().Del("Content-Length")
			w.pending = w.errorBody()
		}
		if w.status >= 400 && w.problem == "" {
			w.problem = "upstream_http_error"
		}
	}
	if len(w.pending) > 0 {
		if err := w.write(w.pending); err != nil {
			w.problem = "downstream_write_error"
		}
	}
}
