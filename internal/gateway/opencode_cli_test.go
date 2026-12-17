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
		name, provider, model, apiBase, apiPath string
	}{
		{"zen", "opencode", "opencode/big-pickle", "/inference/openai/v1", "/inference/openai/v1/chat/completions"},
		{"go", "opencode-go", "opencode-go/kimi-k3", "/inference/go/openai/v1", "/inference/go/openai/v1/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCLI(t, "opencode", "opencode", func(root, base string) ([]string, []string) {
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
					"OPENCODE_API_KEY=fake-opencode-key",
					"OPENCODE_DISABLE_AUTOUPDATE=1",
					"OPENCODE_DISABLE_LSP_DOWNLOAD=1",
				}
			}, func(r *http.Request) bool {
				return r.Method == http.MethodPost && r.URL.Path == tc.apiPath &&
					r.Header.Get("Authorization") == "Bearer fake-opencode-key" &&
					(tc.name != "go" || r.Header.Get("x-opencode-session") != "")
			})
		})
	}
}
