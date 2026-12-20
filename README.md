# Verified Risk Engine — Pre-Trade Position-Limit Gate

**Five pre-trade risk bugs in Go that pass `go test -race`, three TLA+ models that catch them, and a fair measurement of four concurrency designs.**

This repository is a self-contained Go and TLA+ study of a single-instrument **pre-trade position-limit gate** across an asynchronous order lifecycle (`Submit`, `RequestCancel`, `OnFill`, `OnCancelAck`, `OnReject`) for **Buy** and **Sell** orders under concurrent callers and reordered, duplicated exchange execution reports.

[Interactive walkthrough (RU / EN)](publication/lab.html) · [Technical article](publication/article.md) · [LinkedIn post](publication/linkedin.txt) · [Seven-page carousel PDF](publication/race-free-go.pdf)

### Scope & Non-Goals
This component models **position-limit reservation and execution-report reconciliation** (`[-MaxShort, +MaxLong]`). A full production pre-trade risk engine also requires price collars, notional/margin checks, max-order-size limits, `OrderCancelReplaceRequest` (amend) transitions, multi-instrument portfolio netting, kill switches, and persistent crash recovery — none of which are claimed here.

Likewise, "verified" refers strictly to **finite-state TLC model checking of the abstract protocol and synchronization designs** ([formal/](formal/)), complemented by differential fuzzing, linearizability checks, rejection-storm tests, and `-race` in Go ([risk/engine_test.go](risk/engine_test.go)) — not a mechanized refinement proof of compiled Go binaries.

## Core Domain Rules

An account tracks signed filled position `pos` and remaining open quantities `openBuy >= 0`, `openSell >= 0`. Open buys and open sells never offset each other because one side can fill while the opposite side rests unfilled on the book:

```text
WorstLong  = pos + openBuy  <= MaxLong
WorstShort = pos - openSell >= -MaxShort
```

Four protocol rules keep local risk state conservative even when exchange execution reports are delayed, duplicated, or delivered out of order:
1. **`RequestCancel` never frees risk headroom.** Capacity is released only when `OnCancelAck` confirms cancellation from the exchange.
2. **`OnFill(orderID, cumQty)` tracks a cumulative high-water mark (FIX `CumQty`).** Duplicate or stale out-of-order fills (`cumQty <= filledQty`) are idempotent no-ops.
3. **`OnCancelAck(orderID, finalCumQty)` reconciles unseen fills before releasing canceled remainder.** If `CancelAck(finalCumQty=40)` overtakes `PartialFill(40)` on the network, `pos` advances by `40` immediately and only `origQty - 40` leaves `openBuy`/`openSell`; the late `PartialFill(40)` is then ignored.
4. **Coupled fields transition atomically, and rejected submits do not dirty the order table.** Accepted orders remain recorded for the session epoch (for `ClOrdID` uniqueness and late-report idempotency), while rejected `Submit` calls consume zero table slots.

## Run Locally

