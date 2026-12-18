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
	hijacked bool
}

// Upgrades and tunnels write their status directly to the connection.
func (w *accessWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

func accessLog(next http.Handler, logger *slog.Logger, routeName func(*http.Request) string) http.Handler {
	if logger == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		name := routeName(r)
		if name == "" {
			name = "unknown"
		}
		out := &accessWriter{recorder: recorder{ResponseWriter: w}}
		completed := false
		defer func() {
			status := out.status
			if out.hijacked && r.Method == http.MethodConnect {
				status = http.StatusOK
			} else if out.hijacked {
				status = http.StatusSwitchingProtocols
			}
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
