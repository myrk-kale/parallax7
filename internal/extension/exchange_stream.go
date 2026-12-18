package extension

import (
	"bytes"
	"context"
	"strings"
	"unicode/utf8"
)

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
					out, ab, f := x.emitThrough(ctx, list, i+1, msgs)
					return out, true, ab, f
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

// emitThrough runs emitted messages through the remaining onMessage hooks.
// StreamEnd uses the same path so emitted units have identical semantics.
func (x *Exchange) emitThrough(ctx context.Context, list []*Extension, from int, msgs []Message) ([]Message, *Aborted, *Failure) {
	var out []Message
	for _, item := range msgs {
		sub, _, abort, failure := x.process(ctx, list, from, item)
		if failure != nil {
			return nil, nil, failure
		}
		out = append(out, sub...)
		if abort != nil {
			abort.Messages = append(out, abort.Messages...)
			return nil, abort, nil
		}
	}
	return out, nil, nil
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
					var ab *Aborted
					var fail *Failure
					var emitted []Message
					emitted, ab, fail = x.emitThrough(ctx, list, i+1, msgs)
					if fail != nil {
						return nil, nil, fail
					}
					out = append(out, emitted...)
					if ab != nil {
						ab.Messages = append(out, ab.Messages...)
						return nil, ab, nil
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
