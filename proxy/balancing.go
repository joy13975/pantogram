package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const autoPrefix = "auto-fallback/"

// The usage endpoint returns 429 after about five quick calls, and calls made while
// limited prolong it. Busy subscriptions report their usage on every response, so
// polling only covers idle ones and limits the headers omit.
const quotaCheckInterval = 5 * time.Minute
const quotaRateLimited = "quota endpoint HTTP 429"

type autoModel struct {
	Metadata      *cliproxy.ModelInfo `json:"subscription-metadata,omitempty"`
	Subscriptions []string            `json:"subscriptions"`
	Fallback      string              `json:"fallback,omitempty"`
}

func (m autoModel) targets() []string {
	if m.Fallback == "" {
		return slices.Clone(m.Subscriptions)
	}
	return append(slices.Clone(m.Subscriptions), m.Fallback)
}

type balancePolicy struct {
	DailyBudgets map[string]dailyBudget `json:"daily-budgets"`
	ManualOnly   []string               `json:"manual-only-prefixes,omitempty"`
	Prefixes     map[string]float64     `json:"threshold-used-percent"`
	Models       map[string]autoModel   `json:"models"`
}

type quotaSnapshot struct {
	Failures  int                  `json:"consecutive_failures,omitempty"`
	Updated   time.Time            `json:"quota_updated_at,omitzero"`
	Checked   time.Time            `json:"checked_at"`
	Windows   map[string]float64   `json:"used_percent,omitempty"`
	Error     string               `json:"error,omitempty"`
	Resets    map[string]time.Time `json:"resets_at,omitempty"`
	NextCheck time.Time            `json:"next_check"`
}
type sessionBinding struct {
	Target    string    `json:"target_model,omitempty"`
	Models    []string  `json:"active_models,omitempty"`
	Owner     string    `json:"owner"`
	Prefix    string    `json:"prefix,omitempty"`
	Preferred string    `json:"preferred,omitempty"`
	Model     string    `json:"model,omitempty"`
	Automatic bool      `json:"automatic"`
	Seen      time.Time `json:"last_seen"`
}
type balanceState struct {
	ClientBlocked map[string]map[string]time.Time `json:"client_rejections,omitempty"`
	Blocked       map[string]time.Time            `json:"quota_rejections,omitempty"`
	Next          int                             `json:"next"`
	Sessions      map[string]sessionBinding       `json:"sessions"`
	Quotas        map[string]quotaSnapshot        `json:"quotas"`
}
type quotaBalancer struct {
	modelEvents chan struct{}
	policy      balancePolicy
	statePath   string
	mutex       sync.Mutex
	poll        sync.Mutex
	snapshots   map[string]quotaSnapshot
	blocked     map[string]time.Time
	manager     *auth.Manager
	context     context.Context
	execute     func(string, []byte, *requestAttempt) attemptResult
}

func loadBalancer(path string) (*quotaBalancer, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var policy balancePolicy
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&policy); err != nil {
		return nil, err
	}
	if (len(policy.Models) == 0) != (len(policy.Prefixes) == 0) {
		return nil, fmt.Errorf("auto-fallback requires models and subscription thresholds")
	}
	for prefix, threshold := range policy.Prefixes {
		if slices.Contains(policy.ManualOnly, prefix) {
			return nil, fmt.Errorf("manual-only channel cannot have an automatic threshold: %s", prefix)
		}
		if prefix == "" || threshold <= 0 || threshold > 100 {
			return nil, fmt.Errorf("invalid quota threshold for %q", prefix)
		}
	}
	for name, model := range policy.Models {
		for _, id := range model.targets() {
			if slices.Contains(policy.ManualOnly, prefixOfModel(id)) {
				return nil, fmt.Errorf("manual-only channel cannot enter automatic routing: %s", id)
			}
		}
		if model.Fallback != "" && !isRequestyModel(model.Fallback) {
			return nil, fmt.Errorf("automatic fallback must use Requesty: %s", model.Fallback)
		}
		if name == "" || (len(model.Subscriptions) == 0 && model.Fallback == "") {
			return nil, fmt.Errorf("invalid auto-fallback model %q", name)
		}
		prefixes := map[string]bool{}
		for _, id := range model.Subscriptions {
			prefix, _, _ := strings.Cut(id, "/")
			if _, ok := policy.Prefixes[prefix]; !ok || prefixes[prefix] {
				return nil, fmt.Errorf("missing threshold or duplicate subscription prefix: %s", id)
			}
			prefixes[prefix] = true
		}
	}
	for prefix, budget := range policy.DailyBudgets {
		if err = budget.validate(); err != nil {
			return nil, fmt.Errorf("daily budget for %s: %w", prefix, err)
		}
		if !slices.Contains(policy.ManualOnly, prefix) {
			return nil, fmt.Errorf("budgeted channel must be manual-only: %s", prefix)
		}
	}
	q := &quotaBalancer{modelEvents: make(chan struct{}, 1), policy: policy, statePath: filepath.Join(filepath.Dir(path), "balancing.state.json"), snapshots: map[string]quotaSnapshot{}, blocked: map[string]time.Time{}, context: context.Background()}
	state, err := q.readState()
	if err != nil {
		return nil, err
	}
	if state.Quotas != nil {
		q.snapshots = state.Quotas
	}
	if state.Blocked != nil {
		q.blocked = state.Blocked
	}
	return q, nil
}

