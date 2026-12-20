# Verified Risk Engine

**A formally checked, multi-architecture pre-trade position risk engine in Go and TLA+.**

This repository models and benchmarks a single-instrument pre-trade risk gate across the full asynchronous order lifecycle (`Submit`, `RequestCancel`, `OnFill`, `OnCancelAck`, `OnReject`) for both **Buy** and **Sell** orders under concurrent callers and reordering, duplicating exchange execution reports.

It pairs:
- **Five real-world negative-control bugs** (split-atomic submit, torn multi-field fill, naive open-order netting, premature cancel release, and `CancelAck` overtaking `PartialFill`) — **all of which pass `go test -race` cleanly while breaching true exchange position limits**.
- **Two TLA+ specifications** checked exhaustively with TLC ([RiskProtocol.tla](formal/RiskProtocol.tla) and [RiskConcurrency.tla](formal/RiskConcurrency.tla)): 5 minimal counterexamples + 6 exhaustive safety passes up to 34,974 generated states.
- **Four zero-allocation verified Go concurrency architectures** implementing the identical `risk.Engine` contract:
  1. `mutex` — `sync.Mutex` over full `int64` limits and a flat open-addressed order table.
  2. `packed-cas` — lock-free bit-packed `atomic.Uint64` `(pos, openBuy, openSell)` exposure word + lock-free packed per-order slots (21-bit lot bounds, fixed pre-allocated table).
  3. `channel-writer` — idiomatic single-owner goroutine over an unbuffered Go channel (unbatched actor baseline).
  4. `batched-writer` — single-owner goroutine over a 128-byte-padded lock-free Vyukov MPSC ring buffer with batch draining and `ApplyBatch` frame support.

The experiment is offline and self-contained with zero third-party Go module dependencies.

## Core Safety Invariants

An account tracks signed filled net position `pos` and remaining open quantities `openBuy >= 0`, `openSell >= 0` within immutable limits `[-MaxShort, +MaxLong]`. Open buys and sells **never** net against each other because either side may fill while the opposite side rests unfilled:

```text
WorstLong  = pos + openBuy  <= MaxLong
WorstShort = pos - openSell >= -MaxShort
```

Protocol rules enforced across asynchronous, duplicating, and reordered exchange reports:
1. **`RequestCancel` never releases risk headroom.** Capacity is freed only when the exchange confirms cancellation via `OnCancelAck`.
2. **`OnFill(orderID, cumQty)` uses cumulative high-water-mark fills (FIX `CumQty`).** Duplicate or stale out-of-order fill reports (`cumQty <= filledQty`) are idempotent no-ops.
3. **`OnCancelAck(orderID, finalCumQty)` reconciles unseen fills atomically.** If `CancelAck(40)` overtakes a delayed `PartialFill(40)` on the network, `OnCancelAck` folds the missing `40` lots into `pos` before releasing only the true canceled remainder (`origQty - 40`), and the late `PartialFill(40)` becomes an idempotent no-op.
4. **Coupled multi-field updates are atomic.** Updating `pos` and `openBuy` across two separate `atomic.Int64` counters creates a race-detector-clean window that either breaches `WorstLong` (decrement `openBuy` first) or causes transient limit violations / false refusals (increment `pos` first).

## Run the Experiment

