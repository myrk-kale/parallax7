package extension

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	switch res.Op {
	case OpContinue:
		return nil, nil
	case OpRespond:
		return x.reply(e, hook, res)
	case OpReplace:
		switch hook {
		case OnRequest, OnUpgrade:
			if !e.can(RequestHeadersWrite) {
				return nil, invalid("missing %q", RequestHeadersWrite)
			}
			return nil, editHeaders(st.Header, res)
		case OnRequestBody:
			if !e.can(RequestBodyWrite) {
				return nil, invalid("missing %q", RequestBodyWrite)
			}
			b, err := res.Body.Bytes()
			if err != nil || res.Body == nil {
				return nil, invalid("replace needs a valid body")
			}
			if int64(len(b)) > x.limits.BodyBytes {
				return nil, invalid("body exceeds %d bytes", x.limits.BodyBytes)
			}
			st.Body, st.BodyChanged = b, true
			return nil, nil
		}
	case OpPatch:
		if hook == OnRequestBody {
			if !e.can(RequestBodyWrite) {
				return nil, invalid("missing %q", RequestBodyWrite)
			}
			b, err := x.patch(st.Body, res.Patch, x.limits.BodyBytes)
			if err != nil {
				return nil, err
			}
			st.Body, st.BodyChanged = b, true
			return nil, nil
		}
	}
	return nil, invalid("operation %q is not allowed in %s", res.Op, hook)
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
	switch res.Op {
	case OpContinue:
		return nil, nil
	case OpRespond:
		return x.reply(e, hook, res)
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
			if !e.can(ResponseBodyWrite) {
				return nil, invalid("missing %q", ResponseBodyWrite)
			}
			b, err := res.Body.Bytes()
			if err != nil || res.Body == nil {
				return nil, invalid("replace needs a valid body")
			}
			if int64(len(b)) > x.limits.BodyBytes {
				return nil, invalid("body exceeds %d bytes", x.limits.BodyBytes)
			}
			st.Body, st.BodyChanged = b, true
			return nil, nil
		}
	case OpPatch:
		if hook == OnResponseBody {
			if !e.can(ResponseBodyWrite) {
				return nil, invalid("missing %q", ResponseBodyWrite)
			}
			b, err := x.patch(st.Body, res.Patch, x.limits.BodyBytes)
			if err != nil {
				return nil, err
			}
			st.Body, st.BodyChanged = b, true
			return nil, nil
		}
	}
	return nil, invalid("operation %q is not allowed in %s", res.Op, hook)
}

// Messages runs onMessage for one stream unit. It returns the units to write
// and whether any participant changed, dropped or added units.
func (x *Exchange) Messages(ctx context.Context, msg Message) (out []Message, changed bool, abort *Aborted, f *Failure) {
	list := x.ordered(msg.Direction, OnMessage)
	out, changed, abort, f = x.process(ctx, list, 0, msg)
	return
}

func (x *Exchange) receives(e *Extension, msg Message) bool {
	if !e.has(OnMessage) || !e.frames(msg.Framing) || !e.readsMessages(msg.Direction) || !x.active(e) {
		return false
	}
	if msg.Framing == SSE && e.SSEEvents != nil {
		event := "message"
		if msg.SSE != nil && msg.SSE.Event != "" {
			event = msg.SSE.Event
		}
		return e.SSEEvents[event]
	}
	return true
}

func (x *Exchange) process(ctx context.Context, list []*Extension, from int, msg Message) ([]Message, bool, *Aborted, *Failure) {
	changed := false
	for i := from; i < len(list); i++ {
		e := list[i]
		if !x.receives(e, msg) {
			continue
		}
		m := msg
		res, err := x.call(ctx, e, OnMessage, &Input{Message: &m})
		if err == nil {
			switch res.Op {
			case OpContinue:
				continue
			case OpAbort:
				var msgs []Message
				msgs, err = x.normalizeAll(e, msg, res.Messages, false)
				if err == nil {
					return nil, true, &Aborted{Extension: e.ID, Reason: res.Reason, Messages: msgs}, nil
				}
			case OpDrop:
				if err = x.writes(e, msg.Direction); err == nil {
					return nil, true, nil, nil
				}
			case OpReplace, OpPatch:
				var next Message
				if next, err = x.rewrite(e, msg, res); err == nil {
					msg, changed = next, true
					continue
				}
			case OpEmit:
				var msgs []Message
				if msgs, err = x.normalizeAll(e, msg, res.Messages, true); err == nil {
					var out []Message
					for _, item := range msgs {
						sub, _, ab, f := x.process(ctx, list, i+1, item)
						if f != nil {
							return nil, true, nil, f
						}
						out = append(out, sub...)
						if ab != nil {
							ab.Messages = append(out, ab.Messages...)
							return nil, true, ab, nil
						}
					}
					return out, true, nil, nil
				}
			default:
				err = invalid("operation %q is not allowed in %s", res.Op, OnMessage)
			}
		}
		if f := x.fail(e, OnMessage, err); f != nil {
			return nil, true, nil, f
		}
	}
	return []Message{msg}, changed, nil, nil
}

