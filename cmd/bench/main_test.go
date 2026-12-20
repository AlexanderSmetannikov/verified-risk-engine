package main

import "testing"

func TestQuantileNearestRank(t *testing.T) {
	s := make([]int64, 1000)
	for i := range s {
		s[i] = int64(i + 1)
	}
	for _, p := range []int{500, 990, 999} {
		if quantile(s, p) != int64(p) {
			t.Fatalf("p=%d got %d", p, quantile(s, p))
		}
	}
	if quantile(s[:3], 500) != 2 || quantile(s[:3], 999) != 3 {
		t.Fatal("non-integral nearest rank mismatch")
	}
}

func TestBenchmarkPasses(t *testing.T) {
	for _, eng := range engines {
		for _, wl := range workloads {
			for _, timed := range []bool{false, true} {
				ops, d, v := run(eng, wl, 4, 2000, timed)
				if ops <= 0 || d <= 0 {
					t.Fatalf("%s/%s invalid pass ops=%d d=%v", eng, wl, ops, d)
				}
				if timed != (len(v) > 0) {
					t.Fatalf("%s/%s timed=%t samples=%d", eng, wl, timed, len(v))
				}
			}
		}
	}
}
