package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
)

const defaultMockText = "Mock response from parallax7."

func init() {
	register(Spec{
		Name:            "mock",
		Summary:         "Intercept requests and return deterministic fixtures, 429/500 errors, or fake SSE streams without spending tokens.",
		DefaultPriority: 0,
		Params: []ParamSpec{
			{Name: "text", Type: ParamString, Default: defaultMockText, Description: "Simulated text response."},
			{Name: "status", Type: ParamInt, Default: 200, Description: "HTTP status code to return (e.g. 200, 429, 500)."},
			{Name: "stream", Type: ParamString, Default: "auto", Description: "Streaming mode: 'auto', 'true', or 'false'."},
			{Name: "chunk_size", Type: ParamInt, Default: 16, Description: "Characters per SSE delta event when streaming."},
			{Name: "delay_ms", Type: ParamInt, Default: 0, Description: "Simulated latency in milliseconds before responding."},
			{Name: "sequence", Type: ParamStrings, Default: []string{}, Description: "Deterministic sequence of HTTP status codes (e.g. 429,429,200)."},
			{Name: "error_rate", Type: ParamFloat, Default: 0.0, Description: "Deterministic error probability (0.0-1.0) using seed."},
			{Name: "error_status", Type: ParamInt, Default: 500, Description: "HTTP status used when error_rate triggers (default 500)."},
			{Name: "seed", Type: ParamInt, Default: 1, Description: "Deterministic seed for error_rate."},
			{Name: "retry_after", Type: ParamString, Default: "", Description: "Optional Retry-After header value on 429/503 responses."},
			{Name: "fixtures", Type: ParamString, Default: "", Description: "Path to a JSON file containing deterministic fixture rules."},
			{Name: "passthrough_unmatched", Type: ParamBool, Default: false, Description: "Forward unmatched requests upstream when fixtures are configured."},
		},
		build: buildMock,
	})
}

type fixtureFile struct {
	Fixtures []fixtureRule `json:"fixtures"`
}

type fixtureRule struct {
	Name     string          `json:"name"`
	Match    fixtureMatch    `json:"match"`
	Response fixtureResponse `json:"response"`

	promptRe *regexp.Regexp
}

type fixtureMatch struct {
	Route          string `json:"route"`
	Path           string `json:"path"`
	Model          string `json:"model"`
	PromptContains string `json:"prompt_contains"`
	PromptRegex    string `json:"prompt_regex"`
	Turn           int    `json:"turn"` // 1-based request count
}

type fixtureResponse struct {
	Status    int               `json:"status"`
	DelayMs   int               `json:"delay_ms"`
	Stream    *bool             `json:"stream"`
	Headers   map[string]string `json:"headers"`
	Text      string            `json:"text"`
	Chunks    []string          `json:"chunks"`
	Body      json.RawMessage   `json:"body"`
	SSEEvents []fixtureSSEEvent `json:"sse_events"`
}

type fixtureSSEEvent struct {
	Event string `json:"event"`
	ID    string `json:"id"`
	Data  string `json:"data"`
}

type mockExtension struct {
	id                   string
	text                 string
	status               int
	streamMode           string
	chunkSize            int
	delay                time.Duration
	sequence             []int
	errorRate            float64
	errorStatus          int
	retryAfter           string
	fixtures             []fixtureRule
	passthroughUnmatched bool
	logf                 func(string, ...any)

	mu   sync.Mutex
	turn int
	rng  *rand.Rand
}

