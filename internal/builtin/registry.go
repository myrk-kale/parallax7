// Package builtin implements built-in gateway extensions that run through the
// standard extension pipeline without requiring external WebAssembly modules.
package builtin

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
)

// ParamType describes how CLI string values are parsed for a parameter.
type ParamType string

const (
	ParamString  ParamType = "string"
	ParamInt     ParamType = "int"
	ParamFloat   ParamType = "float"
	ParamBool    ParamType = "bool"
	ParamStrings ParamType = "strings"
	ParamJSON    ParamType = "json"
)

// ParamSpec documents and types one parameter of a built-in extension.
type ParamSpec struct {
	Name        string
	Type        ParamType
	Default     any
	Description string
}

// Options provide host dependencies when constructing a built-in extension.
type Options struct {
	Logf       func(string, ...any)
	BaseDir    string
	HTTPClient *http.Client
}

// Activation selects one built-in extension and its configuration overrides.
type Activation struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Priority *int           `json:"priority,omitempty"`
	Routes   []string       `json:"routes,omitempty"`
	FailOpen *bool          `json:"failOpen,omitempty"`
	Params   map[string]any `json:"params,omitempty"`
}

// Spec describes one built-in extension available through the CLI or config.
type Spec struct {
	Name            string
	Summary         string
	DefaultPriority int
	DefaultTimeout  time.Duration
	Params          []ParamSpec
	build           func(id string, params map[string]any, opts Options) (*extension.Extension, func() error, error)
}

var (
	// DefaultLLMRoutes are the HTTP/SSE/WebSocket routes covered by built-in
	// extensions when the user does not restrict match.routes explicitly.
	// Binary Connect routes such as "cursor" are excluded by default.
	DefaultLLMRoutes = []string{
		"openai",
		"anthropic",
		"chatgpt",
		"gemini",
		"cloudcode",
		"opencode",
		"openrouter",
		"grok",
		"xai",
	}

	registry = map[string]Spec{}
)

func register(s Spec) {
	registry[s.Name] = s
}

// List returns all built-in extensions sorted by name.
func List() []Spec {
	names := slices.Sorted(maps.Keys(registry))
	out := make([]Spec, 0, len(names))
	for _, n := range names {
		out = append(out, registry[n])
	}
	return out
}

// Lookup returns the specification for a built-in extension by name.
func Lookup(name string) (Spec, bool) {
	s, ok := registry[name]
	return s, ok
}

// ParseSpecs parses one CLI --ext argument.
//
// Supported forms:
//   - "secrets"
//   - "secrets,compact" (comma-separated names with no params)
//   - "compact:max_tokens=180000,mode=error" (one extension with inline params)
func ParseSpecs(raw string) ([]Activation, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("extension name must not be empty")
	}
	if !strings.Contains(raw, ":") {
		parts := strings.Split(raw, ",")
		out := make([]Activation, 0, len(parts))
		for _, p := range parts {
			name := strings.TrimSpace(p)
			if name == "" {
				return nil, fmt.Errorf("empty extension name in %q", raw)
			}
			if _, ok := Lookup(name); !ok {
				return nil, fmt.Errorf("unknown built-in extension %q (available: %s)", name, strings.Join(Names(), ", "))
			}
			out = append(out, Activation{Name: name})
		}
		return out, nil
	}
	name, rest, _ := strings.Cut(raw, ":")
	name = strings.TrimSpace(name)
	if _, ok := Lookup(name); !ok {
		return nil, fmt.Errorf("unknown built-in extension %q (available: %s)", name, strings.Join(Names(), ", "))
	}
	act := Activation{Name: name, Params: map[string]any{}}
	if strings.TrimSpace(rest) == "" {
		return []Activation{act}, nil
	}
	for _, pair := range splitParams(rest) {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("extension %q: invalid param %q, expected key=value", name, pair)
		}
		if err := ApplyParam(&act, strings.TrimSpace(k), strings.TrimSpace(v)); err != nil {
			return nil, err
		}
	}
	return []Activation{act}, nil
}

