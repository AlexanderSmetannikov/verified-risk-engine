# Race-free Go, broken trading limit

*How two eight-lot requests slipped through ten lots of headroom, and what happened when I timed three fixes.*

Imagine you are reviewing a buy-side risk check. The account holds 90 lots. The position limit is 100. Two independent orders arrive for eight lots each. You have ten lots left. Which order gets them?

The first implementation approved both. Every access to the shared counter was atomic. I can make the failure happen every time, even under `go test -race`.

This is a local concurrency experiment with synthetic orders. No trades were sent anywhere. The number 106 is potential exposure if the accepted orders fill. The actual position stays at 90 throughout this example.

## The line that looks harmless

To isolate one decision, I froze the position and limit for the lifetime of a gate. That leaves a budget of ten lots. A positive reservation consumes part of that budget permanently. Every caller asks once. There are no cancellations, fills, releases or retries by order ID.

Here is the broken implementation, with the scheduling hook omitted.

```go
func (g *naiveGate) TryReserve(q int64) bool {
    if q <= 0 || q > g.capacity-g.reserved.Load() {
        return false
    }
    g.reserved.Add(q)
    return true
}
```

The counter is an atomic.Int64. The capacity never changes. The subtraction checks headroom before addition, so no large positive input needs to be added just to decide whether it fits.

The interesting part is the gap between the load and the add. An atomic add uses the latest value of the counter. It has no knowledge of the value that justified the earlier decision.

| Step | Caller A | Caller B | Reserved | Potential exposure |
|---|---|---|---:|---:|
| 1 | Reads 0, passes | | 0 | 90 |
| 2 | | Reads 0, passes | 0 | 90 |
| 3 | Adds 8 | | 8 | 98 |
| 4 | | Adds 8 | 16 | 106 |

Neither update was lost. In fact, the counter is exactly right. The gate made two promises against the same available capacity.

## A test that doesn’t depend on luck

I installed a test hook immediately after a successful check in the broken gate. Both goroutines wait at that point until the other one arrives. After the barrier, each performs the real atomic add. No counter is edited by the test. The barrier simply picks one legal ordering.

The negative-control test expects to see the breach. A green test means the witness reproduced it. In the three repaired gates, the two callers start together without the internal barrier. Exactly one wins, leaving eight lots reserved and an exposure of 98.

Go’s [race detector](https://go.dev/doc/articles/race_detector) looks for conflicting unsynchronized memory accesses in executions it observes. The [Go memory model](https://go.dev/ref/mem#atomic) gives atomic operations a sequentially consistent order. The four rows above are already such an order. The risk limit is a separate rule we have to express ourselves.

## Let the model find the schedule

I wrote one parameterized TLA+ model and asked TLC to explore the possible interleavings. It has no barrier. Each client owns a program counter and a snapshot of the reservation total.

The critical invariant is short.

```tla
CapacityBound == 0 <= total /\ Position + total <= Limit
```

Two companion checks matter. The recorded total must equal the quantity of all committed approvals, including replies in flight. A declined request must be too large for the remaining budget. That last check depends on the budget decreasing monotonically.

TLC reached the bad state in four actions, five states including the initial one. The trace goes from two successful checks to two additions. It is the same sequence the Go test forced. The search stopped at that first failure.

## Three ways to make the decision stick

**Mutex.** Take the lock before checking capacity and hold it through the update. A second caller cannot observe the old budget between those operations.

**Compare-and-swap.** Read the counter and calculate whether the request fits. Commit only if the counter still equals that snapshot. On failure, read and check again. In the example, the loser sees only two lots left and declines.

**Single writer.** One goroutine owns the counter. Callers send requests on an unbuffered channel and wait for individual replies. This implementation pools reply channels. The owner processes each request before receiving the next one.

The three repaired models passed the two-order test. Then I reduced the capacity to four lots and explored all 64 ordered triples of quantities from one to four. TLC visited 1,610 distinct mutex states, 2,924 CAS states and 5,776 writer states. Differences in the number of modeled steps influence these counts. They say nothing about runtime cost.

These are finite model checks. Connecting their results to an arbitrary Go binary would require an additional argument about how its executions correspond to model transitions.

## The chart I almost trusted

I measured only the three repairs on an Apple M4 Pro running Go 1.28rc1 with GOMAXPROCS set to four. The main experiment used one, two, four and eight synchronous callers. Each caller waits for an answer before making another request.

To isolate the commit path, each successful call reserved one lot. There was enough capacity to accept every request. In a separate workload the gate was full from the beginning. I measured throughput without per-call timers and collected latency samples in a second pass.

Here is the four-caller approval workload. Each entry is the median across nine runs of one million calls per pass.

| Gate | Million calls/s | p99 | p99.9 |
|---|---:|---:|---:|
| Mutex | 10.688 | 0.959 µs | 8.584 µs |
| CAS | 27.154 | 1.791 µs | 44.833 µs |
| Single writer | 3.476 | 6.625 µs | 13.958 µs |

![Median p99 by concurrent callers, in microseconds on a log scale](latency.svg)

CAS delivered 2.54 times the throughput of the mutex. The mutex had the lowest median p99. But its individual p99 readings ran from 0.750 to 8.708 microseconds. That spread was hard to ignore.

I ran a follow-up with the two contenders, balancing which measurement pass came first and rotating each treatment through every run slot. Across 16 observations per gate, the median p99 was 7.875 microseconds for mutex and 2.250 for CAS. The ranking reversed. Both measurement orders still produced wide variation. This experiment didn’t establish the cause.

The throughput advantage for CAS persisted in the follow-up. I would investigate the latency distribution with a controlled arrival process and a dedicated machine before choosing a design for a tail-latency target. This closed-loop benchmark leaves out the exchange, network, external queueing and the rest of the trading system.

## The question I now ask

For any shared budget, I want to point to the exact operation that gives one caller the right to spend it. That could be a successful swap, a protected update or the moment the sole owner changes its state.

The next interesting change would be to allow a partial fill while a cancel request is in flight. Then position and outstanding quantity both change. The one-counter argument no longer covers the problem.

Which operation in your system makes a promise irreversible?

---

**Reproduce locally.** In the accompanying repository run `make demonstrate-bug`, `make race`, `make verify` and `make benchmark`. The follow-up is `make order-study`. The [model guide](../formal/README.md), [TLC trace](../results/tlc/naive-pair.txt) and [run-level data](../results/runs.csv) are included. For a short introduction to model checking, see [Writing an Invariant](https://learntla.com/core/invariants.html).
