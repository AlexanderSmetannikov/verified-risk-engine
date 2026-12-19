package main

import "testing"

func TestNearestRank(t *testing.T) {
	s := make([]int64, 1000)
	for i := range s {
		s[i] = int64(i + 1)
	}
	for _, p := range []int{500, 990, 999} {
		if q(s, p) != int64(p) {
			t.Fatal(p)
		}
	}
	if q(s[:3], 500) != 2 || q(s[:3], 999) != 3 {
		t.Fatal("nonintegral rank")
	}
}
func TestPasses(t *testing.T) {
	for _, g := range gates {
		for _, s := range scenarios {
			for _, timed := range []bool{false, true} {
				a, _, v := run(g, s, 4, 1001, timed)
				if (s == "admit" && a != 1001) || (s == "full" && a != 0) || timed != (len(v) == 1001) {
					t.Fatal(g, s, a)
				}
			}
		}
	}
}
