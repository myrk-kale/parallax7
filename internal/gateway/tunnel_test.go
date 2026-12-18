package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestTunnelPolicy(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	var calls []string
	handler := withTunnels(next, nil, func(_ context.Context, network, address string) (net.Conn, error) {
		calls = append(calls, network+" "+address)
		return nil, errors.New("private dial error")
	})
	for _, host := range []string{"localhost:443", "127.0.0.1:443", "api2.cursor.sh:80", "api2.cursor.sh.invalid:443", "api2.cursor.sh:443/path", "evil.cursor.sh:443", "api2.cursor.sh:443?key=secret"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodConnect, host, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("CONNECT %s = %d", host, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/openai/v1/models", nil))
	if rec.Code != http.StatusAccepted || len(calls) != 0 {
		t.Fatalf("status %d, unexpected dials %v", rec.Code, calls)
	}
	for _, host := range []string{"api2.cursor.sh:443", "api3.cursor.sh:443", "api2direct.cursor.sh:443", "cli-chat-proxy.grok.com:443"} {
		calls = nil
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodConnect, host, nil))
		if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "private") || len(calls) != 1 || calls[0] != "tcp "+host {
			t.Errorf("CONNECT %s = %d, dials %v", host, rec.Code, calls)
		}
		rec = httptest.NewRecorder()
		New(DefaultTargets(), nil).ServeHTTP(rec, httptest.NewRequest(http.MethodConnect, host, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("tunnels enabled by default for %s", host)
		}
	}
}

func TestTunnelTLS(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.Header.Get("Authorization") != "Bearer private-token" || r.Host != "api2.cursor.sh" {
			t.Error("missing TLS, credentials or original authority")
		}
		io.WriteString(w, "private-reply")
	}))
	defer origin.Close()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	handler := withTunnels(http.NotFoundHandler(), logger, func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "api2.cursor.sh:443" {
			t.Errorf("destination = %q", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, origin.Listener.Addr().String())
	})
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	proxy, _ := url.Parse(server.URL)
	transport := origin.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxy)
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DisableKeepAlives = true
	client := http.Client{Transport: transport, Timeout: 3 * time.Second}
	req, _ := http.NewRequest("POST", "https://api2.cursor.sh/private-path", strings.NewReader("private-message"))
	req.Header.Set("Authorization", "Bearer private-token")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "private-reply" {
		t.Fatalf("response %q, err %v", body, err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("tunnel did not close")
	}
	var record struct {
		Method, Route, Outcome string
		Status                 int
	}
	if json.Unmarshal(logs.Bytes(), &record) != nil || strings.Contains(logs.String(), "private") || record.Method != "CONNECT" || record.Route != "cursor" || record.Status != 200 || record.Outcome != "complete" {
		t.Fatal(logs.String())
	}
}

func TestTunnelBufferedBytesAndShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream, peer := net.Pipe()
	defer peer.Close()
	server := httptest.NewUnstartedServer(withTunnels(http.NotFoundHandler(), nil, func(context.Context, string, string) (net.Conn, error) {
		return upstream, nil
	}))
	server.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	server.Start()
	defer server.Close()
	client, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	deadline := time.Now().Add(3 * time.Second)
	client.SetDeadline(deadline)
	peer.SetDeadline(deadline)
	fmt.Fprint(client, "CONNECT api3.cursor.sh:443 HTTP/1.1\r\nHost: api3.cursor.sh:443\r\n\r\nhello")
	resp, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: "CONNECT"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("handshake %v %v", resp, err)
	}
	defer resp.Body.Close()
	first := make([]byte, 5)
	if _, err := io.ReadFull(peer, first); err != nil || string(first) != "hello" {
		t.Fatalf("first bytes %q, err %v", first, err)
	}
	cancel()
	if _, err := client.Read(first); err != io.EOF {
		t.Fatalf("client still open after shutdown: %v", err)
	}
}