func (q *quotaBalancer) registerModels() error {
	if len(q.policy.Models) == 0 {
		return nil
	}
	registry := cliproxy.GlobalModelRegistry()
	byID := map[string]*cliproxy.ModelInfo{}
	disabled := map[string]bool{}
	for _, entry := range q.manager.List() {
		if entry.Disabled || entry.Status == auth.StatusDisabled {
			disabled[entry.Prefix] = true
		}
		for _, info := range registry.GetModelsForClient(entry.ID) {
			byID[info.ID] = info
		}
	}
	var aliases []*cliproxy.ModelInfo
	for name, model := range q.policy.Models {
		var alias *cliproxy.ModelInfo
		size := 0
		for _, id := range model.targets() {
			info := byID[id]
			if info == nil {
				if disabled[prefixOfModel(id)] {
					continue
				}
				return fmt.Errorf("auto-fallback target is absent from the proxy catalog: %s", id)
			}
			window := info.MaxContextLength
			if window == 0 {
				window = info.ContextLength
			}
			if window == 0 {
				window = info.InputTokenLimit
			}
			if window < minimumContext {
				return fmt.Errorf("auto-fallback target %s has context %d below %d", id, window, minimumContext)
			}
			if alias == nil {
				copy := *info
				alias = &copy
				size = window
			}
			if window < size {
				size = window
			}
		}
		if alias == nil {
			return fmt.Errorf("no registered metadata for auto-fallback/%s", name)
		}
		alias.ID = autoPrefix + name
		alias.DisplayName = alias.ID
		alias.Name = alias.ID
		alias.ContextLength = size
		alias.InputTokenLimit = size
		alias.MaxContextLength = size
		aliases = append(aliases, alias)
	}
	registry.RegisterClient("pantogram-auto-fallback", "claude", aliases)
	return nil
}

// observeResponses adopts the usage that upstream responses reported since the last
// check. A quota rejection still needs a successful check to clear.
func (q *quotaBalancer) observeResponses() error {
	changed := false
	for _, entry := range q.manager.List() {
		snapshot := q.snapshots[entry.Prefix]
		if _, monitored := q.policy.Prefixes[entry.Prefix]; !monitored || !entry.Quota.ObservedAt.After(snapshot.Updated) {
			continue
		}
		used, resets := parseQuotaHeaders(entry.Provider, entry.Quota.Signals)
		if len(used) == 0 {
			continue
		}
		windows := map[string]float64{}
		maps.Copy(windows, snapshot.Windows)
		maps.Copy(windows, used)
		merged := map[string]time.Time{}
		maps.Copy(merged, snapshot.Resets)
		maps.Copy(merged, resets)
		changed = changed || snapshot.Error != "" || !maps.Equal(windows, snapshot.Windows)
		if snapshot.Error != "" {
			snapshot.Error, snapshot.Failures = "", 0
			if _, rejected := q.blocked[entry.Prefix]; !rejected {
				snapshot.NextCheck = snapshot.Checked.Add(quotaCheckInterval)
			}
		}
		snapshot.Windows, snapshot.Resets, snapshot.Updated = windows, merged, entry.Quota.ObservedAt
		q.snapshots[entry.Prefix] = snapshot
	}
	if !changed {
		return nil
	}
	state, err := q.readState()
	if err != nil {
		return err
	}
	return q.persist(state)
}

