// Package gateway routes requests by their first path segment.
package gateway

import (
	"net/http"
	"strings"
)

// route returns the path prefix selecting a backend.
func route(path string) (string, bool) {
	if !strings.HasPrefix(path, "/") {
		return "", false
	}
	segment, _, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok || segment == "" {
		return "", false
	}
	return segment, true
}

func newRouter(backends map[string]http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			http.NotFound(w, r)
			return
		}
		name, ok := route(r.URL.EscapedPath())
		if !ok {
			http.NotFound(w, r)
			return
		}
		backend := backends[name]
		if backend == nil {
			http.NotFound(w, r)
			return
		}
		backend.ServeHTTP(w, r)
	})
}
