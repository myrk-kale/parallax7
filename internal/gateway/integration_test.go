package gateway_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/gateway"
)

func TestGatewayHTTPPassthrough(t *testing.T) {
	cases := []struct {
		name, route, path, body string
		headers                 map[string]string
	}{
		{"anthropic messages", "anthropic", "/v1/messages?beta=true", `{"model":"claude-test"}`, map[string]string{
			"x-api-key": "client-key", "anthropic-version": "2023-06-01", "anthropic-beta": "oauth-2025-04-20",
		}},
		{"anthropic token count", "anthropic", "/v1/messages/count_tokens", `{"model":"claude-test"}`, map[string]string{
			"Authorization": "Bearer oauth-token", "anthropic-version": "2023-06-01", "anthropic-beta": "oauth-2025-04-20",
		}},
		{"openai responses", "openai", "/v1/responses?stream=true", `{"model":"gpt-test"}`, map[string]string{
			"Authorization": "Bearer client-key",
		}},
		{"chatgpt codex responses", "chatgpt", "/backend-api/codex/responses?stream=true", `{"model":"gpt-test"}`, map[string]string{
			"Authorization": "Bearer oauth-token", "ChatGPT-Account-ID": "account-test",
		}},
		{"gemini generate content", "gemini", "/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse", `{"contents":[]}`, map[string]string{
			"x-goog-api-key": "gemini-key",
		}},
		{"cloudcode subscription", "cloudcode", "/v1internal:streamGenerateContent?alt=sse", `{"model":"gemini-test"}`, map[string]string{
			"Authorization": "Bearer oauth-token",
		}},
		{"opencode go inference", "opencode", "/inference/go/openai/v1/chat/completions", `{"model":"kimi-k3"}`, map[string]string{
			"Authorization": "Bearer opencode-key", "x-opencode-session": "session-test",
		}},
		{"opencode inference", "opencode", "/inference/openai/v1/chat/completions", `{"model":"big-pickle"}`, map[string]string{
			"Authorization": "Bearer opencode-key", "x-opencode-session": "session-test",
		}},
		{"openrouter chat completions", "openrouter", "/api/v1/chat/completions", `{"model":"deepseek/deepseek-v4.1-flash"}`, map[string]string{
			"Authorization": "Bearer openrouter-key",
		}},
		{"grok chat completions", "grok", "/v1/chat/completions", `{"model":"grok-test"}`, map[string]string{
			"Authorization": "Bearer grok-key",
		}},
		{"xai responses", "xai", "/v1/responses", `{"model":"grok-4.6"}`, map[string]string{
			"Authorization": "Bearer xai-key",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath, wantQuery, _ := strings.Cut(tc.path, "?")
				if r.URL.Path != "/base"+wantPath || r.URL.RawQuery != wantQuery {
					t.Errorf("upstream target = %q, want path %q query %q", r.URL.String(), "/base"+wantPath, wantQuery)
				}
				got, _ := io.ReadAll(r.Body)
				if string(got) != tc.body {
					t.Errorf("body = %q, want %q", got, tc.body)
				}
				for name, want := range tc.headers {
					if got := r.Header.Get(name); got != want {
						t.Errorf("header %s = %q, want %q", name, got, want)
					}
				}
				w.Header().Set("X-Upstream", "preserved")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTeapot)
				_, _ = io.WriteString(w, `{"error":"upstream"}`)
			}))
			defer upstream.Close()

			target, _ := url.Parse(upstream.URL + "/base")
			server := httptest.NewServer(gateway.New(map[string]*url.URL{tc.route: target}, nil))
			defer server.Close()
			req, _ := http.NewRequest(http.MethodPost, server.URL+"/"+tc.route+tc.path, strings.NewReader(tc.body))
			req.Header.Set("X-Request-ID", "req-test")
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			client := &http.Client{Timeout: 3 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusTeapot || string(got) != `{"error":"upstream"}` || resp.Header.Get("X-Upstream") != "preserved" || resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("response: status=%d body=%q headers=%v", resp.StatusCode, got, resp.Header)
			}
		})
	}
}

func TestGatewayStreamsSSEIncrementally(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: last\n\n")
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	server := httptest.NewServer(gateway.New(map[string]*url.URL{"anthropic": target}, nil))
	defer server.Close()
	defer close(release)

	client := &http.Client{Timeout: 2 * time.Second}
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "data: first" {
		t.Fatalf("first SSE event = %q, err = %v", line, err)
	}
}

func TestGatewayWebSocketDuplex(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" || r.URL.RawQuery != "mode=ws" {
			t.Errorf("upstream target = %q", r.URL.String())
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream cannot hijack connection")
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		_ = rw.Flush()

		got := make([]byte, 12)
		if _, err := io.ReadFull(rw, got); err != nil {
			t.Errorf("read client frame: %v", err)
			return
		}
		want := []byte{0x82, 0x86, 1, 2, 3, 4, 'b', 'n', 'j', 'a', 'o', 'v'}
		if string(got) != string(want) {
			t.Errorf("client frame = %v, want %v", got, want)
		}
		_, _ = rw.Write([]byte{0x82, 6, 's', 'e', 'r', 'v', 'e', 'r'})
		_ = rw.Flush()
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	server := httptest.NewServer(gateway.New(map[string]*url.URL{"chatgpt": target}, nil))
	defer server.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = io.WriteString(conn, "GET /chatgpt/backend-api/codex/responses?mode=ws HTTP/1.1\r\nHost: gateway.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols || response.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("upgrade response: status=%d headers=%v", response.StatusCode, response.Header)
	}
	if _, err := conn.Write([]byte{0x82, 0x86, 1, 2, 3, 4, 'b', 'n', 'j', 'a', 'o', 'v'}); err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, 8)
	if _, err := io.ReadFull(reader, frame); err != nil {
		t.Fatalf("read upstream frame: %v", err)
	}
	if string(frame) != string([]byte{0x82, 6, 's', 'e', 'r', 'v', 'e', 'r'}) {
		t.Fatalf("server frame = %v", frame)
	}
}
