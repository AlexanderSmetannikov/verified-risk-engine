# Formal Verification Guide (TLA+ / TLC)

Run `make verify` from the repository root. Three TLA+ modules model the three distinct concurrency hazards in this repository:
1. **Asynchronous exchange protocol** ([RiskProtocol.tla](RiskProtocol.tla)) — domain rules under reordered and duplicated execution reports.
2. **Multi-field lock-free exposure transitions** ([RiskConcurrency.tla](RiskConcurrency.tla)) — split atomics vs two-step bit-packed CAS and serialized baselines.
3. **MPSC sequence ring & park/wake handoff** ([RingBuffer.tla](RingBuffer.tla)) — Vyukov ring wrap-around, store-then-load consumer parking, 3-state waiter wakeup, and `Close()` draining.

Together they execute **14 deterministic TLC runs**: **6 negative controls** (each producing a minimal-depth counterexample or deadlock trace) and **8 exhaustive finite-state checks**.

## 1. Asynchronous Exchange Protocol ([RiskProtocol.tla](RiskProtocol.tla))

Models clients, the position-limit gate, an exchange matching engine (`exchPos`, `exchFilled`, `exchStatus`), and an asynchronous network (`net` modeled as a set of emitted `ExecReport` records, allowing arbitrary reordering and unbounded duplicate delivery).

| Configuration | Orders | Limits | Expected |
|---|---|---|---|
| `proto-bug-naive-netting` | 3 (`Buy 2, Sell 2, Buy 2`) | `[-2, +2]` | Counterexample (`exchPos = 4 > 2`) |
| `proto-bug-early-cancel` | 2 (`Buy 2, Buy 2`) | `[-2, +2]` | Counterexample (`exchPos = 4 > 2`) |
| `proto-bug-reorder-cancel-fill` | 2 (`Buy 2, Buy 2`) | `[-2, +2]` | Counterexample (`exchPos = 3 > 2`) |
| `proto-safe-lifecycle` | 2 (all 16 `{Buy,Sell} x {1,2}` inputs) | `[-2, +2]` | Exhaustive PASS |
| `proto-safe-netting` | 3 (`Buy 2, Sell 2, Buy 2`) | `[-2, +2]` | Exhaustive PASS |

Checked invariants: `TrueExchangeBound`, `WorstCaseBound`, `ConservativeEnvelope` (`pos - openSell <= exchPos <= pos + openBuy` even mid-flight), `Accounting`, and `QuiescentSync`.

## 2. Multi-Field Exposure & Two-Step Packed CAS ([RiskConcurrency.tla](RiskConcurrency.tla))

| Configuration | Modeled mechanism | Scenario | Expected |
|---|---|---|---|
| `conc-bug-split-submit` | Separate atomic counters | Two concurrent `Buy(8)` at `pos=90, limit=100` | Counterexample (`WorstLong = 106`) |
| `conc-bug-torn-fill` | Separate atomic counters | Open `Buy(8)` filling concurrently with `Buy(8)` | Counterexample (`WorstLong = 106`) |
| `conc-packed-cas-mixed` | Multi-step `packed-cas` | Concurrent `OnFill(o1,2)` + `OnCancelAck(o1,2)` + `Submit(Buy 3)` + `Submit(Sell 4)` | Exhaustive PASS |
| `conc-packed-cas-dup` | Multi-step `packed-cas` + duplicate-ID rollback | Two concurrent `Submit(id=1, Buy 3)` + `Submit(id=2, Buy 3)` | Exhaustive PASS |
| `conc-mutex-mixed` | Serialized critical section baseline | Same 4-worker mixed race | Exhaustive PASS |
| `conc-channel-writer-mixed` | Rendezvous single-owner baseline | Same 4-worker mixed race | Exhaustive PASS |
| `conc-batched-writer-mixed` | Queued single-owner baseline | Same 4-worker mixed race | Exhaustive PASS |

Note on abstraction fidelity: `conc-mutex-mixed`, `conc-channel-writer-mixed`, and `conc-batched-writer-mixed` model domain serialization via an atomic `ExecTask` transition (so they serve only as structural sanity checks on lock/queue serialization). The genuinely non-trivial checks here are **`conc-packed-cas-mixed`** and **`conc-packed-cas-dup`**, which decompose `packed-cas` into its distinct hardware CAS steps (order-slot CAS separated from exposure-word CAS, plus duplicate-`orderID` exposure rollback) and verify `WorstCaseBound` and `QuiescentAccounting` across all interleavings.

## 3. Vyukov MPSC Ring & Park/Wake Protocol ([RingBuffer.tla](RingBuffer.tla))

Models the low-level coordination inside `batchedWriterEngine` ([risk/writers.go](../risk/writers.go)) with 3 concurrent producers and `RingSize = 2` (forcing immediate wrap-around on slot sequence numbers `head + RingSize`):

| Configuration | Modeled mechanism | Expected |
|---|---|---|
| `ring-bug-lost-wakeup` | Consumer parks after `sleeping := 1` without re-checking `slot.seq == head + 1` | Deadlock counterexample |
| `ring-safe-wrap` | Store-then-load recheck + 3-state `Pending/Parked/Done` waiter + `Close()` | Exhaustive PASS |

Checked properties: deadlock freedom up to `Terminated`, `NoSlotOverwrite` across ring wrap-around, `NoMissedWaiterWakeup`, and `CleanShutdown` (`head = tail` and all producers answered before consumer stops).

## What Is Not Formally Verified
- **No mechanized binary refinement:** TLA+ checks abstract state-transition models over small finite bounds, not the compiled Go assembly, hash-table probing arithmetic, bit shifts, or runtime `sync.Pool`. Those layers are exercised by unit tests, rejection-storm tests, `-race`, and differential fuzzing in [risk/engine_test.go](../risk/engine_test.go).
- **Liveness under arbitrary scheduling:** The models check safety invariants and deadlock freedom, not starvation bounds or lock-free progress under unfair OS/Go goroutine preemption.