func buildMock(id string, params map[string]any, opts Options) (*extension.Extension, func() error, error) {
	status := paramInt(params, "status", http.StatusOK)
	if !validMockStatus(status) {
		return nil, nil, fmt.Errorf("status must be 2xx, 4xx, or 5xx, got %d", status)
	}
	streamMode := strings.ToLower(strings.TrimSpace(paramString(params, "stream", "auto")))
	if streamMode != "auto" && streamMode != "true" && streamMode != "false" {
		return nil, nil, fmt.Errorf("stream must be 'auto', 'true', or 'false', got %q", streamMode)
	}
	chunkSize := paramInt(params, "chunk_size", 16)
	if chunkSize <= 0 {
		return nil, nil, fmt.Errorf("chunk_size must be positive")
	}
	delayMs := paramInt(params, "delay_ms", 0)
	if delayMs < 0 {
		return nil, nil, fmt.Errorf("delay_ms must not be negative")
	}
	errRate := paramFloat(params, "error_rate", 0)
	if errRate < 0 || errRate > 1 {
		return nil, nil, fmt.Errorf("error_rate must be between 0 and 1")
	}
	errStatus := paramInt(params, "error_status", http.StatusInternalServerError)
	if errStatus < 400 || errStatus > 599 {
		return nil, nil, fmt.Errorf("error_status must be between 400 and 599")
	}
	seed := paramInt(params, "seed", 1)

	var seq []int
	for _, item := range paramStrings(params, "sequence") {
		code, err := strconv.Atoi(strings.TrimSpace(item))
		if err != nil || !validMockStatus(code) {
			return nil, nil, fmt.Errorf("invalid status %q in sequence", item)
		}
		seq = append(seq, code)
	}

	var fixtures []fixtureRule
	maxDelay := time.Duration(delayMs) * time.Millisecond
	if fixPath := paramString(params, "fixtures", ""); fixPath != "" {
		if !filepath.IsAbs(fixPath) && opts.BaseDir != "" {
			fixPath = filepath.Join(opts.BaseDir, fixPath)
		}
		loaded, err := loadFixtures(fixPath)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range loaded {
			if d := time.Duration(f.Response.DelayMs) * time.Millisecond; d > maxDelay {
				maxDelay = d
			}
		}
		fixtures = loaded
	}

	m := &mockExtension{
		id:                   id,
		text:                 paramString(params, "text", defaultMockText),
		status:               status,
		streamMode:           streamMode,
		chunkSize:            chunkSize,
		delay:                time.Duration(delayMs) * time.Millisecond,
		sequence:             seq,
		errorRate:            errRate,
		errorStatus:          errStatus,
		retryAfter:           paramString(params, "retry_after", ""),
		fixtures:             fixtures,
		passthroughUnmatched: paramBool(params, "passthrough_unmatched", false),
		logf:                 opts.Logf,
		rng:                  rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15)),
	}

	timeout := 5 * time.Second
	if maxDelay+5*time.Second > timeout {
		timeout = maxDelay + 5*time.Second
	}

	ext := &extension.Extension{
		Timeout: timeout,
		Hooks:   map[extension.Hook]bool{extension.OnRequestBody: true},
		Permissions: map[extension.Permission]bool{
			extension.RequestBodyRead: true,
			extension.Respond:         true,
			extension.RespondSuccess:  true,
		},
		Runner: extension.RunnerFunc(m.run),
	}
	return ext, nil, nil
}

func validMockStatus(code int) bool {
	return (code >= 200 && code <= 299) || (code >= 400 && code <= 599)
}

func loadFixtures(path string) ([]fixtureRule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read fixtures: %w", err)
	}
	var ff fixtureFile
	if err := json.Unmarshal(data, &ff); err != nil {
		return nil, fmt.Errorf("parse fixtures: %w", err)
	}
	for i := range ff.Fixtures {
		f := &ff.Fixtures[i]
		if f.Match.PromptRegex != "" {
			re, err := regexp.Compile(f.Match.PromptRegex)
			if err != nil {
				return nil, fmt.Errorf("fixture %d (%s): invalid prompt_regex: %w", i, f.Name, err)
			}
			f.promptRe = re
		}
		if f.Response.Status != 0 && !validMockStatus(f.Response.Status) {
			return nil, fmt.Errorf("fixture %d (%s): invalid status %d", i, f.Name, f.Response.Status)
		}
	}
	return ff.Fixtures, nil
}

