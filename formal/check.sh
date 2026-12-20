#!/usr/bin/env bash
# Run from the repository root. Invalid specs, unexpected deadlocks, missing
# counterexamples, and unexpected TLC errors fail the run.
set -euo pipefail

jar=${TLA_JAR:-tools/tla2tools.jar}
java=${JAVA_BIN:-java}
out=${RESULTS:-results}/tlc
mkdir -p "$out"
if [ ! -f "$jar" ]; then
    echo "Missing $jar. Run make tools or supply TLA_JAR." >&2
    exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

printf 'module,config,verdict,generated,distinct,depth\n' > "$tmp/summary.csv"

run_case() {
    local mod=$1
    local cfg=$2
    local expect=$3
    local needle=$4
    local code=0

    "$java" -Xmx2g -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 -fp 0 -seed 1 \
      -metadir "$tmp/$cfg" -noGenerateSpecTE -config "formal/$cfg.cfg" "formal/$mod" >"$tmp/log" 2>&1 || code=$?

    fail() {
        cat "$tmp/log" >&2
        echo "Unexpected TLC result ($code) for $mod / $cfg" >&2
        exit 1
    }

    local verdict=""
    if [ "$expect" = "COUNTEREXAMPLE" ]; then
        [ "$code" -ne 0 ] && grep -Fq "$needle" "$tmp/log" || fail
        verdict="COUNTEREXAMPLE"
    else
        [ "$code" -eq 0 ] && grep -Fq 'Model checking completed. No error has been found.' "$tmp/log" || fail
        verdict="PASS"
    fi

    # Strip machine-specific absolute paths from saved logs.
    sed '/^Parsing file /d' "$tmp/log" > "$out/$cfg.txt"
    local counts
    counts=$(awk '/ states generated, .* distinct states found, /{g=$1;d=$4} /The depth of the complete state graph search is/{z=$NF;sub(/\.$/,"",z)} END{if(!(g && d && z))exit 1;print g "," d "," z}' "$tmp/log") || fail
    printf '%s,%s,%s,%s\n' "$mod" "$cfg" "$verdict" "$counts" >> "$tmp/summary.csv"
}

# 1. Asynchronous exchange protocol checks (RiskProtocol.tla)
run_case RiskProtocol proto-bug-naive-netting       COUNTEREXAMPLE 'Error: Invariant TrueExchangeBound is violated.'
run_case RiskProtocol proto-bug-early-cancel        COUNTEREXAMPLE 'Error: Invariant TrueExchangeBound is violated.'
run_case RiskProtocol proto-bug-reorder-cancel-fill COUNTEREXAMPLE 'Error: Invariant TrueExchangeBound is violated.'
run_case RiskProtocol proto-safe-lifecycle          PASS ''
run_case RiskProtocol proto-safe-netting            PASS ''

# 2. Multi-field exposure & lock-free packed-cas interleavings (RiskConcurrency.tla)
run_case RiskConcurrency conc-bug-split-submit      COUNTEREXAMPLE 'Error: Invariant WorstCaseBound is violated.'
run_case RiskConcurrency conc-bug-torn-fill         COUNTEREXAMPLE 'Error: Invariant WorstCaseBound is violated.'
run_case RiskConcurrency conc-mutex-mixed           PASS ''
run_case RiskConcurrency conc-packed-cas-mixed      PASS ''
run_case RiskConcurrency conc-packed-cas-dup        PASS ''
run_case RiskConcurrency conc-channel-writer-mixed  PASS ''
run_case RiskConcurrency conc-batched-writer-mixed  PASS ''

# 3. Vyukov MPSC sequence ring + consumer park/wake + waiter handoff (RingBuffer.tla)
run_case RingBuffer ring-bug-lost-wakeup            COUNTEREXAMPLE 'Error: Deadlock reached.'
run_case RingBuffer ring-safe-wrap                  PASS ''

cp "$tmp/summary.csv" "$out/summary.csv"
cat "$out/summary.csv"
