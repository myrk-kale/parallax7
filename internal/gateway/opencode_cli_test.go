//go:build cli

package gateway_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestCLIOpenCode(t *testing.T) {
	for _, tc := range []struct {
		name, provider, route, keyEnv, model, apiBase string
	}{
		{"zen", "opencode", "opencode", "OPENCODE_API_KEY", "opencode/big-pickle", "/inference/openai/v1"},
		{"go", "opencode-go", "opencode", "OPENCODE_API_KEY", "opencode-go/kimi-k3", "/inference/go/openai/v1"},
		{"openrouter", "openrouter", "openrouter", "OPENROUTER_API_KEY", "openrouter/deepseek/deepseek-v4.1-flash", "/api/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCLI(t, "opencode", tc.route, func(root, base string) ([]string, []string) {
				config := map[string]any{
					"$schema": "https://opencode.ai/config.json",
					"providers": map[string]any{
						tc.provider: map[string]any{
							"settings": map[string]string{"baseURL": base + tc.apiBase},
						},
					},
				}
				configJSON, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "opencode.json"), configJSON, 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{"run", "--model", tc.model, "Reply with one word."}, []string{
					tc.keyEnv + "=fake-opencode-key",
					"OPENCODE_DISABLE_AUTOUPDATE=1",
					"OPENCODE_DISABLE_LSP_DOWNLOAD=1",
				}
			}, func(r *http.Request) bool {
				return r.Method == http.MethodPost && r.URL.Path == tc.apiBase+"/chat/completions" &&
					r.Header.Get("Authorization") == "Bearer fake-opencode-key" &&
					(tc.name != "go" || r.Header.Get("x-opencode-session") != "")
			})
		})
	}
}
