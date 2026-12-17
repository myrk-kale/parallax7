# parallax7

parallax7 is a small local HTTP gateway that routes requests to fixed OpenAI, Anthropic, and ChatGPT upstreams. It lets supported CLI clients send inference requests through a loopback URL while keeping their normal credentials in the client.

## Install

Download the ZIP for your OS and architecture from the [GitHub Releases](https://github.com/myrk-kale/parallax7/releases) page, then extract and run the binary. Or install Go 1.26+ and run from a checkout:

```sh
go run ./cmd/parallax7
```

The gateway listens only on `127.0.0.1:7878` by default. Choose another port with `-port`:

```sh
parallax7 -port 8787
```

## Configure a client

Run parallax7 in one terminal, then start your client in another. Routes use the first path segment to select an upstream and remove that segment before forwarding the request.

### Claude Code

For Claude Code, set `ANTHROPIC_BASE_URL` for that command:

```sh
ANTHROPIC_BASE_URL=http://127.0.0.1:7878/anthropic claude
```

This keeps Claude Code's normal login and subscription flow. If you use API key authentication instead, set the key through Claude Code's supported environment variable or credential flow; do not put it in a parallax7 URL or config file. See [Claude Code's gateway and subscription documentation](https://code.claude.com/docs/en/llm-gateway#subscriptions-and-gateways).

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

Do not mix ChatGPT login with API key credentials. Do not save credentials in shell scripts, URLs, or parallax7 configuration. The gateway forwards request authorization headers to the selected upstream.

The gateway passes streaming SSE and WebSocket connections through to the selected upstream.

## Scope and privacy

parallax7 proxies inference HTTP requests only. It does not intercept client login, telemetry, or other client traffic. It does not log or store request bodies or credentials. Traffic between a local client and parallax7 uses plaintext HTTP on loopback; the gateway uses HTTPS to its fixed upstream services. Treat the local machine and other processes running under your account as trusted.

## Development

```sh
gofmt -w $(find . -name '*.go')
go vet ./...
go test -race ./...
go build ./...
```

The implementation is intentionally small: `cmd/parallax7` defines the fixed upstreams and local HTTP server; `internal/gateway` strips the route prefix and forwards the request with Go's standard reverse proxy.

Optional live CLI tests use keyless local mocks, but require both `claude` and `codex` installed:

```sh
go test -tags cli -run TestCLI ./internal/gateway
```
