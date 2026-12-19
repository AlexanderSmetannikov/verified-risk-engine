# What the model checks

Run `make verify` from the repository root. One parameterized TLA+ module keeps the inputs, accounting convention and three invariants identical across all four algorithms. Seven configurations select the transition relation and scenario. The CLI intentionally treats the precise negative control as success. Any other unexpected model violation, deadlock, error or missing counterexample fails the target.

| Configuration | Clients | Position | Limit | Order sizes |
|---|---:|---:|---:|---|
| pair | 2 | 90 | 100 | (8, 8) |
| grid | 3 | 0 | 4 | All 64 ordered triples from 1 through 4 |

Each client calls once. TLC explores interleavings within a configuration. The grid exercises an exact fit, a refusal, several successful commits and repeated failed swaps. Nonpositive inputs are tested in Go. The state variables are the immutable vector of requested quantities, each caller's program counter and snapshot, lock ownership and the running total. All quantities are mathematical integers here.

## Mapping to Go

| Mode | Model step | Corresponding operation |
|---|---|---|
| naive | Read, then Add | A successful load/check followed by an unconditional atomic add to the current total |
| mutex | Lock, then CommitAndUnlock | One protected check and update. No other caller can observe an intermediate state. |
| cas | Read, then CompareSwap | A stale snapshot sends the client back to read and test capacity again. |
| writer | Offer, Handle, Receive | An unbuffered submission, one owner applying a request, and a pending reply that the caller can collect later |

A reservation counts when committed, including a positive reply in transit. For a decline, the linearization point is the failed capacity check. For an approval, it is the locked update, successful compare-and-swap, or owner update. The Go witness inserts a barrier in the negative control. The TLA+ model has no barrier and discovers that ordering through search.

## Invariants

- **Accounting.** The reserved total equals the sum of all committed approvals. A write that loses an approval can respect the numeric cap and still fail this check.
- **NoFalseRefusal.** A declined request cannot fit in the remaining budget. This is a persistent property only because reservations never decrease.
- **CapacityBound.** The total is nonnegative and position plus total cannot exceed the limit.

TLC checks deadlocks with an explicit self-loop when every client finishes. No fairness, wait-time or starvation claim follows. The negative control stops at the first violation, so its counts do not measure the full graph. The three corrected configurations for each scenario must exhaust their reachable states. See [the trace](../results/tlc/naive-pair.txt) and [the summary](../results/tlc/summary.csv).

## Limits of the argument

This model does not model Go instructions, integer overflow, goroutine scheduling internals, the memory allocator, channel pooling or shutdown. It assumes correct atomic operations, mutex exclusion and reliable request/reply delivery. A stalled owner is outside the progress claims. No refinement proof relates the TLA+ actions to the Go binaries. Stress tests, finite history checks and the race detector complement model checking.

For this monotone abstraction there is a separate paper argument for arbitrary positive order sizes. Initially the reserved amount is zero. At a successful serialization point, let c be capacity and r the current reserved amount. The guard q ≤ c − r implies 0 ≤ r + q ≤ c. Rejections leave r unchanged. Induction preserves the bound for any finite sequence of these abstract transitions. In the broken design the guard reads an earlier r, so this implication cannot be used at commit time.

