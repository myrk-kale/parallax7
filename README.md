# parallax7

parallax7 is a small local HTTP gateway for supported AI CLIs. It routes requests by a fixed path prefix to configured OpenAI, Anthropic, ChatGPT, Gemini, OpenCode, xAI, or Grok upstreams. It forwards client credentials to the selected upstream without inspecting request or response payloads. Optional [WebAssembly extensions](docs/extensions.md) can observe, change or block requests, responses, SSE events and WebSocket messages.

## Install

Download a binary for your OS and architecture from the [GitHub Releases](https://github.com/myrk-kale/parallax7/releases) page, then extract and run it. OpenCode, Grok Build, and Antigravity support requires v0.2.0 or later.

To run from source, install Go 1.26 or later and start the gateway from a checkout:

```sh
go run ./cmd/parallax7
```

The gateway listens only on `127.0.0.1:7878` by default. Choose another port with `-port`, or `-port 0` to let the system pick a free one:

```sh
parallax7 -port 8787
```

## Configure a client

Run parallax7 in one terminal, then start your client in another. Routes use the first path segment to select an upstream and remove that segment before forwarding the request.

### Claude Code

Set `ANTHROPIC_BASE_URL` for that command:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:7878/anthropic claude
```

Use Claude Code's supported login or API key credential flow. Do not put credentials in a parallax7 URL or config file. See [Claude Code's gateway and subscription documentation](https://code.claude.com/docs/en/llm-gateway#subscriptions-and-gateways).

### Codex with ChatGPT login

Use Codex's built-in `openai_base_url` override while retaining its normal ChatGPT login:

```sh
codex -c 'openai_base_url="http://127.0.0.1:7878/chatgpt/backend-api/codex"'
```

### Codex with an API key

For the OpenAI API, log in with `codex login --with-api-key`, then point Codex at the `/openai/v1` route:

```sh
codex -c 'openai_base_url="http://127.0.0.1:7878/openai/v1"'
```

Do not mix ChatGPT login with API key credentials or store credentials in shell scripts, URLs, or parallax7 configuration.

### Antigravity CLI

Set `GOOGLE_GEMINI_BASE_URL` to the Gemini route and select the Gemini provider:

```sh
GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:7878/gemini \
  agy --settings '{"modelProvider":"gemini"}'
```

Provide `GEMINI_API_KEY` through your existing environment or secret manager. This route uses Gemini API billing and credentials, not a Google Antigravity subscription.

### OpenCode 2.5.1

Set the provider base URLs in `opencode.json`:

```json
{
  "providers": {
    "opencode": {
      "settings": {
        "baseURL": "http://127.0.0.1:7878/opencode/inference/openai/v1"
      }
    },
    "opencode-go": {
      "settings": {
        "baseURL": "http://127.0.0.1:7878/opencode/inference/go/openai/v1"
      }
    }
  }
}
```

Set `OPENCODE_API_KEY` through your environment or secret manager, then run the model whose provider has the corresponding URL:

```sh
opencode run --model opencode/big-pickle "Reply with one word."
opencode run --model opencode-go/kimi-k3 "Reply with one word."
```

The gateway routes chat completions requests from these selected models to `opencode.ai`. Other models and auxiliary requests may use different endpoints.

### Grok Build

Set `GROK_CLI_CHAT_PROXY_BASE_URL` to Grok's `/v1` route for managed chat-proxy traffic:

```sh
GROK_CLI_CHAT_PROXY_BASE_URL=http://127.0.0.1:7878/grok/v1 grok
```

This variable redirects only chat-proxy traffic. It does not redirect requests authenticated with `XAI_API_KEY`. To route xAI API-key requests, configure a custom model in `~/.grok/config.toml`:

```toml
[model.parallax]
model = "grok-4.6"
base_url = "http://127.0.0.1:7878/xai/v1"
env_key = "XAI_API_KEY"
api_backend = "responses"
```

Then select it when starting Grok Build:

```sh
grok --model parallax
```

Keep the value of `XAI_API_KEY` in your environment or secret manager. The gateway forwards its bearer authorization to the fixed `api.x.ai` upstream. The custom model routes requests for the selected model. Auxiliary requests such as model catalog or title calls may bypass it.

The gateway passes streaming SSE and WebSocket connections through to the selected upstream.

## Extensions

An application that starts parallax7 can pass a configuration that loads WebAssembly modules:

```sh
parallax7 -config parallax7.json
```

Modules run in a sandbox inside the gateway and can be written in any language that compiles to WebAssembly and follows the [extension contract](docs/extensions.md). They can edit headers and JSON bodies, rewrite, drop or emit SSE events, NDJSON lines and WebSocket messages, and block a request with a status and body of their choice. The configuration decides which routes each module sees, what it may read or change, and what happens when it fails. Modules never receive credentials. Routes without a matching module keep the direct path.

## Scope and privacy

parallax7 forwards HTTP requests only for the configured inference routes. It does not intercept client login, telemetry, or other client traffic. It does not log or store request bodies or credentials. Extensions see only the data their permissions grant, without credential headers or credential query values. Traffic between a local client and parallax7 uses plaintext HTTP on loopback. The gateway uses HTTPS to its fixed upstream services. Treat the local machine and other processes running under your account as trusted.

## Development

```sh
gofmt -w $(find . -name '*.go')
go vet ./...
go test -race ./...
go build ./...
```

`cmd/parallax7` defines the fixed upstreams and the local HTTP server. `internal/gateway` strips the route prefix and forwards requests with Go's standard reverse proxy, sending requests that match an extension through the extension pipeline. `internal/extension` orders hooks and applies their results, `internal/stream` frames SSE, NDJSON and WebSocket traffic, `internal/wasm` runs modules with [wazero](https://wazero.io), and `internal/config` loads the configuration.

Tests build a Go test module for `wasip1`, so they need only the Go toolchain. Fuzz targets cover the stream codecs, result handling and configuration parsing:

```sh
go test ./internal/stream -run '^$' -fuzz FuzzSSESplit -fuzztime 60s
```

Optional CLI tests use isolated local mock servers, verify the expected authentication headers, and do not make model calls. Each harness runs once on the direct path and once through a WebAssembly extension. Claude Code and Codex also print a streamed answer that a module rewrote. Each CLI test skips independently when its CLI is not installed:

```sh
go test -tags cli -count=1 -run TestCLI ./internal/gateway
```
