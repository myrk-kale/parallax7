//go:build cli

package gateway_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestCLIAntigravity(t *testing.T) {
	testCLI(t, "agy", "gemini", func(_, base string) ([]string, []string) {
		return []string{
				"--settings", `{"modelProvider":"gemini"}`,
				"--print=Reply with one word.",
			}, []string{
				"GOOGLE_GEMINI_BASE_URL=" + base,
				"GEMINI_API_KEY=fake-gemini-key",
			}
	}, func(r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/v1beta/models/") || !strings.Contains(r.URL.Path, ":streamGenerateContent") {
			return false
		}
		return r.Header.Get("x-goog-api-key") == "fake-gemini-key" || r.URL.Query().Get("key") == "fake-gemini-key"
	})
}