// Quota endpoints are shared per subscription; requests never wait for a poll.
func (q *quotaBalancer) schedule() {
	if q.manager == nil {
		return
	}
	q.mutex.Lock()
	if err := q.observeResponses(); err != nil {
		log.Printf("pantogram: persist observed quota: %v", err)
	}
	needed := []string{}
	for prefix := range q.policy.Prefixes {
		snapshot := q.snapshots[prefix]
		if snapshot.Checked.IsZero() || time.Now().After(snapshot.NextCheck) {
			needed = append(needed, prefix)
		}
	}
	q.mutex.Unlock()
	if len(needed) == 0 || !q.poll.TryLock() {
		return
	}
	go func() {
		defer q.poll.Unlock()
		for _, prefix := range needed {
			var credential *auth.Auth
			for _, entry := range q.manager.List() {
				if entry.Prefix == prefix && !entry.Disabled && entry.Status != auth.StatusDisabled && (entry.Provider == "claude" || entry.Provider == "codex") {
					if credential != nil {
						credential = nil
						break
					}
					credential = entry
				}
			}
			q.mutex.Lock()
			rejection := q.blocked[prefix]
			q.mutex.Unlock()
			snapshot := quotaSnapshot{Checked: time.Now()}
			if credential == nil {
				snapshot.Error = "expected exactly one enabled subscription credential"
			} else {
				snapshot.Windows, snapshot.Resets, snapshot.Error = q.fetch(q.context, credential)
			}
			if q.context.Err() != nil {
				return
			}
			if snapshot.Error != "" {
				log.Printf("pantogram: quota %s: %s", prefix, snapshot.Error)
			}
			q.mutex.Lock()
			previous := q.snapshots[prefix]
			if snapshot.Error != "" {
				snapshot.Windows = previous.Windows
				snapshot.Resets = previous.Resets
				snapshot.Updated = previous.Updated
				snapshot.Failures = previous.Failures + 1
			} else {
				snapshot.Updated = time.Now()
			}
			used := 0.0
			for _, value := range snapshot.Windows {
				used = max(used, value)
			}
			snapshot.NextCheck = time.Now().Add(quotaCheckInterval)
			_, rejected := q.blocked[prefix]
			if snapshot.Error != "" || used >= q.policy.Prefixes[prefix] || rejected {
				snapshot.NextCheck = time.Now().Add(10 * time.Minute)
				for key, reset := range snapshot.Resets {
					if snapshot.Windows[key] >= q.policy.Prefixes[prefix] {
						at := reset.Add(time.Minute)
						if at.After(time.Now()) && at.Before(snapshot.NextCheck) {
							snapshot.NextCheck = at
						}
					}
				}
			}
			if snapshot.Error == "" && q.blocked[prefix] == rejection {
				delete(q.blocked, prefix)
			} else if snapshot.Error != "" {
				retry := min(10*time.Minute, 30*time.Second*time.Duration(1<<min(snapshot.Failures-1, 5)))
				if snapshot.Error == quotaRateLimited {
					retry = max(retry, quotaCheckInterval)
				}
				snapshot.NextCheck = time.Now().Add(retry)
			}
			q.snapshots[prefix] = snapshot
			state, err := q.readState()
			if err == nil {
				err = q.persist(state)
			}
			q.mutex.Unlock()
			if err != nil {
				log.Printf("pantogram: persist quota state: %v", err)
			}
		}
	}()
}

func (q *quotaBalancer) fetch(ctx context.Context, credential *auth.Auth) (map[string]float64, map[string]time.Time, string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := "https://api.anthropic.com/api/oauth/usage"
	if credential.Provider == "codex" {
		endpoint = "https://chatgpt.com/backend-api/wham/usage"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, nil, err.Error()
	}
	req.Header.Set("Accept", "application/json")
	if credential.Provider == "codex" {
		account, _ := credential.Metadata["account_id"].(string)
		if account == "" {
			return nil, nil, "OpenAI subscription account_id is missing"
		}
		req.Header.Set("Chatgpt-Account-Id", account)
		req.Header.Set("User-Agent", "codex-tui")
	} else {
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}
	response, err := q.manager.HttpRequest(ctx, credential, req)
	if err != nil {
		return nil, nil, "quota request failed: " + err.Error()
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, nil, fmt.Sprintf("quota endpoint HTTP %d", response.StatusCode)
	}
	var raw map[string]json.RawMessage
	if err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&raw); err != nil {
		return nil, nil, "invalid quota response"
	}
	var windows map[string]float64
	var resets map[string]time.Time
	if credential.Provider == "codex" {
		windows, resets, err = parseCodexQuota(raw)
	} else {
		windows, resets, err = parseQuota(raw)
	}
	if err != nil {
		return nil, nil, err.Error()
	}
	return windows, resets, ""
}

