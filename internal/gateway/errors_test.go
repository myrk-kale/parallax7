package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestLocalErrorsUseProviderEnvelope(t *testing.T) {
	for _, tc := range []struct{ route, wantType string }{{"openai", "server_error"}, {"anthropic", "api_error"}} {
		t.Run(tc.route, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeLocalError(w, tc.route, 503, "gateway saturated")
			if w.Code != 503 || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("response status/header: %d %v", w.Code, w.Header())
			}
			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if tc.route == "anthropic" {
				if got["type"] != "error" || got["error"].(map[string]any)["type"] != tc.wantType {
					t.Fatalf("body = %v", got)
				}
			} else if got["error"].(map[string]any)["type"] != tc.wantType {
				t.Fatalf("body = %v", got)
			}
		})
	}
}

func TestDirectProxyFailureUsesProviderEnvelope(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream.Close()
	server := httptest.NewServer(New(map[string]*url.URL{"anthropic": target}, nil))
	defer server.Close()
	resp, err := http.Get(server.URL + "/anthropic/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway || got["type"] != "error" || got["error"].(map[string]any)["type"] != "api_error" {
		t.Fatalf("proxy error: status=%d body=%v", resp.StatusCode, got)
	}
}
