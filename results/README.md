# Measurement notes

## Main comparison

The published host was an Apple M4 Pro, 12 logical CPUs, macOS 27.3 on arm64. Go 1.28rc1, GOMAXPROCS=4, no race instrumentation, no CPU pinning. [Environment](environment.txt) contains the measured timer baseline. [Serial benchmark](allocations.txt) contains the CPU identification. No live market data or trading system was involved.

Each of the 24 combinations (3 repaired gates × 4 caller counts × 2 workloads) ran nine times. [runs.csv](runs.csv) contains all 216 per-run summaries. The harness keeps only quantiles and the maximum after sorting each pass. It does not retain individual call timestamps. The [main table](summary.csv) reports medians of those run-level quantiles and the min/max of p99 across repetitions. An initial shorter pilot run was excluded from the reported series. The sensitivity experiment is separate.

- **admit** uses a fresh counter, initial position zero and capacity equal to the warm-up count plus the number of measured calls. Every request is one lot. Even the last one fits.
- **full** uses zero remaining capacity from the beginning. All calls are refused. CAS in this case can decline after an atomic load. Do not interpret that rate as a commit rate.
- Each pass warms up with 1,024 requests on the same gate. A start barrier releases 1, 2, 4 or 8 workers. Each has an equal share of the 1,000,000 calls and waits for each response before making the next call. The same count is used across worker settings. Worker and gate startup are excluded from the timed section, but the start signal and final wait are included in aggregate throughput. The writer uses a synchronous handoff and a pool of buffered reply channels.
- The throughput pass measures the whole group with one outer timer. Million calls/s equals calls × 1,000 divided by elapsed nanoseconds. The latency pass separately measures each call using Go's monotonic clock and records samples into disjoint regions of a preallocated slice. Both passes check every run's approved count and total reservation.
- Each run rotates gate order, worker count and workload. Odd repetitions put the throughput pass first, even repetitions put the per-call timing pass first. Quantiles use nearest rank. At 1,000,000 observations the p99.9 sample is at one-based rank 999,000. The per-call measurements include clock overhead. The empty timer pair had a median of 0 ns and p99 of 42 ns. A reading of 0 means the timer could not resolve the interval. No timer cost was subtracted.
- [allocations.txt](allocations.txt) is a separate serial Go test benchmark with five repetitions per gate. Each reported 0 B/op and 0 allocs/op at the display precision for that warmed-up workload. Startup, occasional pool misses and concurrent behavior can still allocate.
- These synchronous, closed-loop measurements omit queueing at an independently paced source. A paused caller generates less work. Do not interpret these quantiles as feed-to-order latency, open-loop service guarantees or physical worst-case bounds.

## Secondary experiment

The initial mutex p99 at four callers varied from 750 to 8,708 ns and seemed to alternate between repetitions. A separate [2 × 2 study](order-study.csv) used the same approval path with two gates and two measurement orders. Each of the four treatments appeared once in each of eight rounds and twice in every run slot. Each gate therefore has 16 observations. Even-sized medians average the two central values.

| Gate | Timed pass first, p99 | Timed pass second, p99 | All follow-up p99 | All follow-up million calls/s |
|---|---:|---:|---:|---:|
| Mutex | 4,625 ns | 7,916.5 ns | 7,875 ns | 13.509 |
| CAS | 1,916.5 ns | 3,333.5 ns | 2,250 ns | 25.443 |

The follow-up throughput ordering agreed with the first series. The p99 ordering did not. The follow-up was exploratory. The workload and timer overhead, operating system, core placement and thermal state may all matter. This comparison does not isolate a cause or support a universal performance claim.

## Other recorded checks

[Demo](demo.txt) · [Go vet and tests](tests.txt) · [Race detector](race.txt) · [Fuzzing](fuzz.txt) · [TLC results](tlc/summary.csv)

The negative control intentionally violates the limit. The scripts reject any other type of TLC failure. The [model guide](../formal/README.md) explains the smaller domain and the difference between state exploration and proof about an implementation.

