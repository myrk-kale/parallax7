package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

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
