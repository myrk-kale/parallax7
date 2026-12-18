package extension

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
)

// Failure is an extension error that must stop the operation.
type Failure struct {
	Extension string
	Status    int
	Required  bool
	Err       error
}

func (f *Failure) Error() string {
	return fmt.Sprintf("extension %q failed: %v", f.Extension, f.Err)
}

// Reply is a response produced by an extension instead of the provider.
type Reply struct {
	Extension string
	Status    int
	Header    http.Header
	Body      []byte
}

// Aborted asks the gateway to end a stream after writing Messages.
type Aborted struct {
	Extension string
	Reason    string
	Messages  []Message
}

// RequestState is the request data shared along the request hooks.
type RequestState struct {
	Method      string
	Path        string
	Query       string
	Header      http.Header
	Body        []byte
	HasBody     bool
	BodyChanged bool
}

// ResponseState is the response data shared along the response hooks.
type ResponseState struct {
	Status      int
	Header      http.Header
	Body        []byte
	HasBody     bool
	BodyChanged bool
}

// Exchange runs the hooks of one request. Message methods may be called from
// two goroutines, one per direction.
type Exchange struct {
	ID          string
	Route       string
	limits      Limits
	logf        func(string, ...any)
	parts       []*Extension
	started     time.Time
	hasRequired bool
	noSuccess   bool

	mu       sync.Mutex
	state    map[string]string
	failed   map[string]bool
	finished bool
	executed []string
}

// Begin starts an exchange for the selected participants.
func (p *Plan) Begin(route string, parts []*Extension) *Exchange {
	x := &Exchange{
		ID:      newID(),
		Route:   route,
		limits:  p.Limits,
		logf:    p.logf,
		parts:   parts,
		started: time.Now(),
		state:   map[string]string{},
		failed:  map[string]bool{},
	}
	for _, e := range parts {
		if e.Required {
			x.hasRequired = true
			if e.readsResponseContent() {
				x.noSuccess = true
			}
		}
	}
	return x
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Limits returns the limits of the exchange.
func (x *Exchange) Limits() Limits { return x.limits }

func (x *Exchange) active(e *Extension) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return !x.failed[e.ID]
}

// Uses reports whether a participant implements hook h.
func (x *Exchange) Uses(h Hook) bool {
	for _, e := range x.parts {
		if e.has(h) {
			return true
		}
	}
	return false
}

// NeedsRequestBody reports whether a hook reads the whole request body.
func (x *Exchange) NeedsRequestBody() bool {
	for _, e := range x.parts {
		if e.has(OnRequestBody) || (e.has(BeforeSend) && e.can(RequestBodyRead)) {
			return true
		}
	}
	return false
}

// NeedsResponseBody reports whether a hook reads a whole response body.
func (x *Exchange) NeedsResponseBody() bool { return x.Uses(OnResponseBody) }

// UsesMessages reports whether a participant receives messages of framing f
// travelling in direction d.
func (x *Exchange) UsesMessages(d Direction, f Framing) bool {
	for _, e := range x.parts {
		if (e.has(OnMessage) || e.has(OnStreamEnd)) && e.frames(f) && e.readsMessages(d) {
			return true
		}
	}
	return false
}

// ReadsResponse reports whether any participant reads response content.
func (x *Exchange) ReadsResponse() bool {
	for _, e := range x.parts {
		if e.can(ResponseBodyRead) || e.can(ResponseMessagesRead) {
			return true
		}
	}
	return false
}

// FailOpen reports whether every participant whose hooks pass the filter fails
// open, so an unprocessable unit may be forwarded untouched.
func (x *Exchange) FailOpen(filter func(*Extension) bool) bool {
	for _, e := range x.parts {
		if filter(e) && !e.FailOpen {
			return false
		}
	}
	return true
}

// BodyReaders selects participants that read the whole request body.
func BodyReaders(e *Extension) bool {
	return e.has(OnRequestBody) || (e.has(BeforeSend) && e.can(RequestBodyRead))
}

// ResponseBodyReaders selects participants that read the whole response body.
func ResponseBodyReaders(e *Extension) bool { return e.has(OnResponseBody) }

// MessageReaders selects participants that receive messages of f in d.
func MessageReaders(d Direction, f Framing) func(*Extension) bool {
	return func(e *Extension) bool {
		return (e.has(OnMessage) || e.has(OnStreamEnd)) && e.frames(f) && e.readsMessages(d)
	}
}

