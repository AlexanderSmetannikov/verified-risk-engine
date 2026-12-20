# Race-free Go, broken position limit

*Five pre-trade risk bugs that pass `go test -race`, three TLA+ models that catch them, and two benchmark myths that didn't survive a fair test.*

Imagine reviewing a single-instrument position-limit gate. An account can hold between `-100` and `+100` lots. Concurrent goroutines submit `Buy` and `Sell` orders, request cancellations, and process execution reports (`Fill`, `CancelAck`, `Reject`) arriving from an exchange that can delay, duplicate, or reorder messages.

I built five broken versions of this gate before comparing four repairs. Every single broken version passes `go test -race` cleanly. Three of them hold a `sync.Mutex` around every method call. All five allow the true filled position at the exchange to breach the 100-lot limit.

This repository is an offline concurrency and protocol study, not a full institutional risk engine: price collars, notional/margin checks, `Cancel/Replace` amendments, multi-instrument portfolios, and crash recovery are out of scope. Narrowing the problem to position reservation and execution reconciliation makes the concurrency and protocol boundaries sharp enough to model-check end to end.

## Two ways to break atomics without a data race

An account tracks three coupled integers: signed filled position `pos`, reserved unfilled buy quantity `openBuy >= 0`, and reserved unfilled sell quantity `openSell >= 0`.

Putting those three counters in separate `atomic.Int64` fields fails in two distinct places:

1. **Check-then-act on `Submit`.** At `pos = 90` against a limit of `100`, two concurrent `Buy(8)` calls both load `openBuy == 0`, see `10` lots of headroom, and call `openBuy.Add(8)`. Potential exposure reaches `106`.
2. **Torn multi-field update on `OnFill`.** Even with a single open `Buy(8)` at `pos = 90`, when the fill arrives you must subtract `8` from `openBuy` and add `8` to `pos`. Decrementing `openBuy` first opens a race-free window where `(pos=90, openBuy=0)` lets a concurrent `Buy(8)` slip through (`98 + 8 = 106`). Incrementing `pos` first creates the mirror anomaly `(pos=98, openBuy=8)`, transiently reporting `106` and falsely rejecting fitting orders.

Go's race detector checks for unsynchronized conflicting memory accesses. Separate atomic loads and adds already form a valid sequentially consistent execution under the Go memory model. The broken invariant lives above individual variables.

## Three ways to break a `sync.Mutex` gate

Wrapping the entire struct in a `sync.Mutex` eliminates torn state, yet three common order-lifecycle shortcuts still breach the limit:

| Bug | What the code does | How the exchange breaks it (limit = 100) | True `exchPos` |
|---|---|---|---:|
| **Naive open-order netting** | Checks `pos + openBuy - openSell + qty <= MaxLong` | Trader submits `Buy 80`, `Sell 80`, `Buy 80`; both buys fill while the sell rests unfilled | **160** |
| **Early cancel release** | Subtracts `remaining` on `RequestCancel` before `CancelAck` | Trader submits `Buy 80`, requests cancel, submits `Buy 80`; exchange had already matched order 1 | **160** |
| **Unreconciled reordered `CancelAck`** | `OnCancelAck` frees locally-known `remaining`, ignoring `finalCumQty` | Order 1 (`Buy 80`) partially fills `40`, then cancels `40`; `CancelAck` arrives *before* `PartialFill(40)`, freeing all `80` so `Buy 80` enters | **120** |

The repairs come directly from worst-case accounting and FIX `CumQty` semantics:
- Check each side independently: `pos + openBuy <= MaxLong` and `pos - openSell >= -MaxShort`.
- Keep open exposure reserved through `CancelPending` until `OnCancelAck` arrives.
- Treat `OnFill(orderID, cumQty)` as a monotonic high-water mark (`cumQty <= filledQty` is an idempotent no-op).
- Carry authoritative `finalCumQty` on `OnCancelAck(orderID, finalCumQty)`: fold `finalCumQty - filledQty` into `pos` first, release `origQty - filledQty` from open exposure, and let any delayed `PartialFill(<= finalCumQty)` arrive later as a safe no-op.

## What TLA+ actually earned here

For a single monotonic counter, TLA+ is overkill. Once an asynchronous exchange can partially fill, cancel, duplicate, and reorder reports — or once a lock-free design splits state across multiple CAS steps — exhaustive search pays for itself.

Three TLA+ specifications run 14 deterministic TLC configurations (`make verify`):

1. **`RiskProtocol.tla`** models clients, the gate, an exchange (`exchPos`, `exchFilled`), and a reordering, duplicating network (`net` as a set of emitted reports). Without test barriers, TLC finds minimal counterexamples for naive netting (depth 6), early cancel (depth 6), and reordered `CancelAck`/`PartialFill` (depth 7), then exhausts `proto-safe-lifecycle` (19,326 generated / 3,926 distinct states) and `proto-safe-netting` (34,974 generated / 5,195 distinct states), verifying `TrueExchangeBound`, `WorstCaseBound`, `ConservativeEnvelope` (`pos - openSell <= exchPos <= pos + openBuy` even mid-flight), `Accounting`, and `QuiescentSync`.
2. **`RiskConcurrency.tla`** decomposes our bit-packed lock-free gate (`packed-cas`) into its separate hardware CAS instructions: per-order slot CAS followed by bit-packed `(pos, openBuy, openSell)` exposure CAS, plus exposure rollback when two callers race a duplicate `orderID`. TLC verifies that arbitrary interleavings between those steps preserve `WorstCaseBound` and `QuiescentAccounting`.
3. **`RingBuffer.tla`** models the low-level synchronization inside `batched-writer`: a bounded Vyukov MPSC sequence ring (`RingSize = 2` with 3 producers to force lap wrap-around), a 3-state `Pending / Parked / Done` caller waiter, and the consumer's `sleeping` park/wake protocol. When the consumer omits re-checking `slot.seq == head + 1` after storing `sleeping = 1`, TLC finds a **13-step lost-wakeup deadlock**. With the store-then-load recheck in place, TLC exhausts 40,564 generated (11,254 distinct) states at depth 23 with zero deadlocks, zero slot overwrites, and clean `Close()` draining.

