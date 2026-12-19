package risk_test

import (
	"example.com/verified-risk-engine/risk"
	"math"
	"testing"
)

// A separate serial microbenchmark for allocation counts, not for latency quantiles.
func BenchmarkReserve(b *testing.B) {
	for _, k := range safe {
		b.Run(k, func(b *testing.B) {
			g := risk.New(k, 0, math.MaxInt64)
			defer g.Close()
			b.ReportAllocs()
			for b.Loop() {
				if !g.TryReserve(1) {
					b.Fatal("capacity exhausted")
				}
			}
		})
	}
}
