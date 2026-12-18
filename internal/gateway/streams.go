package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"

	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/stream"
)

var errStreamAborted = errors.New("stream aborted by extension")

// unitStream splits a body into framed units, runs onMessage on each unit and
// yields the result progressively. Reads pull from the source on demand, so a
// slow reader slows the upstream.
type unitStream struct {
	ctx         context.Context
	x           *extension.Exchange
	src         io.ReadCloser
	dir         extension.Direction
	framing     extension.Framing
	max         int
	pending     []byte
	out         bytes.Buffer
	chunk       []byte
	seq         uint64
	err         error
	passthrough bool
	failure     *extension.Failure
}

func newUnitStream(ctx context.Context, x *extension.Exchange, src io.ReadCloser, d extension.Direction, f extension.Framing) *unitStream {
	return &unitStream{ctx: ctx, x: x, src: src, dir: d, framing: f, max: x.Limits().MessageBytes, chunk: make([]byte, 32<<10)}
}

func (s *unitStream) Read(p []byte) (int, error) {
	for s.out.Len() == 0 {
		if s.err != nil {
			return 0, s.err
		}
		s.fill()
	}
	return s.out.Read(p)
}

func (s *unitStream) Close() error { return s.src.Close() }

func (s *unitStream) fill() {
	if s.framing == extension.Connect {
		s.readConnect()
		return
	}
	n, err := s.src.Read(s.chunk)
	data := s.chunk[:n]
	atEOF := errors.Is(err, io.EOF)
	if err != nil && !atEOF {
		s.err = err
	}
	switch {
	case s.passthrough:
		s.out.Write(data)
	case s.framing == extension.Chunk:
		if n > 0 {
			s.unit(append([]byte(nil), data...))
		}
	default:
		s.pending = append(s.pending, data...)
		for s.err == nil && len(s.pending) > 0 {
			k := s.next(atEOF)
			if k == 0 {
				break
			}
			block := append([]byte(nil), s.pending[:k]...)
			s.pending = s.pending[k:]
			s.unit(block)
		}
		if s.err == nil && len(s.pending) > s.max {
			if !s.x.FailOpen(extension.MessageReaders(s.dir, s.framing)) {
				s.fail(&extension.Failure{Err: errors.New("stream unit exceeds the limit")})
				return
			}
			s.out.Write(s.pending)
			s.pending, s.passthrough = nil, true
		}
	}
	if atEOF && s.err == nil {
		if !s.passthrough {
			s.end()
		}
		if s.err == nil {
			s.err = io.EOF
		}
	}
}

func (s *unitStream) next(atEOF bool) int {
	if s.framing == extension.SSE {
		return stream.NextSSE(s.pending, atEOF)
	}
	return stream.NextLine(s.pending, atEOF)
}

func (s *unitStream) unit(block []byte) {
	msg := extension.Message{Direction: s.dir, Framing: s.framing}
	var term []byte
	switch s.framing {
	case extension.SSE:
		ev := stream.ParseSSE(block)
		if !ev.HasData {
			s.out.Write(block)
			return
		}
		msg.Data = extension.NewBody([]byte(ev.Data))
		msg.SSE = &extension.SSEFields{Event: ev.Event}
		if ev.HasID {
			id := ev.ID
			msg.SSE.ID = &id
		}
		if ev.HasRetry {
			retry := ev.Retry
			msg.SSE.Retry = &retry
		}
	case extension.NDJSON:
		var content []byte
		content, term = stream.SplitLine(block)
		if len(bytes.TrimSpace(content)) == 0 {
			s.out.Write(block)
			return
		}
		msg.Data = extension.NewBody(content)
	default:
		msg.Data = extension.NewBody(block)
	}
	s.seq++
	msg.Seq = s.seq
	out, changed, abort, f := s.x.Messages(s.ctx, msg)
	switch {
	case f != nil:
		s.fail(f)
	case abort != nil:
		s.write(abort.Messages, term)
		if len(abort.Messages) > 0 {
			s.err = io.EOF
		} else {
			s.err = errStreamAborted
		}
	case !changed:
		s.out.Write(block)
	default:
		s.write(out, term)
	}
}

func (s *unitStream) end() {
	out, abort, f := s.x.StreamEnd(s.ctx, s.dir, s.framing)
	switch {
	case f != nil:
		s.fail(f)
	case abort != nil:
		s.write(abort.Messages, []byte("\n"))
		if len(abort.Messages) == 0 {
			s.err = errStreamAborted
		}
	default:
		s.write(out, []byte("\n"))
	}
}

func (s *unitStream) fail(f *extension.Failure) {
	s.failure = f
	s.err = f
}

// write encodes messages for the framing. term ends NDJSON lines and is nil
// for a final line that had no terminator.
func (s *unitStream) write(msgs []extension.Message, term []byte) {
	for i, m := range msgs {
		data, err := m.Data.Bytes()
		if err != nil {
			continue
		}
		switch s.framing {
		case extension.SSE:
			ev := stream.SSEEvent{Data: string(data), HasData: true}
			if m.SSE != nil {
				ev.Event = m.SSE.Event
				if m.SSE.ID != nil {
					ev.ID, ev.HasID = *m.SSE.ID, true
				}
				if m.SSE.Retry != nil {
					ev.Retry, ev.HasRetry = *m.SSE.Retry, true
				}
			}
			s.out.Write(stream.EncodeSSE(ev))
		case extension.NDJSON:
			s.out.Write(data)
			if term != nil || i < len(msgs)-1 {
				if term == nil {
					s.out.WriteByte('\n')
				} else {
					s.out.Write(term)
				}
			}
		default:
			s.out.Write(data)
		}
	}
}

// readConnect holds a whole envelope until all required policies allow it.
// The end-stream envelope contains protocol metadata, not a protobuf message.
func (s *unitStream) readConnect() {
	var prefix [5]byte
	if _, err := io.ReadFull(s.src, prefix[:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		s.err = err
		return
	}
	size := int64(binary.BigEndian.Uint32(prefix[1:]))
	if (prefix[0] != 0 && prefix[0] != 2) || size > int64(s.max) {
		s.err = errors.New("invalid, compressed or oversized Connect envelope")
		return
	}
	data, err := io.ReadAll(io.LimitReader(s.src, size))
	if err != nil {
		s.err = err
		return
	}
	if int64(len(data)) != size {
		s.err = io.ErrUnexpectedEOF
		return
	}
	var abort *extension.Aborted
	var failure *extension.Failure
	if prefix[0] == 2 {
		_, abort, failure = s.x.StreamEnd(s.ctx, s.dir, s.framing)
	} else {
		s.seq++
		_, _, abort, failure = s.x.Messages(s.ctx, extension.Message{
			Direction: s.dir, Framing: s.framing, Seq: s.seq, Data: extension.NewBody(data),
		})
	}
	// Use a terminal Connect error rather than a reset that invites retries.
	switch {
	case failure != nil:
		prefix[0] = 2
		data = []byte(`{"error":{"code":"internal","message":"required extension failed"}}`)
	case abort != nil:
		prefix[0] = 2
		data = []byte(`{"error":{"code":"permission_denied","message":"blocked by extension"}}`)
	}
	if prefix[0] == 2 {
		binary.BigEndian.PutUint32(prefix[1:], uint32(len(data)))
		s.err = io.EOF
	}
	s.out.Write(prefix[:])
	s.out.Write(data)
}
