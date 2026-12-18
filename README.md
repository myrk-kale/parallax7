<div align="center">
  <img src="docs/logo.png" width="144" height="144" alt="">
  <h1>parallax7</h1>
  <p><strong>A local gateway for the AI coding tools you already use.</strong></p>
  <p>Watch inference requests across five CLIs and run your own WebAssembly rules on live traffic.</p>
  <p>
    <a href="https://github.com/myrk-kale/parallax7/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/myrk-kale/parallax7?color=4636ed"></a>
    <a href="https://github.com/myrk-kale/parallax7/actions/workflows/ci-release.yml"><img alt="CI and release" src="https://github.com/myrk-kale/parallax7/actions/workflows/ci-release.yml/badge.svg?branch=main"></a>
    <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/badge/license-MIT-00897b"></a>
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

For Linux distribution packages, see [Install on Linux](#install-on-linux). You can also [download a ZIP](https://github.com/myrk-kale/parallax7/releases/latest) for macOS or Linux (arm64 or amd64), or Windows (amd64). Check it against `SHA256SUMS`, extract it and put the executable on your `PATH`. With Go 1.26 or newer, run `go install github.com/myrk-kale/parallax7/cmd/parallax7@latest`.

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

Download the [installer](packaging/install.sh) from GitHub Releases and review it before running it. It detects x86-64 or ARM64, downloads the matching package, verifies its SHA-256 checksum and calls the package manager you choose. Only the installation step needs root or `sudo`.

```sh
curl -fL https://github.com/myrk-kale/parallax7/releases/latest/download/install.sh -o install.sh
cat install.sh
```

| Distribution | Command | Package |
| --- | --- | --- |
| Debian, Ubuntu, Linux Mint | `sh install.sh apt` | `.deb` |
| Fedora, RHEL, Rocky Linux | `sh install.sh dnf` | `.rpm` |
| openSUSE | `sh install.sh zypper` | `.rpm` |
| Arch Linux | `sh install.sh pacman` | `.pkg.tar.zst` |
| Alpine Linux | `sh install.sh apk` | `.apk` |

On Alpine you can download the script with `wget -O install.sh https://github.com/myrk-kale/parallax7/releases/latest/download/install.sh`. Packages are unsigned. Alpine requires `--allow-untrusted` for the verified local file. The checksum comes from the same release and protects against file corruption. Review any package trust prompts before accepting.

Prefer a manual install? Download the package from [GitHub Releases](https://github.com/myrk-kale/parallax7/releases/latest) and compare its SHA-256 digest with the release manifest (`SHA256SUMS-linux` for v0.4.0). Install it as a local file with your package manager. The package installs `/usr/bin/parallax7`. It adds no repository or background service. To upgrade, repeat the installation with the latest release. To remove it, uninstall `parallax7` with the same manager.

## Why run a gateway?

When a coding agent stalls, it helps to know which provider it reached, how long the request took and whether a local rule ran. With parallax7, you can keep one terminal open while switching between Codex, Claude Code, OpenCode, Grok Build and Antigravity.

You can also put a rule in one place and apply it across clients. For example, a team can reject requests for unapproved models before they leave the machine. A developer investigating a streaming client can rewrite a single event type and leave the rest of the stream alone. Each module gets explicit permissions and a set of routes to match.

## How it works

```mermaid
flowchart LR
  A["Coding CLI"] --> B["Local gateway"]
  B -->|No matching rule| C["HTTPS upstream"]
  B -->|Matching rule| D["Wasm request hooks"]
  D -->|Allow| C
  D -->|Block| A
  C --> E["Response or stream"]
  E -->|Direct| A
  E -->|Matching hooks| F["Wasm response hooks"]
  F --> A
```

The first path segment selects a fixed upstream. For example, `POST /openai/v1/responses` becomes `POST https://api.openai.com/v1/responses`. The client keeps its authentication flow and provider protocol.

The [Go reverse proxy](internal/gateway) forwards unmatched traffic directly. For matching requests, the [extension pipeline](internal/extension) orders hooks and checks their results. The [stream codecs](internal/stream) reassemble SSE events, NDJSON lines and WebSocket messages across network reads. Modules can also process raw HTTP chunks. Whole-body hooks buffer content within configured limits.

Only requests pointed at the gateway pass through it. Login, telemetry, model discovery and other auxiliary calls may go directly to a service.

## Connect a client

The examples use the default port and POSIX shell syntax. If you change the port, update the client URL too. Keep credentials in the client's normal login flow, environment or secret manager.

| Client | Route | Upstream host |
| --- | --- | --- |
| [Claude Code](#claude-code) | `/anthropic` | `api.anthropic.com` |
| [Codex](#codex) | `/chatgpt` or `/openai` | `chatgpt.com` or `api.openai.com` |
| [OpenCode](#opencode) | `/opencode` | `opencode.ai` |
| [Grok Build](#grok-build) | `/grok` or `/xai` | `cli-chat-proxy.grok.com` or `api.x.ai` |
| [Antigravity](#antigravity) | `/gemini` | `generativelanguage.googleapis.com` |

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

Merge the provider entries you use into `opencode.json`. These examples cover Zen and Go with OpenCode 2.5.1.

```json
{
  "providers": {
    "opencode": {
      "settings": { "baseURL": "http://127.0.0.1:7878/opencode/inference/openai/v1" }
    },
    "opencode-go": {
      "settings": { "baseURL": "http://127.0.0.1:7878/opencode/inference/go/openai/v1" }
    }
  }
}
```

With `OPENCODE_API_KEY` available, choose a model for the configured provider.

```sh
opencode run --model opencode/big-pickle "Reply with one word."
opencode run --model opencode-go/kimi-k3 "Reply with one word."
```

### Grok Build

For managed chat-proxy traffic, set the proxy base URL.

```sh
GROK_CLI_CHAT_PROXY_BASE_URL=http://127.0.0.1:7878/grok/v1 grok
```

For requests authenticated with `XAI_API_KEY`, add a custom model to `~/.grok/config.toml` and launch `grok --model parallax`.

```toml
[model.parallax]
model = "grok-4.6"
base_url = "http://127.0.0.1:7878/xai/v1"
env_key = "XAI_API_KEY"
api_backend = "responses"
```

### Antigravity

Select the Gemini provider and supply `GEMINI_API_KEY` through your environment. This setup uses Gemini API credentials and billing. An Antigravity subscription does not cover these calls.

```sh
GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:7878/gemini \
  agy --settings '{"modelProvider":"gemini"}'
```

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
| `--config parallax7.json` | Load modules, permissions, limits and an optional readiness file. |
| `--log-level warn` | Set the minimum severity to `debug`, `info` (default), `warn` or `error`. |
| `--log-file PATH` | Choose the JSON Lines file. Use `-` for stderr only. |
| `--metrics 30s` | Report cumulative module counters every 30 seconds. Off by default. |
| `--wasm-debug` | Forward rate-limited guest stderr for debugging trusted modules. |

By default the server writes JSON records to stderr and to `parallax7/server.jsonl` under the user cache directory. It rotates at 10 MiB and keeps one backup with the suffix `.1`. Set `PARALLAX7_LOG_FILE` in both terminals or pass the same `--log-file PATH` to the server and viewer. Give each concurrent server a separate file.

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
