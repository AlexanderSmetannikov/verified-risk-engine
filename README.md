# Verified Risk Engine

**A trading limit of 100 lots. A position of 90. Two requests for eight. An atomic counter records an exposure of 106.**

This repository is a small, reproducible Go and TLA+ lab about the gap between a data race and a broken business invariant. It contains one intentionally broken implementation, three repairs, a forced schedule, a model checker and measurements. The experiment is offline. It has no exchange connection or broker credentials.

[Interactive walkthrough in Russian and English](publication/lab.html) · [Technical article](publication/article.md) · [LinkedIn caption](publication/linkedin.txt) · [Seven-page carousel](publication/race-free-go.pdf)

Download and open the HTML file locally to step through the two callers. The page embeds the benchmark data. It simulates the algorithm steps in JavaScript. The actual implementations are in [risk/gate.go](risk/gate.go).

## Run the experiment

Use a Unix-like shell, Make, and Go with toolchain selection. The published run used **Go 1.28rc1** on darwin/arm64. The Makefile defaults to that toolchain. A network connection may be needed on the first run. With an already installed compatible Go 1.28 toolchain use `make test GOTOOLCHAIN=local`. There are no third-party Go module dependencies.

```sh
make test
make demonstrate-bug
make race
make verify
make benchmark
make order-study
```

- `make test` runs vet and all package tests. `make race` needs a supported Go race build, cgo and a C compiler. `make fuzz` runs a short sequential fuzz check, including edge quantities.
- `make verify` needs a Java runtime (tested with OpenJDK 21), Bash, curl and sha256sum or shasum. It downloads [TLC v1.8.0](https://github.com/tlaplus/tlaplus/releases/tag/v1.8.0) from the official release on first use and verifies the SHA-256 digest. For an offline copy set `TLA_JAR=/absolute/path/to/tla2tools.jar`. Set `JAVA_BIN` to select a Java binary.
- `make benchmark` runs two separate workloads and a serial allocation microbenchmark. Try `make benchmark N=10000 REPS=1` for a quick smoke test. Use an odd, positive number of repetitions. The published settings are `N=1000000 REPS=9 PROCS=4`.
- `make order-study` runs the separate four-client sensitivity experiment. `make reproduce` runs the full sequence including fuzzing. Use the same quiet machine for comparisons. The recorded values are observations, not acceptance thresholds.

The Makefile saves new benchmark and TLC logs under `out/`. The [published results](results/) remain intact. Do not run benchmarks with race instrumentation.

## Read the witness

| Implementation | Accepted requests | Reserved lots | Position plus reservations |
|---|---:|---:|---:|
| Unconditional atomic add | 2 | 16 | **106** |
| Mutex | 1 | 8 | 98 |
| Compare-and-swap | 1 | 8 | 98 |
| Single writer | 1 | 8 | 98 |

The actual position stays at 90. Exposure is what the position would reach if all accepted purchases filled. The [witness](risk/witness.go) forces both reads to finish before either add in the broken gate. The [Go race test](results/race.txt) and [model trace](results/tlc/naive-pair.txt) are separate evidence. A passing negative control means the test reproduced the expected bug. No negative-control implementation is ranked in the benchmark.

## What is verified

Each request consumes a positive number of lots from a single immutable budget. The repaired gates must not exceed the limit, lose an accepted reservation or decline a fitting request. The [TLA+ model](formal/Reservations.tla) checks these properties over a pair of callers and all 64 ordered three-client inputs in the small grid. For the precise scope and mapping to Go, see [the model guide](formal/README.md).

The tests include extreme integer values, zero and negative orders, a 16-client contention test, a sequential fuzz oracle and a small history checker. The checker searches for a valid serial explanation respecting observed invocation and response order. These exercises do not constitute a formal verification of the binary. The package requires callers to join before calling Close once. Position changes, sells, fills, cancellation and release, duplicate IDs, distributed state and fairness are out of scope. This is a teaching experiment, not a production order gateway.

## What was measured

![Median p99 for admitted calls across caller counts](publication/latency.svg)

On the test machine, four concurrent callers in the approval workload produced medians of 27.154 million calls/s for CAS, 10.688 for mutex and 3.476 for the writer. A follow-up reversed the p99 ordering of mutex and CAS. See the [full measurement notes](results/README.md) before interpreting the plot.

## Where to look

| Purpose | Files |
|---|---|
| Go implementations and tests | [risk](risk/), [cmd/demo](cmd/demo/) |
| Model, finite configurations and expected negative control | [formal](formal/) |
| Benchmark harness and its checks | [cmd/bench](cmd/bench/) |
| Inputs to the figures | [Runs](results/runs.csv), [summary](results/summary.csv), [follow-up](results/order-study.csv) |
| English article and visual assets | [publication](publication/) |

Further reading includes the [Go memory model](https://go.dev/ref/mem#atomic), [race detector](https://go.dev/doc/articles/race_detector), [Go 1.28 release notes](https://go.dev/doc/go1.28) and [TLA+ invariants](https://learntla.com/core/invariants.html).

