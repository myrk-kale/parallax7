package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRunProcessHelper(t *testing.T) {
	if os.Getenv("PARALLAX7_RUN_HELPER") != "1" {
		return
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, rw, err := h.Hijack()
		if err != nil {
			return
		}
		_, _ = fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		_ = rw.Flush()
		<-r.Context().Done()
		_ = conn.Close()
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	os.Args = []string{"parallax7", "-config", os.Getenv("PARALLAX7_CONFIG")}
	if err := runWithTargets(map[string]*url.URL{"chatgpt": u}); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestRunSIGTERMWithOpenWebSocket(t *testing.T) {
	dir := t.TempDir()
	readyPath := filepath.Join(dir, "ready.json")
	config := filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"version":1,"port":0,"readyFile":%q,"extensions":[]}`, readyPath)), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunProcessHelper$")
	cmd.Env = append(os.Environ(), "PARALLAX7_RUN_HELPER=1", "PARALLAX7_CONFIG="+config, "PARALLAX7_LOG_FILE="+filepath.Join(dir, "server.jsonl"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	var processErr error
	go func() { processErr = cmd.Wait(); close(finished) }()
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-finished
	}()
	var ready struct {
		Address string `json:"address"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(readyPath)
		if err == nil && json.Unmarshal(data, &ready) == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ready.Address == "" {
		t.Fatal("gateway did not publish readiness")
	}
	conn, err := net.DialTimeout("tcp", ready.Address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = fmt.Fprintf(conn, "GET /chatgpt/ws HTTP/1.1\r\nHost: local\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("websocket status = %d", response.StatusCode)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
		if processErr != nil {
			t.Fatalf("gateway exit: %v", processErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not stop after SIGTERM")
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("websocket read after shutdown = %v, want EOF", err)
	}
	if _, err := os.Stat(readyPath); !os.IsNotExist(err) {
		t.Fatalf("readiness file still present: %v", err)
	}
}

func TestTargets(t *testing.T) {
	want := map[string]string{
		"openai":    "https://api.openai.com",
		"anthropic": "https://api.anthropic.com",
		"chatgpt":   "https://chatgpt.com",
		"gemini":    "https://generativelanguage.googleapis.com",
		"opencode":  "https://opencode.ai",
		"grok":      "https://cli-chat-proxy.grok.com",
		"xai":       "https://api.x.ai",
	}
	got := targets()
	if len(got) != len(want) {
		t.Fatalf("got %d targets, want %d", len(got), len(want))
	}
	for name, raw := range want {
		u, ok := got[name]
		if !ok {
			t.Errorf("missing target %q", name)
			continue
		}
		if u.String() != raw {
			t.Errorf("target %q = %q, want %q", name, u, raw)
		}
	}
}

func TestListenAddress(t *testing.T) {
	address, err := listenAddress(7878)
	if err != nil {
		t.Fatal(err)
	}
	if address != "127.0.0.1:7878" {
		t.Fatalf("address = %q, want 127.0.0.1:7878", address)
	}
}

func TestListenAddressAcceptsSystemPort(t *testing.T) {
	address, err := listenAddress(0)
	if err != nil || address != "127.0.0.1:0" {
		t.Fatalf("listenAddress(0) = %q, %v", address, err)
	}
}

func TestWriteReadyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ready.json")
	if err := writeReadyFile(path, "127.0.0.1:4321"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Address, URL string
		PID          int
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Address != "127.0.0.1:4321" || got.URL != "http://127.0.0.1:4321" || got.PID != os.Getpid() {
		t.Fatalf("ready file = %s", data)
	}
}

func TestListenAddressRejectsInvalidPort(t *testing.T) {
	for _, port := range []int{-1, 65536} {
		if _, err := listenAddress(port); err == nil {
			t.Errorf("listenAddress(%d) succeeded, want error", port)
		}
	}
}
