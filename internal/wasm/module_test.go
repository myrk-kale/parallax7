package wasm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
	"github.com/myrk-kale/parallax7/internal/wasm"
	"github.com/myrk-kale/parallax7/internal/wasmtest"
)

func load(t *testing.T, path string, actions map[string]any, mutate ...func(*wasm.Options)) *wasm.Module {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{"actions": actions})
	if err != nil {
		t.Fatal(err)
	}
	opts := wasm.Options{ID: "test", Config: cfg, Cache: wasmtest.Cache(), Instances: 2, MemoryBytes: 64 << 20}
	for _, m := range mutate {
		m(&opts)
	}
	mod, err := wasm.Load(context.Background(), wasmtest.Read(t, path), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mod.Close(context.Background()) })
	return mod
}

func run(t *testing.T, mod *wasm.Module, hook extension.Hook, timeout time.Duration) (*extension.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return mod.Run(ctx, hook, &extension.Input{Contract: 1, Hook: hook, ID: "req", Route: "openai", State: "s1"})
}

func TestRunPassesEnvelopeAndDecodesResult(t *testing.T) {
	mod := load(t, wasmtest.Guest(t), map[string]any{"onRequest": map[string]any{"kind": "echo"}})
	res, err := run(t, mod, extension.OnRequest, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Op != extension.OpRespond || res.Status != 418 {
		t.Fatalf("result = %+v", res)
	}
	if m := mod.Metrics(); m.ID != "test" || m.Calls != 1 || m.Errors != 0 || m.InputBytes == 0 || m.OutputBytes == 0 || m.TotalDuration != m.MaxDuration || m.InFlight != 0 {
		t.Fatalf("metrics: %+v", m)
	}
	var in extension.Input
	if err := json.Unmarshal(res.Body.JSON, &in); err != nil {
		t.Fatal(err)
	}
	if in.Contract != 1 || in.Hook != extension.OnRequest || in.Route != "openai" || in.State != "s1" {
		t.Fatalf("module saw %+v", in)
	}
}

func TestRunWithoutActionContinues(t *testing.T) {
	mod := load(t, wasmtest.Guest(t), nil)
	res, err := run(t, mod, extension.OnMessage, 5*time.Second)
	if err != nil || res.Op != extension.OpContinue {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

func TestFaultyCallsDiscardInstance(t *testing.T) {
	for _, kind := range []string{"loop", "oom", "panic", "badResult", "outOfRange"} {
		t.Run(kind, func(t *testing.T) {
			mod := load(t, wasmtest.Guest(t), map[string]any{
				"onRequest": map[string]any{"kind": kind},
				"onClose":   map[string]any{"kind": "result", "result": map[string]string{"op": "continue"}},
			}, func(o *wasm.Options) { o.Instances = 1 })
			if _, err := run(t, mod, extension.OnRequest, 300*time.Millisecond); err == nil {
				t.Fatal("faulty call succeeded")
			}
			res, err := run(t, mod, extension.OnClose, 5*time.Second)
			if err != nil || res.Op != extension.OpContinue {
				t.Fatalf("module did not recover: %+v, %v", res, err)
			}
		})
	}
}

func TestSaturatedPool(t *testing.T) {
	mod := load(t, wasmtest.Guest(t), map[string]any{"onRequest": map[string]any{"kind": "loop"}},
		func(o *wasm.Options) { o.Instances = 1 })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = run(t, mod, extension.OnRequest, time.Second)
	}()
	time.Sleep(100 * time.Millisecond)
	_, err := run(t, mod, extension.OnRequest, 50*time.Millisecond)
	if !errors.Is(err, extension.ErrSaturated) {
		t.Fatalf("err = %v, want saturated", err)
	}
	<-done
	if m := mod.Metrics(); m.Saturated != 1 || m.Errors != 2 || m.Calls != 2 || m.Capacity != 1 {
		t.Fatalf("metrics: %+v", m)
	}
}

func TestConcurrentCalls(t *testing.T) {
	mod := load(t, wasmtest.Guest(t), map[string]any{"onMessage": map[string]any{"kind": "upper"}})
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			text := fmt.Sprintf("msg-%d", i)
			res, err := mod.Run(ctx, extension.OnMessage, &extension.Input{Message: &extension.Message{Data: &extension.Body{Text: &text}}})
			if err != nil {
				t.Error(err)
				return
			}
			got, _ := res.Message.Data.Bytes()
			if string(got) != strings.ToUpper(text) {
				t.Errorf("got %q for %q", got, text)
			}
		}()
	}
	wg.Wait()
}

func TestCheckHook(t *testing.T) {
	mod := load(t, wasmtest.Guest(t), nil)
	if err := mod.CheckHook(extension.OnMessage); err != nil {
		t.Fatal(err)
	}
	if !mod.Exports("alloc") || mod.Exports("missing") {
		t.Fatal("unexpected exports")
	}
}

func TestLoadRejectsInvalidModules(t *testing.T) {
	ctx := context.Background()
	if _, err := wasm.Load(ctx, []byte("not wasm"), wasm.Options{}); err == nil {
		t.Fatal("loaded invalid bytes")
	}
	// A module importing fetch fails to load without the capability.
	_, err := wasm.Load(ctx, wasmtest.Read(t, wasmtest.Fetcher(t)), wasm.Options{Cache: wasmtest.Cache()})
	if err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("err = %v, want missing capability", err)
	}
	// Minimal module without the contract exports.
	empty := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	if _, err := wasm.Load(ctx, empty, wasm.Options{}); err == nil {
		t.Fatal("loaded module without contract")
	}
}

func TestFetchAllowList(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("model blocked"))
	}))
	defer app.Close()
	host := strings.TrimPrefix(app.URL, "http://")
	actions := map[string]any{"beforeSend": map[string]any{"kind": "fetch", "url": app.URL + "/allow", "deny": "blocked"}}

	mod := load(t, wasmtest.Fetcher(t), actions, func(o *wasm.Options) { o.FetchHosts = []string{host} })
	res, err := run(t, mod, extension.BeforeSend, 5*time.Second)
	if err != nil || res.Op != extension.OpRespond || res.Status != 403 {
		t.Fatalf("allowed fetch result = %+v, %v", res, err)
	}

	actions["beforeSend"] = map[string]any{"kind": "fetch", "url": app.URL + "/allow", "deny": "error"}
	other := load(t, wasmtest.Fetcher(t), actions, func(o *wasm.Options) { o.FetchHosts = []string{"127.0.0.1:1"} })
	res, err = run(t, other, extension.BeforeSend, 5*time.Second)
	if err != nil || res.Op != extension.OpRespond {
		t.Fatalf("denied fetch result = %+v, %v", res, err)
	}
	body, _ := res.Body.Bytes()
	if !strings.Contains(string(body), "host not allowed") {
		t.Fatalf("fetch outside the allow list returned %q", body)
	}
}

func TestLogIsSanitizedAndLimited(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	mod := load(t, wasmtest.Guest(t), map[string]any{"onRequest": map[string]any{"kind": "log", "text": "line\nbreak"}},
		func(o *wasm.Options) {
			o.Logf = func(format string, args ...any) {
				mu.Lock()
				lines = append(lines, fmt.Sprintf(format, args...))
				mu.Unlock()
			}
		})
	for range 60 {
		if _, err := run(t, mod, extension.OnRequest, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 || len(lines) > 50 {
		t.Fatalf("got %d log lines, want 1..50", len(lines))
	}
	if strings.Contains(lines[0], "\n") || !strings.Contains(lines[0], "line break") {
		t.Fatalf("log line = %q", lines[0])
	}
}