Requires Go 1.25+ and Make (zero third-party Go dependencies). `make verify` additionally uses Java (tested with OpenJDK 21), Bash, and [TLC v1.8.0](https://github.com/tlaplus/tlaplus/releases/tag/v1.8.0) (auto-downloaded with SHA-256 check on first use, or supply `TLA_JAR=/path/to/tla2tools.jar`).

```sh
make test             # go vet + unit, rejection-storm, 16-worker stress, and linearizability tests
make demonstrate-bug  # 5 deterministic negative-control witnesses vs 4 safe implementations
make race             # full test suite under Go race detector (-race stays silent on all 5 bugs)
make fuzz             # differential fuzzing across all 4 safe implementations
make verify           # 14 deterministic TLC runs across 3 TLA+ modules
make benchmark        # 3 workloads x 4 engines x 4 caller counts + serial allocation checks
```

Replays write to `out/` by default; recorded reference outputs live in [results/](results/).

## Five Bugs That Pass `go test -race`

Run `make demonstrate-bug` ([results/demo.txt](results/demo.txt)):

| # | Negative control | Defect | Buggy `exchPos` / `worstLong` (limit 100) | All 4 repaired gates | TLC depth |
|---|---|---|---:|---:|---:|
| 1 | `bug-split-atomic` (submit) | `atomic.Load` check separated from `atomic.Add` | **106** | 98 (`OK`) | 5 |
| 2 | `bug-split-atomic` (torn fill) | `OnFill` decrements `openBuy` before incrementing `pos` | **106** | 98 (`OK`) | 5 |
| 3 | `bug-naive-netting` | Checks `pos + openBuy - openSell`; resting sell never fills | **160** | 80 (`OK`) | 6 |
| 4 | `bug-early-cancel` | Frees headroom on `RequestCancel`; in-flight fill wins at exchange | **160** | 80 (`OK`) | 6 |
| 5 | `bug-reorder-cancel-fill` | `CancelAck` overtakes `PartialFill` and ignores `finalCumQty` | **120** | 40 (`OK`) | 7 |

Bugs 3–5 hold a `sync.Mutex` around every operation: they are pure domain-protocol races with zero memory unsynchronization.

## What TLA+ Checks (14 Configurations Across 3 Modules)

See [formal/README.md](formal/README.md) and [results/tlc/summary.csv](results/tlc/summary.csv):

| Module | Configuration | Verdict | Generated | Distinct | Depth | What it checks |
|---|---|---|---:|---:|---:|---|
| `RiskProtocol` | `proto-bug-naive-netting` | `COUNTEREXAMPLE` | 670 | 290 | 6 | Open-sell netting breach (`exchPos > MaxLong`) |
| `RiskProtocol` | `proto-bug-early-cancel` | `COUNTEREXAMPLE` | 159 | 77 | 6 | Cancel-request release breach |
| `RiskProtocol` | `proto-bug-reorder-cancel-fill` | `COUNTEREXAMPLE` | 206 | 82 | 7 | `CancelAck` overtaking `PartialFill` |
| `RiskProtocol` | `proto-safe-lifecycle` | `PASS` | 19,326 | 3,926 | 11 | 16 `{Buy,Sell}×{1,2}` inputs, reordering & duplicates |
| `RiskProtocol` | `proto-safe-netting` | `PASS` | 34,974 | 5,195 | 15 | 3-order `Buy/Sell/Buy` lifecycle + `QuiescentSync` |
| `RiskConcurrency` | `conc-bug-split-submit` | `COUNTEREXAMPLE` | 13 | 11 | 5 | Split atomic load + add |
| `RiskConcurrency` | `conc-bug-torn-fill` | `COUNTEREXAMPLE` | 12 | 10 | 5 | Split multi-field `OnFill` across `openBuy` and `pos` |
| `RiskConcurrency` | `conc-packed-cas-mixed` | `PASS` | 991 | 416 | 11 | Two-step slot CAS → exposure CAS interleavings |
| `RiskConcurrency` | `conc-packed-cas-dup` | `PASS` | 518 | 280 | 12 | Duplicate-`orderID` reservation rollback |
| `RiskConcurrency` | `conc-{mutex,channel,batched}-mixed` | `PASS` | 66–938 | 48–393 | 9–13 | Serialized `ExecTask` baseline checks |
| `RingBuffer` | `ring-bug-lost-wakeup` | `COUNTEREXAMPLE` | 9,170 | 3,343 | 13 | Missing post-`sleeping:=1` recheck causes deadlock |
| `RingBuffer` | `ring-safe-wrap` | `PASS` | 40,564 | 11,254 | 23 | Vyukov sequence wrap-around, 3-state waiter, `Close()` |

## Four Concurrency Designs & Measured Trade-Offs

All four implementations share the same flat open-addressed order table layout and allocate `0 B/op, 0 allocs/op` in steady-state serial benchmarks ([results/allocations.txt](results/allocations.txt)). Recorded on Apple M4 Pro, Go `go1.25.6`, `GOMAXPROCS=4`, 7 repetitions of 400,000 logical risk ops per pass ([results/summary.csv](results/summary.csv)):

### 1. Unbatched Full Lifecycle (`Submit + PartialFill + CancelAck`)
| Callers | `mutex` Mops/s (p99) | `packed-cas` Mops/s (p99) | `channel-writer` Mops/s (p99) | `batched-writer` Mops/s (p99) |
|---:|---:|---:|---:|---:|
| 1 | 81.91 (`0.13 µs`) | 96.31 (`0.13 µs`) | 2.84 (`4.75 µs`) | 1.98 (`5.67 µs`) |
| 2 | 31.53 (`0.63 µs`) | 38.64 (`0.21 µs`) | 3.24 (`6.50 µs`) | 2.88 (`5.29 µs`) |
| 4 | 13.12 (`7.79 µs`) | 11.11 (`2.00 µs`) | 2.59 (`9.71 µs`) | 3.24 (`6.25 µs`) |
| 8 *(oversubscribed)* | 10.65 (`18.58 µs`) | 11.13 (`2.13 µs`, max `3.76 ms`) | 2.68 (`14.96 µs`) | 4.16 (`6.92 µs`) |

### 2. Fair 32-Op Batch Framing (`ApplyBatch`, 1 round-trip per 32 ops in both writers)
| Callers | `mutex` Mops/s (batch p99) | `packed-cas` Mops/s (batch p99) | `channel-writer` Mops/s (batch p99) | `batched-writer` Mops/s (batch p99) |
|---:|---:|---:|---:|---:|
| 1 | 84.63 (`0.63 µs`) | 91.68 (`0.71 µs`) | 37.77 (`5.67 µs`) | 28.71 (`6.54 µs`) |
| 4 | 70.64 (`47.33 µs`) | 9.28 (`27.96 µs`) | 49.24 (`9.67 µs`) | 45.65 (`7.25 µs`) |
| 8 *(oversubscribed)* | 65.09 (`112.54 µs`) | 9.26 (`32.67 µs`) | 47.33 (`13.75 µs`) | 50.23 (`10.00 µs`) |

### 3. At-Limit Fast Refusal (`reject`, 4 callers)
- `packed-cas`: `2,262.55 Mops/s` (`p99 = 0.042 µs`) — exits after one read-only shared cache-line `atomic.Load()` without probing the order table.
- `mutex`: `17.52 Mops/s` (`p99 = 0.54 µs`); `batched-writer`: `3.48 Mops/s`; `channel-writer`: `2.94 Mops/s`.

### Key Observations (Without Cherry-Picking)
1. **Batching mattered far more than replacing Go `chan` with a custom lock-free ring.** When both single-writer engines send an `ApplyBatch` slice in one message, idiomatic `channel-writer` reaches `49.2 Mops/s` at 4 callers — essentially matching the custom Vyukov MPSC `batched-writer` (`45.7–50.2 Mops/s`), with `batched-writer` trimming batch `p99` by ~25–30% (`7.25 µs` vs `9.67 µs`). On single unbatched calls with 1 caller, *both* actor designs are ~30–40× slower than `mutex` (`2–3` vs `82 Mops/s`) and occupy an extra background goroutine (`callers + 1` active goroutines on `GOMAXPROCS=4`).
2. **Lock-free `packed-cas` is not universally faster than `sync.Mutex`.** Enforcing fixed-table capacity tickets (`usedSlots`) alongside packed exposure CAS means `Submit` touches two contended atomics; at 4 callers `mutex` slightly leads unbatched throughput (`13.1` vs `11.1 Mops/s`) and wins batched throughput (`70.6` vs `9.3 Mops/s`, since `mutex` locks once per 32 ops while `packed-cas` performs 32 individual CAS cycles). `packed-cas` wins on 4-caller unbatched `p99` (`2.0 µs` vs `7.8 µs`) and read-only rejections (`2.26 Gops/s`), at the cost of 21-bit lot bounds (`MaxLong + MaxShort <= 2,097,151`) and a fixed session table.
3. **Oversubscription (`8 callers on GOMAXPROCS=4`) measures scheduler interaction.** Tight non-yielding CAS loops hold all 4 Ps until Go's `sysmon` triggers asynchronous preemption (`~3.8–10 ms` `max` latency spikes for waiting runnable goroutines), whereas `mutex` barging inflates batch `p99` to `112.5 µs` while FIFO single-writer queues keep batch `p99` around `10–14 µs`. See [results/README.md](results/README.md) for full caveats.

## Repository Map

| Purpose | Files |
|---|---|
| Position-limit gate implementations | [risk/engine.go](risk/engine.go), [risk/packed_cas.go](risk/packed_cas.go), [risk/writers.go](risk/writers.go) |
| Five negative-control bugs & witnesses | [risk/bugs.go](risk/bugs.go), [risk/witness.go](risk/witness.go), [cmd/demo/main.go](cmd/demo/main.go) |
| Unit, rejection-storm, stress, linearizability & fuzz tests | [risk/engine_test.go](risk/engine_test.go), [risk/bench_test.go](risk/bench_test.go) |
| TLA+ protocol, CAS, and ring-buffer models | [formal/RiskProtocol.tla](formal/RiskProtocol.tla), [formal/RiskConcurrency.tla](formal/RiskConcurrency.tla), [formal/RingBuffer.tla](formal/RingBuffer.tla) |
| Benchmark harness & recorded outputs | [cmd/bench/main.go](cmd/bench/main.go), [results/](results/) |
| Article, interactive lab, LinkedIn post & PDF carousel | [publication/](publication/) |
