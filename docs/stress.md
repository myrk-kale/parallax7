# Gateway stress benchmarks

Run the stress suite separately from the standard gateway benchmarks:

```sh
GOCACHE=/private/tmp/parallax7-go-cache GOMODCACHE=/private/tmp/parallax7-go-mod \
  go test ./internal/gateway -run '^$' -bench '^BenchmarkStress' -benchmem -benchtime=20x
```

The benchmarks use the actual WASI guest compiled by `internal/wasmtest`, the
production config loader, a real HTTP gateway, and local upstream servers.
Cases cover a throttled SSE reader, a 4 MiB inspected request body, eight
concurrent requests contending for one guest instance running until timeout,
and a guest trap with fail-open behavior. Results include Go's ns/op, B/op and
allocs/op, plus p50/p95/p99 operation latency and process heap/total allocation
snapshots.

## Reference run

Apple M4, macOS arm64, Go 1.26.2, GOMAXPROCS 10, 20 iterations per case.
Latency is in milliseconds. With 20 observations p99 is the maximum observed.
Pool latency measures a batch of eight requests.

| Scenario | Mean | p50 | p95 | p99 | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Slow SSE client | 7.99 | 7.82 | 8.78 | 9.31 | 4,083,052 | 4,057 |
| 4 MiB body | 770.12 | 768.56 | 784.00 | 788.90 | 73,430,688 | 391 |
| Guest pool contention | 53.39 | 53.74 | 54.47 | 54.48 | 14,611,236 | 81,178 |
| Guest trap | 2.49 | 2.50 | 2.86 | 2.94 | 7,473,466 | 41,816 |

The benchmark checks status and response content on every iteration. Pool
contention also asserts that the real module metric records saturation; the
trap case asserts an error was recorded. The body hook has a 10 second timeout
because processing 4 MiB in the guest exceeded the default 1 second during
validation. Heap and total allocation snapshots are process-wide and include
setup plus earlier benchmark work, so use `-benchmem`'s B/op and allocs/op
for per-operation comparisons. The SSE test adds 100 µs pauses while draining
64 events, so its latency includes client backpressure by design.
