package gateway_test

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/config"
	"github.com/myrk-kale/parallax7/internal/gateway"
	"github.com/myrk-kale/parallax7/internal/stream"
	"github.com/myrk-kale/parallax7/internal/wasmtest"
)

// ext describes one test extension backed by the Go guest module.
type ext map[string]any

func act(kind string, fields ...any) map[string]any {
	a := map[string]any{"kind": kind}
	for i := 0; i+1 < len(fields); i += 2 {
		a[fields[i].(string)] = fields[i+1]
	}
	return a
}

// startGateway loads a configuration through the config package and serves
// the gateway with the given routes.
func startGateway(t *testing.T, routes map[string]string, limits map[string]any, exts ...ext) *httptest.Server {
	t.Helper()
	guest := wasmtest.Guest(t)
	list := make([]any, 0, len(exts))
	for _, e := range exts {
		if e["module"] == nil {
			e["module"] = guest
		}
		list = append(list, map[string]any(e))
	}
	doc := map[string]any{"version": 1, "extensions": list}
	if limits != nil {
		doc["limits"] = limits
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "parallax7.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	targets := map[string]*url.URL{}
	for name, raw := range routes {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		names[name], targets[name] = true, u
	}
	settings, err := config.Load(context.Background(), path, names, config.Options{Cache: wasmtest.Cache(), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(gateway.NewLogged(targets, settings.Plan, slog.New(slog.DiscardHandler)))
	if targets["cursor"] != nil {
		server.Config.Protocols = new(http.Protocols)
		server.Config.Protocols.SetHTTP1(true)
		server.Config.Protocols.SetUnencryptedHTTP2(true)
	}
	server.Start()
	t.Cleanup(func() {
		server.Close()
		_ = settings.Plan.Close()
	})
	return server
}

func post(t *testing.T, url, body string, headers ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExtensionBlocksBeforeUpstream(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil, ext{
		"id": "access", "required": true, "hooks": []string{"beforeSend"},
		"permissions": []string{"request.body.read", "respond"},
		"config": map[string]any{"actions": map[string]any{"beforeSend": act("result", "result", map[string]any{
			"op": "respond", "status": 429, "headers": map[string][]string{"Retry-After": {"30"}},
			"body": map[string]any{"json": map[string]any{"error": map[string]string{"message": "Modelo indisponível neste workspace."}}},
		})}},
	})
	res := post(t, gw.URL+"/openai/v1/responses", `{"model":"gpt-x"}`, "Authorization", "Bearer k")
	body := readAll(t, res.Body)
	if res.StatusCode != 429 || res.Header.Get("Retry-After") != "30" || res.Header.Get("Content-Type") != "application/json" ||
		!strings.Contains(body, "Modelo indisponível") {
		t.Fatalf("got %d %v %s", res.StatusCode, res.Header, body)
	}
	if calls.Load() != 0 {
		t.Fatalf("upstream called %d times", calls.Load())
	}
}

func TestExtensionsComposeBodiesInBothDirections(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readAll(t, r.Body)
		if r.Header.Get("Authorization") != "Bearer k" || r.Header.Get("X-Ext") != "added" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("upstream headers = %v", r.Header)
		}
		if r.ContentLength != int64(len(body)) {
			t.Errorf("content length %d for %d bytes", r.ContentLength, len(body))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Etag", `"v1"`)
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()
	tagger := func(id string, prio int) ext {
		return ext{
			"id": id, "priority": prio, "hooks": []string{"onRequestBody", "onResponseBody"},
			"permissions": []string{"request.body.read", "request.body.write", "response.body.read", "response.body.write"},
			"config":      map[string]any{"actions": map[string]any{"onRequestBody": act("tag", "text", id), "onResponseBody": act("tag", "text", id)}},
		}
	}
	header := ext{"id": "header", "hooks": []string{"onRequest"}, "permissions": []string{"request.headers.write"},
		"config": map[string]any{"actions": map[string]any{"onRequest": act("addHeader", "header", "X-Ext", "value", "added")}}}
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil, tagger("b", 2), tagger("a", 1), header)
	res := post(t, gw.URL+"/openai/v1/responses", `{"tags":[]}`, "Authorization", "Bearer k", "Accept-Encoding", "gzip")
	body := readAll(t, res.Body)
	if body != `{"tags":["a","b","b","a"]}` {
		t.Fatalf("body = %s", body)
	}
	if res.Header.Get("Content-Length") != fmt.Sprint(len(body)) || res.Header.Get("Etag") != "" {
		t.Fatalf("stale headers: %v", res.Header)
	}
}

func TestModuleNeverSeesCredentials(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"gemini": upstream.URL}, nil, ext{
		"id": "echo", "hooks": []string{"onRequest"}, "permissions": []string{"respond"},
		"config": map[string]any{"actions": map[string]any{"onRequest": act("echo")}},
	})
	res := post(t, gw.URL+"/gemini/v1beta/models/x:streamGenerateContent?alt=sse&key=secret-query", `{}`,
		"Authorization", "Bearer secret-auth", "X-Goog-Api-Key", "secret-header", "Cookie", "secret-cookie")
	body := readAll(t, res.Body)
	if res.StatusCode != 418 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	if strings.Contains(body, "secret") {
		t.Fatalf("module saw a credential: %s", body)
	}
	if !strings.Contains(body, `"path":"/v1beta/models/x:streamGenerateContent"`) || !strings.Contains(body, "alt=sse") {
		t.Fatalf("module did not see the request: %s", body)
	}
}

