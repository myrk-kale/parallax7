package builtin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

type protocolKind string

const (
	protoAnthropic protocolKind = "anthropic"
	protoResponses protocolKind = "responses"
	protoChat      protocolKind = "chat"
	protoGemini    protocolKind = "gemini"
)

func detectProtocol(route, path string, body map[string]any) protocolKind {
	switch route {
	case "anthropic":
		return protoAnthropic
	case "gemini", "cloudcode":
		return protoGemini
	}
	lowerPath := strings.ToLower(path)
	switch {
	case strings.Contains(lowerPath, "/messages"):
		return protoAnthropic
	case strings.Contains(lowerPath, "generatecontent"):
		return protoGemini
	case strings.Contains(lowerPath, "/responses"):
		return protoResponses
	}
	if body != nil {
		if _, ok := body["contents"]; ok {
			return protoGemini
		}
		if _, ok := body["input"]; ok {
			if _, hasMsgs := body["messages"]; !hasMsgs {
				return protoResponses
			}
		}
	}
	return protoChat
}

func isStreamingRequest(proto protocolKind, path string, body map[string]any) bool {
	if proto == protoGemini && strings.Contains(strings.ToLower(path), "streamgeneratecontent") {
		return true
	}
	if body == nil {
		return false
	}
	if v, ok := body["stream"].(bool); ok {
		return v
	}
	return false
}

// estimateTokens estimates input token count from semantic text fields of a
// JSON request payload, falling back to raw byte length for non-JSON bodies.
func estimateTokens(raw []byte, body map[string]any, charsPerToken float64) int {
	if charsPerToken <= 0 {
		charsPerToken = 4.0
	}
	var chars int
	if body != nil {
		for _, key := range []string{"system", "instructions", "systemInstruction", "system_instruction", "messages", "input", "contents", "tools"} {
			if v, ok := body[key]; ok {
				chars += countValueChars(v)
			}
		}
		if req, ok := body["request"].(map[string]any); ok {
			for _, key := range []string{"systemInstruction", "system_instruction", "contents", "tools"} {
				if v, ok := req[key]; ok {
					chars += countValueChars(v)
				}
			}
		}
	}
	if chars == 0 {
		chars = utf8.RuneCount(raw)
	}
	return int(math.Ceil(float64(chars) / charsPerToken))
}

func countValueChars(v any) int {
	switch x := v.(type) {
	case string:
		return utf8.RuneCountInString(x)
	case []any:
		total := 0
		for _, item := range x {
			total += countValueChars(item)
		}
		return total
	case map[string]any:
		total := 0
		for _, val := range x {
			total += countValueChars(val)
		}
		return total
	default:
		return 0
	}
}

// extractPromptText collects human-readable prompt text for matching, hashing
// and optional evaluation capture.
func extractPromptText(proto protocolKind, body map[string]any) string {
	if body == nil {
		return ""
	}
	var parts []string
	appendStrings := func(v any) {
		collectText(v, &parts)
	}
	switch proto {
	case protoAnthropic:
		appendStrings(body["system"])
		appendStrings(body["messages"])
	case protoResponses:
		appendStrings(body["instructions"])
		appendStrings(body["input"])
	case protoGemini:
		if req, ok := body["request"].(map[string]any); ok {
			appendStrings(req["systemInstruction"])
			appendStrings(req["contents"])
		} else {
			appendStrings(body["systemInstruction"])
			appendStrings(body["contents"])
		}
	default:
		appendStrings(body["messages"])
	}
	return strings.Join(parts, "\n")
}

func collectText(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			*out = append(*out, x)
		}
	case []any:
		for _, item := range x {
			collectText(item, out)
		}
	case map[string]any:
		for _, key := range []string{"text", "content", "output", "input", "parts", "arguments"} {
			if val, ok := x[key]; ok {
				collectText(val, out)
			}
		}
	}
}