func codexWindow(seconds int64) string {
	switch seconds {
	case 18000:
		return "five_hour"
	case 604800:
		return "seven_day"
	}
	return fmt.Sprintf("%gh", float64(seconds)/3600)
}

// parseQuotaHeaders reads the account windows a subscription response reports.
func parseQuotaHeaders(provider string, signals map[string]string) (map[string]float64, map[string]time.Time) {
	windows := map[string]float64{}
	resets := map[string]time.Time{}
	record := func(window, used, reset string, scale float64) {
		value, err := strconv.ParseFloat(used, 64)
		if err != nil || !(value >= 0) {
			return
		}
		windows[window] = math.Round(min(value*scale, 100)*100) / 100
		if at, err := strconv.ParseInt(reset, 10, 64); err == nil {
			resets[window] = time.Unix(at, 0)
		}
	}
	if provider == "codex" {
		for _, name := range []string{"X-Codex-Primary-", "X-Codex-Secondary-"} {
			if minutes, err := strconv.ParseInt(signals[name+"Window-Minutes"], 10, 64); err == nil && minutes > 0 {
				record(codexWindow(minutes*60), signals[name+"Used-Percent"], signals[name+"Reset-At"], 1)
			}
		}
		return windows, resets
	}
	for label, window := range map[string]string{"5h": "five_hour", "7d": "seven_day"} {
		name := "Anthropic-Ratelimit-Unified-" + label + "-"
		record(window, signals[name+"Utilization"], signals[name+"Reset"], 100)
	}
	return windows, resets
}

func parseCodexQuota(raw map[string]json.RawMessage) (map[string]float64, map[string]time.Time, error) {
	var limits map[string]json.RawMessage
	if err := json.Unmarshal(raw["rate_limit"], &limits); err != nil {
		return nil, nil, fmt.Errorf("invalid OpenAI quota response: %w", err)
	}
	windows := map[string]float64{}
	resets := map[string]time.Time{}
	for _, name := range []string{"primary_window", "secondary_window"} {
		value := limits[name]
		if len(value) == 0 || string(value) == "null" {
			continue
		}
		var window struct {
			Used  *float64 `json:"used_percent"`
			Reset *int64   `json:"reset_at"`
			Span  int64    `json:"limit_window_seconds"`
		}
		if err := json.Unmarshal(value, &window); err != nil {
			return nil, nil, fmt.Errorf("invalid OpenAI quota window %s: %w", name, err)
		}
		if window.Used == nil || *window.Used < 0 || *window.Used > 100 || window.Span <= 0 {
			return nil, nil, fmt.Errorf("invalid OpenAI quota window %s", name)
		}
		label := codexWindow(window.Span)
		windows[label] = *window.Used
		if window.Reset != nil {
			resets[label] = time.Unix(*window.Reset, 0)
		}
	}
	if len(windows) == 0 {
		return nil, nil, fmt.Errorf("OpenAI quota response has no quota windows")
	}
	return windows, resets, nil
}

func parseQuota(raw map[string]json.RawMessage) (map[string]float64, map[string]time.Time, error) {
	windows := map[string]float64{}
	resets := map[string]time.Time{}
	for _, key := range []string{"five_hour", "seven_day", "seven_day_oauth_apps", "seven_day_opus", "seven_day_sonnet", "seven_day_haiku", "seven_day_fable"} {
		value, ok := raw[key]
		if !ok || string(value) == "null" {
			continue
		}
		var window struct {
			Utilization *float64   `json:"utilization"`
			Reset       *time.Time `json:"resets_at"`
		}
		if err := json.Unmarshal(value, &window); err != nil {
			return nil, nil, fmt.Errorf("invalid quota window %s", key)
		}
		if window.Utilization == nil {
			continue
		}
		if *window.Utilization < 0 || *window.Utilization > 100 {
			return nil, nil, fmt.Errorf("invalid utilization in %s", key)
		}
		windows[key] = *window.Utilization
		if window.Reset != nil {
			resets[key] = *window.Reset
		}
	}
	if _, ok := windows["five_hour"]; !ok && string(raw["five_hour"]) != "null" {
		return nil, nil, fmt.Errorf("quota response has no five_hour utilization")
	}
	if _, ok := windows["seven_day"]; !ok {
		return nil, nil, fmt.Errorf("quota response has no seven_day utilization")
	}
	return windows, resets, nil
}