func (x *Exchange) writes(e *Extension, d Direction) error {
	p := RequestMessagesWrite
	if d == Response {
		p = ResponseMessagesWrite
	}
	if !e.can(p) {
		return invalid("missing %q", p)
	}
	return nil
}

func (x *Exchange) rewrite(e *Extension, msg Message, res *Result) (Message, error) {
	if err := x.writes(e, msg.Direction); err != nil {
		return Message{}, err
	}
	if res.Op == OpPatch {
		data, err := msg.Data.Bytes()
		if err != nil {
			return Message{}, err
		}
		out, err := x.patch(data, res.Patch, int64(x.limits.MessageBytes))
		if err != nil {
			return Message{}, err
		}
		next := msg
		next.Data = NewBody(out)
		return next, x.checkMessage(next)
	}
	if res.Message == nil {
		return Message{}, invalid("replace needs a message")
	}
	return x.normalize(msg, *res.Message)
}

func (x *Exchange) normalizeAll(e *Extension, orig Message, msgs []Message, emitting bool) ([]Message, error) {
	if len(msgs) == 0 && !emitting {
		return nil, nil
	}
	if err := x.writes(e, orig.Direction); err != nil {
		return nil, err
	}
	if len(msgs) > x.limits.EmitCount {
		return nil, invalid("more than %d messages", x.limits.EmitCount)
	}
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		n, err := x.normalize(orig, m)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// normalize keeps the stream identity of orig and takes content from m.
func (x *Exchange) normalize(orig, m Message) (Message, error) {
	next := Message{Direction: orig.Direction, Framing: orig.Framing, Seq: orig.Seq, Data: m.Data}
	if next.Data == nil {
		return Message{}, invalid("message needs data")
	}
	switch orig.Framing {
	case SSE:
		next.SSE = m.SSE
		if next.SSE == nil {
			next.SSE = &SSEFields{}
		}
	case WebSocket:
		next.WebSocket = m.WebSocket
		if next.WebSocket == nil {
			next.WebSocket = orig.WebSocket
		}
	}
	return next, x.checkMessage(next)
}

func (x *Exchange) checkMessage(m Message) error {
	data, err := m.Data.Bytes()
	if err != nil {
		return invalid("%v", err)
	}
	if len(data) > x.limits.MessageBytes {
		return invalid("message exceeds %d bytes", x.limits.MessageBytes)
	}
	switch m.Framing {
	case SSE:
		if strings.ContainsAny(m.SSE.Event, "\r\n\x00") || (m.SSE.ID != nil && strings.ContainsAny(*m.SSE.ID, "\r\n\x00")) {
			return invalid("sse fields cannot contain line breaks")
		}
		if m.SSE.Retry != nil && *m.SSE.Retry < 0 {
			return invalid("sse retry must not be negative")
		}
	case NDJSON:
		if bytes.ContainsAny(data, "\r\n") {
			return invalid("ndjson messages cannot contain line breaks")
		}
	case WebSocket:
		if m.WebSocket == nil || (m.WebSocket.Type != "text" && m.WebSocket.Type != "binary") {
			return invalid("websocket type must be text or binary")
		}
		if m.WebSocket.Type == "text" && !utf8.Valid(data) {
			return invalid("websocket text must be UTF-8")
		}
	}
	return nil
}

// StreamEnd runs onStreamEnd when a stream in direction d ends normally.
func (x *Exchange) StreamEnd(ctx context.Context, d Direction, f Framing) ([]Message, *Aborted, *Failure) {
	list := x.ordered(d, OnStreamEnd)
	var out []Message
	for i, e := range list {
		if !e.has(OnStreamEnd) || !e.frames(f) || !e.readsMessages(d) || !x.active(e) {
			continue
		}
		res, err := x.call(ctx, e, OnStreamEnd, &Input{Message: &Message{Direction: d, Framing: f}})
		orig := Message{Direction: d, Framing: f}
		if f == WebSocket {
			orig.WebSocket = &WebSocketFields{Type: "text"}
		}
		if err == nil {
			switch res.Op {
			case OpContinue:
				continue
			case OpAbort:
				var msgs []Message
				if msgs, err = x.normalizeAll(e, orig, res.Messages, false); err == nil {
					return nil, &Aborted{Extension: e.ID, Reason: res.Reason, Messages: append(out, msgs...)}, nil
				}
			case OpEmit:
				var msgs []Message
				if msgs, err = x.normalizeAll(e, orig, res.Messages, true); err == nil {
					for _, m := range msgs {
						sub, _, ab, fail := x.process(ctx, list, i+1, m)
						if fail != nil {
							return nil, nil, fail
						}
						out = append(out, sub...)
						if ab != nil {
							ab.Messages = append(out, ab.Messages...)
							return nil, ab, nil
						}
					}
					continue
				}
			default:
				err = invalid("operation %q is not allowed in %s", res.Op, OnStreamEnd)
			}
		}
		if fail := x.fail(e, OnStreamEnd, err); fail != nil {
			return nil, nil, fail
		}
	}
	return out, nil, nil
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
