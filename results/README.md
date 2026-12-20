# Measurement & Verification Notes

## Host & Build Environment

Recorded on an Apple M4 Pro (12 logical CPUs, `darwin/arm64`), Go `go1.25.6`, `GOMAXPROCS=4`, no race instrumentation during benchmarks, no OS CPU pinning. See [environment.txt](environment.txt) and [allocations.txt](allocations.txt).

## Benchmark Design & Methodological Caveats

Each of the 48 cells (`4 engines × 4 caller counts × 3 workloads`) ran 7 repetitions of ~400,000 logical risk operations per pass with rotated execution order. [runs.csv](runs.csv) contains all 336 per-run summaries; [summary.csv](summary.csv) reports medians across repetitions plus the `min_p99_ns`–`max_p99_ns` spread.

- **`lifecycle`**: Unbatched single-op mixed Buy/Sell cycles (`Submit Buy 1 -> OnFill 1` paired with `Submit Sell 2 -> OnFill 1 -> OnCancelAck 1`, 5 logical ops per cycle, net position delta 0).
- **`batched`**: 32-op gateway frames via `ApplyBatch` (16 alternating Buy/Sell `Submit` + `OnFill` pairs = 32 logical ops per call). Both `channel-writer` and `batched-writer` send the entire 32-op slice in **one single message round-trip** (`opBatch`), while `mutex` acquires its lock once per 32-op slice and `packed-cas` executes 32 individual lock-free operations. Throughput (`mops`) counts logical risk operations per second; latency quantiles measure one 32-op `ApplyBatch` call.
- **`reject`**: Initialized at `InitPos = MaxLong = 100`; every caller submits `Buy(1)` which is refused. `packed-cas` exits on its initial read-only `exposure.Load()` check without probing or mutating the order table.
- **Working-set size vs serial microbenchmark**: With `N = 400,000`, `lifecycle` inserts ~160,000 unique order IDs (~5–8 MB table, largely L2/SLC-resident on M4 Pro, ~10–12 ns/op at 1 caller). In contrast, [allocations.txt](allocations.txt) sweeps a `1 << 20` (1,048,576-order, 16–32 MB) table before resetting, reporting both per-iteration time and `ns/risk-op` (~20–30 ns/risk-op) across a larger cache footprint.
- **Goroutine count vs `GOMAXPROCS=4`**: `mutex` and `packed-cas` execute in caller goroutines (`1, 2, 4` callers fit within `4` Ps; `8` callers is 2× oversubscribed). `channel-writer` and `batched-writer` spawn an additional single-owner goroutine (`callers + 1` active goroutines), so at `4` callers there are `5` goroutines sharing `4` Ps, and at `1` caller cross-goroutine handoff makes both actor designs ~30–40× slower than in-thread execution.
- **Oversubscription & Go scheduler preemption**: At `8` callers on `GOMAXPROCS=4`, multi-millisecond `max_ns` spikes in `packed-cas` (`~3.8–10 ms`) reflect runnable caller goroutines waiting in Go's run queue while 4 peers run tight non-yielding loops until asynchronous preemption (`forcePreemptNS = 10ms`), rather than lock blocking inside CAS itself.
- **Timer quantization & closed-loop load**: On Apple Silicon (`darwin/arm64`), `time.Now()` resolves in ~41.67 ns ticks (`41/42/42 ns` empty pair baseline; not subtracted). Per-call `time.Now()` calls add non-critical-section work in the timed pass. All measurements are synchronous closed-loop (no independent open-loop arrival process or network stack).

## Recorded Verification Artifacts

- [demo.txt](demo.txt) — 5 negative-control witnesses vs all 4 repaired implementations
- [tests.txt](tests.txt) — `go vet` + unit, rejection-storm, duplicate-ID race, 16-worker stress, and linearizability tests
- [race.txt](race.txt) — full suite under `go test -race`
- [fuzz.txt](fuzz.txt) — `FuzzLifecycleEquivalence` differential fuzzing across all 4 engines
- [allocations.txt](allocations.txt) — serial `BenchmarkLifecycleSerial` and `BenchmarkBatch32Serial` (`0 B/op, 0 allocs/op` + `ns/risk-op`)
- [tlc/summary.csv](tlc/summary.csv) and `tlc/*.txt` — all 14 deterministic TLC model-checking runs across `RiskProtocol`, `RiskConcurrency`, and `RingBuffer`