// Uncovered returns a required participant that inspects content travelling
// in d but would not see it in framing f, so letting it through would bypass
// the participant. An empty framing stands for a whole, buffered body.
func (x *Exchange) Uncovered(d Direction, f Framing) *Extension {
	for _, e := range x.parts {
		if !e.Required {
			continue
		}
		var cares, covers bool
		if d == Request {
			cares = e.can(RequestBodyRead) || e.can(RequestMessagesRead)
			covers = f == "" && (e.has(OnRequestBody) || (e.has(BeforeSend) && e.can(RequestBodyRead)))
		} else {
			cares = e.can(ResponseBodyRead) || e.can(ResponseMessagesRead)
			covers = f == "" && e.has(OnResponseBody)
		}
		if f != "" {
			covers = e.has(OnMessage) && e.frames(f) && e.readsMessages(d)
		}
		if cares && !covers {
			return e
		}
	}
	return nil
}

func (x *Exchange) ordered(d Direction, h Hook) []*Extension {
	list := make([]*Extension, 0, len(x.parts))
	if d == Response {
		for i := len(x.parts) - 1; i >= 0; i-- {
			list = append(list, x.parts[i])
		}
	} else {
		list = append(list, x.parts...)
	}
	if h == BeforeSend {
		var required, rest []*Extension
		for _, e := range list {
			if e.Required {
				required = append(required, e)
			} else {
				rest = append(rest, e)
			}
		}
		list = append(required, rest...)
	}
	return list
}

var errInvalid = errors.New("invalid result")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errInvalid, fmt.Sprintf(format, args...))
}

func (x *Exchange) call(ctx context.Context, e *Extension, hook Hook, in *Input) (*Result, error) {
	in.Contract = ContractVersion
	in.Hook = hook
	in.ID = x.ID
	in.Route = x.Route
	x.mu.Lock()
	in.State = x.state[e.ID]
	if !slices.Contains(x.executed, e.ID) {
		x.executed = append(x.executed, e.ID)
	}
	x.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()
	res, err := e.Runner.Run(cctx, hook, in)
	if err != nil {
		if errors.Is(err, ErrSaturated) {
			return nil, err
		}
		if ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, err
	}
	if res == nil {
		res = &Result{}
	}
	if res.Op == "" {
		res.Op = OpContinue
	}
	if res.State != nil {
		if len(*res.State) > x.limits.StateBytes {
			return nil, invalid("state exceeds %d bytes", x.limits.StateBytes)
		}
		x.mu.Lock()
		x.state[e.ID] = *res.State
		x.mu.Unlock()
	}
	return res, nil
}

// fail records a failed participant. It returns nil when the participant
// fails open and processing may continue without it.
func (x *Exchange) fail(e *Extension, hook Hook, err error) *Failure {
	x.mu.Lock()
	x.failed[e.ID] = true
	x.mu.Unlock()
	if x.logf != nil {
		x.logf("extension %q failed in %s: %v", e.ID, hook, err)
	}
	if e.FailOpen {
		return nil
	}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrTimeout):
		status = http.StatusGatewayTimeout
	case errors.Is(err, ErrSaturated):
		status = http.StatusServiceUnavailable
	}
	return &Failure{Extension: e.ID, Status: status, Required: e.Required, Err: err}
}

func (x *Exchange) requestView(e *Extension, st *RequestState) *RequestView {
	v := &RequestView{Method: st.Method, Path: st.Path, Query: RedactQuery(st.Query), Headers: VisibleHeaders(st.Header)}
	if st.HasBody && e.can(RequestBodyRead) {
		v.Body = NewBody(st.Body)
	}
	return v
}

// Request runs onRequest, onRequestBody, onUpgrade or beforeSend.
func (x *Exchange) Request(ctx context.Context, hook Hook, st *RequestState) (*Reply, *Failure) {
	for _, e := range x.ordered(Request, hook) {
		if !e.has(hook) || !x.active(e) {
			continue
		}
		res, err := x.call(ctx, e, hook, &Input{Request: x.requestView(e, st)})
		if err == nil {
			var reply *Reply
			reply, err = x.applyRequest(e, hook, res, st)
			if reply != nil {
				return reply, nil
			}
		}
		if err != nil {
			if f := x.fail(e, hook, err); f != nil {
				return nil, f
			}
		}
	}
	return nil, nil
}