func (m *mockExtension) run(ctx context.Context, hook extension.Hook, in *extension.Input) (*extension.Result, error) {
	if hook != extension.OnRequestBody || in.Request == nil {
		return nil, nil
	}
	var raw []byte
	if in.Request.Body != nil {
		var err error
		raw, err = in.Request.Body.Bytes()
		if err != nil {
			return nil, err
		}
	}
	body, _ := decodeJSONMap(raw)
	proto := detectProtocol(in.Route, in.Request.Path, body)
	model := extractModel(body, in.Request.Path)
	if model == "" {
		model = "mock-model"
	}
	prompt := extractPromptText(proto, body)

	m.mu.Lock()
	m.turn++
	turn := m.turn
	seqStatus := 0
	if len(m.sequence) > 0 {
		seqStatus = m.sequence[(turn-1)%len(m.sequence)]
	}
	injectErr := m.errorRate > 0 && m.rng.Float64() < m.errorRate
	m.mu.Unlock()

	// Check fixtures first.
	if len(m.fixtures) > 0 {
		for _, f := range m.fixtures {
			if f.matches(in.Route, in.Request.Path, model, prompt, turn) {
				if err := waitDelay(ctx, time.Duration(f.Response.DelayMs)*time.Millisecond); err != nil {
					return nil, err
				}
				return m.buildFixtureResult(proto, model, prompt, in.Request.Path, body, f, turn), nil
			}
		}
		if m.passthroughUnmatched {
			return nil, nil
		}
	}

	if err := waitDelay(ctx, m.delay); err != nil {
		return nil, err
	}

	status := m.status
	if seqStatus != 0 {
		status = seqStatus
	} else if injectErr {
		status = m.errorStatus
	}

	if m.logf != nil {
		m.logf("extension %q: route=%s turn=%d status=%d", m.id, in.Route, turn, status)
	}

	headers := http.Header{"X-Parallax-Mock": {"true"}}
	if status >= 400 {
		return m.errorResult(proto, status, headers), nil
	}

	wantStream := m.wantStream(proto, in.Request.Path, body, nil)
	detID := deterministicID(in.Route, model, prompt, turn)
	chunks := splitChunks(m.text, m.chunkSize)
	return m.successResult(proto, status, detID, model, m.text, chunks, wantStream, headers), nil
}

func (f fixtureRule) matches(route, path, model, prompt string, turn int) bool {
	if f.Match.Route != "" && f.Match.Route != route {
		return false
	}
	if f.Match.Path != "" && f.Match.Path != path {
		return false
	}
	if f.Match.Model != "" && f.Match.Model != model {
		return false
	}
	if f.Match.Turn > 0 && f.Match.Turn != turn {
		return false
	}
	if f.Match.PromptContains != "" && !strings.Contains(prompt, f.Match.PromptContains) {
		return false
	}
	if f.promptRe != nil && !f.promptRe.MatchString(prompt) {
		return false
	}
	return true
}