func TestRoutesWithoutMatchingExtensionsStayDirect(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL, "anthropic": upstream.URL}, nil, ext{
		"id": "echo", "hooks": []string{"onRequest"}, "permissions": []string{"respond"},
		"match":  map[string]any{"routes": []string{"anthropic"}, "paths": []string{"/v1/messages"}},
		"config": map[string]any{"actions": map[string]any{"onRequest": act("echo")}},
	})
	for _, path := range []string{"/openai/v1/messages", "/anthropic/v1/messages/count_tokens"} {
		if res := post(t, gw.URL+path, `{}`); res.StatusCode != 200 || readAll(t, res.Body) != "direct" {
			t.Fatalf("%s went through the extension", path)
		}
	}
	if res := post(t, gw.URL+"/anthropic/v1/messages", `{}`); res.StatusCode != 418 {
		t.Fatalf("matching request status = %d", res.StatusCode)
	}
}

func sseUpstream(t *testing.T, gate <-chan struct{}, events ...string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Content-Length", "")
		flusher := w.(http.Flusher)
		for i, ev := range events {
			_, _ = io.WriteString(w, ev)
			flusher.Flush()
			if i == 0 && gate != nil {
				select {
				case <-gate:
				case <-time.After(10 * time.Second):
					t.Error("client did not receive the first event before the stream ended")
				}
			}
		}
	}))
}

func TestSSEEventsAreTransformedIncrementally(t *testing.T) {
	gate := make(chan struct{})
	upstream := sseUpstream(t, gate,
		"event: response.output_text.delta\ndata: {\"delta\":\"hello\"}\n\n",
		": keepalive\n\n",
		"event: response.output_text.delta\r\ndata: wor\r\ndata: ld\r\n\r\n",
		"event: ping\ndata: 1\n\n",
		"event: response.completed\ndata: {\"done\":true}\n\n",
	)
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil,
		ext{
			"id": "upper", "hooks": []string{"onMessage"}, "framings": []string{"sse"},
			"sseEvents":   []string{"response.output_text.delta"},
			"permissions": []string{"response.messages.read", "response.messages.write"},
			"config":      map[string]any{"actions": map[string]any{"onMessage": act("upper")}},
		},
		ext{
			"id": "filter", "hooks": []string{"onMessage", "onStreamEnd"}, "framings": []string{"sse"},
			"permissions": []string{"response.messages.read", "response.messages.write"},
			"config": map[string]any{"actions": map[string]any{
				"onMessage":   act("dropEvent", "event", "ping"),
				"onStreamEnd": act("streamEnd", "text", "[END]", "event", "gateway.done"),
			}},
		},
	)
	res := post(t, gw.URL+"/openai/v1/responses", `{"stream":true}`)
	reader := bufio.NewReader(res.Body)
	first := readEvent(t, reader)
	if first != "event: response.output_text.delta\ndata: {\"DELTA\":\"HELLO\"}\n\n" {
		t.Fatalf("first event = %q", first)
	}
	close(gate)
	rest := readAll(t, reader)
	want := ": keepalive\n\n" +
		"event: response.output_text.delta\ndata: WOR\ndata: LD\n\n" +
		"event: response.completed\ndata: {\"done\":true}\n\n" +
		"event: gateway.done\ndata: [END]\n\n"
	if rest != want {
		t.Fatalf("rest = %q\nwant  %q", rest, want)
	}
}

