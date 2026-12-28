package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var boundThinkingError = regexp.MustCompile("^messages\\.\\d+\\.content\\.\\d+: Invalid `signature` in `thinking` block\\. The block is bound to a different conversation\\.")

func isBoundThinkingFailure(result attemptResult) bool {
	if result.status != http.StatusBadRequest {
		return false
	}
	message := strings.TrimSpace(result.message)
	for message != "" {
		if boundThinkingError.MatchString(message) {
			return true
		}
		if !strings.HasPrefix(message, "{") {
			return false
		}
		value := gjson.Parse(message)
		if inner := value.Get("error"); inner.IsObject() {
			message = inner.Raw
		} else {
			message = strings.TrimSpace(value.Get("message").String())
		}
	}
	return false
}

func thinkingSignature(block gjson.Result) string {
	switch block.Get("type").String() {
	case "thinking":
		return block.Get("signature").String()
	case "redacted_thinking":
		return block.Get("data").String()
	}
	return ""
}

func filterThinking(body []byte, drop func(string) bool) ([]byte, int) {
	var messages []json.RawMessage
	removed := 0
	for _, message := range gjson.GetBytes(body, "messages").Array() {
		content := message.Get("content")
		if message.Get("role").String() != "assistant" || !content.IsArray() {
			messages = append(messages, json.RawMessage(message.Raw))
			continue
		}
		blocks := content.Array()
		kept := make([]json.RawMessage, 0, len(blocks))
		for _, block := range blocks {
			if signature := thinkingSignature(block); signature != "" && drop(signature) {
				removed++
				continue
			}
			kept = append(kept, json.RawMessage(block.Raw))
		}
		if len(kept) == len(blocks) {
			messages = append(messages, json.RawMessage(message.Raw))
		} else if len(kept) > 0 {
			content, _ := json.Marshal(kept)
			updated, _ := sjson.SetRaw(message.Raw, "content", string(content))
			messages = append(messages, json.RawMessage(updated))
		}
	}
	if removed == 0 {
		return body, 0
	}
	data, _ := json.Marshal(messages)
	updated, _ := sjson.SetRawBytes(body, "messages", data)
	return updated, removed
}

func (r *helperRouter) thinkingState(path string, add map[string]bool) (map[string]bool, error) {
	excluded := make(map[string]bool)
	if path == "" {
		return excluded, nil
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, &excluded); err != nil {
			return nil, err
		}
		if excluded == nil {
			return nil, fmt.Errorf("expected a signature map in %s", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(add) > 0 {
		maps.Copy(excluded, add)
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		data, _ = json.Marshal(excluded)
		if err = os.WriteFile(path+".new", data, 0600); err != nil {
			return nil, err
		}
		if err = os.Rename(path+".new", path); err != nil {
			return nil, err
		}
	}
	return excluded, nil
}

func canRecoverThinking(c *gin.Context, model string, body []byte) bool {
	if c.Request.URL.Path != "/v1/messages" || !strings.HasPrefix(filepath.Base(model), "claude-") {
		return false
	}
	found := false
	gjson.GetBytes(body, "messages").ForEach(func(_, message gjson.Result) bool {
		if message.Get("role").String() == "assistant" {
			message.Get("content").ForEach(func(_, block gjson.Result) bool {
				found = thinkingSignature(block) != ""
				return !found
			})
		}
		return !found
	})
	return found
}

func (r *helperRouter) recoverThinking(model string, body []byte, attempt *requestAttempt, execute func([]byte) attemptResult) attemptResult {
	if !canRecoverThinking(attempt.c, model, body) {
		return execute(body)
	}
	var path string
	if session, _ := conversation(attempt.c); session != "" {
		path = filepath.Join(filepath.Dir(r.directory), "thinking-rejections", sessionFile(session+"\x00"+model))
	}
	excluded, err := r.thinkingState(path, nil)
	if err != nil {
		return attemptResult{500, "reading Pantogram thinking recovery state: " + err.Error()}
	}
	if len(excluded) > 0 {
		body, _ = filterThinking(body, func(signature string) bool { return excluded[sessionFile(signature)] })
	}
	headers := attempt.c.Writer.Header().Clone()
	failure := execute(body)
	if attempt.started || attempt.context.Err() != nil || !isBoundThinkingFailure(failure) {
		return failure
	}
	rejected := make(map[string]bool)
	// Provider block indices refer to SDK-transformed history, not the incoming message array.
	body, removed := filterThinking(body, func(signature string) bool {
		rejected[sessionFile(signature)] = true
		return true
	})
	if removed == 0 {
		return failure
	}
	if _, err = r.thinkingState(path, rejected); err != nil {
		return attemptResult{500, "saving Pantogram thinking recovery state: " + err.Error()}
	}
	log.Printf("pantogram: removed %d replayed thinking blocks after a binding rejection on %s; retrying once", removed, model)
	clear(attempt.c.Writer.Header())
	maps.Copy(attempt.c.Writer.Header(), headers)
	return execute(body)
}

func (r *helperRouter) serveClaudeWithRecovery(c *gin.Context, model string, body []byte, handler func(*gin.Context)) {
	c.Abort()
	attempt := &requestAttempt{context: c.Request.Context(), c: c, stream: gjson.GetBytes(body, "stream").Bool()}
	failure := r.recoverThinking(model, body, attempt, func(body []byte) attemptResult {
		return executeHandler(handler, body, attempt)
	})
	if failure.status == 0 || attempt.started {
		return
	}
	if json.Valid([]byte(failure.message)) {
		c.Data(failure.status, "application/json", []byte(failure.message))
	} else {
		c.JSON(failure.status, gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": failure.message}})
	}
}

func (r *helperRouter) servePinnedThinking(c *gin.Context, model string, body []byte) {
	if r.claude != nil && canRecoverThinking(c, model, body) {
		r.serveClaudeWithRecovery(c, model, body, r.claude)
	}
}

func (r *helperRouter) serveSearchThinking(c *gin.Context, model string, body []byte) {
	if !canRecoverThinking(c, model, body) {
		r.search.serve(c, body, model)
		return
	}
	r.serveClaudeWithRecovery(c, model, body, func(next *gin.Context) {
		cleaned, err := io.ReadAll(next.Request.Body)
		if err != nil {
			panic(err)
		}
		r.search.serve(next, cleaned, model)
	})
}
