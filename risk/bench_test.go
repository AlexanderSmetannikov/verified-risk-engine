package risk_test

import (
	"testing"

	"example.com/verified-risk-engine/risk"
)

// Serial microbenchmark verifying steady-state allocation counts across all four engines.
// Each iteration executes a full 2-step order lifecycle (Submit + OnFill) alternating Buy/Sell
// so net position stays bounded around zero.
func BenchmarkLifecycleSerial(b *testing.B) {
	const tableCap = 1 << 20 // 1,048,576 unique orders before clean reset
	for _, kind := range risk.SafeKinds {
		b.Run(kind, func(b *testing.B) {
			cfg := risk.Config{
				InitPos:   0,
				MaxLong:   1000,
				MaxShort:  1000,
				MaxOrders: tableCap,
			}
			e := risk.New(kind, cfg)
			defer func() { e.Close() }()

			var id uint64 = 1
			ops := 0
			b.ReportAllocs()
			for b.Loop() {
				if id > tableCap {
					b.StopTimer()
					e.Close()
					e = risk.New(kind, cfg)
					id = 1
					b.StartTimer()
				}
				side := risk.Buy
				if id&1 == 0 {
					side = risk.Sell
				}
				if !e.Submit(id, side, 1) || !e.OnFill(id, 1) {
					b.Fatalf("%s lifecycle failed at id=%d", kind, id)
				}
				id++
				ops += 2
			}
			if ops > 0 {
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(ops), "ns/risk-op")
			}
		})
	}
}

// Serial batched-frame microbenchmark: submits 16 orders + 16 fills (32 ops) per ApplyBatch call.
func BenchmarkBatch32Serial(b *testing.B) {
	const (
		tableCap  = 1 << 20
		ordersPer = 16
	)
	for _, kind := range risk.SafeKinds {
		b.Run(kind, func(b *testing.B) {
			cfg := risk.Config{
				InitPos:   0,
				MaxLong:   1000,
				MaxShort:  1000,
				MaxOrders: tableCap,
			}
			e := risk.New(kind, cfg)
			defer func() { e.Close() }()

			ops := make([]risk.BatchOp, ordersPer*2)
			res := make([]bool, len(ops))
			var id uint64 = 1
			b.ReportAllocs()
			for b.Loop() {
				if id+ordersPer > tableCap {
					b.StopTimer()
					e.Close()
					e = risk.New(kind, cfg)
					id = 1
					b.StartTimer()
				}
				for j := range ordersPer {
					side := risk.Buy
					if (id+uint64(j))&1 == 0 {
						side = risk.Sell
					}
					oid := id + uint64(j)
					ops[2*j] = risk.BatchOp{Kind: risk.BatchSubmit, OrderID: oid, Side: side, Qty: 1}
					ops[2*j+1] = risk.BatchOp{Kind: risk.BatchOnFill, OrderID: oid, Qty: 1}
				}
				id += ordersPer
				e.ApplyBatch(ops, res)
			}
			if b.N > 0 {
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(ops)), "ns/risk-op")
			}
		})
	}
}
