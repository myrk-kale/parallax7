// Package extension runs ordered request and response hooks for the gateway.
//
// The types in this file are the version 1 contract exchanged with extension
// modules. Their JSON form is the envelope documented in docs/extensions.md.
package extension

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"
)

// ContractVersion is the envelope version sent to and expected from modules.
const ContractVersion = 1

// Hook names a point of the request lifecycle.
type Hook string

// Hooks in lifecycle order.
const (
	OnRequest      Hook = "onRequest"
	OnRequestBody  Hook = "onRequestBody"
	OnUpgrade      Hook = "onUpgrade"
	BeforeSend     Hook = "beforeSend"
	OnResponse     Hook = "onResponse"
	OnResponseBody Hook = "onResponseBody"
	OnMessage      Hook = "onMessage"
	OnStreamEnd    Hook = "onStreamEnd"
	OnError        Hook = "onError"
	OnComplete     Hook = "onComplete"
	OnClose        Hook = "onClose"
)

var hookExports = map[Hook]string{
	OnRequest:      "on_request",
	OnRequestBody:  "on_request_body",
	OnUpgrade:      "on_upgrade",
	BeforeSend:     "before_send",
	OnResponse:     "on_response",
	OnResponseBody: "on_response_body",
	OnMessage:      "on_message",
	OnStreamEnd:    "on_stream_end",
	OnError:        "on_error",
	OnComplete:     "on_complete",
	OnClose:        "on_close",
}

// Valid reports whether h is a known hook.
func (h Hook) Valid() bool { _, ok := hookExports[h]; return ok }

// Export returns the module export implementing h.
func (h Hook) Export() string { return hookExports[h] }

// Direction says which way a message travels.
type Direction string

// Message directions.
const (
	Request  Direction = "request"
	Response Direction = "response"
)

// Framing names how a stream is split into messages.
type Framing string

// Supported framings.
const (
	SSE       Framing = "sse"
	NDJSON    Framing = "ndjson"
	WebSocket Framing = "websocket"
	Chunk     Framing = "chunk"
	Connect   Framing = "connect"
)

// Valid reports whether f is a known framing.
func (f Framing) Valid() bool {
	switch f {
	case SSE, NDJSON, WebSocket, Chunk, Connect:
		return true
	}
	return false
}

// Permission grants access to data or an operation.
type Permission string

// Permissions granted by the hosting application.
const (
	RequestHeadersWrite   Permission = "request.headers.write"
	RequestBodyRead       Permission = "request.body.read"
	RequestBodyWrite      Permission = "request.body.write"
	RequestMessagesRead   Permission = "request.messages.read"
	RequestMessagesWrite  Permission = "request.messages.write"
	ResponseHeadersWrite  Permission = "response.headers.write"
	ResponseBodyRead      Permission = "response.body.read"
	ResponseBodyWrite     Permission = "response.body.write"
	ResponseMessagesRead  Permission = "response.messages.read"
	ResponseMessagesWrite Permission = "response.messages.write"
	Respond               Permission = "respond"
	RespondSuccess        Permission = "respond.success"
)

// Valid reports whether p is a known permission.
func (p Permission) Valid() bool {
	switch p {
	case RequestHeadersWrite, RequestBodyRead, RequestBodyWrite, RequestMessagesRead, RequestMessagesWrite,
		ResponseHeadersWrite, ResponseBodyRead, ResponseBodyWrite, ResponseMessagesRead, ResponseMessagesWrite,
		Respond, RespondSuccess:
		return true
	}
	return false
}

// Writes reports whether p allows changing data.
func (p Permission) Writes() bool {
	switch p {
	case RequestHeadersWrite, RequestBodyWrite, RequestMessagesWrite, ResponseHeadersWrite, ResponseBodyWrite, ResponseMessagesWrite:
		return true
	}
	return false
}

// Op is the operation a module returns.
type Op string

// Operations of the result contract.
const (
	OpContinue Op = "continue"
	OpReplace  Op = "replace"
	OpPatch    Op = "patch"
	OpRespond  Op = "respond"
	OpDrop     Op = "drop"
	OpEmit     Op = "emit"
	OpAbort    Op = "abort"
)

// Body carries bytes as exactly one of text, JSON or base64.
type Body struct {
	Text   *string         `json:"text,omitempty"`
	JSON   json.RawMessage `json:"json,omitempty"`
	Base64 *string         `json:"base64,omitempty"`
}

