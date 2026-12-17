//go:build cli

package gateway_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestCLIGrok(t *testing.T) {
	testCLI(t, "grok", "xai", func(root, base string) ([]string, []string) {
		grokHome := filepath.Join(root, "home", ".grok")
		if err := os.MkdirAll(grokHome, 0o700); err != nil {
			t.Fatal(err)
		}
		config := `[model.parallax]
model = "grok-4.6"
base_url = "` + base + `/v1"
env_key = "XAI_API_KEY"
api_backend = "responses"
`
		if err := os.WriteFile(filepath.Join(grokHome, "config.toml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		return []string{"--no-memory", "--no-subagents", "--model", "parallax", "-p", "hello"}, []string{
			"XAI_API_KEY=fake-grok-key",
			"GROK_SHARED_DAEMON=false",
		}
	}, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == "/v1/responses" &&
			r.Header.Get("Authorization") == "Bearer fake-grok-key"
	})
}
