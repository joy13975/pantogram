package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// tokenRates are USD per million tokens.
type tokenRates struct {
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	CacheWrite5m float64 `json:"cache-write-5m"`
	CacheWrite1h float64 `json:"cache-write-1h"`
	CacheRead    float64 `json:"cache-read"`
}

type dailyBudget struct {
	LimitUSD float64               `json:"limit-usd"`
	Timezone string                `json:"timezone"`
	Rates    map[string]tokenRates `json:"usd-per-million-tokens"`
}

func (b dailyBudget) validate() error {
	if b.LimitUSD <= 0 || len(b.Rates) == 0 || b.Timezone == "" {
		return fmt.Errorf("limit, timezone and model rates are required")
	}
	for model, r := range b.Rates {
		if min(r.Input, r.Output, r.CacheWrite5m, r.CacheWrite1h, r.CacheRead) <= 0 {
			return fmt.Errorf("incomplete rates for %s", model)
		}
	}
	_, err := time.LoadLocation(b.Timezone)
	return err
}

type daySpend struct {
	Day string  `json:"day"`
	USD float64 `json:"usd"`
}

// spendGuard caps what budgeted channels cost per day. It sits on the upstream
// transport so every client protocol is counted. A request reserves its worst
// case before it is sent and is corrected to the reported usage afterwards.
type spendGuard struct {
	budgets map[string]dailyBudget
	path    string
	mutex   sync.Mutex
}

// RoundTripperFor returns nil for unbudgeted credentials, which keeps the SDK's own transport.
func (g *spendGuard) RoundTripperFor(entry *auth.Auth) http.RoundTripper {
	if entry == nil {
		return nil
	}
	if budget, ok := g.budgets[entry.Prefix]; ok {
		return &budgetTransport{guard: g, channel: entry.Prefix, budget: budget}
	}
	return nil
}

// add moves today's total by delta, refusing an increase that would pass the limit.
func (g *spendGuard) add(channel string, budget dailyBudget, delta float64, admit bool) error {
	g.mutex.Lock()
	defer g.mutex.Unlock()
	zone, err := time.LoadLocation(budget.Timezone)
	if err != nil {
		return err
	}
	state := map[string]daySpend{}
	data, err := os.ReadFile(g.path)
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("spend state %s: %w", g.path, err)
	}
	today := time.Now().In(zone).Format(time.DateOnly)
	spent := state[channel]
	if spent.Day != today {
		// A request that crossed midnight left its reservation in yesterday's total.
		spent = daySpend{Day: today}
		delta = max(delta, 0)
	}
	if admit && spent.USD+delta > budget.LimitUSD {
		return &budgetExceeded{fmt.Sprintf("%s daily limit $%.2f: $%.2f used, this request may cost up to $%.2f; resets at 00:00 %s", channel, budget.LimitUSD, spent.USD, delta, budget.Timezone)}
	}
	spent.USD += delta
	state[channel] = spent
	if data, err = json.Marshal(state); err != nil {
		return err
	}
	if err = os.WriteFile(g.path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(g.path+".new", g.path)
}

type budgetExceeded struct{ message string }

func (e *budgetExceeded) Error() string { return e.message }

type budgetTransport struct {
	guard   *spendGuard
	channel string
	budget  dailyBudget
}

func refuse(req *http.Request, message string) *http.Response {
	body, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": message}})
	return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}
}

func (t *budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	// Bedrock rejects the JSON user_id that Claude Code sends as request metadata.
	if body, err = sjson.DeleteBytes(body, "metadata"); err != nil {
		return nil, err
	}
	model := gjson.GetBytes(body, "model").String()
	rates, priced := t.budget.Rates[model]
	allowance := gjson.GetBytes(body, "max_tokens").Int()
	if !strings.HasSuffix(req.URL.Path, "/v1/messages") || !priced || allowance <= 0 {
		return refuse(req, fmt.Sprintf("%s cannot price this request (%s, model %q)", t.channel, req.URL.Path, model)), nil
	}
	// A token is at least one byte, so the body length bounds the input tokens.
	write := rates.CacheWrite5m
	if bytes.Contains(body, []byte(`"ttl":"1h"`)) {
		write = rates.CacheWrite1h
	}
	reserved := (float64(len(body))*write + float64(allowance)*rates.Output) / 1e6
	if err = t.guard.add(t.channel, t.budget, reserved, true); err != nil {
		var exceeded *budgetExceeded
		if errors.As(err, &exceeded) {
			return refuse(req, exceeded.message), nil
		}
		return nil, err
	}
	settle := func(cost float64) {
		if err := t.guard.add(t.channel, t.budget, cost-reserved, false); err != nil {
			log.Printf("pantogram: %s keeps its $%.4f reservation: %v", t.channel, reserved, err)
		}
	}
	req = req.Clone(req.Context())
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = nil
	// Usage is read from the response bytes.
	req.Header.Set("Accept-Encoding", "identity")
	response, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		if req.Context().Err() == nil {
			settle(0)
		}
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		settle(0)
		return response, nil
	}
	response.Body = &meteredBody{ReadCloser: response.Body, rates: rates, reserved: reserved, allowance: allowance, settle: settle,
		stream: strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream")}
	return response, nil
}

// meteredBody reads the usage out of a Messages response as it passes through.
type meteredBody struct {
	io.ReadCloser
	rates     tokenRates
	reserved  float64
	allowance int64
	settle    func(float64)
	stream    bool
	pending   []byte
	usage     map[string]int64
	final     bool
	once      sync.Once
}

func (m *meteredBody) Read(data []byte) (int, error) {
	n, err := m.ReadCloser.Read(data)
	m.pending = append(m.pending, data[:n]...)
	for m.stream {
		line, rest, found := bytes.Cut(m.pending, []byte("\n"))
		if !found {
			break
		}
		if event, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			switch gjson.GetBytes(event, "type").String() {
			case "message_start":
				m.record(gjson.GetBytes(event, "message.usage"))
			case "message_delta":
				m.record(gjson.GetBytes(event, "usage"))
				m.final = true
			}
		}
		m.pending = rest
	}
	return n, err
}

func (m *meteredBody) record(usage gjson.Result) {
	if m.usage == nil {
		m.usage = map[string]int64{}
	}
	for _, key := range []string{"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "cache_creation.ephemeral_1h_input_tokens"} {
		if value := usage.Get(key); value.Exists() {
			m.usage[key] = value.Int()
		}
	}
}

func (m *meteredBody) cost() float64 {
	if !m.stream && gjson.ValidBytes(m.pending) {
		if usage := gjson.GetBytes(m.pending, "usage"); usage.Exists() {
			m.record(usage)
			m.final = true
		}
	}
	if m.usage == nil {
		return m.reserved
	}
	output := m.usage["output_tokens"]
	if !m.final {
		output = m.allowance
	}
	long := m.usage["cache_creation.ephemeral_1h_input_tokens"]
	return (float64(m.usage["input_tokens"])*m.rates.Input +
		float64(m.usage["cache_creation_input_tokens"]-long)*m.rates.CacheWrite5m +
		float64(long)*m.rates.CacheWrite1h +
		float64(m.usage["cache_read_input_tokens"])*m.rates.CacheRead +
		float64(output)*m.rates.Output) / 1e6
}

func (m *meteredBody) Close() error {
	m.once.Do(func() { m.settle(m.cost()) })
	return m.ReadCloser.Close()
}