func (q *quotaBalancer) healthy(model string) (bool, string) {
	prefix, _, _ := strings.Cut(model, "/")
	threshold, monitored := q.policy.Prefixes[prefix]
	if !monitored {
		return true, ""
	}
	if q.manager != nil {
		enabled := false
		for _, entry := range q.manager.List() {
			if entry.Prefix == prefix && (entry.Provider == "claude" || entry.Provider == "codex") && !entry.Disabled && entry.Status != auth.StatusDisabled {
				_, native, _ := strings.Cut(model, "/")
				registry := cliproxy.GlobalModelRegistry()
				if !registry.ClientSupportsModel(entry.ID, model) && !registry.ClientSupportsModel(entry.ID, native) {
					return false, "subscription model catalog not ready"
				}
				enabled = true
				selector := &auth.FillFirstSelector{}
				for _, key := range []string{model, native} {
					if _, err := selector.Pick(q.context, entry.Provider, key, executor.Options{}, []*auth.Auth{entry}); err != nil {
						return false, "SDK subscription unavailable: " + err.Error()
					}
				}
				break
			}
		}
		if !enabled {
			return false, "subscription disabled or credential missing"
		}
	}
	snapshot := q.snapshots[prefix]
	if _, rejected := q.blocked[prefix]; rejected {
		return false, "recent upstream quota rejection"
	}
	for _, window := range quotaWindows(model, snapshot.Windows) {
		if used, ok := snapshot.Windows[window]; ok && used >= threshold {
			return false, fmt.Sprintf("%s %.1f%% >= %.1f%%", window, used, threshold)
		}
	}
	if snapshot.Checked.IsZero() {
		return true, "quota check pending"
	}
	if snapshot.Error != "" {
		return true, "quota check failed: " + snapshot.Error
	}
	return true, ""
}

func (q *quotaBalancer) readState() (balanceState, error) {
	state := balanceState{Sessions: map[string]sessionBinding{}}
	data, err := os.ReadFile(q.statePath)
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(data, &state)
	if err == nil && state.Sessions == nil {
		err = fmt.Errorf("invalid session allocation state")
	}
	return state, err
}

func (q *quotaBalancer) route(session, model, parent string, helper bool) (string, error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	state, err := q.readState()
	if err != nil {
		return "", err
	}
	return q.routeWithState(state, session, model, parent, helper, true)
}

