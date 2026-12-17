package gateway

import (
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// New returns an HTTP handler routing requests to fixed upstream targets.
func New(targets map[string]*url.URL) http.Handler {
	backends := make(map[string]http.Handler, len(targets))
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.Proxy = nil
	for name, target := range targets {
		if name == "" || strings.Contains(name, "/") || target == nil || target.Scheme == "" || target.Host == "" {
			continue
		}
		upstream := *target
		proxy := &httputil.ReverseProxy{
			Rewrite: func(req *httputil.ProxyRequest) {
				query := req.In.URL.RawQuery
				req.SetURL(&upstream)
				req.Out.URL.RawQuery = query
			},
			Transport: transport,
			ErrorLog:  log.New(io.Discard, "", 0),
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "upstream unavailable", http.StatusBadGateway)
			},
		}
		backends[name] = http.StripPrefix("/"+name, proxy)
	}
	return newRouter(backends)
}
