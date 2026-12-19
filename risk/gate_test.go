package risk_test

import (
	"example.com/verified-risk-engine/risk"
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

var safe = []string{risk.Mutex, risk.CAS, risk.Writer}

func TestForcedSchedule(t *testing.T) {
	for _, k := range []string{risk.Naive, risk.Mutex, risk.CAS, risk.Writer} {
		t.Run(k, func(t *testing.T) {
			a, r := risk.Witness(k)
			expected := 1
			if k == risk.Naive {
				expected = 2
			}
			if a != expected || r != int64(8*expected) {
				t.Fatalf("accepted=%d reserved=%d", a, r)
			}
			t.Logf("accepted=%d reserved=%d exposure=%d", a, r, 90+r)
		})
	}
}

func TestSequentialEdges(t *testing.T) {
	const m = math.MaxInt64
	for _, k := range safe {
		for _, tc := range []struct {
			p, l int64
			qs   []int64
		}{
			{0, 0, []int64{0, -1, 1}}, {90, 100, []int64{8, 8, 2, 1, -1}},
			{m - 3, m, []int64{m, math.MinInt64, 1, 2, m}},
			{0, m, []int64{1, m, m - 1, 1}},
		} {
			g := risk.New(k, tc.p, tc.l)
			var total int64
			for _, q := range tc.qs {
				// Independent unsigned sum fits even for two MaxInt64 values.
				ok := q > 0 && uint64(tc.p+total)+uint64(q) <= uint64(tc.l)
				if got := g.TryReserve(q); got != ok {
					t.Fatalf("%s q=%d got %t, want %t", k, q, got, ok)
				}
				if ok {
					total += q
				}
				if g.Reserved() != total {
					t.Fatal(k, "wrong total")
				}
			}
			g.Close()
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, f := range []func(){func() { risk.New("?", 0, 1) }, func() { risk.New(risk.CAS, 2, 1) }, func() { risk.New(risk.Mutex, -1, 1) }} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("expected panic")
				}
			}()
			f()
		}()
	}
}

func TestContendedCapacity(t *testing.T) {
	for _, k := range safe {
		t.Run(k, func(t *testing.T) {
			g := risk.New(k, 17, 1017)
			defer g.Close()
			var a atomic.Int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range 16 {
				wg.Go(func() {
					<-start
					for range 128 {
						if g.TryReserve(1) {
							a.Add(1)
						}
					}
				})
			}
			close(start)
			wg.Wait()
			if a.Load() != 1000 || g.Reserved() != 1000 {
				t.Fatal(a.Load(), g.Reserved())
			}
		})
	}
}

type call struct {
	q, begin, end int64
	ok            bool
}

// Search all serial explanations preserving observed non-overlap.
// This checks a finite history, not every possible Go execution.
func linearizable(h []call, used uint, budget int64) bool {
	if used == (1<<len(h))-1 {
		return true
	}
	for i, c := range h {
		if used&(1<<i) != 0 {
			continue
		}
		ready := true
		for j, d := range h {
			if used&(1<<j) == 0 && d.end < c.begin {
				ready = false
				break
			}
		}
		if !ready || c.ok != (c.q > 0 && c.q <= budget) {
			continue
		}
		next := budget
		if c.ok {
			next -= c.q
		}
		if linearizable(h, used|(1<<i), next) {
			return true
		}
	}
	return false
}

func TestMixedHistories(t *testing.T) {
	if linearizable([]call{{8, 1, 3, true}, {8, 2, 4, true}}, 0, 10) {
		t.Fatal("oracle missed double approval")
	}
	if linearizable([]call{{8, 1, 2, false}, {8, 3, 4, true}}, 0, 10) {
		t.Fatal("oracle ignored real-time order")
	}
	for _, k := range safe {
		for range 20 {
			g := risk.New(k, 90, 100)
			h := []call{{q: 3}, {q: 8}, {q: 4}, {q: 6}, {q: 2}, {q: 1}}
			var seq atomic.Int64
			var wg sync.WaitGroup
			for i := range 3 {
				wg.Go(func() {
					for _, j := range []int{i, i + 3} {
						h[j].begin = seq.Add(1)
						h[j].ok = g.TryReserve(h[j].q)
						h[j].end = seq.Add(1)
					}
				})
			}
			wg.Wait()
			total := int64(0)
			for _, c := range h {
				if c.ok {
					total += c.q
				}
			}
			if !linearizable(h, 0, 10) || g.Reserved() != total || total > 10 {
				t.Fatalf("%s %+v total=%d", k, h, total)
			}
			g.Close()
		}
	}
}

func FuzzSequential(f *testing.F) {
	f.Add([]byte{8, 8, 2, 0, 255})
	f.Add([]byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 100 {
			b = b[:100]
		}
		for _, k := range safe {
			g := risk.New(k, 90, 100)
			remaining := 10
			for _, x := range b {
				q := int(int8(x))
				ok := q > 0 && q <= remaining
				if g.TryReserve(int64(q)) != ok {
					t.Fatal(k, q, remaining)
				}
				if ok {
					remaining -= q
				}
				if g.Reserved() != int64(10-remaining) {
					t.Fatal(k, "accounting")
				}
			}
			g.Close()
		}
	})
}
