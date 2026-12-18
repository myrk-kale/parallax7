# WebAssembly extensions

parallax7 can run WebAssembly modules on the traffic between a harness and its provider. A module can read and change request and response headers, bodies, SSE events, NDJSON lines and WebSocket messages. It can also block a request with a response of its choice. Modules can be written in any language that compiles to a WebAssembly core module and follows the contract below. Routes without a matching extension keep the direct pass-through path.

## Start the gateway with extensions

```sh
parallax7 -config parallax7.json
```

```json
{
  "version": 1,
  "port": 0,
  "readyFile": "parallax7-ready.json",
  "limits": { "bodyBytes": 33554432, "messageBytes": 16777216, "maxInFlight": 64 },
  "extensions": [
    {
      "id": "access",
      "module": "./access.wasm",
      "sha256": "<optional hex digest of access.wasm>",
      "required": true,
      "match": { "routes": ["openai", "chatgpt"] },
      "hooks": ["beforeSend"],
      "permissions": ["request.body.read", "respond"],
      "limits": { "timeoutMs": 300 }
    },
    {
      "id": "redact",
      "module": "./redact.wasm",
      "priority": 10,
      "hooks": ["onMessage"],
      "framings": ["sse", "websocket"],
      "sseEvents": ["response.output_text.delta"],
      "permissions": ["response.messages.read", "response.messages.write"],
      "failurePolicy": "open",
      "limits": { "timeoutMs": 50, "memoryMiB": 64, "instances": 8 }
    }
  ]
}
```

With `"port": 0` the system picks a free port. The gateway writes `{"address","url","pid"}` to `readyFile` once every module is compiled and the listener is open, and removes the file on exit. `-port` overrides `port`. Relative paths are resolved from the configuration file. Unknown fields, unknown routes, hooks a module does not export and imports that the configuration does not grant are startup errors.

| Field | Meaning | Default |
| --- | --- | --- |
| `match.routes`, `match.methods`, `match.paths` | Run only where every listed category matches. `paths` are exact, escaped and without the route prefix or query | any |
| `priority` | Lower runs first on the request side and last on the response side. Ties keep file order | 0 |
| `required` | Mandatory policy: fails closed, cannot write or answer with success, runs first in `beforeSend` | false |
| `failurePolicy` | `closed` stops the request on a module failure, `open` skips the module and keeps the last valid data | `closed` |
| `framings` | Streams delivered to `onMessage` and `onStreamEnd`: `sse`, `ndjson`, `websocket`, `chunk`, `connect` | `sse`, `ndjson`, `websocket` |
| `sseEvents` | Only these SSE event types reach the module | all |
| `capabilities.fetch.hosts` | Hosts (`host` or `host:port`) the module may call | none |
| `limits.timeoutMs` | Deadline of one hook call | 1000 |
| `limits.memoryMiB` | Linear memory cap per instance | 128 |
| `limits.instances` | Instances running calls at the same time | 4 |

### Cursor Connect responses

