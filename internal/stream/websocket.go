package stream

import (
	"encoding/binary"
	"errors"
	"unicode/utf8"
)

// WebSocket opcodes from RFC 6455.
const (
	OpContinuation byte = 0x0
	OpText         byte = 0x1
	OpBinary       byte = 0x2
	OpClose        byte = 0x8
	OpPing         byte = 0x9
	OpPong         byte = 0xA
)

// WebSocket close codes used by the gateway.
const (
	CloseProtocolError   = 1002
	ClosePolicyViolation = 1008
	CloseTooBig          = 1009
	CloseInternalError   = 1011
)

var (
	// ErrProtocol reports a frame that violates RFC 6455.
	ErrProtocol = errors.New("websocket protocol error")
	// ErrTooLarge reports a frame or message above the configured limit.
	ErrTooLarge = errors.New("websocket message too large")
)

// Frame is one decoded WebSocket frame with an unmasked payload.
type Frame struct {
	Fin     bool
	RSV     byte
	Opcode  byte
	Masked  bool
	Payload []byte
}

// IsControl reports whether the frame is a close, ping or pong frame.
func (f Frame) IsControl() bool { return f.Opcode&0x8 != 0 }

// ParseFrame decodes the first frame in buf. It returns n == 0 and a nil error
// when buf does not yet hold a whole frame.
func ParseFrame(buf []byte, maxPayload int) (Frame, int, error) {
	if len(buf) < 2 {
		return Frame{}, 0, nil
	}
	f := Frame{
		Fin:    buf[0]&0x80 != 0,
		RSV:    (buf[0] >> 4) & 0x7,
		Opcode: buf[0] & 0xF,
		Masked: buf[1]&0x80 != 0,
	}
	switch f.Opcode {
	case OpContinuation, OpText, OpBinary, OpClose, OpPing, OpPong:
	default:
		return Frame{}, 0, ErrProtocol
	}
	n := 2
	length := uint64(buf[1] & 0x7F)
	switch length {
	case 126:
		if len(buf) < n+2 {
			return Frame{}, 0, nil
		}
		length = uint64(binary.BigEndian.Uint16(buf[n:]))
		n += 2
	case 127:
		if len(buf) < n+8 {
			return Frame{}, 0, nil
		}
		length = binary.BigEndian.Uint64(buf[n:])
		if length>>63 != 0 {
			return Frame{}, 0, ErrProtocol
		}
		n += 8
	}
	if f.IsControl() && (length > 125 || !f.Fin) {
		return Frame{}, 0, ErrProtocol
	}
	if length > uint64(maxPayload) {
		return Frame{}, 0, ErrTooLarge
	}
	var mask [4]byte
	if f.Masked {
		if len(buf) < n+4 {
			return Frame{}, 0, nil
		}
		copy(mask[:], buf[n:n+4])
		n += 4
	}
	if uint64(len(buf)-n) < length {
		return Frame{}, 0, nil
	}
	f.Payload = append([]byte(nil), buf[n:n+int(length)]...)
	if f.Masked {
		for i := range f.Payload {
			f.Payload[i] ^= mask[i%4]
		}
	}
	return f, n + int(length), nil
}

// AppendFrame encodes f after dst. When f.Masked is set the payload is masked
// with key, as required for frames sent by a client.
func AppendFrame(dst []byte, f Frame, key [4]byte) []byte {
	b0 := f.Opcode & 0xF
	if f.Fin {
		b0 |= 0x80
	}
	b0 |= (f.RSV & 0x7) << 4
	dst = append(dst, b0)
	var maskBit byte
	if f.Masked {
		maskBit = 0x80
	}
	switch n := len(f.Payload); {
	case n <= 125:
		dst = append(dst, maskBit|byte(n))
	case n <= 0xFFFF:
		dst = append(dst, maskBit|126)
		dst = binary.BigEndian.AppendUint16(dst, uint16(n))
	default:
		dst = append(dst, maskBit|127)
		dst = binary.BigEndian.AppendUint64(dst, uint64(n))
	}
	if !f.Masked {
		return append(dst, f.Payload...)
	}
	dst = append(dst, key[:]...)
	start := len(dst)
	dst = append(dst, f.Payload...)
	for i := range f.Payload {
		dst[start+i] ^= key[i%4]
	}
	return dst
}

// ClosePayload builds a close frame payload with a code and a UTF-8 reason
// truncated to the 123 bytes allowed in a control frame.
func ClosePayload(code int, reason string) []byte {
	for len(reason) > 123 {
		_, size := utf8.DecodeLastRuneInString(reason)
		reason = reason[:len(reason)-size]
	}
	p := binary.BigEndian.AppendUint16(nil, uint16(code))
	return append(p, reason...)
}

// Assembler joins data frames into whole messages with a size limit.
type Assembler struct {
	max     int
	opcode  byte
	payload []byte
	active  bool
}

// NewAssembler returns an assembler for messages up to max bytes.
func NewAssembler(max int) *Assembler { return &Assembler{max: max} }

// Add consumes one data frame. It returns the message opcode and payload when
// the frame completes a message.
func (a *Assembler) Add(f Frame) (opcode byte, payload []byte, done bool, err error) {
	if f.IsControl() || f.RSV != 0 {
		return 0, nil, false, ErrProtocol
	}
	if f.Opcode == OpContinuation {
		if !a.active {
			return 0, nil, false, ErrProtocol
		}
	} else {
		if a.active {
			return 0, nil, false, ErrProtocol
		}
		a.active, a.opcode, a.payload = true, f.Opcode, nil
	}
	if len(a.payload)+len(f.Payload) > a.max {
		return 0, nil, false, ErrTooLarge
	}
	a.payload = append(a.payload, f.Payload...)
	if !f.Fin {
		return 0, nil, false, nil
	}
	opcode, payload = a.opcode, a.payload
	a.active, a.opcode, a.payload = false, 0, nil
	if opcode == OpText && !utf8.Valid(payload) {
		return 0, nil, false, ErrProtocol
	}
	return opcode, payload, true, nil
}
