package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/version"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

const helperPrefix = "pantogram-helper/"

func sessionFile(session string) string {
	digest := sha256.Sum256([]byte(session))
	return hex.EncodeToString(digest[:]) + ".json"
}

func canonicalRequestyModel(model string) string {
	if strings.HasPrefix(model, "requesty/") {
		return "requesty-api/" + strings.TrimPrefix(model, "requesty/")
	}
	return model
}

func replaceRequestBody(c *gin.Context, body []byte) {
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	c.Request.Header.Set("Content-Length", fmt.Sprint(len(body)))
}

type helperRouter struct {
	directory string
	models    func() []string
	mutex     sync.Mutex
	search    *requestySearch
	quotas    *quotaBalancer
	claude    func(*gin.Context)
}

func (r *helperRouter) route(session, model, parentSession, initialModel string) (string, error) {
	model = canonicalRequestyModel(model)
	if session == "" {
		return "", fmt.Errorf("missing conversation session identity")
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	path := filepath.Join(r.directory, sessionFile(session))
	models := r.models()
	initialModel = strings.TrimSuffix(canonicalRequestyModel(initialModel), "[1m]")
	if !strings.HasPrefix(model, helperPrefix) {
		selected := strings.TrimSuffix(model, "[1m]")
		if r.quotas != nil && strings.HasPrefix(selected, autoPrefix) {
			routed, err := r.quotas.route(session, model, parentSession, false)
			if err != nil {
				return "", err
			}
			if _, err = r.remember(path, selected); err != nil {
				return "", err
			}
			return routed, nil
		}
		if !slices.Contains(models, selected) && (r.quotas == nil || !strings.Contains(selected, "/")) {
			return model, nil
		}
		if _, err := r.remember(path, selected); err != nil {
			return "", err
		}
		if r.quotas != nil {
			if err := r.quotas.recordPinned(session, selected); err != nil {
				return "", err
			}
		}
		return model, nil
	}
	data, err := os.ReadFile(path)
	initialize := os.IsNotExist(err)
	if err != nil && !initialize {
		return "", err
	}
	var parent string
	if !initialize {
		if err := json.Unmarshal(data, &parent); err != nil {
			return "", err
		}
	} else if parentSession != "" {
		digest := sha256.Sum256([]byte(parentSession))
		data, err := os.ReadFile(filepath.Join(r.directory, hex.EncodeToString(digest[:])+".json"))
		if err != nil {
			return "", fmt.Errorf("parent session has no initiating model: %w", err)
		}
		if err := json.Unmarshal(data, &parent); err != nil {
			return "", err
		}
	} else if slices.Contains(models, initialModel) {
		parent = initialModel
	} else {
		return "", fmt.Errorf("no initiating model request for this session")
	}
	if canonical := canonicalRequestyModel(parent); parent != canonical {
		parent = canonical
		if !initialize {
			if _, err := r.remember(path, parent); err != nil {
				return "", err
			}
			if r.quotas != nil {
				if err := r.quotas.recordPinned(session, parent); err != nil {
					return "", err
				}
			}
		}
	}
	save := func(target string) (string, error) {
		if initialize {
			return r.remember(path, target)
		}
		return target, nil
	}
	family, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(model, helperPrefix), "claude-"), "[1m]"), "-")
	if r.quotas != nil && strings.HasPrefix(parent, autoPrefix) {
		if !strings.HasPrefix(strings.TrimPrefix(parent, autoPrefix), "claude-") {
			if _, err := save(parent); err != nil {
				return "", err
			}
			return r.quotas.route(session, parent, parentSession, true)
		}
		var targets []string
		for native := range r.quotas.policy.Models {
			if strings.HasPrefix(native, "claude-"+family+"-") {
				targets = append(targets, autoPrefix+native)
			}
		}
		target, err := selectHelper(parent, family, targets)
		if err != nil {
			return "", err
		}
		if _, err := save(target); err != nil {
			return "", err
		}
		return r.quotas.route(session, target, parentSession, true)
	}
	prefix, native, ok := strings.Cut(parent, "/")
	if !ok {
		return "", fmt.Errorf("initiating model has no channel: %s", parent)
	}
	if !strings.Contains(native, "claude-") {
		if !slices.Contains(models, parent) {
			return "", fmt.Errorf("initiating model is no longer offered: %s", parent)
		}
		return save(parent)
	}
	var matches []string
	for _, candidate := range models {
		channel, name, _ := strings.Cut(candidate, "/")
		if channel == prefix && strings.Contains("/"+name, "/claude-"+family+"-") {
			matches = append(matches, candidate)
		}
	}
	target, err := selectHelper(parent, family, matches)
	if err != nil {
		return "", err
	}
	return save(target)
}