func (x *Exchange) applyRequest(e *Extension, hook Hook, res *Result, st *RequestState) (*Reply, error) {
	if handled, reply, err := x.applyCommon(e, hook, res); handled {
		return reply, err
	}
	switch res.Op {
	case OpReplace:
		switch hook {
		case OnRequest, OnUpgrade:
			if !e.can(RequestHeadersWrite) {
				return nil, invalid("missing %q", RequestHeadersWrite)
			}
			return nil, editHeaders(st.Header, res)
		case OnRequestBody:
			return nil, x.replaceBody(e, RequestBodyWrite, res, &st.Body, &st.BodyChanged)
		}
	case OpPatch:
		if hook == OnRequestBody {
			return nil, x.patchBody(e, RequestBodyWrite, res.Patch, &st.Body, &st.BodyChanged)
		}
	}
	return nil, invalid("operation %q is not allowed in %s", res.Op, hook)
}

func (x *Exchange) applyCommon(e *Extension, hook Hook, res *Result) (bool, *Reply, error) {
	switch res.Op {
	case OpContinue:
		return true, nil, nil
	case OpRespond:
		reply, err := x.reply(e, hook, res)
		return true, reply, err
	default:
		return false, nil, nil
	}
}

func (x *Exchange) replaceBody(e *Extension, permission Permission, res *Result, body *[]byte, changed *bool) error {
	if !e.can(permission) {
		return invalid("missing %q", permission)
	}
	b, err := res.Body.Bytes()
	if err != nil || res.Body == nil {
		return invalid("replace needs a valid body")
	}
	if int64(len(b)) > x.limits.BodyBytes {
		return invalid("body exceeds %d bytes", x.limits.BodyBytes)
	}
	*body, *changed = b, true
	return nil
}

func (x *Exchange) patchBody(e *Extension, permission Permission, ops []byte, body *[]byte, changed *bool) error {
	if !e.can(permission) {
		return invalid("missing %q", permission)
	}
	b, err := x.patch(*body, ops, x.limits.BodyBytes)
	if err != nil {
		return err
	}
	*body, *changed = b, true
	return nil
}

func editHeaders(h http.Header, res *Result) error {
	next := h.Clone()
	if err := EditHeaders(next, res.Headers, res.RemoveHeaders); err != nil {
		return invalid("%v", err)
	}
	for k := range h {
		delete(h, k)
	}
	for k, v := range next {
		h[k] = v
	}
	return nil
}

func (x *Exchange) patch(doc []byte, ops []byte, limit int64) ([]byte, error) {
	if len(ops) == 0 {
		return nil, invalid("patch is empty")
	}
	p, err := jsonpatch.DecodePatch(ops)
	if err != nil {
		return nil, invalid("patch: %v", err)
	}
	out, err := p.Apply(doc)
	if err != nil {
		return nil, invalid("patch: %v", err)
	}
	if int64(len(out)) > limit {
		return nil, invalid("patched data exceeds %d bytes", limit)
	}
	return out, nil
}

func (x *Exchange) reply(e *Extension, hook Hook, res *Result) (*Reply, error) {
	if !e.can(Respond) {
		return nil, invalid("missing %q", Respond)
	}
	s := res.Status
	switch {
	case s >= 400 && s <= 599:
	case s >= 200 && s <= 299:
		if !e.can(RespondSuccess) {
			return nil, invalid("missing %q", RespondSuccess)
		}
		if x.noSuccess {
			return nil, invalid("a required extension inspects the response")
		}
		if x.hasRequired && (hook == OnRequest || hook == OnRequestBody || hook == OnUpgrade) {
			return nil, invalid("success is not allowed before required extensions run")
		}
	default:
		return nil, invalid("status %d is not allowed", s)
	}
	header := http.Header{}
	if err := EditHeaders(header, res.Headers, nil); err != nil {
		return nil, invalid("%v", err)
	}
	body, err := res.Body.Bytes()
	if err != nil {
		return nil, invalid("%v", err)
	}
	if int64(len(body)) > x.limits.BodyBytes {
		return nil, invalid("body exceeds %d bytes", x.limits.BodyBytes)
	}
	if header.Get("Content-Type") == "" && res.Body != nil && res.Body.JSON != nil {
		header.Set("Content-Type", "application/json")
	}
	return &Reply{Extension: e.ID, Status: s, Header: header, Body: body}, nil
}

