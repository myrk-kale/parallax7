<div align="center">
  <img src="docs/logo.png" width="144" height="144" alt="">
  <h1>parallax7</h1>
  <p><strong>A local gateway for the AI coding tools you already use.</strong></p>
  <p>Watch inference requests across five CLIs and run your own WebAssembly rules on live traffic.</p>
  <p>
    <a href="https://github.com/myrk-kale/parallax7/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/myrk-kale/parallax7?color=5965ed"></a>
    <a href="https://github.com/myrk-kale/parallax7/actions/workflows/ci-release.yml"><img alt="CI and release" src="https://github.com/myrk-kale/parallax7/actions/workflows/ci-release.yml/badge.svg?branch=main"></a>
    <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/badge/license-MIT-e95420"></a>
  </p>
  <p>
    <a href="#quick-start">Quick start</a> ·
    <a href="#connect-a-client">Client setup</a> ·
    <a href="#watch-traffic">Logs</a> ·
    <a href="docs/extensions.md">Extension guide</a> ·
    <a href="https://github.com/myrk-kale/parallax7/releases/latest">Download</a>
  </p>
</div>

## Quick start

**1. Install the gateway.** On macOS or Linux with Homebrew, use the [Kale tap](https://github.com/myrk-kale/homebrew-tap).

```sh
brew install myrk-kale/tap/parallax7
```

For Linux distribution packages, see [Install on Linux](#install-on-linux). You can also [download a ZIP](https://github.com/myrk-kale/parallax7/releases/latest) for macOS or Linux (arm64 or amd64), or Windows (amd64). Check it against `SHA256SUMS`, extract it and put the executable on your `PATH`.

With Go 1.26 or newer, install the CLI directly:

```sh
go install github.com/myrk-kale/parallax7/cmd/parallax7@latest
```

To embed the gateway in an application, [use the Go library](#go-library).

**2. Start the server.** The default address is `http://127.0.0.1:7878`. You can start without a configuration file.

```sh
parallax7
```

**3. Watch requests.** Open a second terminal and leave this running.

```sh
parallax7 server logs --watch
```

**4. Try a local request.** Run this in a third terminal. The gateway returns a deliberate `404` for the unknown route. The watcher shows a warning with `/unknown`. This check stays on your machine and needs no API key.

```sh
curl -i http://127.0.0.1:7878/local-check/ping
```

Now start an authenticated client in that terminal. For example, with Claude Code in a POSIX shell:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:7878/anthropic claude
```

Send a prompt. When the request finishes, look for `POST /anthropic` in the watcher. Normal provider usage and billing apply. [See the other clients below](#connect-a-client).

## Install on Linux

With curl:

```sh
curl -fsSL https://github.com/myrk-kale/parallax7/releases/latest/download/install.sh | sh
```

On Alpine:

```sh
wget -qO- https://github.com/myrk-kale/parallax7/releases/latest/download/install.sh | sh
```

The [installer](packaging/install.sh) detects x86-64 or ARM64 and uses APT, DNF, Zypper, Pacman or APK. It checks the package against the release's SHA-256 manifest before installing it as root or with `sudo`. Packages are unsigned. On Alpine, the installer uses `--allow-untrusted` for the verified local APK.

## Go library

From a Go 1.26+ module, add parallax7 as a dependency. The public handler is available from v0.5.0. Go records the resolved version in your `go.mod`.

```sh
go get github.com/myrk-kale/parallax7@latest
```

```go
package main

import (
    "log"
    "net/http"
    "time"

    "github.com/myrk-kale/parallax7"
)

func main() {
    server := &http.Server{
        Addr:              "127.0.0.1:7878",
        Handler:           parallax7.NewHandler(),
        ReadHeaderTimeout: 10 * time.Second,
    }
    log.Fatal(server.ListenAndServe())
}
```

`NewHandler` returns a pass-through `http.Handler` with the CLI's provider routes. Your application controls the listener, logging and shutdown. Keep it on loopback. The CLI handles Wasm configuration and file-based access logs.

## Why run a gateway?

When a coding agent stalls, it helps to know which provider it reached, how long the request took and whether a local rule ran. With parallax7, you can keep one terminal open while switching between Codex, Claude Code, OpenCode, Grok Build and Antigravity.

You can also put a rule in one place and apply it across clients. For example, a team can reject requests for unapproved models before they leave the machine. A developer investigating a streaming client can rewrite a single event type and leave the rest of the stream alone. Each module gets explicit permissions and a set of routes to match.

## How it works

<p align="center">
  <img src="docs/gateway.png" width="480" alt="The CLI sends requests through parallax7 to the provider. Unmatched traffic passes through directly. Matching Wasm hooks can inspect, edit or block requests and responses, including streams.">
</p>

The first path segment selects a fixed upstream. For example, `POST /openai/v1/responses` becomes `POST https://api.openai.com/v1/responses`. The client keeps its authentication flow and provider protocol.

The [Go reverse proxy](internal/gateway) forwards unmatched traffic directly. For matching requests, the [extension pipeline](internal/extension) orders hooks and checks their results. The [stream codecs](internal/stream) reassemble SSE events, NDJSON lines and WebSocket messages across network reads. Modules can also process raw HTTP chunks. Whole-body hooks buffer content within configured limits.

Only requests pointed at the gateway pass through it. Login, telemetry, model discovery and other auxiliary calls may go directly to a service.

## Connect a client

The examples use the default port and POSIX shell syntax. If you change the port, update the client URL too. Keep credentials in the client's normal login flow, environment or secret manager.

| Client | Route | Upstream host |
| --- | --- | --- |
| [Claude Code](#claude-code) | `/anthropic` | `api.anthropic.com` |
| [Codex](#codex) | `/chatgpt` or `/openai` | `chatgpt.com` or `api.openai.com` |
| [OpenCode](#opencode) | `/opencode` or `/openrouter` | `opencode.ai` or `openrouter.ai` |
| [Grok Build](#grok-build) | `/grok` or `/xai` | `cli-chat-proxy.grok.com` or `api.x.ai` |
| [Cursor CLI inspection](#cursor-cli-inspection) | `/cursor` with `--inspect-cursor` | `https://api2.cursor.sh` |
| [Grok Build and Cursor CLI](#grok-build-and-cursor-cli) | HTTPS tunnel (`--tunnel`) | `api2.cursor.sh`, `api3.cursor.sh`, `api2direct.cursor.sh` or `cli-chat-proxy.grok.com` |
| [Antigravity](#antigravity) | `/cloudcode` or `/gemini` | `daily-cloudcode-pa.googleapis.com` or `generativelanguage.googleapis.com` |

### Claude Code

The [quick start](#quick-start) sets `ANTHROPIC_BASE_URL` for one session. To reuse the route in the current shell, export it before launching Claude Code.

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:7878/anthropic
claude
```

Check [Claude Code's gateway guidance](https://code.claude.com/docs/en/llm-gateway#subscriptions-and-gateways) for authentication requirements.

### Codex

With ChatGPT login, keep the Codex backend path.

```sh
codex -c 'openai_base_url="http://127.0.0.1:7878/chatgpt/backend-api/codex"'
```

With OpenAI API key authentication, use the API route instead.

```sh
codex -c 'openai_base_url="http://127.0.0.1:7878/openai/v1"'
```

### OpenCode

Merge the provider entries you use into `opencode.json`. These examples cover Zen, Go and OpenRouter with OpenCode 2.5.1.

```json
{
  "providers": {
    "opencode": {
      "settings": { "baseURL": "http://127.0.0.1:7878/opencode/inference/openai/v1" }
    },
    "opencode-go": {
      "settings": { "baseURL": "http://127.0.0.1:7878/opencode/inference/go/openai/v1" }
    },
    "openrouter": {
      "settings": { "baseURL": "http://127.0.0.1:7878/openrouter/api/v1" }
    }
  }
}
```

With `OPENCODE_API_KEY` available, choose a model for the configured provider.

```sh
opencode run --model opencode/big-pickle "Reply with one word."
opencode run --model opencode-go/kimi-k3 "Reply with one word."
```

For OpenRouter, use your saved OpenCode credentials or set `OPENROUTER_API_KEY`.

```sh
opencode run --model openrouter/deepseek/deepseek-v4.1-flash "Reply with one word."
```

### Cursor CLI inspection

Use this mode to let a required Wasm policy block a tool call before Cursor receives it. The standalone **Cursor CLI 2026.12.15-99da7c2** on macOS arm64 was tested against a local provider fixture with a dummy `CURSOR_API_KEY`. The test covers key exchange, startup and a denied shell call over HTTP/2 Connect with binary Protobuf. Live credentials, browser sign-in, other versions and the unified Grok client are unverified.

1. Set `CURSOR_API_KEY` in the client environment. Check `cursor-agent --version` and confirm that your organization permits custom endpoints.
2. Put your [Connect policy](docs/extensions.md#cursor-connect-responses) in `policy.wasm` next to this `parallax7.json`:

```json
{
  "version": 1,
  "extensions": [{
    "id": "shell-policy",
    "module": "./policy.wasm",
    "required": true,
    "match": {"routes": ["cursor"]},
    "hooks": ["onMessage"],
    "framings": ["connect"],
    "permissions": ["response.messages.read"]
  }]
}
```

Start the gateway, then run the second command in another terminal:

```sh
parallax7 --inspect-cursor --config parallax7.json
cursor-agent --endpoint http://127.0.0.1:7878/cursor
```

The CLI sends credentials and conversation data over plaintext loopback (HTTP/1.1 for setup, h2c for Run). Use a trusted machine, keep loopback out of other proxies, and trust only modules you control. The gateway verifies provider TLS using system roots. No custom CA or TLS interception is needed.

The gateway rejects `--tunnel` alongside inspection and refuses to start without a matching required policy. Unsupported RPCs including RunPoll and RunSSE are rejected. If the client cannot use a custom endpoint, inspection is unavailable. Only calls routed through this endpoint are covered.

### Grok Build and Cursor CLI

For account-based access, sign in with the client as usual. Start the CLI gateway with HTTPS tunnels enabled:

```sh
parallax7 --tunnel
```

In another terminal, run the command for your client. These examples keep the proxy setting local to one process.

```sh
HTTPS_PROXY=http://127.0.0.1:7878 grok
HTTPS_PROXY=http://127.0.0.1:7878 agent
```

Grok Build 2.0.21 in unified mode uses Cursor hosts. On some installations both commands launch the same unified client. Check `agent --version` to identify yours.

The gateway accepts HTTP CONNECT only for the four hosts in the table on port 443. Other HTTPS destinations receive 403. If your client uses external MCP servers or sign-in services, include their hosts in `NO_PROXY` when they should connect directly. For example:

```sh
NO_PROXY="${NO_PROXY:+$NO_PROXY,}localhost,127.0.0.1,mcp.example.com" HTTPS_PROXY=http://127.0.0.1:7878 agent
```

TLS stays between the client and the provider. Wasm hooks cannot inspect, modify or enforce model rules on tunneled traffic. When the connection closes, `CONNECT /cursor 200` or `CONNECT /grok 200` confirms the tunnel opened. Check the client output for the inference result.

### Grok Build

For managed chat-proxy traffic, set the proxy base URL.

```sh
GROK_CLI_CHAT_PROXY_BASE_URL=http://127.0.0.1:7878/grok/v1 grok
```

Grok Build 2.0.21 in unified mode can ignore this setting. Use the [HTTPS tunnel](#grok-build-and-cursor-cli) for that mode.

For requests authenticated with `XAI_API_KEY`, add a custom model to `~/.grok/config.toml` and launch `grok --model parallax`.

```toml
[model.parallax]
model = "grok-4.6"
base_url = "http://127.0.0.1:7878/xai/v1"
env_key = "XAI_API_KEY"
api_backend = "responses"
```

### Antigravity

For an Antigravity subscription, sign in with Google and point the CLI's Cloud Code endpoint at the gateway. This route uses the same host as Antigravity CLI 1.5.30.

```sh
CLOUD_CODE_URL=http://127.0.0.1:7878/cloudcode agy
```

With a Gemini API key, select the Gemini provider and supply `GEMINI_API_KEY` through your environment. This setup uses Gemini API credentials and billing. An Antigravity subscription does not cover these calls.

```sh
GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:7878/gemini \
  agy --settings '{"modelProvider":"gemini"}'
```

Only requests to the configured endpoint pass through the gateway.

## Watch traffic

```sh
parallax7 server logs
parallax7 server logs --watch
parallax7 server logs -n 0 --watch
parallax7 server logs -n 100 --json
```

The first command prints the last 20 records in the current file. Add `--watch` to follow new records across rotation, or `-n 0` to skip history. Ctrl+C stops the watcher independently of the server.

An example access record after a request completes:

```text
15:04:05 INFO  POST /openai 200 842.310ms complete [audit]
```

The duration includes streaming time. For WebSockets, the record appears when the connection ends. The final list shows which modules ran. An empty list means no module ran.

### Server options

| Flag | Behavior |
| --- | --- |
| `--port 8787` | Override the configured port. Use `0` for a free port. |
| `--inspect-cursor` | Enable [Cursor CLI inspection](#cursor-cli-inspection) with a required Wasm policy. Disabled by default. |
| `--tunnel` | Enable [Grok and Cursor HTTPS tunnels](#grok-build-and-cursor-cli). Disabled by default. |
| `--config parallax7.json` | Load Wasm or built-in extensions, permissions, limits and an optional readiness file. |
| `--ext name[:k=v,...]` | Enable a [built-in extension](#built-in-extensions-and-presets) with optional inline params (repeatable). |
| `--ext-param ext.k=v` | Override one parameter on an enabled built-in extension (repeatable). |
| `--preset name` | Load a built-in, user-saved, or JSON file preset of extensions. |
| `--log-level warn` | Set the minimum severity to `debug`, `info` (default), `warn` or `error`. |
| `--log-file PATH` | Choose the JSON Lines file. Use `-` for stderr only. |
| `--metrics 30s` | Report cumulative module counters every 30 seconds. Off by default. |
| `--wasm-debug` | Forward rate-limited guest stderr for debugging trusted modules. |

By default the server writes JSON records to stderr and to `parallax7/server.jsonl` under the user cache directory. It rotates at 10 MiB and keeps one backup with the suffix `.1`. Set `PARALLAX7_LOG_FILE` in both terminals or pass the same `--log-file PATH` to the server and viewer. Give each concurrent server a separate file.

## Built-in extensions and presets

Enable ready-to-use extensions directly from the CLI without editing global harness configs or writing a Wasm module. They run through the same extension pipeline and compose with `--config`.

| Extension | Purpose | Key parameters |
| --- | --- | --- |
| `compact` | Trigger harness conversation compaction when estimated request tokens reach a limit. | `max_tokens` (default `250000`), `mode` (`error` \| `inject`), `chars_per_token`, `bypass_compaction` |
| `secrets` | Detect and block or redact `.env` secrets, API tokens, private keys and credentials before sending. | `action` (`block` \| `redact` \| `warn`), `status`, `patterns`, `allow`, `scan_websocket` |
| `mock` | Intercept requests with deterministic fixtures, `429`/`500` errors and fake SSE streams without spending tokens. | `text`, `status`, `stream`, `sequence`, `delay_ms`, `retry_after`, `fixtures`, `error_rate` |
| `experiment` | Test system prompt, instruction or model variants and record latency, TTFT, tokens and external eval scores. | `name`, `variants_file`, `models`, `system_variants`, `strategy`, `results_file`, `eval_url` |
| `prune` | Deduplicate repeated history blocks, strip ANSI, collapse noisy logs and truncate large tool outputs. | `dedupe`, `max_tool_chars`, `max_message_chars`, `keep_recent`, `head_ratio`, `strip_ansi` |

List every extension and all parameters:

```sh
parallax7 extensions
parallax7 extensions mock
```

Activate extensions with inline parameters or `--ext-param`:

```sh
parallax7 --ext secrets --ext compact:max_tokens=200000 --ext prune:max_tool_chars=6000
parallax7 --ext mock --ext-param mock.sequence=429,429,200 --ext-param mock.retry_after=1 --ext-param mock.text="Local test OK"
```

### Presets

Built-in presets bundle common combinations (`safe`, `lean`, `dev`, `test-mock`). You can run a preset, override individual parameters on the fly, or save your own presets under the user config directory (`PARALLAX7_PRESETS_DIR` overrides the location):

```sh
parallax7 preset list
parallax7 --preset dev --ext-param compact.max_tokens=180000

parallax7 preset create ci-mock \
  --description "Deterministic mock with 429 retry test" \
  --ext mock:retry_after=1 \
  --ext-param mock.sequence=429,200 \
  --ext-param mock.text="CI OK"

parallax7 preset show ci-mock
parallax7 --preset ci-mock
parallax7 preset delete ci-mock
```

## Write a WebAssembly extension

The gateway embeds [wazero](https://wazero.io/). Any language that can produce a WebAssembly core module with the required exports can implement the [hook contract](docs/extensions.md). The host exchanges JSON envelopes with the module.

For a working example, compile the **access** module from the [Go example](docs/extensions.md#example-in-go), then save the following as `parallax7.json` next to `access.wasm`.

```json
{
  "version": 1,
  "extensions": [
    {
      "id": "access",
      "module": "./access.wasm",
      "required": true,
      "match": { "routes": ["openai"] },
      "hooks": ["beforeSend"],
      "permissions": ["request.body.read", "respond"]
    }
  ]
}
```

Restart with `parallax7 --config parallax7.json --metrics 30s`. The module can inspect the request body and return a local rejection before the proxy contacts the provider. The sample allows only `gpt-5.5`. Edit the model check in the Go source and rebuild the module to change it.

See the [JSON Schema](docs/wasm-contract.schema.json) for envelope fields, the [test guest](internal/wasmtest/testdata/guest/main.go) for hook implementations and the [stress measurements](docs/stress.md) for help sizing limits. The [gateway benchmarks](docs/benchmarks.md) include latency to the first SSE event and the cost of transforming a stream.

## Privacy and trust

- The listener binds to `127.0.0.1`. Local HTTP is plaintext. Use it on a trusted machine and avoid exposing it through a public tunnel.
- The gateway forwards credentials to the selected upstream over HTTPS. Keep secrets out of URLs and gateway configuration.
- Access records omit request bodies, headers, query strings and paths beyond the route prefix. A module with body access can still read sensitive content. Review its permissions and pin its SHA-256 digest before deployment.
- Guest output goes to stderr and may contain sensitive data. Review logs before sharing them.

## Troubleshooting

| Symptom | First check |
| --- | --- |
| The gateway returns 404 | Include the route prefix and a path after it. Check the provider's expected API suffix. |
| The watcher is quiet | Wait for the request to finish. Check the log path, minimum severity and whether the selected model uses the configured endpoint. |
| A request fails only with extensions enabled | Check the module ID, granted permissions and timeout. Use `--metrics 5s` to inspect failures and pool saturation. |
| The gateway cannot bind the port | Run `parallax7 --port 8787` and update the client base URL. |

## Development and contributions

Clone the repository and run the checks with Go 1.26 or newer.

```sh
git clone https://github.com/myrk-kale/parallax7.git
cd parallax7
go build ./...
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go test -race ./...
```

The optional CLI suite runs installed clients with temporary profiles, fake credentials and local upstreams. It checks direct and Wasm routes and verifies rewritten SSE output in Claude Code and Codex. Missing clients are skipped. These tests do not verify live account access.

```sh
go test -tags cli -count=1 -v -run '^TestCLI' ./internal/gateway
go test ./internal/stream -run '^$' -fuzz '^FuzzSSESplit$' -fuzztime 60s
```

[Open an issue](https://github.com/myrk-kale/parallax7/issues/new) with your OS, CLI version, route and a minimal reproduction. Remove secrets and prompt content. For a pull request, keep the change focused, format Go files with `gofmt` and include a regression test for any bug fix.

## License

[MIT](LICENSE) © Kale
