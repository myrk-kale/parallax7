package wasm

import (
	"bytes"
	"strings"
	"testing"
)

func TestBoundedStderrSanitizesAndCaps(t *testing.T) {
	var dst bytes.Buffer
	w := &boundedStderr{dst: &dst}
	input := strings.Repeat("x", maxStderrBytes+100) + "\x00\n"
	n, err := w.Write([]byte(input))
	if err != nil || n != len(input) {
		t.Fatalf("Write() = %d, %v", n, err)
	}
	if dst.Len() != maxStderrBytes {
		t.Fatalf("wrote %d bytes, want %d", dst.Len(), maxStderrBytes)
	}
	dst.Reset()
	if _, err = w.Write([]byte("secret\x00text\n")); err != nil {
		t.Fatal(err)
	}
	if got := dst.String(); got != "secret text\n" {
		t.Fatalf("sanitized output %q", got)
	}
}

func TestBoundedStderrRateLimit(t *testing.T) {
	var dst bytes.Buffer
	w := &boundedStderr{dst: &dst}
	for range maxStderrWritesPerSecond + 5 {
		if n, err := w.Write([]byte("x")); n != 1 || err != nil {
			t.Fatalf("Write() = %d, %v", n, err)
		}
	}
	if dst.Len() != maxStderrWritesPerSecond {
		t.Fatalf("got %d writes", dst.Len())
	}
}