// Response runs onResponse or onResponseBody in reverse order.
func (x *Exchange) Response(ctx context.Context, hook Hook, st *ResponseState) (*Reply, *Failure) {
	for _, e := range x.ordered(Response, hook) {
		if !e.has(hook) || !x.active(e) {
			continue
		}
		v := &ResponseView{Status: st.Status, Headers: VisibleHeaders(st.Header)}
		if st.HasBody && e.can(ResponseBodyRead) {
			v.Body = NewBody(st.Body)
		}
		res, err := x.call(ctx, e, hook, &Input{Response: v})
		if err == nil {
			var reply *Reply
			reply, err = x.applyResponse(e, hook, res, st)
			if reply != nil {
				return reply, nil
			}
		}
		if err != nil {
			if f := x.fail(e, hook, err); f != nil {
				return nil, f
			}
		}
	}
	return nil, nil
}

func (x *Exchange) applyResponse(e *Extension, hook Hook, res *Result, st *ResponseState) (*Reply, error) {
	if handled, reply, err := x.applyCommon(e, hook, res); handled {
		return reply, err
	}
	switch res.Op {
	case OpReplace:
		switch hook {
		case OnResponse:
			if !e.can(ResponseHeadersWrite) {
				return nil, invalid("missing %q", ResponseHeadersWrite)
			}
			if res.Status != 0 && (res.Status < 200 || res.Status > 599 || (res.Status >= 300 && res.Status < 400)) {
				return nil, invalid("status %d is not allowed", res.Status)
			}
			if res.Status >= 200 && res.Status < 300 && st.Status >= 400 && (!e.can(RespondSuccess) || x.noSuccess) {
				return nil, invalid("turning an error into success needs %q", RespondSuccess)
			}
			if err := editHeaders(st.Header, res); err != nil {
				return nil, err
			}
			if res.Status != 0 {
				st.Status = res.Status
			}
			return nil, nil
		case OnResponseBody:
			return nil, x.replaceBody(e, ResponseBodyWrite, res, &st.Body, &st.BodyChanged)
		}
	case OpPatch:
		if hook == OnResponseBody {
			return nil, x.patchBody(e, ResponseBodyWrite, res.Patch, &st.Body, &st.BodyChanged)
		}
	}
	return nil, invalid("operation %q is not allowed in %s", res.Op, hook)
}

// Error runs onError. It may return a recovery reply.
func (x *Exchange) Error(ctx context.Context, info ErrorInfo, recoverable bool) *Reply {
	for _, e := range x.ordered(Request, OnError) {
		if !e.has(OnError) || e.ID == info.Extension || !x.active(e) {
			continue
		}
		i := info
		res, err := x.call(ctx, e, OnError, &Input{Error: &i})
		if err == nil && res.Op == OpRespond && recoverable {
			reply, rerr := x.reply(e, OnError, res)
			if rerr == nil {
				return reply
			}
			err = rerr
		} else if err == nil && res.Op != OpContinue && res.Op != OpRespond {
			err = invalid("operation %q is not allowed in %s", res.Op, OnError)
		}
		if err != nil {
			x.fail(e, OnError, err)
		}
	}
	return nil
}

// Finish runs onComplete when the exchange completed and onClose always.
// Later calls do nothing.
func (x *Exchange) Finish(o Outcome) {
	x.mu.Lock()
	if x.finished {
		x.mu.Unlock()
		return
	}
	x.finished = true
	x.mu.Unlock()
	o.DurationMs = time.Since(x.started).Milliseconds()
	hooks := []Hook{OnClose}
	if o.Reason == "complete" {
		hooks = []Hook{OnComplete, OnClose}
	}
	for _, h := range hooks {
		for _, e := range x.ordered(Response, h) {
			if !e.has(h) {
				continue
			}
			oc := o
			if _, err := x.call(context.Background(), e, h, &Input{Outcome: &oc}); err != nil && x.logf != nil {
				x.logf("extension %q failed in %s: %v", e.ID, h, err)
			}
		}
	}
	x.mu.Lock()
	x.state = map[string]string{}
	x.mu.Unlock()
}

// Executed returns unique module IDs in order of first invocation.
func (x *Exchange) Executed() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.executed)
}
