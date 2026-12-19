package main

import (
	"example.com/verified-risk-engine/risk"
	"fmt"
	"slices"
	"time"
)

// Secondary experiment. Each two-round block puts the four treatments in
// different slots. Each treatment occupies each slot twice over 8 rounds.
// The same code path measures all four cells of the 2 x 2 comparison.
func orderStudy(dir string, n int) {
	out, closeOut := sheet(dir, "order-study.csv")
	defer closeOut()
	write(out, "round", "slot", "gate", "timed_pass", "workers", "requests_per_pass", "p50_ns", "p99_ns", "p999_ns", "mops")
	cells := []struct {
		k     string
		first bool
	}{{risk.Mutex, true}, {risk.CAS, false}, {risk.Mutex, false}, {risk.CAS, true}}
	for r := range 8 {
		for j := range 4 {
			i := (r + j) % 4
			if r >= 4 {
				i = (r + 4 - j) % 4
			}
			cell := cells[i]
			var samples []int64
			var d time.Duration
			for pass := range 2 {
				if (pass == 0) == cell.first {
					_, _, samples = run(cell.k, "admit", 4, n, true)
				} else {
					_, d, _ = run(cell.k, "admit", 4, n, false)
				}
			}
			slices.Sort(samples)
			order := "second"
			if cell.first {
				order = "first"
			}
			write(out, r+1, j+1, cell.k, order, 4, n, q(samples, 500), q(samples, 990), q(samples, 999), fmtRate(float64(n)/d.Seconds()/1e6))
		}
		fmt.Printf("Order study %d/8\n", r+1)
	}
}