These finite models verify abstract transition systems, not compiled Go assembly or bit-shift arithmetic. In Go, we complement them with differential fuzzing (`FuzzLifecycleEquivalence`), a real-time linearizability checker, 16-worker stress tests, and a rejection-storm test ensuring rejected unique `orderID`s consume zero slots in fixed-capacity tables.

## Four Go repairs and two benchmark lessons

All four implementations share the same flat open-addressed order table layout and report `0 B/op, 0 allocs/op` in steady-state serial benchmarks on an Apple M4 Pro (`go1.25.6`, `GOMAXPROCS=4`, 7 repetitions of 400,000 logical ops/pass):

1. **`mutex`** — `sync.Mutex` over full `int64` limits and a growable table.
2. **`packed-cas`** — packs `(pos, openBuy, openSell)` into one `atomic.Uint64` (22-bit signed `pos` + 21-bit `openBuy` + 21-bit `openSell`, `MaxLong + MaxShort <= 2,097,151`) and each accepted order into one `atomic.Uint64`, using an atomic slot-ticket counter so rejected orders never dirty the table.
3. **`channel-writer`** — single owner goroutine over an unbuffered Go `chan`.
4. **`batched-writer`** — single owner goroutine over a 128-byte-padded Vyukov MPSC ring buffer.

![Unbatched lifecycle p99 latency across callers](latency.svg)

### Four-caller comparison (`GOMAXPROCS=4`)

| Design | Unbatched lifecycle Mops/s | Unbatched p99 | Fair 32-op batch Mops/s | Batch p99 | At-limit reject Mops/s |
|---|---:|---:|---:|---:|---:|
| `mutex` | **13.12** | 7.79 µs | **70.64** | 47.33 µs | 17.52 |
| `packed-cas` | 11.11 | **2.00 µs** | 9.28 | 27.96 µs | **2,262.55** |
| `channel-writer` | 2.59 | 9.71 µs | 49.24 | 9.67 µs | 2.94 |
| `batched-writer` | 3.24 | 6.25 µs | 45.65 | **7.25 µs** | 3.48 |

Two results pushed back against common low-latency folklore:

- **Lesson 1: Fair batching erased most of the custom ring-buffer headline.** In an earlier draft, `channel-writer` executed `ApplyBatch` as 32 individual channel round-trips while `batched-writer` sent one batch message — creating a misleading 23× gap. Once `channel-writer` also sent the 32-op slice in a single channel message, idiomatic Go `chan` hit **49.24 Mops/s** at 4 callers, matching the custom Vyukov ring (**45.65 Mops/s**, or **50.23 vs 47.33 Mops/s** at 8 callers), with the ring trimming batch `p99` by ~25% (`7.25` vs `9.67 µs`). Meanwhile, for 1 synchronous unbatched caller, *both* single-writer actors are ~30–40× slower than an in-thread `mutex` (`2.0–2.8` vs `81.9 Mops/s`) and keep an extra owner goroutine active (`callers + 1` goroutines competing on `GOMAXPROCS=4`).
- **Lesson 2: Fixing a subtle table leak made `packed-cas` honest.** Before protecting the fixed open-addressing table against rejection storms, `packed-cas` claimed a table slot before checking exposure — allowing 64 rejected unique IDs to fill a small table and DoS subsequent valid orders. Fixing `Submit` to check exposure read-only first and gate accepted inserts with an atomic `usedSlots` ticket eliminated the leak and boosted at-limit read-only rejections to **2.26 billion ops/s**, while adding a second contended atomic on accepted submits. At 4 callers, `mutex` slightly led unbatched throughput (`13.12` vs `11.11 Mops/s`) and dominated batched throughput (`70.64` vs `9.28 Mops/s`), while `packed-cas` kept `3.9×` lower unbatched `p99` (`2.00` vs `7.79 µs`).

At `8` callers (`2×` oversubscribed on `GOMAXPROCS=4`), `packed-cas` recorded `max` spikes of `3.8–10 ms` — matching Go's asynchronous preemption quantum (`10 ms`) when four tight-loop callers hold all four `P`s while runnable peers wait in the run queue. Under the same oversubscription, `mutex` lock barging pushed batch `p99` to `112.5 µs`, whereas FIFO single-writer queues kept batch `p99` at `10.0–13.8 µs`.

## What I'd bring to the next review

Before debating `sync.Mutex` versus lock-free CAS or custom ring buffers, check the state transitions that a mutex cannot save:
1. Can an open sell ever forgive headroom for an open buy before either order fills?
2. Does `CancelRequest` free capacity before the exchange acknowledges it?
3. What happens when `CancelAck` overtakes an earlier `PartialFill` on the wire?

---

**Reproduce locally.** Run `make test`, `make demonstrate-bug`, `make race`, `make fuzz`, `make verify`, and `make benchmark`. See [formal/README.md](../formal/README.md) for TLA+ model scope and [results/README.md](../results/README.md) for measurement methodology.
