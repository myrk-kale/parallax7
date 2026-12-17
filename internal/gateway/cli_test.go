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
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex CLI is not installed")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude CLI is not installed")
	}

	root := t.TempDir()
	env := isolatedCLIEnv(root)
	for _, dir := range []string{filepath.Join(root, "home"), filepath.Join(root, "codex"), filepath.Join(root, "claude")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name, route, wantPath, wantHeader, wantValue string
		command                                      func(context.Context, string) *exec.Cmd
	}{
		{
			name: "codex", route: "openai", wantPath: "/v1/responses",
			wantHeader: "Authorization", wantValue: "Bearer fake-codex-key",
			command: func(ctx context.Context, base string) *exec.Cmd {
				return exec.CommandContext(ctx, codex, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "-c", `openai_base_url="`+base+`"`, "Reply with one word.")
			},
		},
		{
			name: "claude", route: "anthropic", wantPath: "/v1/messages",
			wantHeader: "x-api-key", wantValue: "fake-claude-key",
			command: func(ctx context.Context, base string) *exec.Cmd {
				return exec.CommandContext(ctx, claude, "--bare", "--print", "Reply with one word.", "--tools", "")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.wantPath {
					http.NotFound(w, r)
					return
				}
				if r.Header.Get(tc.wantHeader) != tc.wantValue {
					t.Errorf("expected credential header %q to be forwarded", tc.wantHeader)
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
			server := httptest.NewServer(gateway.New(map[string]*url.URL{tc.route: target}))
			defer server.Close()

			base := server.URL + "/" + tc.route
			if tc.name == "codex" {
				base += "/v1"
			}
			cmd := tc.command(ctx, base)
			cmd.Env = append(env, "ANTHROPIC_BASE_URL="+base, "ANTHROPIC_API_KEY=fake-claude-key", "OPENAI_API_KEY=fake-codex-key")
			cmd.Dir = root
			_ = cmd.Run()

			select {
			case <-seen:
			default:
				t.Fatalf("CLI did not send a request through the gateway")
			}
		})
	}
}

func isolatedCLIEnv(root string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(root, "home"),
		"CODEX_HOME=" + filepath.Join(root, "codex"),
		"CODEX_API_KEY=fake-codex-key",
		"CLAUDE_CONFIG_DIR=" + filepath.Join(root, "claude"),
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_TELEMETRY=1",
		"CI=1",
	}
}
