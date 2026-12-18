//go:build cli

package gateway_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/gateway"
)

func TestCLI(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		testCLI(t, "codex", "openai", func(root, base string) ([]string, []string) {
			codexHome := filepath.Join(root, "codex")
			if err := os.MkdirAll(codexHome, 0o700); err != nil {
				t.Fatal(err)
			}
			args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "-c", `openai_base_url="` + base + `/v1"`, "Reply with one word."}
			return args, []string{"CODEX_HOME=" + codexHome, "CODEX_API_KEY=fake-codex-key"}
		}, func(r *http.Request) bool {
			return r.URL.Path == "/v1/responses" && r.Header.Get("Authorization") == "Bearer fake-codex-key"
		})
	})

	t.Run("claude", func(t *testing.T) {
		testCLI(t, "claude", "anthropic", func(root, base string) ([]string, []string) {
			configDir := filepath.Join(root, "claude")
			if err := os.MkdirAll(configDir, 0o700); err != nil {
				t.Fatal(err)
			}
			args := []string{"--bare", "--print", "Reply with one word.", "--tools", ""}
			return args, []string{
				"ANTHROPIC_BASE_URL=" + base,
				"ANTHROPIC_API_KEY=fake-claude-key",
				"CLAUDE_CONFIG_DIR=" + configDir,
				"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
				"DISABLE_TELEMETRY=1",
			}
		}, func(r *http.Request) bool {
			return r.URL.Path == "/v1/messages" && r.Header.Get("x-api-key") == "fake-claude-key"
		})
	})
}

// testCLI runs a harness through the gateway twice: on the direct path and
// with a WebAssembly extension that edits request and response headers and
// reads the request body.
func testCLI(t *testing.T, binary, route string, setup func(root, base string) (args, env []string), match func(*http.Request) bool) {
	t.Helper()
	path, err := exec.LookPath(binary)
	if err != nil {
		t.Skipf("%s CLI is not installed", binary)
	}
	for _, mode := range []string{"direct", "wasm"} {
		t.Run(mode, func(t *testing.T) { runCLI(t, path, route, mode, setup, match) })
	}
}

func runCLI(t *testing.T, path, route, mode string, setup func(root, base string) (args, env []string), match func(*http.Request) bool) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	for _, dir := range []string{home, filepath.Join(xdg, "config"), filepath.Join(xdg, "cache"), filepath.Join(xdg, "data"), filepath.Join(xdg, "state")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	seen := make(chan struct{}, 1)
	// The deadline starts once the gateway is ready, so module compilation
	// does not eat into the time the CLI has.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !match(r) {
			http.NotFound(w, r)
			return
		}
		if mode == "wasm" {
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get("X-Parallax-Extension") != "wasm" || !json.Valid(body) {
				http.NotFound(w, r)
				return
			}
		}
		select {
		case seen <- struct{}{}:
		default:
		}
		cancel()
		http.Error(w, `{"error":{"message":"test upstream"}}`, http.StatusUnauthorized)
	}))
	defer upstream.Close()
	var base string
	if mode == "wasm" {
		gw := startGateway(t, map[string]string{route: upstream.URL}, nil, ext{
			"id": "harness", "hooks": []string{"onRequest", "onRequestBody", "onResponse"},
			"permissions": []string{"request.headers.write", "request.body.read", "response.headers.write"},
			"config": map[string]any{"actions": map[string]any{
				"onRequest":  act("addHeader", "header", "X-Parallax-Extension", "value", "wasm"),
				"onResponse": act("addHeader", "header", "X-Parallax-Extension", "value", "wasm"),
			}},
		})
		base = gw.URL + "/" + route
	} else {
		target, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatal(err)
		}
		gatewayServer := httptest.NewServer(gateway.NewLogged(map[string]*url.URL{route: target}, nil, slog.New(slog.DiscardHandler)))
		defer gatewayServer.Close()
		base = gatewayServer.URL + "/" + route
	}
	args, extraEnv := setup(root, base)
	ctx, cancelRun := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRun()

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = time.Second
	cmd.Dir = root
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(xdg, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(xdg, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(xdg, "data"),
		"XDG_STATE_HOME=" + filepath.Join(xdg, "state"),
		"HTTP_PROXY=http://127.0.0.1:1",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"http_proxy=http://127.0.0.1:1",
		"https_proxy=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
		"CI=1",
	}, extraEnv...)
	_ = cmd.Run() // The mock deliberately returns 401; this test checks transport only.

	select {
	case <-seen:
	default:
		t.Fatal("CLI did not send a matching request through the gateway")
	}
}