func (m *mockExtension) buildFixtureResult(proto protocolKind, model, prompt, path string, body map[string]any, f fixtureRule, turn int) *extension.Result {
	status := f.Response.Status
	if status == 0 {
		status = http.StatusOK
	}
	headers := http.Header{"X-Parallax-Mock": {"true"}}
	if f.Name != "" {
		headers.Set("X-Parallax-Mock-Fixture", f.Name)
	}
	for k, v := range f.Response.Headers {
		headers.Set(k, v)
	}
	if m.logf != nil {
		m.logf("extension %q: fixture=%q turn=%d status=%d", m.id, f.Name, turn, status)
	}

	// Explicit raw SSE events.
	if len(f.Response.SSEEvents) > 0 {
		var sb strings.Builder
		for _, ev := range f.Response.SSEEvents {
			if ev.Event != "" {
				sb.WriteString("event: " + ev.Event + "\n")
			}
			if ev.ID != "" {
				sb.WriteString("id: " + ev.ID + "\n")
			}
			for _, line := range strings.Split(ev.Data, "\n") {
				sb.WriteString("data: " + line + "\n")
			}
			sb.WriteString("\n")
		}
		if headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "text/event-stream")
		}
		return &extension.Result{
			Op:      extension.OpRespond,
			Status:  status,
			Headers: headers,
			Body:    extension.NewBody([]byte(sb.String())),
		}
	}

	// Explicit raw JSON body.
	if len(f.Response.Body) > 0 {
		if headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "application/json")
		}
		return &extension.Result{
			Op:      extension.OpRespond,
			Status:  status,
			Headers: headers,
			Body:    &extension.Body{JSON: f.Response.Body},
		}
	}

	if status >= 400 {
		return m.errorResult(proto, status, headers)
	}

	text := f.Response.Text
	chunks := f.Response.Chunks
	if len(chunks) > 0 && text == "" {
		text = strings.Join(chunks, "")
	}
	if text == "" {
		text = m.text
	}
	if len(chunks) == 0 {
		chunks = splitChunks(text, m.chunkSize)
	}
	wantStream := m.wantStream(proto, path, body, f.Response.Stream)
	detID := deterministicID(f.Name, model, prompt, turn)
	return m.successResult(proto, status, detID, model, text, chunks, wantStream, headers)
}

func (m *mockExtension) wantStream(proto protocolKind, path string, body map[string]any, override *bool) bool {
	if override != nil {
		return *override
	}
	switch m.streamMode {
	case "true":
		return true
	case "false":
		return false
	default:
		return isStreamingRequest(proto, path, body)
	}
}

func (m *mockExtension) errorResult(proto protocolKind, status int, headers http.Header) *extension.Result {
	errType := "api_error"
	code := "internal_error"
	msg := fmt.Sprintf("simulated %d error from parallax7 mock", status)
	switch status {
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
		code = "rate_limit_exceeded"
		msg = "simulated 429 rate limit exceeded from parallax7 mock"
		if headers.Get("Retry-After") == "" && m.retryAfter != "" {
			headers.Set("Retry-After", m.retryAfter)
		}
	case http.StatusServiceUnavailable:
		errType = "overloaded_error"
		code = "service_unavailable"
		if headers.Get("Retry-After") == "" && m.retryAfter != "" {
			headers.Set("Retry-After", m.retryAfter)
		}
	case http.StatusBadRequest:
		errType = "invalid_request_error"
		code = "invalid_request"
	}
	headers.Set("Content-Type", "application/json")
	payload := formatProviderError(proto, status, errType, code, msg)
	return &extension.Result{
		Op:      extension.OpRespond,
		Status:  status,
		Headers: headers,
		Body:    &extension.Body{JSON: payload},
	}
}

func (m *mockExtension) successResult(proto protocolKind, status int, detID, model, text string, chunks []string, stream bool, headers http.Header) *extension.Result {
	if stream {
		headers.Set("Content-Type", "text/event-stream")
		headers.Set("Cache-Control", "no-cache")
		sse := buildMockSSE(proto, detID, model, text, chunks)
		return &extension.Result{
			Op:      extension.OpRespond,
			Status:  status,
			Headers: headers,
			Body:    extension.NewBody([]byte(sse)),
		}
	}
	headers.Set("Content-Type", "application/json")
	payload := buildMockJSON(proto, detID, model, text)
	return &extension.Result{
		Op:      extension.OpRespond,
		Status:  status,
		Headers: headers,
		Body:    &extension.Body{JSON: payload},
	}
}

