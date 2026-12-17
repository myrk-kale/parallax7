//go:build cli

package gateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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

func testCLI(t *testing.T, binary, route string, setup func(root, base string) (args, env []string), match func(*http.Request) bool) {
	t.Helper()
	path, err := exec.LookPath(binary)
	if err != nil {
		t.Skipf("%s CLI is not installed", binary)
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	for _, dir := range []string{home, filepath.Join(xdg, "config"), filepath.Join(xdg, "cache"), filepath.Join(xdg, "data"), filepath.Join(xdg, "state")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	seen := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !match(r) {
			http.NotFound(w, r)
			return
		}
		select {
		case seen <- struct{}{}:
		default:
		}
		cancel()
		http.Error(w, `{"error":{"message":"test upstream"}}`, http.StatusUnauthorized)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	gatewayServer := httptest.NewServer(gateway.New(map[string]*url.URL{route: target}))
	defer gatewayServer.Close()
	base := gatewayServer.URL + "/" + route
	args, extraEnv := setup(root, base)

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
