// Command bench compares all four verified Risk Engine architectures
// (mutex, packed-cas, channel-writer, batched-writer) across three workloads:
//
//   - lifecycle: unbatched single-op mixed Buy/Sell Submit + PartialFill + CancelAck
//   - batched:   gateway bursts of 32 mixed lifecycle ops via ApplyBatch
//   - reject:    hot-path refusal at exact MaxLong limit
//
// Each point separates an uninstrumented aggregate throughput pass from a
// per-call monotonic-clock latency pass and checks exact accounting after every pass.
package main

import (
	"encoding/csv"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"example.com/verified-risk-engine/risk"
)

const (
	warmupOps = 1024
	batchOps  = 32 // 16 Submit + 16 OnFill per ApplyBatch call
)

var (
	engines   = risk.SafeKinds
	clients   = []int{1, 2, 4, 8}
	workloads = []string{"lifecycle", "batched", "reject"}
)

type row struct {
	workload, engine           string
	workers, rep, ops          int
	median, p99, p999, maximum int64
	elapsed                    int64
	mops                       float64
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func writeRow(w *csv.Writer, fields ...any) {
	rec := make([]string, len(fields))
	for i, f := range fields {
		rec[i] = fmt.Sprint(f)
	}
	check(w.Write(rec))
}

func openCSV(dir, name string) (*csv.Writer, func()) {
	f, err := os.Create(filepath.Join(dir, name))
	check(err)
	w := csv.NewWriter(f)
	return w, func() { w.Flush(); check(w.Error()); check(f.Close()) }
}

// run executes one uninstrumented or per-call-timed pass and returns total logical
// risk operations executed, elapsed wall time, and optional per-call latency samples.
func run(kind, workload string, workers, targetOps int, timed bool) (int, time.Duration, []int64) {
	// Round targetOps to a clean multiple of workers * unit so every worker executes
	// identical balanced Buy/Sell cycles with zero net drift.
	var unitOps, ordersPerUnit int
	switch workload {
	case "lifecycle":
		// 1 cycle = 2 orders (Buy + Sell):
		//   order A (Buy 1):  Submit + OnFill(1)                       = 2 ops
		//   order B (Sell 2): Submit + OnFill(1) + OnCancelAck(1)      = 3 ops
		// Net filled pos change per cycle = +1 - 1 = 0!
		unitOps = 5
		ordersPerUnit = 2
	case "batched":
		// 1 batch = 16 alternating Buy/Sell orders (Submit 1 + OnFill 1) = 32 ops.
		// Net filled pos change per batch = 0!
		unitOps = batchOps
		ordersPerUnit = batchOps / 2
	case "reject":
		unitOps = 1
		ordersPerUnit = 0
	default:
		panic("unknown workload: " + workload)
	}

	unitsPerWorker := max(1, targetOps/(workers*unitOps))
	totalOps := workers * unitsPerWorker * unitOps
	totalOrders := workers*unitsPerWorker*ordersPerUnit + warmupOps

	cfg := risk.Config{
		InitPos:   0,
		MaxLong:   10000,
		MaxShort:  10000,
		MaxOrders: max(totalOrders, 4096),
	}
	if workload == "reject" {
		cfg.InitPos = 100
		cfg.MaxLong = 100
		cfg.MaxShort = 100
		cfg.MaxOrders = 4096
	}

	e := risk.New(kind, cfg)
	defer e.Close()

	// Warm up engine caches, goroutine scheduling, and pools before timing.
	if workload == "reject" {
		for i := range warmupOps {
			if e.Submit(uint64(i+1), risk.Buy, 1) {
				panic("reject warm-up unexpectedly accepted")
			}
		}
	} else {
		for i := range warmupOps / 2 {
			id := uint64(i + 1)
			side := risk.Buy
			if i&1 == 1 {
				side = risk.Sell
			}
			if !e.Submit(id, side, 1) || !e.OnFill(id, 1) {
				panic("warm-up lifecycle failed")
			}
		}
	}
	warmSnap := e.Snapshot()

	// Number of timed calls per worker:
	//   lifecycle: every single API call (5 per unit)
	//   batched:   each ApplyBatch(32 ops) call (1 per unit)
	//   reject:    each Submit call (1 per unit)
	callsPerWorker := unitsPerWorker
	if workload == "lifecycle" {
		callsPerWorker = unitsPerWorker * unitOps
	}
	totalCalls := workers * callsPerWorker

	var samples []int64
	if timed {
		samples = make([]int64, totalCalls)
		// Pre-touch every OS page so page faults do not pollute latency tails.
		for i := 0; i < len(samples); i += 256 {
			samples[i] = 1
		}
	}

	baseID := uint64(warmupOps + 1024)
	start := make(chan struct{})
	var ready, finished sync.WaitGroup
	ready.Add(workers)
	finished.Add(workers)

	for wid := range workers {
		go func() {
			defer finished.Done()
			id := baseID + uint64(wid)*uint64(unitsPerWorker*ordersPerUnit+64)
			sIdx := wid * callsPerWorker

			var bOps []risk.BatchOp
			var bOut []bool
			if workload == "batched" {
				bOps = make([]risk.BatchOp, batchOps)
				bOut = make([]bool, batchOps)
			}

			ready.Done()
			<-start

			switch workload {
			case "lifecycle":
				if timed {
					for range unitsPerWorker {
						id1, id2 := id, id+1
						id += 2

						t := time.Now()
						ok1 := e.Submit(id1, risk.Buy, 1)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++

						t = time.Now()
						ok2 := e.OnFill(id1, 1)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++

						t = time.Now()
						ok3 := e.Submit(id2, risk.Sell, 2)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++

						t = time.Now()
						ok4 := e.OnFill(id2, 1)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++

						t = time.Now()
						ok5 := e.OnCancelAck(id2, 1)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++

						if !(ok1 && ok2 && ok3 && ok4 && ok5) {
							panic("lifecycle op failed")
						}
					}
				} else {
					for range unitsPerWorker {
						id1, id2 := id, id+1
						id += 2
						if !e.Submit(id1, risk.Buy, 1) || !e.OnFill(id1, 1) ||
							!e.Submit(id2, risk.Sell, 2) || !e.OnFill(id2, 1) || !e.OnCancelAck(id2, 1) {
							panic("lifecycle op failed")
						}
					}
				}

			case "batched":
				for range unitsPerWorker {
					for j := range batchOps / 2 {
						oid := id + uint64(j)
						side := risk.Buy
						if j&1 == 1 {
							side = risk.Sell
						}
						bOps[2*j] = risk.BatchOp{Kind: risk.BatchSubmit, OrderID: oid, Side: side, Qty: 1}
						bOps[2*j+1] = risk.BatchOp{Kind: risk.BatchOnFill, OrderID: oid, Qty: 1}
					}
					id += batchOps / 2
					if timed {
						t := time.Now()
						e.ApplyBatch(bOps, bOut)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++
					} else {
						e.ApplyBatch(bOps, bOut)
					}
					if !bOut[0] || !bOut[batchOps-1] {
						panic("batched op failed")
					}
				}

			case "reject":
				rejID := uint64(wid + 1)
				if timed {
					for range unitsPerWorker {
						t := time.Now()
						ok := e.Submit(rejID, risk.Buy, 1)
						samples[sIdx] = time.Since(t).Nanoseconds()
						sIdx++
						if ok {
							panic("reject unexpectedly accepted")
						}
					}
				} else {
					for range unitsPerWorker {
						if e.Submit(rejID, risk.Buy, 1) {
							panic("reject unexpectedly accepted")
						}
					}
				}
			}
		}()
	}

	ready.Wait()
	t0 := time.Now()
	close(start)
	finished.Wait()
	elapsed := time.Since(t0)

	endSnap := e.Snapshot()
	if endSnap != warmSnap {
		panic(fmt.Sprintf("accounting drift in %s/%s: got %+v want %+v", kind, workload, endSnap, warmSnap))
	}
	return totalOps, elapsed, samples
}

// Nearest rank in thousandths (p=500 -> p50, p=990 -> p99, p=999 -> p99.9).
func quantile(a []int64, p int) int64 { return a[(len(a)*p+999)/1000-1] }

func medianFloat(rows []row, pick func(row) float64) float64 {
	v := make([]float64, len(rows))
	for i, r := range rows {
		v[i] = pick(r)
	}
	slices.Sort(v)
	return v[len(v)/2]
}

func fmtRate(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }

func main() {
	dir := flag.String("out", "out", "output directory")
	n := flag.Int("n", 300000, "target logical risk ops per pass (>= 1000)")
	reps := flag.Int("reps", 7, "odd positive number of repetitions")
	flag.Parse()
	if *n < 1000 || *n > 10000000 || *reps < 1 || *reps%2 == 0 {
		panic("require 1000 <= n <= 10M and odd positive reps")
	}
	check(os.MkdirAll(*dir, 0755))

	// Measure empty monotonic clock pair resolution baseline.
	timerSamples := make([]int64, 200000)
	for i := range timerSamples {
		now := time.Now()
		timerSamples[i] = time.Since(now).Nanoseconds()
	}
	slices.Sort(timerSamples)
	env := fmt.Sprintf(
		"Go %s | %s/%s | logical CPUs %d | GOMAXPROCS %d\nTarget ops/pass %d | warm-up %d | batch size %d | repetitions %d | nearest rank\nEmpty timer pair p50/p99/p99.9: %d/%d/%d ns (not subtracted)\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0),
		*n, warmupOps, batchOps, *reps,
		quantile(timerSamples, 500), quantile(timerSamples, 990), quantile(timerSamples, 999),
	)
	fmt.Print(env)
	check(os.WriteFile(filepath.Join(*dir, "environment.txt"), []byte(env), 0644))

	raw, closeRaw := openCSV(*dir, "runs.csv")
	writeRow(raw, "workload", "workers", "engine", "run", "ops_per_pass", "elapsed_uninstrumented_ns", "mops", "p50_ns", "p99_ns", "p999_ns", "max_ns")

	var rows []row
	for rep := range *reps {
		for wi := range clients {
			workers := clients[(rep+wi)%len(clients)]
			for wl := range workloads {
				workload := workloads[(rep+wl)%len(workloads)]
				for ei := range engines {
					kind := engines[(ei+rep+wi+wl)%len(engines)]
					var opsA, opsB int
					var d time.Duration
					var samples []int64
					for pass := range 2 {
						if (rep+pass)%2 == 0 {
							opsA, d, _ = run(kind, workload, workers, *n, false)
						} else {
							opsB, _, samples = run(kind, workload, workers, *n, true)
						}
					}
					if opsA != opsB || d <= 0 || len(samples) == 0 {
						panic("invalid benchmark pass")
					}
					slices.Sort(samples)
					r := row{
						workload: workload,
						engine:   kind,
						workers:  workers,
						rep:      rep + 1,
						ops:      opsA,
						median:   quantile(samples, 500),
						p99:      quantile(samples, 990),
						p999:     quantile(samples, 999),
						maximum:  samples[len(samples)-1],
						elapsed:  d.Nanoseconds(),
						mops:     float64(opsA) / d.Seconds() / 1e6,
					}
					rows = append(rows, r)
					writeRow(raw, workload, workers, kind, r.rep, r.ops, r.elapsed, fmtRate(r.mops), r.median, r.p99, r.p999, r.maximum)
				}
			}
		}
		fmt.Printf("Completed repetition %d/%d\n", rep+1, *reps)
	}
	closeRaw()

	out, closeOut := openCSV(*dir, "summary.csv")
	writeRow(out, "workload", "workers", "engine", "mops", "p50_ns", "p99_ns", "p999_ns", "max_ns", "min_p99_ns", "max_p99_ns")
	for _, wl := range workloads {
		for _, w := range clients {
			for _, eng := range engines {
				var sub []row
				var lo, hi int64 = math.MaxInt64, 0
				for _, r := range rows {
					if r.workload == wl && r.workers == w && r.engine == eng {
						sub = append(sub, r)
						lo = min(lo, r.p99)
						hi = max(hi, r.p99)
					}
				}
				if len(sub) != *reps {
					panic("missing benchmark rows")
				}
				writeRow(out, wl, w, eng,
					fmtRate(medianFloat(sub, func(r row) float64 { return r.mops })),
					int64(medianFloat(sub, func(r row) float64 { return float64(r.median) })),
					int64(medianFloat(sub, func(r row) float64 { return float64(r.p99) })),
					int64(medianFloat(sub, func(r row) float64 { return float64(r.p999) })),
					int64(medianFloat(sub, func(r row) float64 { return float64(r.maximum) })),
					lo, hi,
				)
			}
		}
	}
	closeOut()
}
