package gateway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// WithTunnels enables CONNECT only for fixed provider authorities. The client
// negotiates TLS with the provider, so these connections never enter a Wasm plan.
func WithTunnels(next http.Handler, logger *slog.Logger) http.Handler {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return withTunnels(next, logger, dialer.DialContext)
}

func tunnelRoute(r *http.Request) string {
	if r.ProtoMajor != 1 || r.RequestURI != r.Host || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return ""
	}
	switch r.Host {
	case "api2.cursor.sh:443", "api3.cursor.sh:443", "api2direct.cursor.sh:443":
		return "cursor"
	case "cli-chat-proxy.grok.com:443":
		return "grok"
	default:
		return ""
	}
}

func withTunnels(next http.Handler, logger *slog.Logger, dial func(context.Context, string, string) (net.Conn, error)) http.Handler {
	connect := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tunnelRoute(r) == "" {
			http.Error(w, "tunnel destination not allowed", http.StatusForbidden)
			return
		}
		upstream, err := dial(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		client, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, "tunneling unavailable", http.StatusInternalServerError)
			return
		}
		defer client.Close()
		stop := context.AfterFunc(r.Context(), func() {
			client.Close()
			upstream.Close()
		})
		defer stop()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}

		// Drain any prefetched ClientHello bytes, then use the raw socket so a
		// client half-close doesn't cancel the HTTP request while a reply is due.
		if n := rw.Reader.Buffered(); n > 0 {
			if _, err := io.CopyN(upstream, rw.Reader, int64(n)); err != nil {
				return
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, err := io.Copy(upstream, client)
			if tcp, ok := upstream.(*net.TCPConn); ok && err == nil {
				tcp.CloseWrite()
				tcp.SetReadDeadline(time.Now().Add(10 * time.Second))
			} else {
				upstream.Close()
			}
		}()
		io.Copy(client, upstream)
		client.Close()
		upstream.Close()
		<-done
	}), logger, tunnelRoute)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connect.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
