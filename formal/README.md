# Formal Verification Guide (TLA+ / TLC)

Run `make verify` from the repository root. Two TLA+ modules separate **asynchronous exchange protocol correctness** from **in-process Go concurrency atomicity**. Together they run 11 TLC configurations: **5 negative controls** (each expected to fail with a minimal-depth counterexample) and **6 exhaustive safety checks** (each expected to exhaust the full reachable state graph with zero violations).

## 1. Asynchronous Exchange Protocol ([RiskProtocol.tla](RiskProtocol.tla))

Models clients, the risk engine, an exchange matching engine (`exchPos`, `exchFilled`, `exchStatus`), and an asynchronous network (`net` modeled as a set of emitted `ExecReport` records, which simultaneously allows **arbitrary reordering** and **unbounded duplicate delivery**).

### Scenarios
| Configuration | Orders | Limits | Expected |
|---|---|---|---|
| `proto-bug-naive-netting` | 3 (`Buy 2, Sell 2, Buy 2`) | `[-2, +2]` | Counterexample (`exchPos = 4 > 2`) |
| `proto-bug-early-cancel` | 2 (`Buy 2, Buy 2`) | `[-2, +2]` | Counterexample (`exchPos = 4 > 2`) |
| `proto-bug-reorder-cancel-fill` | 2 (`Buy 2, Buy 2`) | `[-2, +2]` | Counterexample (`exchPos = 3 > 2`) |
| `proto-safe-lifecycle` | 2 (all 16 `{Buy,Sell} x {1,2}` inputs) | `[-2, +2]` | Exhaustive PASS |
| `proto-safe-netting` | 3 (`Buy 2, Sell 2, Buy 2`) | `[-2, +2]` | Exhaustive PASS |

### Verified Invariants
- **`TrueExchangeBound`:** The actual filled position at the exchange never violates `[-MaxShort, +MaxLong]` at any point in time.
- **`WorstCaseBound`:** `pos + openBuy <= MaxLong`, `pos - openSell >= -MaxShort`, and `openBuy, openSell >= 0`.
- **`ConservativeEnvelope`:** Even while execution reports are delayed, reordered, or duplicated in flight, `pos - openSell <= exchPos <= pos + openBuy` always holds.
- **`Accounting`:** `pos`, `openBuy`, and `openSell` equal exact sums over per-order records.
- **`QuiescentSync`:** Once all orders are terminal at the exchange and all emitted reports have been applied, `pos = exchPos` and `openBuy = openSell = 0`.

## 2. In-Process Concurrency ([RiskConcurrency.tla](RiskConcurrency.tla))

Models multiple concurrent goroutines operating simultaneously on coupled multi-field exposure `(pos, openBuy, openSell)` and per-order slots (`Submit`, `OnFill`, `OnCancelAck`):

| Configuration | Architecture | Scenario | Expected |
|---|---|---|---|
| `conc-bug-split-submit` | Separate atomic counters | Two concurrent `Buy(8)` at `pos=90, limit=100` | Counterexample (`WorstLong = 106`) |
| `conc-bug-torn-fill` | Separate atomic counters | Open `Buy(8)` filling concurrently with `Buy(8)` | Counterexample (`WorstLong = 106`) |
| `conc-mutex-mixed` | `sync.Mutex` | Concurrent `OnFill(o1,2)` + `OnCancelAck(o1,2)` + `Submit(Buy 3)` + `Submit(Sell 4)` | Exhaustive PASS |
| `conc-packed-cas-mixed` | Two-step lock-free `packed-cas` | Same 4-worker mixed race | Exhaustive PASS |
| `conc-channel-writer-mixed` | Unbuffered `channel-writer` | Same 4-worker mixed race | Exhaustive PASS |
| `conc-batched-writer-mixed` | MPSC ring `batched-writer` | Same 4-worker mixed race | Exhaustive PASS |

### Why `conc-packed-cas-mixed` Matters
Our lock-free Go engine ([risk/packed_cas.go](../risk/packed_cas.go)) executes `OnFill` and `OnCancelAck` in **two distinct CAS instructions**:
1. CAS the packed per-order slot to atomically claim `(fillDelta, releaseTotal)`.
2. Separately CAS the bit-packed `(pos, openBuy, openSell)` exposure word.

`RiskConcurrency.tla` models these as **two separate non-atomic transitions** (`CASOrderSlot`, then `CASDeltaRead` / `CASDeltaSwap`), allowing `OnCancelAck`, `Submit(Buy)`, and `Submit(Sell)` to interleave arbitrarily between them. TLC proves that `WorstCaseBound` (including non-negativity of `openBuy`/`openSell` and position bounds) holds in every interleaving, and `QuiescentAccounting` holds whenever calls settle.

## Scope & Limits of the Formal Argument
- Model checking exhausts finite domains (`Orders`, bounded `qty`, integer arithmetic without machine overflow). Machine overflow, bit-packing bounds, Go runtime scheduling, and memory allocation are verified separately by unit tests, stress tests, `-race`, and fuzzing in [risk/engine_test.go](../risk/engine_test.go).
- No mechanized refinement proof links the TLA+ specs to compiled Go machine code; instead, the Go implementations mirror the modeled transitions directly and are cross-checked for behavioral equivalence.
- Liveness and lock-free progress/fairness under arbitrary OS preemption are outside the safety invariants checked by TLC.
