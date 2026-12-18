package gateway_test

import (
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myrk-kale/parallax7/internal/gateway"
)

const runPath = "/cursor/agent.v1.AgentService/Run"
const protoType = "application/connect+proto"

func envelope(flags byte, data string) string {
	return string(binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(data)))) + data
}

// AgentServerMessage.exec_server_message -> ExecServerMessage.shell_args -> ShellArgs.command.
func shellCall(cmd string) string {
	field := func(tag byte, v string) string { return string([]byte{tag, byte(len(v))}) + v }
	return field(0x12, "\x08\x01"+field(0x12, field(0x0a, cmd)))
}

func cursorPolicy(action map[string]any) ext {
	return ext{
		"id":          "policy",
		"required":    true,
		"match":       ext{"routes": []string{"cursor"}},
		"hooks":       []string{"onMessage"},
		"framings":    []string{"connect"},
		"permissions": []string{"response.messages.read"},
		"config":      ext{"actions": ext{"onMessage": action}},
	}
}

func cursorServer(t *testing.T, upstream string, policy ext) *httptest.Server {
	t.Helper()
	return startGateway(t, map[string]string{"cursor": upstream}, map[string]any{"messageBytes": 128}, policy)
}

func runCursor(base, path, media string) (int, string, error) {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	c := http.Client{Transport: &http.Transport{Protocols: p}, Timeout: 5 * time.Second}
	defer c.CloseIdleConnections()
	req, _ := http.NewRequest("POST", base+path, strings.NewReader("request"))
	req.Header.Set("Content-Type", media)
	req.Header.Set("Connect-Accept-Encoding", "gzip,br")
	req.Header.Set("Authorization", "Bearer fixture")
	res, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	return res.StatusCode, string(data), err
}

func TestCursorInspection(t *testing.T) {
	const command = "printf P7OK"
	first := envelope(0, "\x0a\x00")
	end := envelope(2, "{}")
	call := envelope(0, shellCall(command))
	for _, tc := range []struct {
		name, body, deny, code string
	}{
		{"allow", call, "other", ""},
		{"deny", call, command, "permission_denied"},
		{"across messages", envelope(0, "printf ") + envelope(0, "P7OK"), command, "permission_denied"},
		{"trap", call, "", "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/agent.v1.AgentService/Run" || r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Connect-Accept-Encoding") != "" {
					t.Error("incorrect upstream request")
				}
				w.Header().Set("Content-Type", protoType)
				for _, b := range []byte(first + tc.body + end) {
					w.Write([]byte{b})
					w.(http.Flusher).Flush()
				}
			}))
			defer upstream.Close()
			policy := cursorPolicy(act("denyBytes", "deny", tc.deny))
			if tc.name == "trap" {
				policy = cursorPolicy(act("panic"))
			}
			server := cursorServer(t, upstream.URL, policy)
			status, body, err := runCursor(server.URL, runPath, protoType)
			if err != nil || status != 200 {
				t.Fatalf("status %d: %v", status, err)
			}
			if tc.code == "" {
				if body != first+tc.body+end {
					t.Fatalf("changed stream: %q", body)
				}
				return
			}
			want := first
			if tc.name == "across messages" {
				want += envelope(0, "printf ")
			}
			if tc.name == "trap" {
				want = ""
			}
			if !strings.HasPrefix(body, want) {
				t.Fatalf("missing allowed prefix: %q", body)
			}
			terminal := body[len(want):]
			if len(terminal) < 5 || terminal[0] != 2 || terminal != envelope(2, terminal[5:]) || !strings.Contains(terminal, tc.code) || strings.Contains(body, "P7OK") {
				t.Fatalf("unsafe response: %q", body)
			}
		})
	}
}

func TestCursorFailsClosed(t *testing.T) {
	if gateway.ValidateCursorPlan(nil) == nil {
		t.Fatal("accepted missing plan")
	}
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer upstream.Close()
	for _, key := range []string{"required", "framings", "match", "transport", "fallback", "beforeSend"} {
		t.Run(key, func(t *testing.T) {
			policy := cursorPolicy(act("panic"))
			path, media := runPath, protoType
			switch key {
			case "required":
				policy[key] = false
			case "framings":
				policy[key] = []string{"chunk"}
			case "match":
				policy[key] = ext{"paths": []string{"/other"}}
			case "transport":
				media = "application/grpc"
			case "fallback":
				path += "SSE"
			case "beforeSend":
				policy["hooks"] = []string{"onMessage", "beforeSend"}
				policy["config"] = ext{"actions": ext{"beforeSend": act("panic")}}
			}
			server := cursorServer(t, upstream.URL, policy)
			status, _, err := runCursor(server.URL, path, media)
			if err != nil || status < 400 || hits.Load() != 0 {
				t.Fatalf("status %d err %v hits %d", status, err, hits.Load())
			}
		})
	}
}

func TestCursorInvalidStream(t *testing.T) {
	for _, body := range []string{
		envelope(1, "gzip"), envelope(4, "unknown"),
		envelope(0, strings.Repeat("x", 129)),
		"\x00\x00\x00\x00\x09abc", "\x00",
	} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", protoType)
			io.WriteString(w, body)
		}))
		server := cursorServer(t, upstream.URL, cursorPolicy(act("denyBytes", "deny", "never")))
		_, got, err := runCursor(server.URL, runPath, protoType)
		upstream.Close()
		if err == nil || got != "" {
			t.Fatalf("invalid stream delivered: %q, %v", got, err)
		}
	}
}
