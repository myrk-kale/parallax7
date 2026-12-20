package builtin

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/myrk-kale/parallax7/internal/extension"
)

type secretRule struct {
	name       string
	re         *regexp.Regexp
	valueGroup int // submatch index containing the secret value; 0 means whole match
}

var defaultSecretRules = []secretRule{
	{
		name: "private_key",
		re:   regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----[\s\S]*?-----END (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----`),
	},
	{
		name: "private_key_header",
		re:   regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----`),
	},
	{
		name: "anthropic_key",
		re:   regexp.MustCompile(`\bsk-ant-(?:api\d{2}-)?[A-Za-z0-9_-]{20,}\b`),
	},
	{
		name: "openai_key",
		re:   regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{24,}\b`),
	},
	{
		name: "github_token",
		re:   regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{22,})\b`),
	},
	{
		name: "aws_access_key",
		re:   regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	},
	{
		name: "google_api_key",
		re:   regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	},
	{
		name: "slack_token",
		re:   regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
	},
	{
		name: "stripe_live_key",
		re:   regexp.MustCompile(`\b(?:sk|rk)_live_[0-9A-Za-z]{20,}\b`),
	},
	{
		name: "huggingface_token",
		re:   regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}\b`),
	},
	{
		name: "xai_key",
		re:   regexp.MustCompile(`\bxai-[A-Za-z0-9]{30,}\b`),
	},
	{
		name: "groq_key",
		re:   regexp.MustCompile(`\bgsk_[A-Za-z0-9]{30,}\b`),
	},
	{
		name: "jwt",
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
	},
	{
		name: "connection_string",
		re:   regexp.MustCompile(`\b(?:postgres|postgresql|mysql|mongodb(?:\+srv)?|redis|rediss|amqp|amqps)://[^\s:/@]+:[^\s/@]{4,}@[^\s"']+`),
	},
	{
		name:       "env_secret",
		re:         regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?[A-Za-z_][A-Za-z0-9_]*(?:SECRET|TOKEN|API_KEY|APIKEY|PASSWORD|PASSWD|PRIVATE_KEY|ACCESS_KEY|AUTH_KEY|CLIENT_SECRET|DATABASE_URL|CONN_STR|CREDENTIAL)[A-Za-z0-9_]*[ \t]*=[ \t]*['"]?([^\s'"#]{8,})['"]?`),
		valueGroup: 1,
	},
}

var placeholderHints = []string{
	"changeme", "example", "placeholder", "your_", "your-", "replace_me", "replace-me",
	"dummy", "sample", "fake", "test_key", "test-key", "xxxx", "****", "<", "${", "{{",
}

func init() {
	register(Spec{
		Name:            "secrets",
		Summary:         "Detect and block or redact .env secrets, API tokens, private keys, and credentials before sending.",
		DefaultPriority: -100,
		Params: []ParamSpec{
			{Name: "action", Type: ParamString, Default: "block", Description: "Action on detection: 'block' (HTTP 403), 'redact' (replace inline), or 'warn' (log only)."},
			{Name: "status", Type: ParamInt, Default: 403, Description: "HTTP status code returned when action=block (default 403)."},
			{Name: "patterns", Type: ParamStrings, Default: []string{}, Description: "Additional regex patterns to treat as secrets."},
			{Name: "allow", Type: ParamStrings, Default: []string{}, Description: "Regex patterns whose matches are allowed and ignored."},
			{Name: "scan_websocket", Type: ParamBool, Default: true, Description: "Also inspect outgoing WebSocket messages."},
		},
		build: buildSecrets,
	})
}

func buildSecrets(id string, params map[string]any, opts Options) (*extension.Extension, func() error, error) {
	action := strings.ToLower(strings.TrimSpace(paramString(params, "action", "block")))
	if action != "block" && action != "redact" && action != "warn" {
		return nil, nil, fmt.Errorf("action must be 'block', 'redact', or 'warn', got %q", action)
	}
	status := paramInt(params, "status", http.StatusForbidden)
	if status < 400 || status > 599 {
		return nil, nil, fmt.Errorf("status must be between 400 and 599")
	}
	scanWS := paramBool(params, "scan_websocket", true)

	rules := append([]secretRule(nil), defaultSecretRules...)
	for i, pat := range paramStrings(params, "patterns") {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid pattern %q: %w", pat, err)
		}
		rules = append(rules, secretRule{name: fmt.Sprintf("custom_%d", i+1), re: re})
	}
	var allowList []*regexp.Regexp
	for _, pat := range paramStrings(params, "allow") {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid allow pattern %q: %w", pat, err)
		}
		allowList = append(allowList, re)
	}

	s := &secretScanner{
		id:        id,
		action:    action,
		status:    status,
		rules:     rules,
		allowList: allowList,
		logf:      opts.Logf,
	}

	hooks := map[extension.Hook]bool{extension.OnRequestBody: true}
	perms := map[extension.Permission]bool{
		extension.RequestBodyRead: true,
		extension.Respond:         true,
	}
	if action == "redact" {
		perms[extension.RequestBodyWrite] = true
	}
	var framings map[extension.Framing]bool
	if scanWS {
		hooks[extension.OnMessage] = true
		perms[extension.RequestMessagesRead] = true
		if action == "redact" {
			perms[extension.RequestMessagesWrite] = true
		}
		framings = map[extension.Framing]bool{extension.WebSocket: true}
	}

	ext := &extension.Extension{
		Hooks:       hooks,
		Framings:    framings,
		Permissions: perms,
		Runner:      extension.RunnerFunc(s.run),
	}
	return ext, nil, nil
}

type secretScanner struct {
	id        string
	action    string
	status    int
	rules     []secretRule
	allowList []*regexp.Regexp
	logf      func(string, ...any)
}

func (s *secretScanner) run(_ context.Context, hook extension.Hook, in *extension.Input) (*extension.Result, error) {
	switch hook {
	case extension.OnRequestBody:
		if in.Request == nil || in.Request.Body == nil {
			return nil, nil
		}
		raw, err := in.Request.Body.Bytes()
		if err != nil || len(raw) == 0 {
			return nil, nil
		}
		return s.handleRequestBody(in, raw)
	case extension.OnMessage:
		if in.Message == nil || in.Message.Direction != extension.Request || in.Message.Data == nil {
			return nil, nil
		}
		raw, err := in.Message.Data.Bytes()
		if err != nil || len(raw) == 0 {
			return nil, nil
		}
		return s.handleMessage(in, raw)
	}
	return nil, nil
}

func (s *secretScanner) handleRequestBody(in *extension.Input, raw []byte) (*extension.Result, error) {
	findings := map[string]int{}
	redact := s.action == "redact"

	if body, ok := decodeJSONMap(raw); ok {
		changed := s.scanJSONValue(body, findings, redact)
		if len(findings) == 0 {
			return nil, nil
		}
		names := sortedFindingNames(findings)
		if s.logf != nil {
			s.logf("extension %q: route=%s action=%s detected=%s", s.id, in.Route, s.action, strings.Join(names, ","))
		}
		switch s.action {
		case "warn":
			return nil, nil
		case "redact":
			if !changed {
				return nil, nil
			}
			updated, err := marshalJSON(body)
			if err != nil {
				return nil, err
			}
			return &extension.Result{Op: extension.OpReplace, Body: extension.NewBody(updated)}, nil
		default:
			proto := detectProtocol(in.Route, in.Request.Path, body)
			msg := fmt.Sprintf("request blocked by parallax7 secrets extension: sensitive data detected (%s)", strings.Join(names, ", "))
			payload := formatProviderError(proto, s.status, "permission_error", "secret_detected", msg)
			return &extension.Result{
				Op:     extension.OpRespond,
				Status: s.status,
				Headers: http.Header{
					"Content-Type":          {"application/json"},
					"X-Parallax-Blocked-By": {s.id},
				},
				Body: &extension.Body{JSON: payload},
			}, nil
		}
	}

	// Non-JSON body fallback.
	out, changed := s.scanString(string(raw), findings, redact)
	if len(findings) == 0 {
		return nil, nil
	}
	names := sortedFindingNames(findings)
	if s.logf != nil {
		s.logf("extension %q: route=%s action=%s detected=%s", s.id, in.Route, s.action, strings.Join(names, ","))
	}
	switch s.action {
	case "warn":
		return nil, nil
	case "redact":
		if !changed {
			return nil, nil
		}
		return &extension.Result{Op: extension.OpReplace, Body: extension.NewBody([]byte(out))}, nil
	default:
		proto := detectProtocol(in.Route, in.Request.Path, nil)
		msg := fmt.Sprintf("request blocked by parallax7 secrets extension: sensitive data detected (%s)", strings.Join(names, ", "))
		payload := formatProviderError(proto, s.status, "permission_error", "secret_detected", msg)
		return &extension.Result{
			Op:     extension.OpRespond,
			Status: s.status,
			Headers: http.Header{
				"Content-Type":          {"application/json"},
				"X-Parallax-Blocked-By": {s.id},
			},
			Body: &extension.Body{JSON: payload},
		}, nil
	}
}

func (s *secretScanner) handleMessage(in *extension.Input, raw []byte) (*extension.Result, error) {
	findings := map[string]int{}
	redact := s.action == "redact"
	var out []byte
	changed := false
	if body, ok := decodeJSONMap(raw); ok {
		changed = s.scanJSONValue(body, findings, redact)
		if changed {
			var err error
			out, err = marshalJSON(body)
			if err != nil {
				return nil, err
			}
		}
	} else {
		var str string
		str, changed = s.scanString(string(raw), findings, redact)
		out = []byte(str)
	}
	if len(findings) == 0 {
		return nil, nil
	}
	names := sortedFindingNames(findings)
	if s.logf != nil {
		s.logf("extension %q: route=%s websocket action=%s detected=%s", s.id, in.Route, s.action, strings.Join(names, ","))
	}
	switch s.action {
	case "warn":
		return nil, nil
	case "redact":
		if !changed {
			return nil, nil
		}
		msg := *in.Message
		msg.Data = extension.NewBody(out)
		return &extension.Result{Op: extension.OpReplace, Message: &msg}, nil
	default:
		return &extension.Result{
			Op:     extension.OpAbort,
			Reason: fmt.Sprintf("sensitive data detected (%s)", strings.Join(names, ", ")),
		}, nil
	}
}

func (s *secretScanner) scanJSONValue(v any, findings map[string]int, redact bool) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			switch inner := val.(type) {
			case string:
				if next, mod := s.scanString(inner, findings, redact); mod {
					x[k] = next
					changed = true
				}
			default:
				if s.scanJSONValue(inner, findings, redact) {
					changed = true
				}
			}
		}
	case []any:
		for i, val := range x {
			switch inner := val.(type) {
			case string:
				if next, mod := s.scanString(inner, findings, redact); mod {
					x[i] = next
					changed = true
				}
			default:
				if s.scanJSONValue(inner, findings, redact) {
					changed = true
				}
			}
		}
	}
	return changed
}

func (s *secretScanner) scanString(text string, findings map[string]int, redact bool) (string, bool) {
	if text == "" {
		return text, false
	}
	cur := text
	changed := false
	for _, rule := range s.rules {
		indices := rule.re.FindAllStringSubmatchIndex(cur, -1)
		if len(indices) == 0 {
			continue
		}
		// Collect valid non-allowlisted spans (target span is valueGroup if set).
		type span struct{ start, end int }
		var spans []span
		for _, loc := range indices {
			fullStart, fullEnd := loc[0], loc[1]
			valStart, valEnd := fullStart, fullEnd
			if rule.valueGroup > 0 && len(loc) >= 2*(rule.valueGroup+1) && loc[2*rule.valueGroup] >= 0 {
				valStart, valEnd = loc[2*rule.valueGroup], loc[2*rule.valueGroup+1]
			}
			fullMatch := cur[fullStart:fullEnd]
			valMatch := cur[valStart:valEnd]
			if s.isAllowed(fullMatch) || s.isAllowed(valMatch) {
				continue
			}
			if rule.name == "env_secret" && isLikelyPlaceholder(valMatch) {
				continue
			}
			if strings.Contains(valMatch, "[REDACTED:") {
				continue
			}
			spans = append(spans, span{start: valStart, end: valEnd})
			findings[rule.name]++
		}
		if redact && len(spans) > 0 {
			var b strings.Builder
			last := 0
			replacement := "[REDACTED:" + rule.name + "]"
			for _, sp := range spans {
				if sp.start < last {
					continue
				}
				b.WriteString(cur[last:sp.start])
				b.WriteString(replacement)
				last = sp.end
			}
			b.WriteString(cur[last:])
			cur = b.String()
			changed = true
		}
	}
	return cur, changed
}

func (s *secretScanner) isAllowed(match string) bool {
	for _, re := range s.allowList {
		if re.MatchString(match) {
			return true
		}
	}
	return false
}

func isLikelyPlaceholder(val string) bool {
	lower := strings.ToLower(strings.TrimSpace(val))
	if lower == "" || lower == "true" || lower == "false" || lower == "null" || lower == "none" {
		return true
	}
	for _, h := range placeholderHints {
		if strings.Contains(lower, h) {
			return true
		}
	}
	return false
}

func sortedFindingNames(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
