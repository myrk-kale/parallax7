package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/stream"
)

var errWebSocketClosed = errors.New("websocket closed by gateway")

// webSocketConn sits between the hijacked client connection and the provider
// connection after a 101 response. The reverse proxy writes client bytes with
// Write and reads provider bytes with Read, each from its own goroutine.
// Data messages are reassembled and passed through onMessage; control frames
// pass through untouched.
type webSocketConn struct {
	ctx      context.Context
	x        *extension.Exchange
	back     io.ReadWriteCloser
	max      int
	inspectC bool // client to provider
	inspectP bool // provider to client

	// Provider to client, used only by Read.
	rpending []byte
	rout     bytes.Buffer
	rasm     *stream.Assembler
	rchunk   []byte
	rerr     error
	rseq     uint64

	// Client to provider, used only by Write.
	wpending []byte
	wasm     *stream.Assembler
	wseq     uint64

	writeMu     sync.Mutex
	closeMu     sync.Mutex
	closed      bool
	clientClose []byte
	closeTimer  *time.Timer
	closeOnce   sync.Once
}

func newWebSocketConn(ctx context.Context, x *extension.Exchange, back io.ReadWriteCloser, inspectClient, inspectProvider bool) *webSocketConn {
	max := x.Limits().MessageBytes
	return &webSocketConn{
		ctx: ctx, x: x, back: back, max: max,
		inspectC: inspectClient, inspectP: inspectProvider,
		rasm: stream.NewAssembler(max), wasm: stream.NewAssembler(max),
		rchunk: make([]byte, 32<<10),
	}
}

// Read returns provider frames for the client.
func (c *webSocketConn) Read(p []byte) (int, error) {
	for c.rout.Len() == 0 {
		if c.rerr != nil {
			if frame := c.takeClientClose(); frame != nil {
				c.rout.Write(frame)
				continue
			}
			return 0, c.rerr
		}
		n, err := c.back.Read(c.rchunk)
		if c.isClosed() {
			c.rpending = append(c.rpending, c.rchunk[:n]...)
			c.consumeClose()
			n = 0
		}
		if n > 0 {
			if c.inspectP {
				c.rpending = append(c.rpending, c.rchunk[:n]...)
				c.parse(extension.Response)
			} else {
				c.rout.Write(c.rchunk[:n])
			}
		}
		if err != nil && c.rerr == nil {
			c.rerr = err
		}
	}
	return c.rout.Read(p)
}

// Write takes client frames for the provider.
func (c *webSocketConn) Write(p []byte) (int, error) {
	if c.isClosed() {
		return len(p), nil
	}
	if !c.inspectC {
		return c.writeBack(p)
	}
	c.wpending = append(c.wpending, p...)
	c.parse(extension.Request)
	return len(p), nil
}

func (c *webSocketConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.closeMu.Lock()
		if c.closeTimer != nil {
			c.closeTimer.Stop()
		}
		c.closeMu.Unlock()
		err = c.back.Close()
	})
	return err
}

// Read remains the sole reader during shutdown, even for uninspected responses.
func (c *webSocketConn) consumeClose() {
	for len(c.rpending) > 0 {
		f, n, err := stream.ParseFrame(c.rpending, c.max)
		if err != nil {
			c.rerr = err
			_ = c.Close()
			return
		}
		if n > 0 && f.Opcode == stream.OpClose {
			c.rerr = errWebSocketClosed
			_ = c.Close()
			return
		}
		if n == 0 {
			return
		}
		c.rpending = c.rpending[n:]
	}
}

