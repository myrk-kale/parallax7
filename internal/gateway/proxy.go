package gateway

import (
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/myrk-kale/parallax7/internal/extension"
)

// New returns an HTTP handler routing requests to fixed upstream targets.
// A nil plan keeps every route on the direct pass-through path.
func New(targets map[string]*url.URL, plan *extension.Plan) http.Handler {
	backends := make(map[string]http.Handler, len(targets))
	transport := http.DefaultTransport.(*http.Transport).Clone()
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
		direct := newProxy(&upstream, transport)
		var handler http.Handler = direct
		if plan != nil {
			handler = &routeHandler{name: name, target: &upstream, transport: transport, plan: plan, direct: direct, inflight: inflight}
		}
		backends[name] = http.StripPrefix("/"+name, handler)
	}
	return newRouter(backends)
}

func newProxy(upstream *url.URL, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			query := req.In.URL.RawQuery
			req.SetURL(upstream)
			req.Out.URL.RawQuery = query
		},
		Transport: transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}
}
