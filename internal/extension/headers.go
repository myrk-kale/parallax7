package extension

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

var sensitiveHeaders = map[string]bool{
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Cookie":              true,
	"Set-Cookie":          true,
	"X-Api-Key":           true,
	"Api-Key":             true,
	"X-Goog-Api-Key":      true,
}

var protectedHeaders = map[string]bool{
	"Host":                     true,
	"Content-Length":           true,
	"Content-Encoding":         true,
	"Transfer-Encoding":        true,
	"Connection":               true,
	"Keep-Alive":               true,
	"Proxy-Connection":         true,
	"Te":                       true,
	"Trailer":                  true,
	"Upgrade":                  true,
	"Sec-Websocket-Key":        true,
	"Sec-Websocket-Accept":     true,
	"Sec-Websocket-Version":    true,
	"Sec-Websocket-Extensions": true,
}

// Sensitive reports whether a header carries credentials. Sensitive headers
// are hidden from modules and cannot be edited.
func Sensitive(name string) bool {
	name = http.CanonicalHeaderKey(name)
	if sensitiveHeaders[name] {
		return true
	}
	lower := strings.ToLower(name)
	for _, part := range []string{"token", "secret", "api-key", "apikey", "password", "credential"} {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

// Protected reports whether a header is controlled by the gateway.
func Protected(name string) bool {
	name = http.CanonicalHeaderKey(name)
	return protectedHeaders[name] || Sensitive(name)
}

// VisibleHeaders returns a copy of h without sensitive headers.
func VisibleHeaders(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		if !Sensitive(name) {
			out[name] = append([]string(nil), values...)
		}
	}
	return out
}

// EditHeaders sets and removes editable headers of dst. Protected or invalid
// names make the whole edit fail without changing dst.
func EditHeaders(dst http.Header, set http.Header, remove []string) error {
	for name, values := range set {
		if err := checkHeaderName(name); err != nil {
			return err
		}
		for _, v := range values {
			if !validHeaderValue(v) {
				return fmt.Errorf("header %q has an invalid value", name)
			}
		}
	}
	for _, name := range remove {
		if err := checkHeaderName(name); err != nil {
			return err
		}
	}
	for _, name := range remove {
		dst.Del(name)
	}
	for name, values := range set {
		dst.Del(name)
		for _, v := range values {
			dst.Add(name, v)
		}
	}
	return nil
}

func checkHeaderName(name string) error {
	if !validHeaderName(name) {
		return fmt.Errorf("invalid header name %q", name)
	}
	if Protected(name) {
		return fmt.Errorf("header %q is protected", http.CanonicalHeaderKey(name))
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

func validHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '\r' || c == '\n' || c == 0 || (c < ' ' && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

var sensitiveQuery = map[string]bool{
	"key": true, "api_key": true, "apikey": true, "api-key": true, "token": true, "access_token": true,
	"auth": true, "password": true, "secret": true, "signature": true, "sig": true, "client_secret": true,
}

// RedactQuery hides values of query parameters that usually carry credentials.
// The order and encoding of other parameters is preserved.
func RedactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		key, _, hasValue := strings.Cut(part, "=")
		name, err := url.QueryUnescape(key)
		if err != nil {
			name = key
		}
		lower := strings.ToLower(name)
		if hasValue && (sensitiveQuery[lower] || strings.Contains(lower, "token") || strings.Contains(lower, "secret")) {
			parts[i] = key + "=REDACTED"
		}
	}
	return strings.Join(parts, "&")
}