func readEvent(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		b.WriteString(line)
		if err != nil {
			t.Fatalf("read event: %v (%q)", err, b.String())
		}
		if line == "\n" {
			return b.String()
		}
	}
}

func TestNDJSONLinesAndRequiredCoverage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, "{\"a\":1}\n\n{\"b\":2}")
	}))
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"opencode": upstream.URL}, nil, ext{
		"id": "nd", "hooks": []string{"onMessage"}, "framings": []string{"ndjson"},
		"permissions": []string{"response.messages.read", "response.messages.write"},
		"config":      map[string]any{"actions": map[string]any{"onMessage": act("emitTwice")}},
	})
	if body := readAll(t, post(t, gw.URL+"/opencode/x", "").Body); body != "{\"a\":1}\n{\"a\":1}\n\n{\"b\":2}\n{\"b\":2}" {
		t.Fatalf("body = %q", body)
	}

	// A required policy that only reads SSE refuses an NDJSON response it cannot see.
	gw = startGateway(t, map[string]string{"opencode": upstream.URL}, nil, ext{
		"id": "policy", "required": true, "hooks": []string{"onMessage"}, "framings": []string{"sse"},
		"permissions": []string{"response.messages.read"},
	})
	if res := post(t, gw.URL+"/opencode/x", ""); res.StatusCode != http.StatusBadGateway {
		t.Fatalf("uncovered stream status = %d", res.StatusCode)
	}
}

