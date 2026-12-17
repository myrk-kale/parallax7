// Package stream frames progressive HTTP and WebSocket payloads into units.
package stream

import (
	"bytes"
	"strconv"
	"strings"
)

// SSEEvent holds the fields of one server-sent event.
type SSEEvent struct {
	Event    string
	ID       string
	HasID    bool
	Data     string
	HasData  bool
	Retry    int
	HasRetry bool
}

// Type returns the dispatched event type, which defaults to "message".
func (e SSEEvent) Type() string {
	if e.Event == "" {
		return "message"
	}
	return e.Event
}

// NextSSE returns the length of the first complete event block in buf,
// including the blank line that ends it, or 0 when more input is needed.
// At EOF a trailing block without a blank line is returned whole.
func NextSSE(buf []byte, atEOF bool) int {
	lineStart := 0
	for i := 0; i < len(buf); i++ {
		c := buf[i]
		if c != '\n' && c != '\r' {
			continue
		}
		term := 1
		if c == '\r' {
			if i+1 == len(buf) {
				if !atEOF {
					return 0
				}
			} else if buf[i+1] == '\n' {
				term = 2
			}
		}
		if i == lineStart {
			return i + term
		}
		i += term - 1
		lineStart = i + 1
	}
	if atEOF {
		return len(buf)
	}
	return 0
}

// ParseSSE parses one event block as defined by the HTML event stream format.
func ParseSSE(block []byte) SSEEvent {
	var e SSEEvent
	var data strings.Builder
	for len(block) > 0 {
		line := block
		next := len(block)
		if i := bytes.IndexAny(block, "\r\n"); i >= 0 {
			line = block[:i]
			next = i + 1
			if block[i] == '\r' && i+1 < len(block) && block[i+1] == '\n' {
				next = i + 2
			}
		}
		block = block[next:]
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], line[i+1:]
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
		}
		switch string(field) {
		case "event":
			e.Event = string(value)
		case "data":
			e.HasData = true
			data.Write(value)
			data.WriteByte('\n')
		case "id":
			if bytes.IndexByte(value, 0) < 0 {
				e.ID, e.HasID = string(value), true
			}
		case "retry":
			if n, err := strconv.Atoi(string(value)); err == nil && n >= 0 && isDigits(value) {
				e.Retry, e.HasRetry = n, true
			}
		}
	}
	e.Data = strings.TrimSuffix(data.String(), "\n")
	return e
}

func isDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(b) > 0
}

// EncodeSSE serializes an event with LF line endings and a closing blank line.
// Line breaks inside data become separate data lines.
func EncodeSSE(e SSEEvent) []byte {
	var b bytes.Buffer
	if e.Event != "" {
		b.WriteString("event: " + e.Event + "\n")
	}
	if e.HasID {
		b.WriteString("id: " + e.ID + "\n")
	}
	if e.HasRetry {
		b.WriteString("retry: " + strconv.Itoa(e.Retry) + "\n")
	}
	if e.HasData {
		for _, line := range splitLines(e.Data) {
			b.WriteString("data: " + line + "\n")
		}
	}
	b.WriteByte('\n')
	return b.Bytes()
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

// ValidSSEField reports whether s can be written as an event, id or field value.
func ValidSSEField(s string) bool {
	return !strings.ContainsAny(s, "\r\n\x00")
}
