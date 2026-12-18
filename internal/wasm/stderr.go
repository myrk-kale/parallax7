package wasm

import (
	"io"
	"strings"
	"sync"
	"time"
)

const (
	maxStderrBytes           = 1024
	maxStderrWritesPerSecond = 50
)

// boundedStderr prevents a guest from flooding stderr with large or rapid
// writes. It sanitizes control characters and never buffers guest output.
type boundedStderr struct {
	mu     sync.Mutex
	dst    io.Writer
	window time.Time
	writes int
}

func (w *boundedStderr) Write(p []byte) (int, error) {
	n := len(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if now.Sub(w.window) >= time.Second {
		w.window, w.writes = now, 0
	}
	w.writes++
	if w.writes > maxStderrWritesPerSecond {
		return n, nil
	}
	if len(p) > maxStderrBytes {
		p = p[:maxStderrBytes]
	}
	s := strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(string(p), "?"))
	_, err := io.WriteString(w.dst, s)
	return n, err
}
