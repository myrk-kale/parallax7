package builtin

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/myrk-kale/parallax7/internal/extension"
)

const (
	defaultCompactMaxTokens   = 250000
	defaultCompactCharsPerTok = 4.0
	defaultCompactInstruction = "Context budget reached. Compact and summarize the conversation so far, preserving key decisions, file paths, constraints, and pending tasks before continuing."
)

func init() {
	register(Spec{
		Name:            "compact",
		Summary:         "Trigger harness conversation compaction when estimated request tokens reach a threshold.",
		DefaultPriority: -50,
		Params: []ParamSpec{
			{Name: "max_tokens", Type: ParamInt, Default: defaultCompactMaxTokens, Description: "Token threshold that triggers compaction (default 250000)."},
			{Name: "chars_per_token", Type: ParamFloat, Default: defaultCompactCharsPerTok, Description: "Characters per token used for estimation (default 4.0)."},
			{Name: "mode", Type: ParamString, Default: "error", Description: "Trigger mode: 'error' (provider context-overflow 400) or 'inject' (append compaction instruction)."},
			{Name: "bypass_compaction", Type: ParamBool, Default: true, Description: "Allow requests that already appear to be compaction/summarization prompts."},
			{Name: "instruction", Type: ParamString, Default: defaultCompactInstruction, Description: "Instruction injected when mode=inject."},
		},
		build: buildCompact,
	})
}

func buildCompact(id string, params map[string]any, opts Options) (*extension.Extension, func() error, error) {
	maxTokens := paramInt(params, "max_tokens", defaultCompactMaxTokens)
	if maxTokens <= 0 {
		return nil, nil, fmt.Errorf("max_tokens must be positive")
	}
	charsPerToken := paramFloat(params, "chars_per_token", defaultCompactCharsPerTok)
	if charsPerToken <= 0 {
		return nil, nil, fmt.Errorf("chars_per_token must be positive")
	}
	mode := strings.ToLower(strings.TrimSpace(paramString(params, "mode", "error")))
	if mode != "error" && mode != "inject" {
		return nil, nil, fmt.Errorf("mode must be 'error' or 'inject', got %q", mode)
	}
	bypassCompaction := paramBool(params, "bypass_compaction", true)
	instruction := paramString(params, "instruction", defaultCompactInstruction)

	perms := map[extension.Permission]bool{
		extension.RequestBodyRead: true,
		extension.Respond:         true,
	}
	if mode == "inject" {
		perms[extension.RequestBodyWrite] = true
	}

	runner := extension.RunnerFunc(func(_ context.Context, hook extension.Hook, in *extension.Input) (*extension.Result, error) {
		if hook != extension.OnRequestBody || in.Request == nil || in.Request.Body == nil {
			return nil, nil
		}
		raw, err := in.Request.Body.Bytes()
		if err != nil || len(raw) == 0 {
			return nil, nil
		}
		body, isJSON := decodeJSONMap(raw)
		estimated := estimateTokens(raw, body, charsPerToken)
		if estimated < maxTokens {
			return nil, nil
		}
		proto := detectProtocol(in.Route, in.Request.Path, body)
		if bypassCompaction && isJSON && looksLikeCompactionRequest(proto, body) {
			if opts.Logf != nil {
				opts.Logf("extension %q: bypassing compaction request route=%s estimated_tokens=%d", id, in.Route, estimated)
			}
			return nil, nil
		}
		if opts.Logf != nil {
			opts.Logf("extension %q: triggered route=%s mode=%s estimated_tokens=%d max_tokens=%d", id, in.Route, mode, estimated, maxTokens)
		}

		if mode == "inject" {
			if !isJSON {
				return nil, nil
			}
			applySystemMutation(proto, body, "", "", instruction)
			updated, err := marshalJSON(body)
			if err != nil {
				return nil, err
			}
			return &extension.Result{
				Op:   extension.OpReplace,
				Body: extension.NewBody(updated),
			}, nil
		}

		var payload []byte
		switch proto {
		case protoAnthropic:
			msg := fmt.Sprintf("prompt is too long: %d tokens > %d maximum", estimated, maxTokens)
			payload = formatProviderError(proto, http.StatusBadRequest, "invalid_request_error", "context_length_exceeded", msg)
		case protoGemini:
			msg := fmt.Sprintf("The input token count (%d) exceeds the maximum number of tokens allowed (%d).", estimated, maxTokens)
			payload = formatProviderError(proto, http.StatusBadRequest, "invalid_request_error", "context_length_exceeded", msg)
		default:
			msg := fmt.Sprintf("Your input exceeds the context window limit (%d estimated tokens > %d maximum). Please compact or reduce your conversation.", estimated, maxTokens)
			payload = formatProviderError(proto, http.StatusBadRequest, "invalid_request_error", "context_length_exceeded", msg)
		}
		return &extension.Result{
			Op:     extension.OpRespond,
			Status: http.StatusBadRequest,
			Headers: http.Header{
				"Content-Type":                 {"application/json"},
				"X-Parallax-Compact-Triggered": {"true"},
			},
			Body: &extension.Body{JSON: payload},
		}, nil
	})

	ext := &extension.Extension{
		Hooks:       map[extension.Hook]bool{extension.OnRequestBody: true},
		Permissions: perms,
		Runner:      runner,
	}
	return ext, nil, nil
}

// looksLikeCompactionRequest detects common harness summarization/compaction
// turns so triggering mode=error does not block the harness while it compacts.
func looksLikeCompactionRequest(proto protocolKind, body map[string]any) bool {
	signals := []string{
		"summarize this conversation",
		"summarize the conversation",
		"compact the conversation",
		"conversation summary",
		"detailed summary of the conversation",
		"provide a concise summary",
		"resuma esta conversa",
		"compacte a conversa",
		"<summary>",
		"/compact",
	}
	check := func(s string) bool {
		lower := strings.ToLower(s)
		for _, sig := range signals {
			if strings.Contains(lower, sig) {
				return true
			}
		}
		return false
	}
	// Inspect system instructions and only the final message to avoid matching
	// stale mentions buried earlier in the conversation.
	switch proto {
	case protoAnthropic:
		if s := flattenText(body["system"]); check(s) {
			return true
		}
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			return check(flattenText(msgs[len(msgs)-1]))
		}
	case protoResponses:
		if s := flattenText(body["instructions"]); check(s) {
			return true
		}
		if items, ok := body["input"].([]any); ok && len(items) > 0 {
			return check(flattenText(items[len(items)-1]))
		}
	case protoGemini:
		target := body
		if inner, ok := body["request"].(map[string]any); ok {
			target = inner
		}
		if check(flattenText(target["systemInstruction"])) {
			return true
		}
		if contents, ok := target["contents"].([]any); ok && len(contents) > 0 {
			return check(flattenText(contents[len(contents)-1]))
		}
	default:
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if check(flattenText(msgs[0])) {
				return true
			}
			return check(flattenText(msgs[len(msgs)-1]))
		}
	}
	return false
}

func flattenText(v any) string {
	var parts []string
	collectText(v, &parts)
	return strings.Join(parts, "\n")
}