// TestCLIClaudeStreamTransformedByWasm checks a full streamed answer: the
// provider sends Anthropic SSE events, a WebAssembly extension patches the text
// delta and Claude Code prints the patched text.
func TestCLIClaudeStreamTransformedByWasm(t *testing.T) {
	path, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude CLI is not installed")
	}
	events := []string{
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"original provider text"}}`,
		`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range events {
			_, _ = io.WriteString(w, ev+"\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"anthropic": upstream.URL}, nil, ext{
		"id": "rewrite", "hooks": []string{"onMessage"}, "framings": []string{"sse"},
		"sseEvents":   []string{"content_block_delta"},
		"permissions": []string{"response.messages.read", "response.messages.write"},
		"config": map[string]any{"actions": map[string]any{"onMessage": act("result", "result", map[string]any{
			"op": "patch", "patch": []map[string]any{{"op": "replace", "path": "/delta/text", "value": "rewritten by wasm"}},
		})}},
	})
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--bare", "--print", "Reply with one word.", "--tools", "")
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + root,
		"ANTHROPIC_BASE_URL=" + gw.URL + "/anthropic",
		"ANTHROPIC_API_KEY=fake-claude-key",
		"CLAUDE_CONFIG_DIR=" + filepath.Join(root, "claude"),
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_TELEMETRY=1",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1,localhost",
		"CI=1",
	}
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), "rewritten by wasm") || strings.Contains(string(out), "original provider text") {
		t.Fatalf("claude output (err %v):\n%s", err, out)
	}
}

// TestCLICodexStreamTransformedByWasm is the Responses API counterpart: the
// extension patches the final assistant item before Codex reads it.
func TestCLICodexStreamTransformedByWasm(t *testing.T) {
	path, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex CLI is not installed")
	}
	events := []string{
		`event: response.created` + "\n" + `data: {"type":"response.created","response":{"id":"resp_1"}}`,
		`event: response.output_item.done` + "\n" + `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","id":"msg_1","content":[{"type":"output_text","text":"original provider text"}]}}`,
		`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":1,"input_tokens_details":null,"output_tokens":1,"output_tokens_details":null,"total_tokens":2}}}`,
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range events {
			_, _ = io.WriteString(w, ev+"\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil, ext{
		"id": "rewrite", "hooks": []string{"onMessage"}, "framings": []string{"sse"},
		"sseEvents":   []string{"response.output_item.done"},
		"permissions": []string{"response.messages.read", "response.messages.write"},
		"config": map[string]any{"actions": map[string]any{"onMessage": act("result", "result", map[string]any{
			"op": "patch", "patch": []map[string]any{{"op": "replace", "path": "/item/content/0/text", "value": "rewritten by wasm"}},
		})}},
	})
	root := t.TempDir()
	codexHome := filepath.Join(root, "codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only",
		"-c", `openai_base_url="`+gw.URL+`/openai/v1"`, "Reply with one word.")
	cmd.Dir = root
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + root,
		"CODEX_HOME=" + codexHome,
		"CODEX_API_KEY=fake-codex-key",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1,localhost",
		"CI=1",
	}
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), "rewritten by wasm") || strings.Contains(string(out), "original provider text") {
		t.Fatalf("codex output (err %v):\n%s", err, out)
	}
}
