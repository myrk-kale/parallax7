package extension

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Match restricts where an extension runs. A nil set accepts any value.
type Match struct {
	Routes  map[string]bool
	Methods map[string]bool
	Paths   map[string]bool
}

func (m Match) accepts(route, method, path string) bool {
	return (m.Routes == nil || m.Routes[route]) &&
		(m.Methods == nil || m.Methods[method]) &&
		(m.Paths == nil || m.Paths[path])
}

// Extension is one configured participant.
type Extension struct {
	ID          string
	Priority    int
	Required    bool
	FailOpen    bool
	Timeout     time.Duration
	Match       Match
	Hooks       map[Hook]bool
	Framings    map[Framing]bool
	SSEEvents   map[string]bool
	Permissions map[Permission]bool
	Runner      Runner

	order int
}

func (e *Extension) has(h Hook) bool       { return e.Hooks[h] }
func (e *Extension) can(p Permission) bool { return e.Permissions[p] }
func (e *Extension) frames(f Framing) bool { return e.Framings[f] }
func (e *Extension) readsMessages(d Direction) bool {
	if d == Request {
		return e.can(RequestMessagesRead)
	}
	return e.can(ResponseMessagesRead)
}

// readsResponseContent reports whether the extension inspects response data.
func (e *Extension) readsResponseContent() bool {
	return (e.has(OnResponseBody) && e.can(ResponseBodyRead)) ||
		(e.has(OnMessage) && e.can(ResponseMessagesRead)) ||
		e.has(OnResponse)
}

// readsContent reports whether the extension inspects any body or message.
func (e *Extension) readsContent() bool {
	return e.can(RequestBodyRead) || e.can(ResponseBodyRead) ||
		e.can(RequestMessagesRead) || e.can(ResponseMessagesRead)
}

// Limits bound the data an exchange may hold.
type Limits struct {
	BodyBytes    int64
	MessageBytes int
	MaxInFlight  int
	StateBytes   int
	EmitCount    int
}

// DefaultLimits are used for zero fields.
var DefaultLimits = Limits{
	BodyBytes:    32 << 20,
	MessageBytes: 16 << 20,
	MaxInFlight:  64,
	StateBytes:   1 << 20,
	EmitCount:    64,
}

// Plan is the immutable, ordered set of extensions.
type Plan struct {
	Limits     Limits
	extensions []*Extension
	logf       func(string, ...any)
	closers    []func() error
}

// SetLogger sets where extension failures are reported. Messages never
// include request or response content.
func (p *Plan) SetLogger(logf func(string, ...any)) { p.logf = logf }

// OnClose registers a function called by Close, such as a runtime shutdown.
func (p *Plan) OnClose(fn func() error) { p.closers = append(p.closers, fn) }

// Close releases resources held by the plan.
func (p *Plan) Close() error {
	if p == nil {
		return nil
	}
	var errs []error
	for _, fn := range p.closers {
		errs = append(errs, fn())
	}
	return errors.Join(errs...)
}

// NewPlan validates and orders extensions by priority, then by position.
func NewPlan(extensions []*Extension, limits Limits) (*Plan, error) {
	if limits.BodyBytes <= 0 {
		limits.BodyBytes = DefaultLimits.BodyBytes
	}
	if limits.MessageBytes <= 0 {
		limits.MessageBytes = DefaultLimits.MessageBytes
	}
	if limits.MaxInFlight <= 0 {
		limits.MaxInFlight = DefaultLimits.MaxInFlight
	}
	if limits.StateBytes <= 0 {
		limits.StateBytes = DefaultLimits.StateBytes
	}
	if limits.EmitCount <= 0 {
		limits.EmitCount = DefaultLimits.EmitCount
	}
	seen := map[string]bool{}
	list := make([]*Extension, 0, len(extensions))
	for i, e := range extensions {
		if e == nil || e.ID == "" || e.Runner == nil {
			return nil, fmt.Errorf("extension %d is incomplete", i)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("duplicate extension id %q", e.ID)
		}
		seen[e.ID] = true
		if e.Timeout <= 0 {
			return nil, fmt.Errorf("extension %q: timeout must be positive", e.ID)
		}
		if err := validateExtension(e); err != nil {
			return nil, fmt.Errorf("extension %q: %w", e.ID, err)
		}
		c := *e
		c.order = i
		list = append(list, &c)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Priority < list[j].Priority })
	for _, req := range list {
		if !req.Required {
			continue
		}
		for _, other := range list {
			if other.Required || !other.can(RespondSuccess) || !overlap(req.Match.Routes, other.Match.Routes) {
				continue
			}
			if other.has(OnRequest) || other.has(OnRequestBody) || other.has(OnUpgrade) {
				return nil, fmt.Errorf("extension %q may answer with success before required extension %q runs", other.ID, req.ID)
			}
		}
	}
	return &Plan{Limits: limits, extensions: list}, nil
}

func overlap(a, b map[string]bool) bool {
	if a == nil || b == nil {
		return true
	}
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

func validateExtension(e *Extension) error {
	if len(e.Hooks) == 0 {
		return fmt.Errorf("no hooks")
	}
	for h := range e.Hooks {
		if !h.Valid() {
			return fmt.Errorf("unknown hook %q", h)
		}
	}
	for p := range e.Permissions {
		if !p.Valid() {
			return fmt.Errorf("unknown permission %q", p)
		}
	}
	for f := range e.Framings {
		if !f.Valid() {
			return fmt.Errorf("unknown framing %q", f)
		}
	}
	requires := map[Permission]Permission{
		RequestBodyWrite:      RequestBodyRead,
		RequestMessagesWrite:  RequestMessagesRead,
		ResponseBodyWrite:     ResponseBodyRead,
		ResponseMessagesWrite: ResponseMessagesRead,
		RespondSuccess:        Respond,
	}
	for p, need := range requires {
		if e.can(p) && !e.can(need) {
			return fmt.Errorf("permission %q requires %q", p, need)
		}
	}
	if e.has(OnRequestBody) && !e.can(RequestBodyRead) {
		return fmt.Errorf("hook onRequestBody requires %q", RequestBodyRead)
	}
	if e.has(OnResponseBody) && !e.can(ResponseBodyRead) {
		return fmt.Errorf("hook onResponseBody requires %q", ResponseBodyRead)
	}
	streams := e.has(OnMessage) || e.has(OnStreamEnd)
	if streams && !e.can(RequestMessagesRead) && !e.can(ResponseMessagesRead) {
		return fmt.Errorf("hooks onMessage and onStreamEnd require a messages read permission")
	}
	if streams && len(e.Framings) == 0 {
		return fmt.Errorf("hooks onMessage and onStreamEnd require framings")
	}
	if !streams && len(e.Framings) > 0 {
		return fmt.Errorf("framings require onMessage or onStreamEnd")
	}
	if len(e.SSEEvents) > 0 && !e.frames(SSE) {
		return fmt.Errorf("sseEvents require the sse framing")
	}
	if e.Required {
		if e.FailOpen {
			return fmt.Errorf("required extensions must fail closed")
		}
		for p := range e.Permissions {
			if p.Writes() || p == RespondSuccess {
				return fmt.Errorf("required extensions cannot hold %q", p)
			}
		}
	}
	return nil
}

// Select returns the extensions matching a request, in execution order.
func (p *Plan) Select(route, method, path string) []*Extension {
	if p == nil {
		return nil
	}
	var out []*Extension
	for _, e := range p.extensions {
		if e.Match.accepts(route, method, path) {
			out = append(out, e)
		}
	}
	return out
}