func buildMockSSE(proto protocolKind, id, model, fullText string, chunks []string) string {
	var sb strings.Builder
	writeEvent := func(event string, data any) {
		b, _ := marshalJSON(data)
		if event != "" {
			sb.WriteString("event: " + event + "\n")
		}
		sb.WriteString("data: " + string(b) + "\n\n")
	}

	outTokens := max(1, len(fullText)/4)
	switch proto {
	case protoAnthropic:
		writeEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "msg_" + id, "type": "message", "role": "assistant",
				"model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 1},
			},
		})
		writeEvent("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		for _, ch := range chunks {
			writeEvent("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "text_delta", "text": ch},
			})
		}
		writeEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		writeEvent("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": outTokens},
		})
		writeEvent("message_stop", map[string]any{"type": "message_stop"})

	case protoResponses:
		writeEvent("response.created", map[string]any{
			"type":     "response.created",
			"response": map[string]any{"id": "resp_" + id, "model": model, "status": "in_progress"},
		})
		for _, ch := range chunks {
			writeEvent("response.output_text.delta", map[string]any{
				"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "delta": ch,
			})
		}
		writeEvent("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": 0,
			"item": map[string]any{
				"type": "message", "role": "assistant", "id": "msg_" + id,
				"content": []any{map[string]any{"type": "output_text", "text": fullText}},
			},
		})
		writeEvent("response.completed", map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp_" + id, "model": model, "status": "completed",
				"usage": map[string]any{"input_tokens": 10, "output_tokens": outTokens, "total_tokens": 10 + outTokens},
			},
		})

	case protoGemini:
		for i, ch := range chunks {
			cand := map[string]any{
				"index":   0,
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": ch}}},
			}
			ev := map[string]any{"candidates": []any{cand}}
			if i == len(chunks)-1 {
				cand["finishReason"] = "STOP"
				ev["usageMetadata"] = map[string]any{
					"promptTokenCount": 10, "candidatesTokenCount": outTokens, "totalTokenCount": 10 + outTokens,
				}
			}
			writeEvent("", ev)
		}

	default: // Chat Completions
		for _, ch := range chunks {
			writeEvent("", map[string]any{
				"id": "chatcmpl-" + id, "object": "chat.completion.chunk", "model": model,
				"choices": []any{map[string]any{
					"index": 0, "delta": map[string]any{"role": "assistant", "content": ch}, "finish_reason": nil,
				}},
			})
		}
		writeEvent("", map[string]any{
			"id": "chatcmpl-" + id, "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": outTokens, "total_tokens": 10 + outTokens},
		})
		sb.WriteString("data: [DONE]\n\n")
	}
	return sb.String()
}

func buildMockJSON(proto protocolKind, id, model, text string) []byte {
	outTokens := max(1, len(text)/4)
	var payload any
	switch proto {
	case protoAnthropic:
		payload = map[string]any{
			"id": "msg_" + id, "type": "message", "role": "assistant", "model": model,
			"content":     []any{map[string]any{"type": "text", "text": text}},
			"stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 10, "output_tokens": outTokens},
		}
	case protoResponses:
		payload = map[string]any{
			"id": "resp_" + id, "object": "response", "model": model, "status": "completed",
			"output_text": text,
			"output": []any{map[string]any{
				"type": "message", "role": "assistant", "id": "msg_" + id,
				"content": []any{map[string]any{"type": "output_text", "text": text}},
			}},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": outTokens, "total_tokens": 10 + outTokens},
		}
	case protoGemini:
		payload = map[string]any{
			"candidates": []any{map[string]any{
				"index":        0,
				"finishReason": "STOP",
				"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount": 10, "candidatesTokenCount": outTokens, "totalTokenCount": 10 + outTokens,
			},
		}
	default:
		payload = map[string]any{
			"id": "chatcmpl-" + id, "object": "chat.completion", "model": model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": text},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": outTokens, "total_tokens": 10 + outTokens},
		}
	}
	b, _ := marshalJSON(payload)
	return b
}

func splitChunks(s string, size int) []string {
	runes := []rune(s)
	if len(runes) == 0 {
		return []string{""}
	}
	var out []string
	for i := 0; i < len(runes); i += size {
		end := min(i+size, len(runes))
		out = append(out, string(runes[i:end]))
	}
	return out
}

func deterministicID(parts ...any) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%v|", p)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func waitDelay(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