// NewBody encodes b as text when it is valid UTF-8 and as base64 otherwise.
func NewBody(b []byte) *Body {
	if utf8.Valid(b) {
		s := string(b)
		return &Body{Text: &s}
	}
	s := base64.StdEncoding.EncodeToString(b)
	return &Body{Base64: &s}
}

// Bytes decodes the body. A nil body decodes to nil.
func (b *Body) Bytes() ([]byte, error) {
	if b == nil {
		return nil, nil
	}
	set := 0
	for _, ok := range []bool{b.Text != nil, b.JSON != nil, b.Base64 != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return nil, errors.New("body must set exactly one of text, json or base64")
	}
	switch {
	case b.Text != nil:
		return []byte(*b.Text), nil
	case b.JSON != nil:
		if !json.Valid(b.JSON) {
			return nil, errors.New("body json is invalid")
		}
		return append([]byte(nil), b.JSON...), nil
	default:
		return base64.StdEncoding.DecodeString(*b.Base64)
	}
}

// RequestView is the request as shown to a module.
type RequestView struct {
	Method  string      `json:"method"`
	Path    string      `json:"path"`
	Query   string      `json:"query,omitempty"`
	Headers http.Header `json:"headers"`
	Body    *Body       `json:"body,omitempty"`
}

// ResponseView is the response as shown to a module.
type ResponseView struct {
	Status  int         `json:"status"`
	Headers http.Header `json:"headers"`
	Body    *Body       `json:"body,omitempty"`
}

// SSEFields are the event fields of an SSE message.
type SSEFields struct {
	Event string  `json:"event,omitempty"`
	ID    *string `json:"id,omitempty"`
	Retry *int    `json:"retry,omitempty"`
}

// WebSocketFields describe a WebSocket message.
type WebSocketFields struct {
	Type string `json:"type"`
}

// Message is one unit of a stream.
type Message struct {
	Direction Direction        `json:"direction,omitempty"`
	Framing   Framing          `json:"framing,omitempty"`
	Seq       uint64           `json:"seq,omitempty"`
	Data      *Body            `json:"data,omitempty"`
	SSE       *SSEFields       `json:"sse,omitempty"`
	WebSocket *WebSocketFields `json:"websocket,omitempty"`
}

// ErrorInfo describes a failure without internal details.
type ErrorInfo struct {
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	Extension string `json:"extension,omitempty"`
}

// Outcome summarizes how an exchange ended.
type Outcome struct {
	Status     int    `json:"status,omitempty"`
	Origin     string `json:"origin,omitempty"`
	Reason     string `json:"reason"`
	DurationMs int64  `json:"durationMs"`
}

// Input is the envelope sent to a module for one hook call.
type Input struct {
	Contract int           `json:"contract"`
	Hook     Hook          `json:"hook"`
	ID       string        `json:"id"`
	Route    string        `json:"route"`
	Request  *RequestView  `json:"request,omitempty"`
	Response *ResponseView `json:"response,omitempty"`
	Message  *Message      `json:"message,omitempty"`
	Error    *ErrorInfo    `json:"error,omitempty"`
	Outcome  *Outcome      `json:"outcome,omitempty"`
	State    string        `json:"state,omitempty"`
}

// Result is the single answer of a module to one hook call.
type Result struct {
	Op            Op              `json:"op"`
	Status        int             `json:"status,omitempty"`
	Headers       http.Header     `json:"headers,omitempty"`
	RemoveHeaders []string        `json:"removeHeaders,omitempty"`
	Body          *Body           `json:"body,omitempty"`
	Patch         json.RawMessage `json:"patch,omitempty"`
	Message       *Message        `json:"message,omitempty"`
	Messages      []Message       `json:"messages,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	State         *string         `json:"state,omitempty"`
}

// Runner executes hooks of one extension. Implementations must be safe for
// concurrent use.
type Runner interface {
	Run(ctx context.Context, hook Hook, in *Input) (*Result, error)
}

// RunnerFunc adapts a function to Runner.
type RunnerFunc func(ctx context.Context, hook Hook, in *Input) (*Result, error)

// Run calls f.
func (f RunnerFunc) Run(ctx context.Context, hook Hook, in *Input) (*Result, error) {
	return f(ctx, hook, in)
}

// Runner errors with a specific status.
var (
	ErrSaturated = errors.New("extension saturated")
	ErrTimeout   = errors.New("extension timed out")
)