func selectHelper(parent, family string, matches []string) (string, error) {
	if len(matches) == 1 {
		return matches[0], nil
	}
	modelVersion := func(id string) string {
		_, v, _ := strings.Cut(strings.TrimPrefix(filepath.Base(id), "claude-"), "-")
		return "go" + strings.ReplaceAll(v, "-", ".")
	}
	preferred := modelVersion(parent)
	best := ""
	for _, id := range matches {
		v := modelVersion(id)
		if !version.IsValid(v) {
			return "", fmt.Errorf("invalid helper version: %s", id)
		}
		if v == preferred || version.Compare(v, best) > 0 && best != preferred {
			best = v
		}
	}
	var target string
	for _, id := range matches {
		if modelVersion(id) == best {
			if target != "" {
				return "", fmt.Errorf("ambiguous %s helper for %s: %v", family, parent, matches)
			}
			target = id
		}
	}
	if target == "" {
		return "", fmt.Errorf("no %s helper for %s", family, parent)
	}
	return target, nil
}

func (r *helperRouter) remember(path, model string) (string, error) {
	if err := os.MkdirAll(r.directory, 0700); err != nil {
		return "", err
	}
	data, _ := json.Marshal(model)
	if err := os.WriteFile(path+".new", data, 0600); err != nil {
		return "", err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return "", err
	}
	return model, nil
}

func conversation(c *gin.Context) (session, parent string) {
	if session = c.GetHeader("X-Claude-Code-Session-Id"); session != "" {
		return session, c.GetHeader("X-Pantogram-Parent-Session-Id")
	}
	if session = c.GetHeader("X-Opencode-Session-Id"); session != "" {
		parent = c.GetHeader("X-Opencode-Parent-Session-Id")
		if parent != "" {
			parent = "opencode:" + parent
		}
		return "opencode:" + session, parent
	}
	if info, ok := cliproxysession.ExtractSessionInfo(c.Request.Header, nil, nil); ok && info.ClientType == "codex" {
		return info.SessionID, info.ParentSessionID
	}
	return "", ""
}

func (r *helperRouter) middleware(c *gin.Context) {
	if c.Request.Method == http.MethodPost && c.Request.URL.Path == "/pantogram/session-routes" && r.quotas != nil {
		c.Abort()
		var sessions map[string]sessionSelection
		if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)).Decode(&sessions); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		routes, err := r.quotas.previewRoutes(sessions)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, routes)
		return
	}

	if c.Request.Method != http.MethodPost || (c.Request.URL.Path != "/v1/messages" && c.Request.URL.Path != "/v1/messages/count_tokens" && c.Request.URL.Path != "/v1/responses") {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.AbortWithStatusJSON(400, gin.H{"error": gin.H{"type": "invalid_request_error", "message": err.Error()}})
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return
	}
	var model string
	if json.Unmarshal(payload["model"], &model) != nil {
		return
	}
	changed := false
	if messages := payload["messages"]; c.Request.URL.Path != "/v1/responses" && len(messages) > 0 {
		clean := normalizeClaudeBlocks(messages, gjson.ParseBytes(messages))
		if len(clean) != len(messages) {
			payload["messages"] = clean
			changed = true
		}
	}
	if canonical := canonicalRequestyModel(model); model != canonical {
		model = canonical
		payload["model"], _ = json.Marshal(model)
		c.Header("X-Pantogram-Routed-Model", model)
		changed = true
	}
	if changed {
		body, err = json.Marshal(payload)
		if err != nil {
			panic(err)
		}
		replaceRequestBody(c, body)
	}
	originalModel := model
	var tools []struct {
		Type           string   `json:"type"`
		AllowedDomains []string `json:"allowed_domains"`
		BlockedDomains []string `json:"blocked_domains"`
	}
	searchOnly := false
	if c.Request.URL.Path == "/v1/messages" && c.GetHeader("X-App") == "cli" && json.Unmarshal(payload["tools"], &tools) == nil && len(tools) > 0 {
		searchOnly = true
		for _, tool := range tools {
			if !strings.HasPrefix(tool.Type, "web_search_") {
				searchOnly = false
			}
		}
		if searchOnly {
			model = helperPrefix + "haiku"
		}
	}
	session, parent := conversation(c)
	if session == "" && !strings.HasPrefix(model, helperPrefix) {
		r.servePinnedThinking(c, model, body)
		return
	}
	routed, err := r.route(session, model, parent, c.GetHeader("X-Pantogram-Initial-Model"))
	if err != nil {
		c.AbortWithStatusJSON(400, gin.H{"error": gin.H{"type": "invalid_request_error", "message": "pantogram helper routing: " + err.Error()}})
		return
	}
	automatic := strings.HasPrefix(model, autoPrefix)
	if r.quotas != nil && strings.HasPrefix(model, helperPrefix) {
		automatic, err = r.isAutomatic(session)
		if err != nil {
			c.AbortWithStatusJSON(500, gin.H{"error": gin.H{"type": "api_error", "message": err.Error()}})
			return
		}
	}
	if r.quotas != nil && automatic {
		r.serveAuto(c, payload, model, routed, searchOnly)
		return
	}
	changedTools := searchOnly && isRequestyModel(routed)
	if changedTools {
		for _, tool := range tools {
			if len(tool.AllowedDomains) > 0 || len(tool.BlockedDomains) > 0 {
				c.AbortWithStatusJSON(400, gin.H{"error": gin.H{"type": "invalid_request_error", "message": "Requesty server search does not support native domain restrictions"}})
				return
			}
		}
		payload["tools"] = json.RawMessage(`[{"type":"requesty:web_search"}]`)
	}
	if routed != originalModel || changedTools {
		payload["model"], _ = json.Marshal(routed)
		body, err = json.Marshal(payload)
		if err != nil {
			panic(err)
		}
		if changedTools {
			if r.search == nil {
				c.AbortWithStatusJSON(500, gin.H{"error": gin.H{"type": "api_error", "message": "Requesty native search endpoint is not configured"}})
				return
			}
			nativeBody, err := json.Marshal(payload)
			if err != nil {
				panic(err)
			}
			c.Header("X-Pantogram-Routed-Model", routed)
			log.Printf("pantogram: search %s -> %s (session %s)", originalModel, routed, session)
			r.serveSearchThinking(c, routed, nativeBody)
			return
		}
		replaceRequestBody(c, body)
		c.Header("X-Pantogram-Routed-Model", routed)
		log.Printf("pantogram: helper %s -> %s (session %s)", originalModel, routed, session)
	}
	r.servePinnedThinking(c, routed, body)
}

