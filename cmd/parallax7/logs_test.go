package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogLevelAndTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "logs")
	logger, closeLog := newLogger(path, slog.LevelWarn)
	logger.Info("not recorded")
	logger.Warn("first")
	logger.Error("access", "method", "POST", "route", "anthropic", "status", 502, "extensions", []string{"audit"})
	closeLog()
	var buf bytes.Buffer
	if err := readLogs(t.Context(), &buf, path, 1, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "POST /anthropic 502") || !strings.Contains(buf.String(), "audit") || strings.Contains(buf.String(), "first") {
		t.Fatal(buf.String())
	}
	buf.Reset()
	if err := readLogs(t.Context(), &buf, path, 20, false, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "not recorded") || strings.Count(buf.String(), "\n") != 2 {
		t.Fatal(buf.String())
	}
}

func TestWatchRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs")
	file, err := openLog(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	write := func(line string) {
		t.Helper()
		if _, err := fmt.Fprintln(file, line); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	done := make(chan error, 1)
	go func() { err := readLogs(ctx, w, path, 1, true, true); w.CloseWithError(err); done <- err }()
	check := func(want string) {
		t.Helper()
		got := make([]byte, len(want))
		if _, err := io.ReadFull(r, got); err != nil || string(got) != want {
			t.Fatalf("got %q, error %v", got, err)
		}
	}
	check("first\n")
	write("second")
	check("second\n")
	write("third")
	check("third\n")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(path + ".1")
	if err != nil || string(old) != "second\n" {
		t.Fatalf("backup %q: %v", old, err)
	}
}
