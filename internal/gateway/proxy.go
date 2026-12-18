package gateway

import (
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/myrk-kale/parallax7/internal/extension"
)

// DefaultTargets returns a fresh set of provider routes shared by the CLI and library.
func DefaultTargets() map[string]*url.URL {
	return map[string]*url.URL{
		"openai":    mustURL("https://api.openai.com"),
		"anthropic": mustURL("https://api.anthropic.com"),
		"chatgpt":   mustURL("https://chatgpt.com"),
		"gemini":    mustURL("https://generativelanguage.googleapis.com"),
		"opencode":  mustURL("https://opencode.ai"),
		"grok":      mustURL("https://cli-chat-proxy.grok.com"),
		"xai":       mustURL("https://api.x.ai"),
	}
}

func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

// New returns an HTTP handler routing requests to fixed upstream targets.
// A nil plan keeps every route on the direct pass-through path.
func New(targets map[string]*url.URL, plan *extension.Plan) http.Handler {
	return NewLogged(targets, plan, nil)
}

// NewLogged adds one access record per request when logger is set.
func NewLogged(targets map[string]*url.URL, plan *extension.Plan, logger *slog.Logger) http.Handler {
	backends := make(map[string]http.Handler, len(targets))
	transport := &http.Transport{ForceAttemptHTTP2: true}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	transport.DisableCompression = true
	transport.Proxy = nil
	var inflight chan struct{}
	if plan != nil {
		inflight = make(chan struct{}, plan.Limits.MaxInFlight)
	}
	for name, target := range targets {
		if name == "" || strings.Contains(name, "/") || target == nil || target.Scheme == "" || target.Host == "" {
			continue
		}
		upstream := *target
		direct := newProxy(name, &upstream, transport)
		var handler http.Handler = direct
		if plan != nil {
			handler = &routeHandler{name: name, target: &upstream, transport: transport, plan: plan, direct: direct, inflight: inflight}
		}
		backends[name] = http.StripPrefix("/"+name, handler)
	}
	router := newRouter(backends)
	if logger == nil {
		return router
	}
	return accessLog(router, backends, logger)
}

func newProxy(route string, upstream *url.URL, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			query := req.In.URL.RawQuery
			req.SetURL(upstream)
			req.Out.URL.RawQuery = query
		},
		Transport: transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeLocalError(w, route, http.StatusBadGateway, "upstream unavailable")
		},
	}
}