Requires Go 1.25+ and Make. `make verify` additionally requires Java (tested with OpenJDK 21), Bash, and [TLC v1.8.0](https://github.com/tlaplus/tlaplus/releases/tag/v1.8.0) (downloaded automatically with SHA-256 verification on first run, or pass `TLA_JAR=/absolute/path/to/tla2tools.jar` offline).

```sh
make test             # go vet + unit, equivalence, 16-worker stress, and linearizability tests
make demonstrate-bug  # 5 deterministic negative-control witnesses vs all 4 verified engines
make race             # full test suite under Go race detector (-race stays silent on all 5 bugs)
make fuzz             # fuzz behavioral equivalence across all 4 engines
make verify           # 11 deterministic TLC model-checking runs (5 counterexamples + 6 exhaustive passes)
make benchmark        # 3 workloads x 4 engines x 4 worker counts + serial allocation benchmarks
```

Replays write to `out/` by default; the recorded reference snapshot lives in [results/](results/).

## Five Bugs That Pass `go test -race`

Run `make demonstrate-bug` (recorded in [results/demo.txt](results/demo.txt)):

| # | Bug (negative control) | Failure mechanism | Buggy `exchPos` / `worstLong` (limit 100) | All 4 verified engines | TLC depth |
|---|---|---|---:|---:|---:|
| 1 | `bug-split-atomic` (submit) | `atomic.Load` check separated from `atomic.Add` | **106** | 98 (`OK`) | 5 |
| 2 | `bug-split-atomic` (torn fill) | `OnFill` decrements `openBuy` before incrementing `pos` | **106** | 98 (`OK`) | 5 |
| 3 | `bug-naive-netting` | Checks `pos + openBuy - openSell` instead of side worst-case | **160** | 80 (`OK`) | 6 |
| 4 | `bug-early-cancel` | Frees headroom on `RequestCancel`; fill beats cancel at exchange | **160** | 80 (`OK`) | 6 |
| 5 | `bug-reorder-cancel-fill` | `CancelAck` overtakes `PartialFill` and ignores `finalCumQty` | **120** | 40 (`OK`) | 7 |

## Formal Verification Summary (TLA+ / TLC)

See [formal/README.md](formal/README.md) and [results/tlc/summary.csv](results/tlc/summary.csv).

| Module | Configuration | Verdict | Generated states | Distinct states | Depth |
|---|---|---|---:|---:|---:|
| `RiskProtocol` | `proto-bug-naive-netting` | `COUNTEREXAMPLE` | 670 | 290 | 6 |
| `RiskProtocol` | `proto-bug-early-cancel` | `COUNTEREXAMPLE` | 159 | 77 | 6 |
| `RiskProtocol` | `proto-bug-reorder-cancel-fill` | `COUNTEREXAMPLE` | 206 | 82 | 7 |
| `RiskProtocol` | `proto-safe-lifecycle` | `PASS` | 19,326 | 3,926 | 11 |
| `RiskProtocol` | `proto-safe-netting` | `PASS` | 34,974 | 5,195 | 15 |
| `RiskConcurrency` | `conc-bug-split-submit` | `COUNTEREXAMPLE` | 13 | 11 | 5 |
| `RiskConcurrency` | `conc-bug-torn-fill` | `COUNTEREXAMPLE` | 12 | 10 | 5 |
| `RiskConcurrency` | `conc-mutex-mixed` | `PASS` | 66 | 48 | 9 |
| `RiskConcurrency` | `conc-packed-cas-mixed` | `PASS` | 991 | 416 | 11 |
| `RiskConcurrency` | `conc-channel-writer-mixed` | `PASS` | 770 | 256 | 13 |
| `RiskConcurrency` | `conc-batched-writer-mixed` | `PASS` | 938 | 393 | 13 |

In particular, `conc-packed-cas-mixed` models the **two separate CAS steps** of [risk/packed_cas.go](risk/packed_cas.go) (per-order slot CAS followed by packed exposure CAS) and verifies that `WorstCaseBound` and `QuiescentAccounting` hold across every interleaving where `OnCancelAck`, `Submit(Buy)`, and `Submit(Sell)` execute between the two CAS instructions.

## Benchmark Results (Apple M4 Pro, Go 1.25.6, `GOMAXPROCS=4`)

All four engines share the same flat open-addressed order table layout (comparing synchronization rather than Go `map` hashing) and report **`0 B/op, 0 allocs/op`** in steady-state serial benchmarks ([results/allocations.txt](results/allocations.txt)). Medians across 7 repetitions of 200,000 logical risk ops per pass ([results/summary.csv](results/summary.csv)):

### 1. Unbatched Full Order Lifecycle (`Submit + PartialFill + CancelAck`, 4 & 8 callers)
| Callers | Engine | Mops/s | p50 | p99 | p99.9 | max |
|---:|---|---:|---:|---:|---:|---:|
| 4 | `packed-cas` | **20.091** | 0.29 µs | **2.08 µs** | 13.25 µs | 479 µs |
| 4 | `mutex` | 10.141 | 0.17 µs | 7.25 µs | 19.54 µs | 147 µs |
| 4 | `batched-writer` | 3.218 | 1.21 µs | 6.04 µs | **10.04 µs** | **31 µs** |
| 4 | `channel-writer` | 2.489 | 0.88 µs | 11.96 µs | 19.46 µs | 57 µs |
| 8 | `packed-cas` | **17.288** | 0.29 µs | **2.63 µs** | 12.33 µs | **10,888 µs (10.9 ms)** |
| 8 | `mutex` | 10.640 | 0.21 µs | 17.04 µs | 42.92 µs | 117 µs |
| 8 | `batched-writer` | 4.066 | 2.00 µs | 6.96 µs | **11.29 µs** | **28 µs** |
| 8 | `channel-writer` | 2.704 | 1.79 µs | 14.71 µs | 25.04 µs | 62 µs |

### 2. Gateway Burst Framing (`ApplyBatch`, 32 mixed lifecycle ops/call, 4 & 8 callers)
| Callers | Engine | Mops/s | Batch p50 | Batch p99 | Batch p99.9 | Batch max |
|---:|---|---:|---:|---:|---:|---:|
| 4 | `mutex` | **85.636** | 0.29 µs | 26.63 µs | 75.38 µs | 126 µs |
| 4 | `batched-writer` | **52.161** | 2.38 µs | **6.38 µs** | **12.63 µs** | **19.5 µs** |
| 4 | `packed-cas` | 11.420 | 8.67 µs | 31.92 µs | 86.38 µs | 241 µs |
| 4 | `channel-writer` | 2.636 | 45.58 µs | 96.96 µs | 130.00 µs | 162 µs |
| 8 | `mutex` | **80.481** | 0.46 µs | 71.00 µs | 173.17 µs | 287 µs |
| 8 | `batched-writer` | **62.175** | 3.71 µs | **8.33 µs** | **17.04 µs** | **19.4 µs** |
| 8 | `packed-cas` | 14.717 | 6.08 µs | 40.13 µs | 100.92 µs | 142 µs |
| 8 | `channel-writer` | 2.673 | 101.42 µs | 209.96 µs | 253.71 µs | 296 µs |

### 3. At-Limit Refusal (`reject`, 8 callers)
- `packed-cas`: **661.341 Mops/s**, `p99 = 0.042 µs` (pure read-only shared cache line `atomic.Load()`).
- `mutex`: `13.942 Mops/s`, `p99 = 12.67 µs` (exclusive lock required even on refusal).
- `batched-writer`: `4.178 Mops/s`, `p99 = 6.63 µs`; `channel-writer`: `2.886 Mops/s`, `p99 = 14.33 µs`.

### Architectural Takeaway
Each architecture dominates a distinct real-world regime:
- **`mutex`** is simplest, supports full `int64` limits and dynamic table growth, and leads raw batched throughput (`85.6 Mops/s`), but exhibits severe barging tail latency under oversubscription (`71 µs` p99 / `287 µs` max at 8 workers).
- **`packed-cas`** leads unbatched concurrent throughput (`20.1 Mops/s`) and scales read-only rejections to `661 Mops/s`, at the cost of bounded 21-bit limits (`MaxLong + MaxShort <= 2,097,151`), fixed table capacity, and `10.9 ms` worst-case spin-loop preemption tails when `workers > GOMAXPROCS`.
- **`batched-writer`** (MPSC ring buffer + single owner) is **23× faster than naive `channel-writer`** (`62.2` vs `2.67 Mops/s` at 8 workers) while delivering the **tightest, flattest tail latency of all four architectures** (`8.3 µs` p99, `19.4 µs` max — **8.5× lower p99 and 15× lower max than `mutex`**).

See [results/README.md](results/README.md) for measurement methodology and caveats.

## Repository Map

| Purpose | Files |
|---|---|
| Verified Go engines (`mutex`, `packed-cas`, `channel-writer`, `batched-writer`) | [risk/engine.go](risk/engine.go), [risk/packed_cas.go](risk/packed_cas.go), [risk/writers.go](risk/writers.go) |
| Negative-control bugs and deterministic witnesses | [risk/bugs.go](risk/bugs.go), [risk/witness.go](risk/witness.go), [cmd/demo/main.go](cmd/demo/main.go) |
| Tests, 16-worker stress, linearizability oracle, fuzzing, alloc bench | [risk/engine_test.go](risk/engine_test.go), [risk/bench_test.go](risk/bench_test.go) |
| TLA+ protocol & concurrency specs + runner | [formal/RiskProtocol.tla](formal/RiskProtocol.tla), [formal/RiskConcurrency.tla](formal/RiskConcurrency.tla), [formal/check.sh](formal/check.sh) |
| Multi-workload benchmark harness & recorded data | [cmd/bench/main.go](cmd/bench/main.go), [results/](results/) |
| Original v1 single-counter walkthrough & LinkedIn assets (archived) | [publication/](publication/) |
