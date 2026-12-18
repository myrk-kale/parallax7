//go:build cli

package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Exercise the standalone client's key exchange, setup and bidirectional Run
// without a provider account or access to an actual model.
func TestCLICursor(t *testing.T) {
	path, err := exec.LookPath("cursor-agent")
	if err != nil {
		t.Skip("cursor-agent is not installed")
	}
	const command = "printf P7OK"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		media := r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", media)
		switch r.URL.Path {
		case "/auth/exchange_user_api_key":
			if r.Header.Get("Authorization") != "Bearer key_fixture" {
				t.Error("expected fixture API key")
			}
			io.WriteString(w, `{"accessToken":"test.token.here"}`)
		case "/aiserver.v1.AiService/GetDefaultModelForCli", "/aiserver.v1.AiService/GetUsableModels":
			io.WriteString(w, "\x0a\x06\x0a\x04auto")
		case "/agent.v1.AgentService/Run":
			if r.Header.Get("Authorization") != "Bearer test.token.here" {
				t.Error("expected fixture token")
			}
			if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
				t.Error(err)
			}
			io.WriteString(w, envelope(0, shellCall(command))+envelope(2, "{}"))
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()
	server := cursorServer(t, upstream.URL, cursorPolicy(act("denyBytes", "deny", command)))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--endpoint", server.URL+"/cursor", "--model", "auto", "--trust", "-p", "Reply OK")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + cmd.Dir, "CURSOR_API_KEY=key_fixture", "CURSOR_SKIP_UPDATE=1"}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "blocked by extension") {
		t.Fatalf("expected policy denial, got %v: %s", err, out)
	}
}
