// Command bench compares the safe implementations under synchronous closed-loop load.
// One pass times individual calls. A separate pass measures aggregate throughput.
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

const warmup = 1024

var gates = []string{risk.Mutex, risk.CAS, risk.Writer}
var clients = []int{1, 2, 4, 8}
var scenarios = []string{"admit", "full"}

type row struct {
	scenario, gate             string
	workers, rep, accepted     int
	median, p99, p999, maximum int64
	elapsed                    int64
	rate                       float64
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
func write(f *csv.Writer, fields ...any) {
	rec := make([]string, len(fields))
	for i, x := range fields {
		rec[i] = fmt.Sprint(x)
	}
	check(f.Write(rec))
}
func sheet(dir, name string) (*csv.Writer, func()) {
	f, err := os.Create(filepath.Join(dir, name))
	check(err)
	w := csv.NewWriter(f)
	return w, func() { w.Flush(); check(w.Error()); check(f.Close()) }
}

// Each worker owns a contiguous sample range, so no metrics lock is in the hot path.
// Warm-up uses the same still-open gate. In the admit run the last call exactly fits.
func run(kind, scenario string, workers, n int, timed bool) (int, time.Duration, []int64) {
	limit := int64(n + warmup)
	if scenario == "full" {
		limit = 0
	}
	g := risk.New(kind, 0, limit)
	defer g.Close()
	for range warmup {
		if g.TryReserve(1) != (scenario == "admit") {
			panic("warm-up")
		}
	}
	start := make(chan struct{})
	counts := make([]int, workers)
	var samples []int64
	if timed {
		samples = make([]int64, n)
		for i := 0; i < n; i += 256 {
			samples[i] = 1
		}
	}
	var ready, finished sync.WaitGroup
	ready.Add(workers)
	finished.Add(workers)
	for id := range workers {
		go func() {
			defer finished.Done()
			lo, hi := n*id/workers, n*(id+1)/workers
			local := 0
			ready.Done()
			<-start
			if timed {
				for i := lo; i < hi; i++ {
					t := time.Now()
					ok := g.TryReserve(1)
					samples[i] = time.Since(t).Nanoseconds()
					if ok {
						local++
					}
				}
			} else {
				for i := lo; i < hi; i++ {
					if g.TryReserve(1) {
						local++
					}
				}
			}
			counts[id] = local
		}()
	}
	ready.Wait()
	t := time.Now()
	close(start)
	finished.Wait()
	elapsed := time.Since(t)
	count := 0
	for _, v := range counts {
		count += v
	}
	if g.Reserved() != limit || (scenario == "admit" && count != n) || (scenario == "full" && count != 0) {
		panic("accounting mismatch")
	}
	return count, elapsed, samples
}

// Nearest rank, using thousandths to avoid floating point rounding.
func q(a []int64, p int) int64 { return a[(len(a)*p+999)/1000-1] }
func med(rows []row, field func(row) float64) float64 {
	v := make([]float64, len(rows))
	for i, r := range rows {
		v[i] = field(r)
	}
	slices.Sort(v)
	return v[len(v)/2]
}
func fmtRate(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }

func main() {
	dir := flag.String("out", "results", "output directory")
	n := flag.Int("n", 200000, "requests per pass, at least 1000")
	reps := flag.Int("reps", 7, "odd number of repetitions")
	study := flag.Bool("order-study", false, "run the four-client order sensitivity check only")
	flag.Parse()
	if *n < 1000 || *n > 10000000 || *reps < 1 || *reps%2 == 0 {
		panic("need 1000 <= n <= 10M and odd positive reps")
	}
	check(os.MkdirAll(*dir, 0755))
	if *study {
		orderStudy(*dir, *n)
		return
	}
	raw, closeRaw := sheet(*dir, "runs.csv")
	write(raw, "scenario", "workers", "gate", "run", "requests_per_pass", "accepted_per_pass", "elapsed_uninstrumented_ns", "mops", "p50_ns", "p99_ns", "p999_ns", "max_ns")
	var rows []row
	t := make([]int64, *n)
	for i := range t {
		now := time.Now()
		t[i] = time.Since(now).Nanoseconds()
	}
	slices.Sort(t)
	env := fmt.Sprintf("Go %s | %s/%s | logical CPUs %d | GOMAXPROCS %d\nRequests/pass %d | warm-up %d | repetitions %d | nearest rank\nEmpty timer pair p50/p99/p99.9: %d/%d/%d ns (not subtracted)\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0), *n, warmup, *reps, q(t, 500), q(t, 990), q(t, 999))
	fmt.Print(env)
	check(os.WriteFile(filepath.Join(*dir, "environment.txt"), []byte(env), 0644))
	for rep := range *reps {
		for j := range clients {
			workers := clients[(rep+j)%len(clients)]
			for k := range scenarios {
				scenario := scenarios[(rep+k)%len(scenarios)]
				for b := range gates {
					kind := gates[(b+rep+j+k)%len(gates)]
					var a, aa int
					var d time.Duration
					var samples []int64
					for pass := range 2 {
						if (rep+pass)%2 == 0 {
							a, d, _ = run(kind, scenario, workers, *n, false)
						} else {
							aa, _, samples = run(kind, scenario, workers, *n, true)
						}
					}
					if a != aa || d <= 0 {
						panic("invalid sample")
					}
					slices.Sort(samples)
					r := row{scenario, kind, workers, rep + 1, a, q(samples, 500), q(samples, 990), q(samples, 999), samples[*n-1], d.Nanoseconds(), float64(*n) / d.Seconds() / 1e6}
					rows = append(rows, r)
					write(raw, scenario, workers, kind, r.rep, *n, a, r.elapsed, fmtRate(r.rate), r.median, r.p99, r.p999, r.maximum)
				}
			}
		}
		fmt.Printf("Completed %d/%d\n", rep+1, *reps)
	}
	closeRaw()
	out, closeOut := sheet(*dir, "summary.csv")
	write(out, "scenario", "workers", "gate", "p50_ns", "p99_ns", "p999_ns", "mops", "min_p99_ns", "max_p99_ns")
	for _, s := range scenarios {
		for _, w := range clients {
			for _, g := range gates {
				sub := []row{}
				var lo, hi int64 = math.MaxInt64, 0
				for _, r := range rows {
					if r.scenario == s && r.gate == g && r.workers == w {
						sub = append(sub, r)
						lo = min(lo, r.p99)
						hi = max(hi, r.p99)
					}
				}
				if len(sub) != *reps {
					panic("missing runs")
				}
				write(out, s, w, g, med(sub, func(r row) float64 { return float64(r.median) }), med(sub, func(r row) float64 { return float64(r.p99) }), med(sub, func(r row) float64 { return float64(r.p999) }), fmtRate(med(sub, func(r row) float64 { return r.rate })), lo, hi)
			}
		}
	}
	closeOut()
}
