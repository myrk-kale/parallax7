# WebAssembly runtime benchmark baseline

Initial measurements, December 2026. Host: Apple M4, macOS, arm64; Go 1.26.2. These are local microbenchmarks, not production budgets. Rerun on the same host and Go version before comparing.

Run with:

```sh
GOCACHE=/private/tmp/parallax7-go-cache GOMODCACHE=/private/tmp/parallax7-go-mod \
  go test ./internal/wasm -run '^$' \
  -bench 'Benchmark(Run|CompileLoad|RunLatencyPercentiles)$' -benchmem -count=5
```

The initial five `BenchmarkRun` samples were 26.9–27.7 µs/op, 24.9 KiB/op, 18 allocs/op. `BenchmarkCompileLoad` was 551–557 ms/op, about 60.1 MB/op and 289k allocs/op. This is cold compilation and contract validation without a shared compilation cache; it is not per-request runtime cost.

The no-op guest `BenchmarkRunLatencyPercentiles` measured a single-threaded p50 of 29.0 µs, p95 of 39.1 µs and p99 of 49.5 µs over 100 calls on the same host. The percentile sample includes timer and sorting overhead in aggregate `ns/op`; use the custom `p50-ns`, `p95-ns` and `p99-ns` metrics for call latency.

These measurements include JSON envelope creation, instance checkout, guest execution and result decoding. They do not cover full gateway requests, concurrent tails, streaming first-event latency, or real provider traffic. Do not infer default limits or regression budgets from this baseline.

## Gateway with a loopback upstream

Run `go test ./internal/gateway -run '^$' -bench '^BenchmarkGatewayScenarios$' -benchtime=100x -benchmem`.
The same host ran 100 sequential requests per scenario against an in-process handler and a loopback HTTP upstream. The empty plan selects no extensions. The header observer receives the request in a Wasm hook. JSON adds a tag with JSON Patch. The SSE guest uppercases each of 100 five-byte payloads. The benchmark checks status and output and rejects guest errors.

| Scenario | p50 µs | p95 µs | p99 µs | Requests/s | B/op | Allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Direct | 85 | 126 | 166 | 11207 | 40944 | 82 |
| Empty | 72 | 100 | 215 | 13325 | 40971 | 83 |
| Headers | 137 | 181 | 252 | 6816 | 89479 | 141 |
| JSON | 206 | 250 | 547 | 4501 | 138632 | 248 |
| SSE direct | 52 | 63 | 77 | 18971 | 45230 | 89 |
| SSE Wasm | 10559 | 12574 | 14731 | 92 | 5221404 | 6042 |

The upstream sends all 100 events in one write. Mean time to the first complete event at the response writer was 52.5 µs direct and 10.83 ms with Wasm. The stream reader processes complete units in each read before returning output. Mean elapsed time divided by event count was 0.53 µs direct and 108.34 µs with Wasm. A provider that flushes individual events has different latency. Small differences between direct and empty are within the variability of this short run.

Keep the existing 1 s hook timeout as a safety ceiling. These small guest operations fit comfortably within it, but a loop consumes the full timeout. The 32 MiB body and 16 MiB message caps are per-unit admission limits. Memory also depends on concurrent exchanges, serialization and guest copies. The [stress run](stress.md) exercises a 4 MiB body and pool contention. It does not establish safe peak memory at the caps. Tune concurrency and size limits together for the target machine.