// splitParams splits key=value pairs on commas while keeping JSON arrays/objects
// and quoted values intact.
func splitParams(s string) []string {
	var parts []string
	var cur strings.Builder
	depth := 0
	var quote rune
	escaped := false
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if quote != 0 {
			if r == '\\' {
				escaped = true
			} else if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		switch r {
		case '"', '\'':
			quote = r
			cur.WriteRune(r)
		case '[', '{':
			depth++
			cur.WriteRune(r)
		case ']', '}':
			if depth > 0 {
				depth--
			}
			cur.WriteRune(r)
		case ',':
			if depth == 0 {
				if p := strings.TrimSpace(cur.String()); p != "" {
					parts = append(parts, p)
				}
				cur.Reset()
				continue
			}
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	if p := strings.TrimSpace(cur.String()); p != "" {
		parts = append(parts, p)
	}
	return parts
}

// ApplyParam parses rawValue according to the target extension's schema and
// writes it into act.Params (or reserved meta-fields routes/priority/fail_open).
func ApplyParam(act *Activation, key, rawValue string) error {
	spec, ok := Lookup(act.Name)
	if !ok {
		return fmt.Errorf("unknown built-in extension %q", act.Name)
	}
	rawValue = unquoteValue(rawValue)
	switch key {
	case "routes":
		list, err := parseStringList(rawValue)
		if err != nil {
			return fmt.Errorf("extension %q param %q: %w", act.Name, key, err)
		}
		act.Routes = list
		return nil
	case "priority":
		v, err := strconv.Atoi(rawValue)
		if err != nil {
			return fmt.Errorf("extension %q param %q: expected integer", act.Name, key)
		}
		act.Priority = &v
		return nil
	case "fail_open":
		v, err := strconv.ParseBool(rawValue)
		if err != nil {
			return fmt.Errorf("extension %q param %q: expected boolean", act.Name, key)
		}
		act.FailOpen = &v
		return nil
	}
	pSpec, found := spec.param(key)
	if !found {
		return fmt.Errorf("extension %q: unknown param %q", act.Name, key)
	}
	val, err := parseParamValue(pSpec.Type, rawValue)
	if err != nil {
		return fmt.Errorf("extension %q param %q: %w", act.Name, key, err)
	}
	if act.Params == nil {
		act.Params = map[string]any{}
	}
	act.Params[key] = val
	return nil
}

func (s Spec) param(name string) (ParamSpec, bool) {
	for _, p := range s.Params {
		if p.Name == name {
			return p, true
		}
	}
	return ParamSpec{}, false
}

func unquoteValue(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
		return s[1 : len(s)-1]
	}
	return s
}

func parseParamValue(t ParamType, raw string) (any, error) {
	switch t {
	case ParamString:
		return raw, nil
	case ParamInt:
		v, err := strconv.Atoi(raw)
		if err != nil {
			return nil, fmt.Errorf("expected integer, got %q", raw)
		}
		return v, nil
	case ParamFloat:
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("expected number, got %q", raw)
		}
		return v, nil
	case ParamBool:
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("expected boolean, got %q", raw)
		}
		return v, nil
	case ParamStrings:
		return parseStringList(raw)
	case ParamJSON:
		var out any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}
		return out, nil
	default:
		return raw, nil
	}
}

func parseStringList(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []string
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, fmt.Errorf("invalid string array: %w", err)
		}
		return list, nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// Names returns all registered built-in extension names sorted alphabetically.
func Names() []string {
	return slices.Sorted(maps.Keys(registry))
}

