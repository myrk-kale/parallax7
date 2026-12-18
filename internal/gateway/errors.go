package gateway

import (
	"encoding/json"
	"net/http"
)

// writeLocalError uses the provider's native error envelope for clients that
// consume the OpenAI or Anthropic APIs.
func writeLocalError(w http.ResponseWriter, route string, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	var body any
	switch route {
	case "anthropic":
		typ := "api_error"
		if status == http.StatusBadRequest {
			typ = "invalid_request_error"
		}
		body = map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": message}}
	default:
		typ := "server_error"
		if status < 500 {
			typ = "invalid_request_error"
		}
		body = map[string]any{"error": map[string]any{"message": message, "type": typ, "param": nil, "code": nil}}
	}
	_ = json.NewEncoder(w).Encode(body)
}
