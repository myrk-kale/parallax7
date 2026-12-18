package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestRoutesAndPreservesRequestTarget(t *testing.T) {
	var gotPath, gotQuery, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotQuery = r.URL.RawQuery
		if r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("X-Forwarded-Proto") != "" {
			t.Errorf("unexpected forwarded headers: %v", r.Header)
		}
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: pass-through\n\n")
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	gateway := New(map[string]*url.URL{"openai": target}, nil)
	request := httptest.NewRequest(http.MethodPost, "/openai/chat%2Fcompletions?x=1;y=2&x=3", strings.NewReader("raw payload"))
	response := httptest.NewRecorder()
	gateway.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", response.Code, response.Body.String())
	}
	if gotPath != "/v1/chat%2Fcompletions" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if gotQuery != "x=1;y=2&x=3" {
		t.Errorf("upstream query = %q", gotQuery)
	}
	if gotBody != "raw payload" {
		t.Errorf("upstream body = %q", gotBody)
	}
	if response.Header().Get("Content-Type") != "text/event-stream" || response.Body.String() != "data: pass-through\n\n" {
		t.Errorf("response was not passed through: headers=%v body=%q", response.Header(), response.Body.String())
	}
}

func TestRouterDispatchesSelectedBackend(t *testing.T) {
	called := false
	router := newRouter(map[string]http.Handler{"openai": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.URL.RawQuery != "a=1&a=2" {
			t.Errorf("query = %q", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusAccepted)
	})})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/openai/v1/responses?a=1&a=2", nil))
	if !called || response.Code != http.StatusAccepted {
		t.Fatalf("called=%v status=%d", called, response.Code)
	}
}

func TestRouterRejectsUnknownAndConnect(t *testing.T) {
	called := false
	router := newRouter(map[string]http.Handler{"openai": http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })})
	for _, req := range []*http.Request{httptest.NewRequest(http.MethodGet, "/unknown/path", nil), httptest.NewRequest(http.MethodConnect, "http://openai:443", nil)} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s status=%d", req.Method, w.Code)
		}
	}
	if called {
		t.Fatal("backend called for rejected requests")
	}
}

func TestUpstreamErrorsAreSafe502(t *testing.T) {
	target, _ := url.Parse("http://127.0.0.1:1")
	gateway := New(map[string]*url.URL{"openai": target}, nil)
	response := httptest.NewRecorder()
	gateway.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/openai/", nil))
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", response.Code)
	}
	if strings.Contains(response.Body.String(), "127.0.0.1") {
		t.Fatalf("leaked upstream details: %q", response.Body.String())
	}
}

func TestTargets(t *testing.T) {
	want := map[string]string{
		"openai":     "https://api.openai.com",
		"anthropic":  "https://api.anthropic.com",
		"chatgpt":    "https://chatgpt.com",
		"gemini":     "https://generativelanguage.googleapis.com",
		"cloudcode":  "https://daily-cloudcode-pa.googleapis.com",
		"opencode":   "https://opencode.ai",
		"openrouter": "https://openrouter.ai",
		"grok":       "https://cli-chat-proxy.grok.com",
		"xai":        "https://api.x.ai",
	}
	got := DefaultTargets()
	if len(got) != len(want) {
		t.Fatalf("got %d targets, want %d", len(got), len(want))
	}
	for name, raw := range want {
		u, ok := got[name]
		if !ok {
			t.Errorf("missing target %q", name)
			continue
		}
		if u.String() != raw {
			t.Errorf("target %q = %q, want %q", name, u, raw)
		}
	}
}