// Build validates act and instantiates the corresponding extension participant.
func Build(act Activation, validRoutes map[string]bool, opts Options) (*extension.Extension, func() error, error) {
	spec, ok := Lookup(act.Name)
	if !ok {
		return nil, nil, fmt.Errorf("unknown built-in extension %q (available: %s)", act.Name, strings.Join(Names(), ", "))
	}
	id := act.ID
	if id == "" {
		id = act.Name
	}
	// Validate parameter names and normalize JSON numbers/slices.
	params := make(map[string]any, len(act.Params))
	for k, v := range act.Params {
		pSpec, found := spec.param(k)
		if !found {
			return nil, nil, fmt.Errorf("extension %q: unknown param %q", id, k)
		}
		norm, err := normalizeParam(pSpec.Type, v)
		if err != nil {
			return nil, nil, fmt.Errorf("extension %q param %q: %w", id, k, err)
		}
		params[k] = norm
	}

	routes := act.Routes
	if len(routes) == 0 {
		for _, r := range DefaultLLMRoutes {
			if validRoutes == nil || validRoutes[r] {
				routes = append(routes, r)
			}
		}
	} else if validRoutes != nil {
		for _, r := range routes {
			if !validRoutes[r] {
				return nil, nil, fmt.Errorf("extension %q: unknown route %q", id, r)
			}
		}
	}

	ext, closer, err := spec.build(id, params, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("extension %q: %w", id, err)
	}
	ext.ID = id
	if act.Priority != nil {
		ext.Priority = *act.Priority
	} else if ext.Priority == 0 {
		ext.Priority = spec.DefaultPriority
	}
	if act.FailOpen != nil {
		ext.FailOpen = *act.FailOpen
	}
	if ext.Timeout <= 0 {
		if spec.DefaultTimeout > 0 {
			ext.Timeout = spec.DefaultTimeout
		} else {
			ext.Timeout = 5 * time.Second
		}
	}
	if len(routes) > 0 {
		rm := make(map[string]bool, len(routes))
		for _, r := range routes {
			rm[r] = true
		}
		ext.Match.Routes = rm
	}
	return ext, closer, nil
}

func normalizeParam(t ParamType, v any) (any, error) {
	if s, ok := v.(string); ok && t != ParamString {
		return parseParamValue(t, s)
	}
	switch t {
	case ParamString:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("expected string")
		}
		return s, nil
	case ParamInt:
		switch n := v.(type) {
		case int:
			return n, nil
		case int64:
			return int(n), nil
		case float64:
			if n != float64(int(n)) {
				return nil, fmt.Errorf("expected integer")
			}
			return int(n), nil
		case json.Number:
			i, err := n.Int64()
			return int(i), err
		default:
			return nil, fmt.Errorf("expected integer")
		}
	case ParamFloat:
		switch n := v.(type) {
		case float64:
			return n, nil
		case int:
			return float64(n), nil
		case int64:
			return float64(n), nil
		case json.Number:
			return n.Float64()
		default:
			return nil, fmt.Errorf("expected number")
		}
	case ParamBool:
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("expected boolean")
		}
		return b, nil
	case ParamStrings:
		switch x := v.(type) {
		case []string:
			return x, nil
		case []any:
			out := make([]string, 0, len(x))
			for _, item := range x {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("expected array of strings")
				}
				out = append(out, s)
			}
			return out, nil
		default:
			return nil, fmt.Errorf("expected string list")
		}
	case ParamJSON:
		return v, nil
	}
	return v, nil
}

func paramInt(params map[string]any, key string, def int) int {
	if v, ok := params[key].(int); ok {
		return v
	}
	return def
}

func paramFloat(params map[string]any, key string, def float64) float64 {
	if v, ok := params[key].(float64); ok {
		return v
	}
	return def
}

func paramBool(params map[string]any, key string, def bool) bool {
	if v, ok := params[key].(bool); ok {
		return v
	}
	return def
}

func paramString(params map[string]any, key, def string) string {
	if v, ok := params[key].(string); ok {
		return v
	}
	return def
}

func paramStrings(params map[string]any, key string) []string {
	if v, ok := params[key].([]string); ok {
		return v
	}
	return nil
}
