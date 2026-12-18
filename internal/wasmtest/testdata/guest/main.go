// Command guest is the extension module used by the gateway tests. Its
// behaviour per hook comes from the module configuration.
//
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o guest.wasm .
package main

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"unsafe"
)

//go:wasmimport parallax config_len
func configLen() uint32

//go:wasmimport parallax config_read
func configRead(ptr uint32)

//go:wasmimport parallax log
func hostLog(ptr, length uint32)

func main() {}

var (
	input  []byte
	output []byte
	config *settings
)

type action struct {
	Kind   string          `json:"kind"`
	Result json.RawMessage `json:"result"`
	Header string          `json:"header"`
	Value  string          `json:"value"`
	Text   string          `json:"text"`
	Event  string          `json:"event"`
	URL    string          `json:"url"`
	Deny   string          `json:"deny"`
	Status int             `json:"status"`
}

type settings struct {
	Actions map[string]action `json:"actions"`
}

type body struct {
	Text   *string         `json:"text,omitempty"`
	JSON   json.RawMessage `json:"json,omitempty"`
	Base64 *string         `json:"base64,omitempty"`
}

type message struct {
	Data      *body           `json:"data,omitempty"`
	SSE       json.RawMessage `json:"sse,omitempty"`
	WebSocket json.RawMessage `json:"websocket,omitempty"`
}

type envelope struct {
	Request *struct {
		Body *body `json:"body"`
	} `json:"request"`
	Response *struct {
		Body *body `json:"body"`
	} `json:"response"`
	Message *message `json:"message"`
	State   string   `json:"state"`
}

func ptr(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	return uint32(uintptr(unsafe.Pointer(&b[0])))
}

//go:wasmexport alloc
func alloc(size uint32) uint32 {
	input = make([]byte, size)
	return ptr(input)
}

//go:wasmexport contract_version
func contractVersion() int32 { return 1 }

func settingsOnce() *settings {
	if config == nil {
		config = &settings{}
		if n := configLen(); n > 0 {
			raw := make([]byte, n)
			configRead(ptr(raw))
			_ = json.Unmarshal(raw, config)
		}
	}
	return config
}

func logLine(s string) {
	b := []byte(s)
	hostLog(ptr(b), uint32(len(b)))
}

func reply(v any) uint64 {
	if v == nil {
		return 0
	}
	switch r := v.(type) {
	case []byte:
		output = r
	default:
		output, _ = json.Marshal(v)
	}
	return uint64(ptr(output))<<32 | uint64(len(output))
}

func text(b *body) string {
	if b == nil || b.Text == nil {
		return ""
	}
	return *b.Text
}

func handle(hook string, p, n uint32) uint64 {
	raw := unsafe.Slice((*byte)(unsafe.Pointer(uintptr(p))), n)
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		panic(err)
	}
	a, ok := settingsOnce().Actions[hook]
	if !ok {
		return 0
	}
	switch a.Kind {
	case "result":
		return reply([]byte(a.Result))
	case "addHeader":
		return reply(map[string]any{"op": "replace", "headers": map[string][]string{a.Header: {a.Value}}})
	case "appendBody":
		b := env.Request
		if b == nil {
			b = env.Response
		}
		return reply(map[string]any{"op": "replace", "body": map[string]string{"text": text(b.Body) + a.Text}})
	case "tag":
		return reply(map[string]any{"op": "patch", "patch": []map[string]any{{"op": "add", "path": "/tags/-", "value": a.Text}}})
	case "upper", "append":
		m := *env.Message
		s := text(m.Data)
		if a.Kind == "upper" {
			s = strings.ToUpper(s)
		} else {
			s += a.Text
		}
		m.Data = &body{Text: &s}
		return reply(map[string]any{"op": "replace", "message": m})
	case "count":
		count, _ := strconv.Atoi(env.State)
		count++
		state := strconv.Itoa(count)
		m := *env.Message
		s := text(m.Data) + "#" + state
		m.Data = &body{Text: &s}
		return reply(map[string]any{"op": "replace", "message": m, "state": state})
	case "denyBytes":
		data := env.Message.Data
		value := text(data)
		if data.Base64 != nil {
			raw, err := base64.StdEncoding.DecodeString(*data.Base64)
			if err != nil {
				panic(err)
			}
			value = string(raw)
		}
		value = env.State + value
		if strings.Contains(value, a.Deny) {
			return reply(map[string]string{"op": "abort"})
		}
		if len(value) > len(a.Deny) {
			value = value[len(value)-len(a.Deny):]
		}
		return reply(map[string]string{"op": "continue", "state": value})
	case "dropEvent":
		var sse struct{ Event string }
		_ = json.Unmarshal(env.Message.SSE, &sse)
		if sse.Event == a.Event {
			return reply(map[string]any{"op": "drop"})
		}
		return 0
	case "emitTwice":
		return reply(map[string]any{"op": "emit", "messages": []message{*env.Message, *env.Message}})
	case "streamEnd":
		s := a.Text
		return reply(map[string]any{"op": "emit", "messages": []map[string]any{{"data": map[string]string{"text": s}, "sse": map[string]string{"event": a.Event}}}})
	case "echo":
		status := a.Status
		if status == 0 {
			status = 418
		}
		return reply(map[string]any{"op": "respond", "status": status, "body": map[string]json.RawMessage{"json": raw}})
	case "fetch":
		resp := fetch(a.URL)
		if strings.Contains(resp, a.Deny) {
			return reply(map[string]any{"op": "respond", "status": 403, "body": map[string]string{"text": "denied: " + resp}})
		}
		return 0
	case "log":
		logLine(a.Text)
		return 0
	case "loop":
		for {
		}
	case "oom":
		var hold [][]byte
		for {
			hold = append(hold, make([]byte, 1<<20))
		}
	case "panic":
		panic("guest panic")
	case "badResult":
		return reply([]byte(`{"op":`))
	case "outOfRange":
		return uint64(0xFFFFFF00)<<32 | 1024
	}
	return 0
}

//go:wasmexport on_request
func onRequest(p, n uint32) uint64 { return handle("onRequest", p, n) }

//go:wasmexport on_request_body
func onRequestBody(p, n uint32) uint64 { return handle("onRequestBody", p, n) }

//go:wasmexport on_upgrade
func onUpgrade(p, n uint32) uint64 { return handle("onUpgrade", p, n) }

//go:wasmexport before_send
func beforeSend(p, n uint32) uint64 { return handle("beforeSend", p, n) }

//go:wasmexport on_response
func onResponse(p, n uint32) uint64 { return handle("onResponse", p, n) }

//go:wasmexport on_response_body
func onResponseBody(p, n uint32) uint64 { return handle("onResponseBody", p, n) }

//go:wasmexport on_message
func onMessage(p, n uint32) uint64 { return handle("onMessage", p, n) }

//go:wasmexport on_stream_end
func onStreamEnd(p, n uint32) uint64 { return handle("onStreamEnd", p, n) }

//go:wasmexport on_error
func onError(p, n uint32) uint64 { return handle("onError", p, n) }

//go:wasmexport on_complete
func onComplete(p, n uint32) uint64 { return handle("onComplete", p, n) }

//go:wasmexport on_close
func onClose(p, n uint32) uint64 { return handle("onClose", p, n) }