func extractModel(body map[string]any, path string) string {
	if body != nil {
		if m, ok := body["model"].(string); ok && m != "" {
			return m
		}
	}
	// Gemini paths often look like /v1beta/models/gemini-2.5-pro:streamGenerateContent
	if idx := strings.Index(path, "/models/"); idx >= 0 {
		rest := path[idx+len("/models/"):]
		if colon := strings.IndexByte(rest, ':'); colon >= 0 {
			rest = rest[:colon]
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rest = rest[:slash]
		}
		return rest
	}
	return ""
}

// formatProviderError formats an HTTP error body matching the wire schema
// expected by clients on each provider protocol.
func formatProviderError(proto protocolKind, status int, errType, code, message string) []byte {
	var payload any
	switch proto {
	case protoAnthropic:
		if errType == "" {
			errType = "invalid_request_error"
		}
		payload = map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    errType,
				"message": message,
			},
		}
	case protoGemini:
		gs := "INVALID_ARGUMENT"
		switch status {
		case 403:
			gs = "PERMISSION_DENIED"
		case 429:
			gs = "RESOURCE_EXHAUSTED"
		case 500, 502, 503:
			gs = "INTERNAL"
		}
		payload = map[string]any{
			"error": map[string]any{
				"code":    status,
				"message": message,
				"status":  gs,
			},
		}
	default:
		if errType == "" {
			errType = "invalid_request_error"
		}
		errObj := map[string]any{
			"message": message,
			"type":    errType,
		}
		if code != "" {
			errObj["code"] = code
		}
		payload = map[string]any{"error": errObj}
	}
	b, _ := json.Marshal(payload)
	return b
}

// extractUsage pulls input and output token counts from provider JSON payloads
// (either full responses or SSE event data objects).
func extractUsage(proto protocolKind, payload map[string]any) (inTok, outTok int, ok bool) {
	if payload == nil {
		return 0, 0, false
	}
	// Check wrapped CloudCode envelope {"response": {...}}
	if inner, isMap := payload["response"].(map[string]any); isMap {
		if i, o, found := extractUsage(proto, inner); found {
			return i, o, true
		}
	}
	if meta, isMap := payload["usageMetadata"].(map[string]any); isMap {
		i := asInt(meta["promptTokenCount"])
		o := asInt(meta["candidatesTokenCount"])
		if i > 0 || o > 0 {
			return i, o, true
		}
	}
	if msg, isMap := payload["message"].(map[string]any); isMap {
		if i, o, found := extractUsage(proto, msg); found {
			return i, o, true
		}
	}
	if usage, isMap := payload["usage"].(map[string]any); isMap {
		i := asInt(usage["input_tokens"])
		if i == 0 {
			i = asInt(usage["prompt_tokens"])
		}
		o := asInt(usage["output_tokens"])
		if o == 0 {
			o = asInt(usage["completion_tokens"])
		}
		if i > 0 || o > 0 {
			return i, o, true
		}
	}
	return 0, 0, false
}

func extractDeltaText(proto protocolKind, payload map[string]any) string {
	if payload == nil {
		return ""
	}
	switch proto {
	case protoAnthropic:
		if d, ok := payload["delta"].(map[string]any); ok {
			if t, ok := d["text"].(string); ok {
				return t
			}
		}
	case protoResponses:
		if typ, _ := payload["type"].(string); typ == "response.output_text.delta" {
			if d, ok := payload["delta"].(string); ok {
				return d
			}
		}
	case protoGemini:
		if inner, ok := payload["response"].(map[string]any); ok {
			return extractResponseText(protoGemini, inner)
		}
		return extractResponseText(protoGemini, payload)
	default:
		if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
			if c0, ok := choices[0].(map[string]any); ok {
				if d, ok := c0["delta"].(map[string]any); ok {
					if content, ok := d["content"].(string); ok {
						return content
					}
				}
			}
		}
	}
	return ""
}