[Enable the Cursor endpoint](../README.md#cursor-cli-inspection) to inspect `POST /agent.v1.AgentService/Run` on route `cursor`. Every module matching Run must be required, include `onMessage`, opt into `connect` and grant only `response.messages.read`. Scope other modules to their routes. The [allowlisted setup RPCs](../internal/gateway/cursor.go) including key exchange bypass hooks.

The gateway asks for uncompressed `application/connect+proto` responses. It holds each length-prefixed envelope across HTTP/2 frames up to `limits.messageBytes`. Each `onMessage` receives one complete binary Protobuf payload without the five-byte prefix. Read UTF-8 bytes from `message.data.text` or decode `message.data.base64`. The Connect end envelope triggers `onStreamEnd` if configured. Unsupported media types, compression, invalid flags, oversized envelopes and truncation stop delivery.

Decode the version-specific messages in your extension. In the tested CLI, follow `AgentServerMessage.exec_server_message` (field 2), then `ExecServerMessage.shell_args` (2) or `shell_stream_args` (14), then `ShellArgs.command` (1). Decide how to handle other tools and unknown schemas in the module. Use exchange `state` for related messages. Earlier allowed messages cannot be recalled.

- Return `{"op":"continue"}` to deliver the original envelope unchanged.
- Return `{"op":"abort"}` to withhold that envelope and end the stream with Connect `permission_denied`. A hook failure during inspection ends it with `internal`. Neither path opens a tunnel.

Run `go test ./internal/gateway -run TestCursor` for the local Wasm fixtures. With the standalone client on PATH, `go test -tags cli ./internal/gateway -run TestCLICursor -v` exercises the actual client with a fake key. The fixture matches bytes for testing. Use a Protobuf decoder for production policy.

### Diagnostics

With a configuration loaded, `-metrics 30s` logs cumulative counters per module to stderr every 30 seconds. The minimum interval is one second. Zero (default) disables reporting. Calls include pool wait time. Errors include saturation. Aborts count returned `abort` operations. Byte counts measure serialized input and copied output envelopes. Pool usage is a snapshot of occupied slots and capacity.

Guest WASI stderr is discarded by default. Use `-wasm-debug` for trusted modules only. Each module can write up to 50 times per second, capped at 1 KiB per write. Output may contain sensitive data. The existing `parallax.log` import works independently.

See the [envelope schema](wasm-contract.schema.json), [benchmarks](benchmarks.md) and [stress tests](stress.md).

## Hooks

| Hook | Export | When | Allowed results |
| --- | --- | --- | --- |
| `onRequest` | `on_request` | Route resolved, before the body is read | `continue`, `replace` headers, `respond` |
| `onRequestBody` | `on_request_body` | Whole request body, within `bodyBytes` | `continue`, `replace`, `patch`, `respond` |
| `onUpgrade` | `on_upgrade` | WebSocket upgrade request | `continue`, `replace` headers, `respond` |
| `beforeSend` | `before_send` | Last read-only check before the provider | `continue`, `respond` |
| `onResponse` | `on_response` | Provider status and headers | `continue`, `replace` status and headers, `respond` |
| `onResponseBody` | `on_response_body` | Whole non-streaming response body | `continue`, `replace`, `patch`, `respond` |
| `onMessage` | `on_message` | One SSE event, NDJSON line, WebSocket message, Cursor Connect payload or raw chunk, either direction | `continue`, `replace`, `patch`, `drop`, `emit`, `abort` |
| `onStreamEnd` | `on_stream_end` | An HTTP stream ended normally | `continue`, `emit`, `abort` |
| `onError` | `on_error` | Provider unreachable or a module failed | `continue`, `respond` |
| `onComplete` | `on_complete` | The exchange completed | observe only |
| `onClose` | `on_close` | Always, once, at the end | observe only |

Request hooks run in priority order and response hooks in reverse order. Each module sees the result of the previous one. `onMessage` receives SSE when the response is `text/event-stream`, NDJSON for `application/x-ndjson` and `application/jsonl`, every message of a WebSocket after the 101 response, and `chunk` for any other progressive body when the module asks for it. SSE comments and events without data pass through unchanged. Units that no module changed are forwarded byte for byte.

## Permissions

| Permission | Grants |
| --- | --- |
| `request.headers.write`, `response.headers.write` | `replace` in header hooks |
| `request.body.read`, `request.body.write` | The request body in `onRequestBody` and `beforeSend`, and changing it |
| `response.body.read`, `response.body.write` | The response body in `onResponseBody`, and changing it |
| `request.messages.read`, `request.messages.write` | Request-direction messages (WebSocket client messages, streamed request bodies) |
| `response.messages.read`, `response.messages.write` | Response-direction messages |
| `respond` | `respond` with a 4xx or 5xx status |
| `respond.success` | `respond` with a 2xx status, including recovering from failures |

Write permissions require the matching read permission. Credentials are never shown to modules: `Authorization`, `Cookie`, API key headers and similar headers are removed from the envelope, and query values such as `key` or `token` read `REDACTED`. These headers, and framing headers such as `Host` or `Content-Length`, cannot be edited.

A required extension that reads content must see every way that content can travel. If it reads request bodies but not WebSocket messages, upgrades on its routes are refused with 403. If it reads SSE but a 2xx response arrives as NDJSON or as a whole body, the gateway answers 502 instead of letting the content through. A configuration where another extension could answer with success before a required one runs is rejected at startup.

## Module contract, version 1

A module is a WebAssembly core module built as a library (a WASI preview 1 reactor). It runs in a sandbox: it has a clock and random numbers, but no files, environment variables, sockets or processes.

Exports:

| Export | Type | Purpose |
| --- | --- | --- |
| `memory` | memory | Linear memory shared with the host |
| `alloc` | `(size: i32) -> i32` | Returns a buffer of `size` bytes where the host writes the input |
| `contract_version` | `() -> i32` | Must return `1` |
| one export per configured hook | `(ptr: i32, len: i32) -> i64` | Reads the input at `ptr`, returns `(result_ptr << 32) \| result_len` |
| `_initialize` | `() -> ()` | Optional, called once per instance |

A hook returning `0` means `continue`. The result buffer must stay valid until the next call on the same instance. The host instantiates up to `limits.instances` copies of a module and reuses them across requests, so module globals are not request state. Use `state` instead.

Imports from module `parallax`:

| Import | Type | Purpose |
| --- | --- | --- |
| `config_len` | `() -> i32` | Size of the extension `config` as JSON |
| `config_read` | `(ptr: i32)` | Copies the configuration to `ptr` |
| `log` | `(ptr: i32, len: i32)` | Writes a log line, truncated to 1 KiB and limited to 50 lines per second |
| `fetch` | `(ptr: i32, len: i32) -> i32` | Sends the JSON request at `ptr`, returns the size of the JSON response. Needs `capabilities.fetch` |
| `fetch_read` | `(ptr: i32)` | Copies the pending fetch response to `ptr` |

`fetch` takes `{"method","url","headers","body"}` and returns `{"status","headers","body"}` or `{"error"}`. Redirects are not followed. Only listed hosts are reachable, and the call counts against the hook deadline.

### Input

```json
{
  "contract": 1,
  "hook": "onMessage",
  "id": "4f1c0b9e2a7d5c3e8f6a1b2c",
  "route": "openai",
  "request": { "method": "POST", "path": "/v1/responses", "query": "", "headers": { "Content-Type": ["application/json"] }, "body": { "text": "{...}" } },
  "response": { "status": 200, "headers": { "Content-Type": ["text/event-stream"] } },
  "message": {
    "direction": "response",
    "framing": "sse",
    "seq": 3,
    "data": { "text": "{\"type\":\"response.output_text.delta\",\"delta\":\"Hi\"}" },
    "sse": { "event": "response.output_text.delta", "id": "3" }
  },
  "state": "anything the module stored earlier in this exchange"
}
```

Only the fields relevant to the hook are present. Bodies and message data are `{"text": "..."}` when they are valid UTF-8 and `{"base64": "..."}` otherwise. WebSocket messages carry `"websocket": {"type": "text" | "binary"}`. `onError` receives `error` with `kind`, `message` and, for module failures, `extension`. `onComplete` and `onClose` receive `outcome` with `status`, `origin` (`upstream`, `extension` or `gateway`), `reason` (`complete`, `failed`, `canceled` or `aborted`) and `durationMs`.

### Result

| Result | Example |
| --- | --- |
| Continue | `{"op":"continue"}` or an empty result |
| Edit headers | `{"op":"replace","headers":{"X-Workspace":["w1"]},"removeHeaders":["X-Debug"]}` |
| Change status | `{"op":"replace","status":200,"headers":{}}` in `onResponse` |
| Replace a body | `{"op":"replace","body":{"json":{"model":"gpt-5.5"}}}` |
| Patch JSON | `{"op":"patch","patch":[{"op":"replace","path":"/model","value":"gpt-5.5"}]}` |
| Answer locally | `{"op":"respond","status":403,"headers":{"Content-Type":["application/json"]},"body":{"json":{"error":{"message":"blocked"}}}}` |
| Replace a message | `{"op":"replace","message":{"data":{"text":"..."},"sse":{"event":"delta"}}}` |
| Drop a message | `{"op":"drop"}` |
| Emit messages | `{"op":"emit","messages":[{"data":{"text":"a"}},{"data":{"text":"b"}}]}` |
| End a stream | `{"op":"abort","reason":"policy","messages":[{"data":{"text":"{\"type\":\"error\"}"},"sse":{"event":"error"}}]}` |

Any result may also set `"state"` (up to 1 MiB). It is returned to the same module, and only to it, in later hooks of the same exchange. A body is exactly one of `text`, `json` or `base64`. Patches follow [RFC 6902](https://www.rfc-editor.org/rfc/rfc6902) and apply atomically. Emitted messages go only through the modules after the emitter, at most 64 per unit. An `abort` with messages writes them and ends the stream. Without messages, it cuts the HTTP stream so the client cannot mistake it for a complete answer, and it closes a WebSocket with code 1008. Unknown result fields, missing permissions and invalid data count as a module failure.

### Failures

A module failure is a trap, a timeout, too much memory, an invalid result or a missing permission. The instance is discarded and a new one replaces it. With `failurePolicy: "closed"` the client gets 504 for a timeout, 503 when every instance is busy past the deadline, and 500 otherwise. Once a response has started, the stream is cut instead. With `"open"`, the module leaves the exchange and processing continues with the last valid data. Bodies over `bodyBytes` give 413 on requests and 502 on responses unless every interested module fails open. Then the original bytes are forwarded untouched.

Modules are sandboxed, but they still see whatever their permissions grant and can call the hosts listed for `fetch`. Choosing modules and permissions is a security decision of the application that starts the gateway.

## Example in Go

Save this example as `access.go` and build it with Go 1.24 or later. The model check lives in the guest code.

```go
package main

import (
	"encoding/json"
	"unsafe"
)

func main() {}

var in, out []byte

//go:wasmexport alloc
func alloc(size uint32) uint32 { in = make([]byte, size); return ptr(in) }

//go:wasmexport contract_version
func contractVersion() int32 { return 1 }

//go:wasmexport before_send
func beforeSend(p, n uint32) uint64 {
	var env struct {
		Request struct {
			Body struct{ Text string } `json:"body"`
		} `json:"request"`
	}
	_ = json.Unmarshal(unsafe.Slice((*byte)(unsafe.Pointer(uintptr(p))), n), &env)
	var body struct{ Model string }
	_ = json.Unmarshal([]byte(env.Request.Body.Text), &body)
	if body.Model == "gpt-5.5" {
		return 0
	}
	out, _ = json.Marshal(map[string]any{
		"op": "respond", "status": 403,
		"body": map[string]any{"json": map[string]any{"error": map[string]string{"message": "model not allowed"}}},
	})
	return uint64(ptr(out))<<32 | uint64(len(out))
}

func ptr(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	return uint32(uintptr(unsafe.Pointer(&b[0])))
}
```

```sh
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o access.wasm access.go
```

Rust (`cdylib` for `wasm32-wasip1`), Zig, C, AssemblyScript and other languages work the same way: export the functions above and read and write JSON in linear memory. [internal/wasmtest/testdata/guest](../internal/wasmtest/testdata/guest/main.go) is the module the gateway tests use, with every hook implemented.
