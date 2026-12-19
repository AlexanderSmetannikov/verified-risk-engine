# Replays write to out/. The published data in results/ stay unchanged.
GO ?= go
export GOTOOLCHAIN ?= go1.28rc1
export RESULTS ?= out
export TLA_JAR ?= tools/tla2tools.jar
ifneq (,$(wildcard /opt/homebrew/opt/openjdk@21/bin/java))
export JAVA_BIN ?= /opt/homebrew/opt/openjdk@21/bin/java
else
export JAVA_BIN ?= java
endif
N ?= 1000000
REPS ?= 9
PROCS ?= 4

.PHONY: all test race fuzz demonstrate-bug tools verify benchmark allocations order-study reproduce
all: test demonstrate-bug

test:
	$(GO) vet ./...
	$(GO) test -count=1 -timeout 60s ./...

race:
	$(GO) test -race -v -count=1 -timeout 90s ./...

fuzz:
	$(GO) test ./risk -run='^$$' -fuzz=FuzzSequential -fuzztime=6s -parallel=3

demonstrate-bug:
	$(GO) run ./cmd/demo

tools:
	@if [ ! -f "$(TLA_JAR)" ]; then \
		if [ "$(TLA_JAR)" != tools/tla2tools.jar ]; then echo "Missing TLA_JAR=$(TLA_JAR)" >&2; exit 1; fi; \
		bash tools/fetch-tlc.sh; \
	fi

verify: tools
	bash formal/check.sh

allocations:
	@mkdir -p "$(RESULTS)"
	GOMAXPROCS=$(PROCS) $(GO) test ./risk -run='^$$' -bench=BenchmarkReserve -benchmem -count=5 -benchtime=250ms > "$(RESULTS)/allocations.txt"
	@cat "$(RESULTS)/allocations.txt"

benchmark:
	GOMAXPROCS=$(PROCS) $(GO) run ./cmd/bench -n $(N) -reps $(REPS) -out "$(RESULTS)"
	@cat "$(RESULTS)/summary.csv"
	@$(MAKE) allocations

order-study:
	GOMAXPROCS=$(PROCS) $(GO) run ./cmd/bench -n $(N) -order-study -out "$(RESULTS)"

reproduce:
	$(MAKE) test
	$(MAKE) demonstrate-bug
	$(MAKE) race
	$(MAKE) fuzz
	$(MAKE) verify
	$(MAKE) benchmark
	$(MAKE) order-study