func TestRequiredStreamPolicyCannotBeBypassedByWholeBodies(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"secret"}`)
	}))
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil,
		ext{"id": "policy", "required": true, "hooks": []string{"onMessage"}, "framings": []string{"sse"}, "permissions": []string{"response.messages.read"}},
		ext{"id": "reader", "hooks": []string{"onResponseBody"}, "permissions": []string{"response.body.read"}},
	)
	if res := post(t, gw.URL+"/openai/v1/responses", "{}"); res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", res.StatusCode)
	}
}

func TestStreamAbortTruncatesResponse(t *testing.T) {
	upstream := sseUpstream(t, nil, "data: one\n\n", "data: two\n\n")
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil, ext{
		"id": "stop", "hooks": []string{"onMessage"}, "framings": []string{"sse"},
		"permissions": []string{"response.messages.read"},
		"config":      map[string]any{"actions": map[string]any{"onMessage": act("result", "result", map[string]string{"op": "abort", "reason": "blocked"})}},
	})
	res := post(t, gw.URL+"/openai/v1/responses", "")
	if _, err := io.ReadAll(res.Body); err == nil {
		t.Fatal("aborted stream ended as a success")
	}
}

func TestFailurePolicies(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, readAll(t, r.Body))
	}))
	defer upstream.Close()
	loop := func(policy string) ext {
		return ext{
			"id": "loop", "hooks": []string{"onRequestBody"}, "failurePolicy": policy,
			"permissions": []string{"request.body.read", "request.body.write"},
			"limits":      map[string]any{"timeoutMs": 100, "instances": 1},
			"config":      map[string]any{"actions": map[string]any{"onRequestBody": act("loop")}},
		}
	}
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil, loop("closed"))
	if res := post(t, gw.URL+"/openai/v1/responses", "payload"); res.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("fail closed status = %d", res.StatusCode)
	}
	if calls.Load() != 0 {
		t.Fatal("fail closed reached the upstream")
	}
	gw = startGateway(t, map[string]string{"openai": upstream.URL}, nil, loop("open"))
	if res := post(t, gw.URL+"/openai/v1/responses", "payload"); res.StatusCode != 200 || readAll(t, res.Body) != "payload" {
		t.Fatalf("fail open status = %d", res.StatusCode)
	}
}

func TestOversizedBodyFollowsPolicy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, fmt.Sprint(len(readAll(t, r.Body))))
	}))
	defer upstream.Close()
	reader := func(policy string) ext {
		return ext{"id": "r", "hooks": []string{"onRequestBody"}, "failurePolicy": policy, "permissions": []string{"request.body.read"}}
	}
	limits := map[string]any{"bodyBytes": 10}
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, limits, reader("closed"))
	if res := post(t, gw.URL+"/openai/x", strings.Repeat("x", 11)); res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("closed status = %d", res.StatusCode)
	}
	gw = startGateway(t, map[string]string{"openai": upstream.URL}, limits, reader("open"))
	if res := post(t, gw.URL+"/openai/x", strings.Repeat("x", 11)); readAll(t, res.Body) != "11" {
		t.Fatal("open policy did not forward the whole body")
	}
}

func TestOnErrorRecoversUpstreamFailure(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	gw := startGateway(t, map[string]string{"xai": deadURL}, nil, ext{
		"id": "fallback", "hooks": []string{"onError"}, "permissions": []string{"respond"},
		"config": map[string]any{"actions": map[string]any{"onError": act("result", "result", map[string]any{
			"op": "respond", "status": 503, "body": map[string]any{"text": "provider offline"},
		})}},
	})
	res := post(t, gw.URL+"/xai/v1/responses", "{}")
	if res.StatusCode != 503 || readAll(t, res.Body) != "provider offline" {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

func TestFetchCapabilityEndToEnd(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "workspace denied") }))
	defer app.Close()
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"anthropic": upstream.URL}, nil, ext{
		"id": "workspace", "module": wasmtest.Fetcher(t), "required": true, "hooks": []string{"beforeSend"},
		"permissions":  []string{"respond"},
		"capabilities": map[string]any{"fetch": map[string]any{"hosts": []string{strings.TrimPrefix(app.URL, "http://")}}},
		"config":       map[string]any{"actions": map[string]any{"beforeSend": act("fetch", "url", app.URL, "deny", "denied")}},
	})
	if res := post(t, gw.URL+"/anthropic/v1/messages", "{}"); res.StatusCode != 403 {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

func TestConcurrentStreamsKeepStateApart(t *testing.T) {
	upstream := sseUpstream(t, nil, "data: a\n\n", "data: b\n\n", "data: c\n\n")
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"openai": upstream.URL}, nil, ext{
		"id": "count", "hooks": []string{"onMessage"}, "framings": []string{"sse"},
		"permissions": []string{"response.messages.read", "response.messages.write"},
		"limits":      map[string]any{"instances": 3},
		"config":      map[string]any{"actions": map[string]any{"onMessage": act("count")}},
	})
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := http.Post(gw.URL+"/openai/v1/responses", "application/json", nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer res.Body.Close()
			body, _ := io.ReadAll(res.Body)
			if string(body) != "data: a#1\n\ndata: b#2\n\ndata: c#3\n\n" {
				t.Errorf("body = %q", body)
			}
		}()
	}
	wg.Wait()
}

// wsUpstream accepts one WebSocket connection, records what it receives and
// echoes data messages.
func wsUpstream(t *testing.T, received chan<- string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Sec-WebSocket-Extensions") != "" {
			t.Error("compression offer reached the provider")
		}
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(sum[:]), r.Header.Get("Sec-WebSocket-Protocol"))
		_ = rw.Flush()
		frames(t, rw.Reader, func(f stream.Frame) bool {
			if !f.Masked {
				t.Error("client frame reached the provider unmasked")
			}
			switch f.Opcode {
			case stream.OpPing:
				writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpPong, Payload: f.Payload}, false)
			case stream.OpClose:
				received <- "close"
				writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpClose, Payload: f.Payload}, false)
				return false
			default:
				received <- string(f.Payload)
				writeFrame(conn, stream.Frame{Fin: true, Opcode: f.Opcode, Payload: f.Payload}, false)
			}
			return true
		})
	}))
}

func frames(t *testing.T, r io.Reader, fn func(stream.Frame) bool) {
	var buf []byte
	chunk := make([]byte, 4096)
	for {
		for {
			f, n, err := stream.ParseFrame(buf, 1<<20)
			if err != nil {
				t.Errorf("parse frame: %v", err)
				return
			}
			if n == 0 {
				break
			}
			buf = buf[n:]
			if !fn(f) {
				return
			}
		}
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err != nil {
			return
		}
	}
}

func writeFrame(w io.Writer, f stream.Frame, masked bool) {
	f.Masked = masked
	_, _ = w.Write(stream.AppendFrame(nil, f, [4]byte{7, 1, 9, 3}))
}

func dialWebSocket(t *testing.T, gwURL, path string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	u, _ := url.Parse(gwURL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: codex\r\nSec-WebSocket-Extensions: permessage-deflate\r\nAuthorization: Bearer k\r\n\r\n", path, u.Host)
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn, br, res
}

func nextFrame(t *testing.T, br *bufio.Reader) stream.Frame {
	t.Helper()
	var got stream.Frame
	frames(t, br, func(f stream.Frame) bool { got = f; return false })
	return got
}

func TestWebSocketMessagesInBothDirections(t *testing.T) {
	received := make(chan string, 16)
	upstream := wsUpstream(t, received)
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"chatgpt": upstream.URL}, nil, ext{
		"id": "ws", "hooks": []string{"onMessage"}, "framings": []string{"websocket"},
		"permissions": []string{"request.messages.read", "request.messages.write", "response.messages.read", "response.messages.write"},
		"config":      map[string]any{"actions": map[string]any{"onMessage": act("append", "text", "+ext")}},
	})
	conn, br, res := dialWebSocket(t, gw.URL, "/chatgpt/backend-api/codex/responses")
	if res.StatusCode != http.StatusSwitchingProtocols || res.Header.Get("Sec-WebSocket-Protocol") != "codex" {
		t.Fatalf("handshake status %d %v", res.StatusCode, res.Header)
	}
	// A fragmented text message with a ping between the fragments.
	writeFrame(conn, stream.Frame{Opcode: stream.OpText, Payload: []byte("hel")}, true)
	writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpPing, Payload: []byte("p")}, true)
	writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpContinuation, Payload: []byte("lo")}, true)

	if f := nextFrame(t, br); f.Opcode != stream.OpPong || string(f.Payload) != "p" {
		t.Fatalf("expected pong, got %+v", f)
	}
	if got := <-received; got != "hello+ext" {
		t.Fatalf("provider received %q", got)
	}
	if f := nextFrame(t, br); f.Opcode != stream.OpText || string(f.Payload) != "hello+ext+ext" || f.Masked {
		t.Fatalf("client received %+v", f)
	}
	writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpBinary, Payload: []byte{0, 1}}, true)
	if got := <-received; got != "\x00\x01+ext" {
		t.Fatalf("provider received %q", got)
	}
	if f := nextFrame(t, br); f.Opcode != stream.OpBinary || string(f.Payload) != "\x00\x01+ext+ext" {
		t.Fatalf("client received %+v", f)
	}
	writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpClose, Payload: stream.ClosePayload(1000, "bye")}, true)
	if got := <-received; got != "close" {
		t.Fatalf("provider received %q", got)
	}
	if f := nextFrame(t, br); f.Opcode != stream.OpClose {
		t.Fatalf("client received %+v", f)
	}
}

func TestWebSocketAbortClosesWithPolicyCode(t *testing.T) {
	received := make(chan string, 16)
	upstream := wsUpstream(t, received)
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"chatgpt": upstream.URL}, nil, ext{
		"id": "block", "hooks": []string{"onMessage"}, "framings": []string{"websocket"},
		"permissions": []string{"request.messages.read"},
		"config":      map[string]any{"actions": map[string]any{"onMessage": act("result", "result", map[string]string{"op": "abort", "reason": "not allowed"})}},
	})
	conn, br, res := dialWebSocket(t, gw.URL, "/chatgpt/backend-api/codex/responses")
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", res.StatusCode)
	}
	writeFrame(conn, stream.Frame{Fin: true, Opcode: stream.OpText, Payload: []byte("secret prompt")}, true)
	f := nextFrame(t, br)
	if f.Opcode != stream.OpClose || len(f.Payload) < 2 || int(f.Payload[0])<<8|int(f.Payload[1]) != stream.ClosePolicyViolation {
		t.Fatalf("client received %+v", f)
	}
	select {
	case got := <-received:
		if got != "close" {
			t.Fatalf("provider received %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("provider was not closed")
	}
}

func TestRequiredHTTPPolicyRefusesWebSocket(t *testing.T) {
	received := make(chan string, 1)
	upstream := wsUpstream(t, received)
	defer upstream.Close()
	gw := startGateway(t, map[string]string{"chatgpt": upstream.URL}, nil, ext{
		"id": "access", "required": true, "hooks": []string{"beforeSend"}, "permissions": []string{"request.body.read", "respond"},
	})
	_, _, res := dialWebSocket(t, gw.URL, "/chatgpt/backend-api/codex/responses")
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d, want 403", res.StatusCode)
	}
}
