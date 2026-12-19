#!/usr/bin/env bash
# Run from the repository root. Invalid specs, deadlocks and unexpected errors fail.
set -euo pipefail
jar=${TLA_JAR:-tools/tla2tools.jar}
java=${JAVA_BIN:-java}
out=${RESULTS:-results}/tlc
mkdir -p "$out"
if [ ! -f "$jar" ]; then echo "Missing $jar. Run make tools or supply TLA_JAR." >&2; exit 1; fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
printf 'model,scenario,verdict,generated,distinct,depth\n' > "$tmp/summary.csv"
for name in naive-pair mutex-pair cas-pair writer-pair mutex-grid cas-grid writer-grid; do
    code=0
    "$java" -Xmx512m -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 -fp 0 -seed 1 \
      -metadir "$tmp/$name" -noGenerateSpecTE -config "formal/$name.cfg" formal/Reservations >"$tmp/log" 2>&1 || code=$?
    fail(){ cat "$tmp/log" >&2; echo "Unexpected TLC result ($code) for $name" >&2; exit 1; }
    if [ "$name" = naive-pair ]; then
        [ "$code" -eq 12 ] && grep -Fq 'Error: Invariant CapacityBound is violated.' "$tmp/log" && grep -Fq 'total = 16' "$tmp/log" || fail
        verdict=COUNTEREXAMPLE
    else
        [ "$code" -eq 0 ] && grep -Fq 'Model checking completed. No error has been found.' "$tmp/log" || fail
        verdict=PASS
    fi
    # Keep the actual output, excluding machine-specific file paths.
    sed '/^Parsing file /d' "$tmp/log" > "$out/$name.txt"
    counts=$(awk '/ states generated, .* distinct states found, /{g=$1;d=$4} /The depth of the complete state graph search is/{z=$NF;sub(/\.$/,"",z)} END{if(!(g && d && z))exit 1;print g "," d "," z}' "$tmp/log") || fail
    printf '%s,%s,%s,%s\n' "${name%-*}" "${name#*-}" "$verdict" "$counts" >> "$tmp/summary.csv"
done
cp "$tmp/summary.csv" "$out/summary.csv"
cat "$out/summary.csv"

