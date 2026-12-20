package config_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myrk-kale/parallax7/internal/config"
	"github.com/myrk-kale/parallax7/internal/wasmtest"
)

var routes = map[string]bool{"openai": true, "anthropic": true}

func TestParseRejectsInvalidConfigurations(t *testing.T) {
	cases := map[string]string{
		"unknown field":          `{"version":1,"extensions":[],"extra":true}`,
		"version":                `{"version":2}`,
		"port":                   `{"version":1,"port":70000}`,
		"duplicate id":           `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"]},{"id":"a","module":"m","hooks":["onRequest"]}]}`,
		"bad id":                 `{"version":1,"extensions":[{"id":"a b","module":"m","hooks":["onRequest"]}]}`,
		"no module":              `{"version":1,"extensions":[{"id":"a","hooks":["onRequest"]}]}`,
		"no hooks":               `{"version":1,"extensions":[{"id":"a","module":"m"}]}`,
		"unknown hook":           `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onFoo"]}]}`,
		"unknown permission":     `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"permissions":["all"]}]}`,
		"unknown route":          `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"match":{"routes":["nope"]}}]}`,
		"empty match list":       `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"match":{"paths":[]}}]}`,
		"path with query":        `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"match":{"paths":["/v1?x"]}}]}`,
		"lowercase method":       `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"match":{"methods":["post"]}}]}`,
		"failure policy":         `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"failurePolicy":"maybe"}]}`,
		"body hook without read": `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequestBody"]}]}`,
		"required writer":        `{"version":1,"extensions":[{"id":"a","module":"m","required":true,"hooks":["onRequest"],"permissions":["request.headers.write"]}]}`,
		"framing without hook":   `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"framings":["sse"]}]}`,
		"unknown framing":        `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onMessage"],"permissions":["response.messages.read"],"framings":["grpc"]}]}`,
		"sse events without sse": `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onMessage"],"permissions":["response.messages.read"],"framings":["ndjson"],"sseEvents":["x"]}]}`,
		"empty fetch hosts":      `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"capabilities":{"fetch":{"hosts":[]}}}]}`,
		"fetch host with path":   `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"capabilities":{"fetch":{"hosts":["a/b"]}}}]}`,
		"bad sha256":             `{"version":1,"extensions":[{"id":"a","module":"m","sha256":"xyz","hooks":["onRequest"]}]}`,
		"timeout too long":       `{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onRequest"],"limits":{"timeoutMs":999999999}}]}`,
	}
	for name, raw := range cases {
		if _, err := config.Parse([]byte(raw), routes); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseDefaults(t *testing.T) {
	f, err := config.Parse([]byte(`{"version":1,"port":0,"extensions":[{"id":"a","module":"m","hooks":["onMessage"],"permissions":["response.messages.read"]}]}`), routes)
	if err != nil {
		t.Fatal(err)
	}
	if *f.Port != 0 || len(f.Extensions) != 1 {
		t.Fatalf("parsed %+v", f)
	}
}

func writeConfig(t *testing.T, dir string, doc map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadResolvesModulesAndChecksIntegrity(t *testing.T) {
	dir := t.TempDir()
	code := wasmtest.Read(t, wasmtest.Guest(t))
	if err := os.WriteFile(filepath.Join(dir, "guest.wasm"), code, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(code)
	ext := map[string]any{"id": "a", "module": "guest.wasm", "sha256": hex.EncodeToString(sum[:]), "hooks": []string{"onRequest"}}
	path := writeConfig(t, dir, map[string]any{"version": 1, "port": 0, "readyFile": "ready.json", "extensions": []any{ext}})
	s, err := config.Load(context.Background(), path, routes, config.Options{Cache: wasmtest.Cache()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Plan.Close()
	if s.Port != 0 || s.ReadyFile != filepath.Join(dir, "ready.json") || len(s.Plan.Select("openai", "GET", "/")) != 1 {
		t.Fatalf("settings = %+v", s)
	}

	ext["sha256"] = strings.Repeat("0", 64)
	path = writeConfig(t, dir, map[string]any{"version": 1, "extensions": []any{ext}})
	if _, err := config.Load(context.Background(), path, routes, config.Options{Cache: wasmtest.Cache()}); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("err = %v, want hash mismatch", err)
	}
}

func TestLoadRejectsMissingExportsAndConflicts(t *testing.T) {
	dir := t.TempDir()
	guest := wasmtest.Guest(t)
	for name, doc := range map[string]map[string]any{
		"missing module": {"version": 1, "extensions": []any{map[string]any{"id": "a", "module": "nope.wasm", "hooks": []string{"onRequest"}}}},
		"required bypass": {"version": 1, "extensions": []any{
			map[string]any{"id": "access", "module": guest, "required": true, "hooks": []string{"beforeSend"}, "permissions": []string{"request.body.read", "respond"}},
			map[string]any{"id": "cache", "module": guest, "hooks": []string{"onRequest"}, "permissions": []string{"respond", "respond.success"}},
		}},
		"ungranted import": {"version": 1, "extensions": []any{map[string]any{"id": "a", "module": wasmtest.Fetcher(t), "hooks": []string{"onRequest"}}}},
	} {
		path := writeConfig(t, dir, doc)
		if _, err := config.Load(context.Background(), path, routes, config.Options{Cache: wasmtest.Cache()}); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestParseBuiltinExtension(t *testing.T) {
	f, err := config.Parse([]byte(`{"version":1,"extensions":[{"id":"guard","builtin":"secrets","config":{"action":"redact"}},{"id":"budget","builtin":"compact","config":{"max_tokens":100000}}]}`), routes)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Extensions) != 2 || f.Extensions[0].Builtin != "secrets" || f.Extensions[1].Builtin != "compact" {
		t.Fatalf("parsed %+v", f.Extensions)
	}
	for name, raw := range map[string]string{
		"both module and builtin": `{"version":1,"extensions":[{"id":"a","module":"m","builtin":"secrets","hooks":["onRequest"]}]}`,
		"unknown builtin":         `{"version":1,"extensions":[{"id":"a","builtin":"nope"}]}`,
		"builtin with sha256":     `{"version":1,"extensions":[{"id":"a","builtin":"secrets","sha256":"` + strings.Repeat("a", 64) + `"}]}`,
	} {
		if _, err := config.Parse([]byte(raw), routes); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"version":1,"extensions":[{"id":"a","module":"m","hooks":["onMessage"],"permissions":["response.messages.read"],"framings":["sse"],"sseEvents":["x"]}]}`))
	f.Add([]byte(`{"version":1,"port":0,"limits":{"bodyBytes":1},"extensions":[{"id":"r","module":"m","required":true,"hooks":["beforeSend"],"permissions":["respond"]}]}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		file, err := config.Parse(raw, routes)
		if err != nil {
			return
		}
		if file.Version != config.Version {
			t.Fatal("accepted another version")
		}
		for _, e := range file.Extensions {
			if (e.Module == "" && e.Builtin == "") || (e.Module != "" && len(e.Hooks) == 0) {
				t.Fatalf("accepted incomplete extension %+v", e)
			}
		}
	})
}
