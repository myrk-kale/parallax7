package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

func logPath() string {
	if path := os.Getenv("PARALLAX7_LOG_FILE"); path != "" {
		return path
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "parallax7", "server.jsonl")
}

// Keep a single previous generation. Close before renaming for Windows.
type logFile struct {
	mu          sync.Mutex
	path        string
	file        *os.File
	size, limit int64
}

func openLog(path string, limit int64) (*logFile, error) {
	if path == "" {
		return nil, errors.New("no cache directory, set PARALLAX7_LOG_FILE")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	l := &logFile{path: path, limit: limit}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *logFile) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.file, l.size = f, info.Size()
	return nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, os.ErrClosed
	}
	if l.size > 0 && l.size+int64(len(p)) > l.limit {
		if err := l.rotate(); err != nil {
			fmt.Fprintln(os.Stderr, "log rotation failed, continuing on stderr:", err)
			l.file = nil
			return 0, err
		}
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *logFile) rotate() error {
	if err := l.file.Close(); err != nil {
		return err
	}
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		return err
	}
	return l.open()
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func serverLogs(args []string) error {
	flags := flag.NewFlagSet("parallax7 server logs", flag.ContinueOnError)
	watch := flags.Bool("watch", false, "follow new entries across rotation")
	lines := flags.Int("n", 20, "number of recent records")
	raw := flags.Bool("json", false, "print raw JSON lines")
	path := flags.String("log-file", logPath(), "server log path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *lines < 0 || flags.NArg() != 0 || *path == "" {
		return errors.New("usage: parallax7 server logs [--watch] [-n count] [--json] [--log-file path]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return readLogs(ctx, os.Stdout, *path, *lines, *watch, *raw)
}

func readLogs(ctx context.Context, out io.Writer, path string, n int, watch, raw bool) error {
	var file *os.File
	var reader *bufio.Reader
	var partial []byte
	initial := true
	defer func() {
		if file != nil {
			file.Close()
		}
	}()
	for {
		if file == nil {
			f, err := os.Open(path)
			if err == nil {
				file = f
				if initial {
					data, err := io.ReadAll(f)
					if err != nil {
						return err
					}
					rows := bytes.Split(data, []byte{'\n'})
					partial = bytes.Clone(rows[len(rows)-1])
					rows = rows[:len(rows)-1]
					for _, row := range rows[max(0, len(rows)-n):] {
						if err := printRecord(out, row, raw); err != nil {
							return err
						}
					}
					initial = false
				}
				reader = bufio.NewReader(f)
			} else if !watch || !errors.Is(err, os.ErrNotExist) {
				return err
			} else {
				initial = false
			}
		}
		if !watch {
			return nil
		}
		if file != nil {
			for ctx.Err() == nil {
				line, err := reader.ReadBytes('\n')
				partial = append(partial, line...)
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				if err := printRecord(out, bytes.TrimSuffix(partial, []byte{'\n'}), raw); err != nil {
					return err
				}
				partial = nil
			}
			current, err := os.Stat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			old, err := file.Stat()
			if err != nil {
				return err
			}
			if current != nil && !os.SameFile(old, current) {
				file.Close()
				file = nil
				partial = nil
				continue
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func printRecord(out io.Writer, line []byte, raw bool) error {
	var entry struct {
		Time                               time.Time
		Level, Msg, Route, Method, Outcome string
		Status                             int
		Duration                           float64 `json:"duration_ms"`
		Extensions                         []string
	}
	if raw || json.Unmarshal(line, &entry) != nil || entry.Msg != "access" {
		_, err := fmt.Fprintln(out, string(line))
		return err
	}
	_, err := fmt.Fprintf(out, "%s %-5s %s /%s %d %.3fms %s %v\n", entry.Time.Local().Format("15:04:05"), entry.Level, entry.Method, entry.Route, entry.Status, entry.Duration, entry.Outcome, entry.Extensions)
	return err
}

func newLogger(path string, level slog.Level) (*slog.Logger, func()) {
	var dst io.Writer = os.Stderr
	closeLog := func() {}
	if path != "-" {
		file, err := openLog(path, 10<<20)
		if err != nil {
			fmt.Fprintln(os.Stderr, "log file unavailable:", err)
		} else {
			dst = io.MultiWriter(os.Stderr, file)
			closeLog = func() { _ = file.Close() }
		}
	}
	return slog.New(slog.NewJSONHandler(dst, &slog.HandlerOptions{Level: level})), closeLog
}