func extractResponseText(proto protocolKind, payload map[string]any) string {
	if payload == nil {
		return ""
	}
	switch proto {
	case protoAnthropic:
		var parts []string
		if content, ok := payload["content"].([]any); ok {
			for _, item := range content {
				if m, ok := item.(map[string]any); ok {
					if t, ok := m["text"].(string); ok {
						parts = append(parts, t)
					}
				}
			}
		}
		return strings.Join(parts, "")
	case protoResponses:
		if t, ok := payload["output_text"].(string); ok && t != "" {
			return t
		}
		var parts []string
		if output, ok := payload["output"].([]any); ok {
			for _, item := range output {
				m, _ := item.(map[string]any)
				if content, ok := m["content"].([]any); ok {
					for _, c := range content {
						if cm, ok := c.(map[string]any); ok {
							if t, ok := cm["text"].(string); ok {
								parts = append(parts, t)
							}
						}
					}
				}
			}
		}
		return strings.Join(parts, "")
	case protoGemini:
		if inner, ok := payload["response"].(map[string]any); ok {
			return extractResponseText(protoGemini, inner)
		}
		var parts []string
		if cands, ok := payload["candidates"].([]any); ok {
			for _, cand := range cands {
				cm, _ := cand.(map[string]any)
				content, _ := cm["content"].(map[string]any)
				if ps, ok := content["parts"].([]any); ok {
					for _, p := range ps {
						if pm, ok := p.(map[string]any); ok {
							if t, ok := pm["text"].(string); ok {
								parts = append(parts, t)
							}
						}
					}
				}
			}
		}
		return strings.Join(parts, "")
	default:
		if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
			if c0, ok := choices[0].(map[string]any); ok {
				if msg, ok := c0["message"].(map[string]any); ok {
					if content, ok := msg["content"].(string); ok {
						return content
					}
				}
			}
		}
	}
	return ""
}

func asInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		i, _ := x.Int64()
		return int(i)
	}
	return 0
}

func decodeJSONMap(b []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

// applySystemMutation updates, prepends, or appends system instructions across
// all supported provider request schemas.
func applySystemMutation(proto protocolKind, body map[string]any, replace, prepend, appendText string) bool {
	if replace == "" && prepend == "" && appendText == "" {
		return false
	}
	merge := func(existing string) string {
		if replace != "" {
			return replace
		}
		parts := make([]string, 0, 3)
		if prepend != "" {
			parts = append(parts, prepend)
		}
		if existing != "" {
			parts = append(parts, existing)
		}
		if appendText != "" {
			parts = append(parts, appendText)
		}
		return strings.Join(parts, "\n\n")
	}

	switch proto {
	case protoAnthropic:
		switch cur := body["system"].(type) {
		case string:
			body["system"] = merge(cur)
		case []any:
			if replace != "" {
				body["system"] = replace
			} else {
				blocks := append([]any(nil), cur...)
				if prepend != "" {
					blocks = append([]any{map[string]any{"type": "text", "text": prepend}}, blocks...)
				}
				if appendText != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": appendText})
				}
				body["system"] = blocks
			}
		default:
			body["system"] = merge("")
		}
		return true

	case protoResponses:
		cur, _ := body["instructions"].(string)
		body["instructions"] = merge(cur)
		return true

	case protoGemini:
		target := body
		if inner, ok := body["request"].(map[string]any); ok {
			target = inner
		}
		cur := ""
		if si, ok := target["systemInstruction"].(map[string]any); ok {
			if parts, ok := si["parts"].([]any); ok {
				var texts []string
				for _, p := range parts {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							texts = append(texts, t)
						}
					}
				}
				cur = strings.Join(texts, "\n")
			}
		}
		target["systemInstruction"] = map[string]any{
			"parts": []any{map[string]any{"text": merge(cur)}},
		}
		return true

	default: // OpenAI Chat Completions
		msgs, _ := body["messages"].([]any)
		for i, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if role == "system" || role == "developer" {
				cur, _ := m["content"].(string)
				m["content"] = merge(cur)
				msgs[i] = m
				body["messages"] = msgs
				return true
			}
		}
		sysMsg := map[string]any{"role": "system", "content": merge("")}
		body["messages"] = append([]any{sysMsg}, msgs...)
		return true
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func fmtFloat(v float64) string {
	return fmt.Sprintf("%.1f", v)
}
