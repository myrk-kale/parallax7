// Package parallax7 provides a local inference gateway for AI coding clients.
package parallax7

import (
	"net/http"

	"github.com/myrk-kale/parallax7/internal/gateway"
)

// NewHandler returns a pass-through handler using the same fixed provider
// routes as the CLI. Mount it at the root of a trusted loopback server.
// It forwards client credentials and does not authenticate local callers.
func NewHandler() http.Handler {
	return gateway.New(gateway.DefaultTargets(), nil)
}
