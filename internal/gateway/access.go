package gateway

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/myrk-kale/parallax7/internal/extension"
)

type accessWriter struct {
	recorder
	exchange *extension.Exchange
}

// ReverseProxy writes the 101 directly to the hijacked connection.
func (w *accessWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func accessLog(next http.Handler, backends map[string]http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		name, _ := route(r.URL.EscapedPath())
		if backends[name] == nil {
			name = "unknown"
		}
		out := &accessWriter{recorder: recorder{ResponseWriter: w}}
		completed := false
		defer func() {
			status := out.status
			level := slog.LevelInfo
			outcome := "complete"
			switch {
			case r.Context().Err() != nil:
				outcome = "canceled"
				level = slog.LevelWarn
			case !completed:
				outcome = "aborted"
				level = slog.LevelError
			case status >= 500:
				level = slog.LevelError
			case status >= 400:
				level = slog.LevelWarn
			case status == 0:
				status = http.StatusOK
			}
			ids := []string{}
			if out.exchange != nil {
				ids = append(ids, out.exchange.Executed()...)
			}
			logger.Log(r.Context(), level, "access", "method", r.Method, "route", name, "status", status, "duration_ms", float64(time.Since(start).Microseconds())/1000, "extensions", ids, "outcome", outcome)
		}()
		next.ServeHTTP(out, r)
		completed = true
	})
}