func (q *quotaBalancer) routeWithState(state balanceState, session, model, parent string, helper, record bool) (string, error) {
	suffix := ""
	if strings.HasSuffix(model, "[1m]") {
		suffix = "[1m]"
		model = strings.TrimSuffix(model, suffix)
	}
	policy, ok := q.policy.Models[strings.TrimPrefix(model, autoPrefix)]
	if !ok || !strings.HasPrefix(model, autoPrefix) {
		return "", fmt.Errorf("unknown auto-fallback model %s", model)
	}
	owner := session
	if binding, ok := state.Sessions[session]; ok {
		owner = binding.Owner
	} else if binding, ok := state.Sessions[parent]; ok {
		owner = binding.Owner
	}
	binding, exists := state.Sessions[owner]
	if owner != session && exists && !binding.Automatic {
		owner = session
		binding = sessionBinding{Owner: session, Prefix: binding.Prefix, Preferred: binding.Prefix, Model: state.Sessions[session].Model, Automatic: true}
	}
	active := binding.Models
	if !helper && owner == session && binding.Model != model {
		active = nil
	}
	if !slices.Contains(active, model) {
		active = append(slices.Clone(active), model)
	}
	chosen, preferred := q.chooseTarget(state, session, policy, binding.Prefix, binding.Preferred, active)
	if chosen == "" {
		return "", fmt.Errorf("every subscription for %s is ineligible and the model has no API fallback", model)
	}
	prefixOf := prefixOfModel
	current := binding.Prefix
	if !record {
		return chosen + suffix, nil
	}

	if !exists && prefixOf(chosen) != prefixOf(policy.Fallback) {
		preferred = prefixOf(chosen)
	}
	requested := model
	if (helper || owner != session) && binding.Model != "" {
		requested = binding.Model
	}
	if !exists && len(policy.Subscriptions) > 1 {
		state.Next++
		for index, id := range policy.Subscriptions {
			if prefixOf(id) == prefixOf(chosen) {
				state.Next = index + 1
				break
			}
		}
	}
	changed := !exists || current != prefixOf(chosen) || state.Sessions[session].Owner != owner
	target := chosen
	if helper || owner != session {
		if main, ok := q.policy.Models[strings.TrimPrefix(requested, autoPrefix)]; ok {
			if prefixOf(main.Fallback) == prefixOf(chosen) {
				target = main.Fallback
			} else {
				for _, id := range main.Subscriptions {
					if prefixOf(id) == prefixOf(chosen) {
						target = id
						break
					}
				}
			}
		}
	}
	state.Sessions[owner] = sessionBinding{Owner: owner, Target: target, Models: active, Prefix: prefixOf(chosen), Preferred: preferred, Model: requested, Automatic: true, Seen: time.Now()}
	if owner != session {
		state.Sessions[session] = sessionBinding{Owner: owner, Target: chosen, Automatic: true, Seen: time.Now(), Model: model}
	}
	if err := q.persist(state); err != nil {
		return "", err
	}
	if changed {
		log.Printf("pantogram: %s -> %s (session %s)", model, chosen, session)
	}

	return chosen + suffix, nil
}

func (q *quotaBalancer) chooseTarget(state balanceState, session string, policy autoModel, current, preferred string, active []string) (string, string) {
	if len(policy.Subscriptions) == 0 {
		return policy.Fallback, ""
	}
	prefixOf := prefixOfModel
	if !slices.ContainsFunc(policy.Subscriptions, func(id string) bool { return prefixOf(id) == preferred }) {
		preferred = prefixOf(policy.Subscriptions[state.Next%len(policy.Subscriptions)])
	}
	healthy := func(id string) (bool, string) {
		if state.ClientBlocked[sessionClient(session)][prefixOf(id)].After(time.Now()) {
			return false, "recent client access rejection"
		}
		return q.healthy(id)
	}
	eligible := func(id string) bool {
		prefix := prefixOf(id)
		for _, logical := range active {
			role := q.policy.Models[strings.TrimPrefix(logical, autoPrefix)]
			for _, candidate := range role.Subscriptions {
				if prefixOf(candidate) == prefix {
					ok, _ := healthy(candidate)
					if !ok {
						return false
					}
					break
				}
			}
		}
		return true
	}

	chosen := ""
	for _, id := range policy.Subscriptions {
		if prefixOf(id) == preferred {
			if eligible(id) {
				chosen = id
			}
			break
		}
	}

	for _, id := range policy.Subscriptions {
		if chosen == "" && prefixOf(id) == current {
			if eligible(id) {
				chosen = id
			}
			break
		}
	}
	if chosen == "" {
		start := state.Next % len(policy.Subscriptions)
		for index, id := range policy.Subscriptions {
			if prefixOf(id) == current {
				start = (index + 1) % len(policy.Subscriptions)
			}
		}
		for offset := range policy.Subscriptions {
			index := (start + offset) % len(policy.Subscriptions)
			id := policy.Subscriptions[index]
			if eligible(id) {
				chosen = id
				break
			}
		}
		if chosen == "" {
			chosen = policy.Fallback
		}
	}
	return chosen, preferred
}

type sessionSelection struct {
	Model  string `json:"model"`
	Parent string `json:"parent"`
}