type requestySearch struct{ configPath string }

type flushingWriter struct{ gin.ResponseWriter }

func (w flushingWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.Flush()
	return n, err
}

func isRequestyModel(model string) bool {
	return prefixOfModel(model) == "requesty-api" || prefixOfModel(model) == "requesty"
}

func (r *requestySearch) serve(c *gin.Context, body []byte, routed string) {
	c.Abort()
	cfg, err := config.LoadConfig(r.configPath)
	if err != nil {
		c.JSON(500, gin.H{"error": gin.H{"type": "api_error", "message": err.Error()}})
		return
	}
	prefix, native, _ := strings.Cut(strings.TrimSuffix(routed, "[1m]"), "/")
	var endpoint, key, modelName string
	for _, provider := range cfg.ClaudeKey {
		if provider.Prefix != prefix {
			continue
		}
		for _, model := range provider.Models {
			if model.Alias == native || (model.Alias == "" && model.Name == native) {
				endpoint = strings.TrimRight(provider.BaseURL, "/") + "/v1/messages"
				key, modelName = provider.APIKey, model.Name
			}
		}
	}
	for _, provider := range cfg.OpenAICompatibility {
		if endpoint != "" || provider.Prefix != prefix {
			continue
		}
		for _, model := range provider.Models {
			if model.Alias != native && (model.Alias != "" || model.Name != native) {
				continue
			}
			if len(provider.APIKeyEntries) != 1 {
				c.JSON(500, gin.H{"error": gin.H{"type": "api_error", "message": "Requesty search requires one configured Requesty credential"}})
				return
			}
			endpoint = strings.TrimRight(provider.BaseURL, "/") + "/messages"
			key, modelName = provider.APIKeyEntries[0].APIKey, model.Name
		}
	}
	if endpoint == "" {
		c.JSON(500, gin.H{"error": gin.H{"type": "api_error", "message": "Requesty search endpoint is not configured for " + routed}})
		return
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		panic(err)
	}
	payload["model"], _ = json.Marshal(modelName)
	body, err = json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		panic(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", key)
	request.Header.Set("Anthropic-Version", c.GetHeader("Anthropic-Version"))
	if beta := c.GetHeader("Anthropic-Beta"); beta != "" {
		request.Header.Set("Anthropic-Beta", beta)
	}
	request.Header.Set("X-Claude-Code-Session-Id", c.GetHeader("X-Claude-Code-Session-Id"))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		c.JSON(502, gin.H{"error": gin.H{"type": "api_error", "message": err.Error()}})
		return
	}
	defer response.Body.Close()
	c.Header("Content-Type", response.Header.Get("Content-Type"))
	c.Status(response.StatusCode)
	if _, err := io.Copy(flushingWriter{c.Writer}, response.Body); err != nil {
		panic(err)
	}
}