func (c *webSocketConn) parse(d extension.Direction) {
	pending, asm := &c.rpending, c.rasm
	if d == extension.Request {
		pending, asm = &c.wpending, c.wasm
	}
	for !c.isClosed() {
		f, n, err := stream.ParseFrame(*pending, c.max)
		if err != nil {
			code := stream.CloseProtocolError
			if errors.Is(err, stream.ErrTooLarge) {
				code = stream.CloseTooBig
			}
			c.abort(d, code, err.Error())
			return
		}
		if n == 0 {
			return
		}
		raw := append([]byte(nil), (*pending)[:n]...)
		*pending = (*pending)[n:]
		if f.IsControl() {
			c.emitRaw(d, raw)
			continue
		}
		op, payload, done, err := asm.Add(f)
		if err != nil {
			code := stream.CloseProtocolError
			if errors.Is(err, stream.ErrTooLarge) {
				code = stream.CloseTooBig
			}
			c.abort(d, code, err.Error())
			return
		}
		if done {
			c.message(d, op, payload)
		}
	}
}

func (c *webSocketConn) message(d extension.Direction, op byte, payload []byte) {
	typ := "text"
	if op == stream.OpBinary {
		typ = "binary"
	}
	seq := &c.rseq
	if d == extension.Request {
		seq = &c.wseq
	}
	*seq++
	msg := extension.Message{Direction: d, Framing: extension.WebSocket, Seq: *seq, Data: extension.NewBody(payload), WebSocket: &extension.WebSocketFields{Type: typ}}
	out, _, abort, f := c.x.Messages(c.ctx, msg)
	switch {
	case f != nil:
		c.abort(d, stream.CloseInternalError, "extension failed")
	case abort != nil:
		c.emit(d, abort.Messages)
		reason := abort.Reason
		if reason == "" {
			reason = "blocked by extension"
		}
		c.abort(d, stream.ClosePolicyViolation, reason)
	default:
		c.emit(d, out)
	}
}

func (c *webSocketConn) emit(d extension.Direction, msgs []extension.Message) {
	for _, m := range msgs {
		data, err := m.Data.Bytes()
		if err != nil {
			continue
		}
		op := stream.OpText
		if m.WebSocket != nil && m.WebSocket.Type == "binary" {
			op = stream.OpBinary
		}
		c.emitFrame(d, stream.Frame{Fin: true, Opcode: op, Payload: data})
	}
}

// emitFrame encodes a frame for the side that receives direction d: masked
// toward the provider, unmasked toward the client.
func (c *webSocketConn) emitFrame(d extension.Direction, f stream.Frame) {
	if d == extension.Response {
		c.rout.Write(stream.AppendFrame(nil, f, [4]byte{}))
		return
	}
	f.Masked = true
	var key [4]byte
	_, _ = rand.Read(key[:])
	_, _ = c.writeBack(stream.AppendFrame(nil, f, key))
}

func (c *webSocketConn) emitRaw(d extension.Direction, raw []byte) {
	if d == extension.Response {
		c.rout.Write(raw)
		return
	}
	_, _ = c.writeBack(raw)
}

func (c *webSocketConn) writeBack(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.back.Write(p)
}

// abort closes both sides with a close frame. The client frame is delivered by
// Read once the provider connection is closed.
func (c *webSocketConn) abort(d extension.Direction, code int, reason string) {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	payload := stream.ClosePayload(code, reason)
	c.clientClose = stream.AppendFrame(nil, stream.Frame{Fin: true, Opcode: stream.OpClose, Payload: payload}, [4]byte{})
	// Cover both a blocked writer and a peer that never acknowledges Close.
	c.closeTimer = time.AfterFunc(250*time.Millisecond, func() { _ = c.Close() })
	c.closeMu.Unlock()

	var key [4]byte
	_, _ = rand.Read(key[:])
	if _, err := c.writeBack(stream.AppendFrame(nil, stream.Frame{Fin: true, Opcode: stream.OpClose, Masked: true, Payload: payload}, key)); err != nil {
		_ = c.Close()
	}
	if d == extension.Response {
		c.consumeClose()
	}
}

func (c *webSocketConn) isClosed() bool {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.closed
}

func (c *webSocketConn) takeClientClose() []byte {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	frame := c.clientClose
	c.clientClose = nil
	return frame
}
