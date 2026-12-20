# Measurement & Verification Notes

## Host & Build Environment

Recorded on an Apple M4 Pro (12 logical CPUs, `darwin/arm64`), Go `go1.25.6`, `GOMAXPROCS=4`, no race instrumentation during benchmarks, no OS CPU pinning. See [environment.txt](environment.txt) and [allocations.txt](allocations.txt).

## Benchmark Design

Each of the 48 cells (`4 verified engines × 4 worker counts × 3 workloads`) ran 7 repetitions with rotated execution order. [runs.csv](runs.csv) contains all 336 per-run summaries; [summary.csv](summary.csv) reports medians across repetitions plus the `min_p99_ns`–`max_p99_ns` spread.

- **`lifecycle`**: Unbatched single-op mixed Buy/Sell order cycles (`Submit Buy 1 -> OnFill 1` paired with `Submit Sell 2 -> OnFill 1 -> OnCancelAck 1`, 5 logical ops per cycle, net position delta 0). Every order exercises worst-case exposure checks, order-table insertion/lookup, partial fills, and cancel reconciliation.
- **`batched`**: Gateway burst framing via `ApplyBatch` (16 alternating Buy/Sell `Submit` + `OnFill` pairs = 32 logical ops per call). Throughput (`mops`) counts logical risk operations per second; latency quantiles measure one 32-op `ApplyBatch` call.
- **`reject`**: Engine initialized at `InitPos = MaxLong = 100`; every worker submits `Buy(1)` which must be refused. Isolates read-only vs exclusive-lock refusal scaling.
- **Fair table layout**: `mutex`, `channel-writer`, and `batched-writer` share the same pre-sized flat open-addressed order table as `packed-cas` so benchmarks compare synchronization primitives rather than Go runtime `map` hashing.
- **Separate timing passes**: Throughput uses one outer timer around the uninstrumented pass; latency uses a separate pass timing each call into pre-touched per-worker slice regions. Both passes assert exact post-pass `Snapshot()` accounting.
- **Timer quantization & closed-loop caveats**: On Apple Silicon (`darwin/arm64`), `time.Now()` resolves in ~41.67 ns ticks (`0/42/42 ns` empty pair baseline; not subtracted). Per-call `time.Now()` calls add non-critical-section work in the timed pass and act as mild backoff compared to the uninstrumented pass. All passes are synchronous closed-loop (no independent open-loop arrival queue or network stack).

## Recorded Verification Artifacts

- [demo.txt](demo.txt) — 5 negative-control witnesses vs all 4 verified engines
- [tests.txt](tests.txt) — `go vet` + unit, equivalence, 16-worker concurrent stress, and linearizability tests
- [race.txt](race.txt) — full suite under `go test -race`
- [fuzz.txt](fuzz.txt) — `FuzzLifecycleEquivalence` cross-engine differential fuzz run
- [allocations.txt](allocations.txt) — serial `BenchmarkLifecycleSerial` and `BenchmarkBatch32Serial` (`0 B/op, 0 allocs/op` across all four engines)
- [tlc/summary.csv](tlc/summary.csv) and `tlc/*.txt` — all 11 deterministic TLC model-checking runs