// Project the next route without recording a request or changing the round-robin cursor.
func (q *quotaBalancer) previewRoutes(sessions map[string]sessionSelection) (map[string]string, error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	state, err := q.readState()
	if err != nil {
		return nil, err
	}
	targets := make(map[string]string, len(sessions))
	for session, selection := range sessions {
		if selection.Model == "" {
			binding := state.Sessions[session]
			if !binding.Automatic || !state.Sessions[binding.Owner].Automatic {
				continue
			}
			selection.Model = binding.Model
		}
		target, err := q.routeWithState(state, session, selection.Model, selection.Parent, false, false)
		if err != nil {
			return nil, fmt.Errorf("preview %s: %w", session, err)
		}
		targets[session] = target
	}
	return targets, nil
}

func (q *quotaBalancer) reject(model string) error {
	prefix, _, _ := strings.Cut(model, "/")
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.blocked[prefix] = time.Now().Add(10 * time.Minute)
	snapshot := q.snapshots[prefix]
	snapshot.NextCheck = time.Now().Add(10 * time.Minute)
	for _, reset := range snapshot.Resets {
		at := reset.Add(time.Minute)
		if at.After(time.Now()) && at.Before(snapshot.NextCheck) {
			snapshot.NextCheck = at
		}
	}
	q.snapshots[prefix] = snapshot
	state, err := q.readState()
	if err != nil {
		return err
	}
	return q.persist(state)
}

func sessionClient(session string) string {
	if strings.HasPrefix(session, "codex:") {
		return "codex"
	}
	if strings.HasPrefix(session, "opencode:") {
		return "opencode"
	}
	return "claude-code"
}

func (q *quotaBalancer) rejectClient(session, model string) error {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	state, err := q.readState()
	if err != nil {
		return err
	}
	client := sessionClient(session)
	if state.ClientBlocked == nil {
		state.ClientBlocked = map[string]map[string]time.Time{}
	}
	if state.ClientBlocked[client] == nil {
		state.ClientBlocked[client] = map[string]time.Time{}
	}
	state.ClientBlocked[client][prefixOfModel(model)] = time.Now().Add(10 * time.Minute)
	return q.persist(state)
}

func (q *quotaBalancer) persist(state balanceState) error {
	state.Quotas = q.snapshots
	state.Blocked = q.blocked
	if err := os.MkdirAll(filepath.Dir(q.statePath), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err = os.WriteFile(q.statePath+".new", data, 0600); err != nil {
		return err
	}
	return os.Rename(q.statePath+".new", q.statePath)
}

func (q *quotaBalancer) recordPinned(session, model string) error {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	state, err := q.readState()
	if err != nil {
		return err
	}
	prefix, _, _ := strings.Cut(model, "/")
	state.Sessions[session] = sessionBinding{Owner: session, Target: model, Prefix: prefix, Model: model, Seen: time.Now()}
	return q.persist(state)
}

func (q *quotaBalancer) run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	contextTicker := time.NewTicker(15 * time.Second)
	defer contextTicker.Stop()
	ready := false
	publish := func() {
		q.syncSubscriptionModels()
		if err := q.registerModels(); err != nil {
			log.Printf("pantogram: automatic catalog pending: %v", err)
			return
		}
		ready = true
		q.schedule()
	}
	publish()
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.modelEvents:
			publish()
		case <-contextTicker.C:
			q.syncSubscriptionModels()
		case <-ticker.C:
			if ready {
				q.schedule()
			}
		}
	}
}

func (q *quotaBalancer) afterStart(_ *cliproxy.Service) { go q.run(q.context) }
func (q *quotaBalancer) OnModelsRegistered(_ context.Context, _ string, client string, _ []*cliproxy.ModelInfo) {
	q.catalogChanged(client)
}
func (q *quotaBalancer) OnModelsUnregistered(_ context.Context, _ string, client string) {
	q.catalogChanged(client)
}
func (q *quotaBalancer) catalogChanged(client string) {
	if client == "pantogram-auto-fallback" {
		return
	}
	select {
	case q.modelEvents <- struct{}{}:
	default:
	}
}

func prefixOfModel(model string) string { prefix, _, _ := strings.Cut(model, "/"); return prefix }

func quotaWindows(model string, windows map[string]float64) []string {
	_, native, _ := strings.Cut(model, "/")
	if !strings.HasPrefix(native, "claude-") {
		var keys []string
		for key := range windows {
			keys = append(keys, key)
		}
		return keys
	}
	family, _, _ := strings.Cut(strings.TrimPrefix(native, "claude-"), "-")
	return []string{"five_hour", "seven_day", "seven_day_oauth_apps", "seven_day_" + family}
}
