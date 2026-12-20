package risk_test

import (
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"example.com/verified-risk-engine/risk"
)

func TestNegativeControlWitnesses(t *testing.T) {
	cases := []struct {
		name    string
		bugKind string
		run     func(string) risk.WitnessResult
	}{
		{"split-atomic-submit", "bug-split-atomic", risk.RunSplitAtomicWitness},
		{"torn-multi-field-fill", "bug-split-atomic", risk.RunTornFillWitness},
		{"naive-netting", "bug-naive-netting", risk.RunNaiveNettingWitness},
		{"early-cancel-release", "bug-early-cancel", risk.RunEarlyCancelWitness},
		{"reordered-cancel-fill", "bug-reorder-cancel-fill", risk.RunReorderCancelFillWitness},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bugRes := tc.run(tc.bugKind)
			if !bugRes.LimitBreach {
				t.Fatalf("negative control %s failed to reproduce breach: %+v", tc.bugKind, bugRes)
			}
			t.Logf("NEGATIVE CONTROL %s reproduced breach: exchPos=%d worstLong=%d limit=%d",
				tc.bugKind, bugRes.ExchPos, bugRes.Snap.WorstLong, bugRes.Limit)

			for _, kind := range risk.SafeKinds {
				res := tc.run(kind)
				if res.LimitBreach {
					t.Fatalf("safe engine %s breached invariant: %+v", kind, res)
				}
				if res.Snap.OpenBuy < 0 || res.Snap.OpenSell < 0 {
					t.Fatalf("safe engine %s negative open exposure: %+v", kind, res.Snap)
				}
			}
		})
	}
}

func TestInvalidConfigs(t *testing.T) {
	bad := []func(){
		func() { risk.New("unknown", risk.Config{MaxLong: 10, MaxShort: 10}) },
		func() { risk.New(risk.Mutex, risk.Config{MaxLong: -1, MaxShort: 10}) },
		func() { risk.New(risk.Mutex, risk.Config{MaxLong: 10, MaxShort: -1}) },
		func() { risk.New(risk.Mutex, risk.Config{InitPos: 11, MaxLong: 10, MaxShort: 10}) },
		func() { risk.New(risk.Mutex, risk.Config{InitPos: -11, MaxLong: 10, MaxShort: 10}) },
		func() { risk.New(risk.Mutex, risk.Config{MaxLong: 10, MaxShort: 10, MaxOrders: -1}) },
		func() {
			risk.New(risk.PackedCAS, risk.Config{
				MaxLong:  risk.MaxPackedLimit,
				MaxShort: 1, // sum exceeds MaxPackedLimit
			})
		},
	}
	for i, fn := range bad {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("case %d: expected panic", i)
				}
			}()
			fn()
		}()
	}
}

func TestOverflowAndBoundaryLimits(t *testing.T) {
	const M = math.MaxInt64
	wideKinds := []string{risk.Mutex, risk.ChannelWriter, risk.BatchedWriter}
	for _, kind := range wideKinds {
		t.Run(kind, func(t *testing.T) {
			// Extreme positive/negative int64 range without signed overflow.
			e := risk.New(kind, risk.Config{InitPos: -10, MaxLong: M, MaxShort: M, MaxOrders: 32})
			defer e.Close()

			if e.Submit(0, risk.Buy, 1) {
				t.Fatal("orderID 0 must fail")
			}
			if e.Submit(1, risk.Buy, 0) || e.Submit(1, risk.Buy, -5) || e.Submit(1, risk.Buy, math.MinInt64) {
				t.Fatal("non-positive qty must fail")
			}
			if e.Submit(1, risk.Side(99), 1) {
				t.Fatal("invalid side must fail")
			}
			// MaxLong - (-10) exceeds MaxInt64, but openBuy itself must fit in int64.
			if !e.Submit(1, risk.Buy, M) {
				t.Fatal("Buy(MaxInt64) should fit when pos=-10 and openBuy=0")
			}
			if e.Submit(2, risk.Buy, 1) {
				t.Fatal("second Buy(1) would overflow int64 openBuy")
			}
			// Fill 10 lots -> pos=0, openBuy=M-10, can now add 10 more lots!
			if !e.OnFill(1, 10) {
				t.Fatal("OnFill(1, 10) failed")
			}
			if !e.Submit(2, risk.Buy, 10) {
				t.Fatal("Buy(10) should exactly fit remaining headroom")
			}
			if e.Submit(3, risk.Buy, 1) {
				t.Fatal("Buy(1) should be refused at exact MaxLong")
			}
			// Sell side: pos=0, MaxShort=M -> Sell(M) fits!
			if !e.Submit(4, risk.Sell, M) {
				t.Fatal("Sell(MaxInt64) should fit independently of openBuy")
			}
			if e.Submit(5, risk.Sell, 1) {
				t.Fatal("Sell(1) should be refused at exact -MaxShort")
			}
		})
	}

	t.Run("packed-cas-exact-bounds", func(t *testing.T) {
		half := risk.MaxPackedLimit / 2 // 1,048,575; sum = 2,097,150 <= MaxPackedLimit
		e := risk.New(risk.PackedCAS, risk.Config{InitPos: -half, MaxLong: half, MaxShort: half, MaxOrders: 16})
		defer e.Close()

		// Maximum possible openBuy = MaxLong - InitPos = 2 * half = 2,097,150 (fits in 21 bits!).
		if !e.Submit(1, risk.Buy, 2*half) {
			t.Fatal("max legal packed Buy failed")
		}
		if e.Submit(2, risk.Buy, 1) {
			t.Fatal("should reject above MaxLong")
		}
		if !e.OnFill(1, 2*half) {
			t.Fatal("full fill failed")
		}
		snap := e.Snapshot()
		if snap.Pos != half || snap.OpenBuy != 0 || snap.WorstLong != half {
			t.Fatalf("unexpected snap after fill: %+v", snap)
		}
		// Now flip all the way to -half using a single Sell of 2*half.
		if !e.Submit(3, risk.Sell, 2*half) || !e.OnFill(3, 2*half) {
			t.Fatal("full reversal sell failed")
		}
		snap = e.Snapshot()
		if snap.Pos != -half || snap.OpenSell != 0 || snap.WorstShort != -half {
			t.Fatalf("unexpected snap after reversal: %+v", snap)
		}
	})
}

func TestLifecycleProtocolEquivalence(t *testing.T) {
	cfg := risk.Config{InitPos: 10, MaxLong: 50, MaxShort: 40, MaxOrders: 64}
	engines := make([]risk.Engine, len(risk.SafeKinds))
	for i, kind := range risk.SafeKinds {
		engines[i] = risk.New(kind, cfg)
		defer engines[i].Close()
	}

	assertEqual := func(step string, id uint64) {
		t.Helper()
		refSnap := engines[0].Snapshot()
		refOrd, refOK := engines[0].Order(id)
		for i := 1; i < len(engines); i++ {
			gotSnap := engines[i].Snapshot()
			if gotSnap != refSnap {
				t.Fatalf("%s: %s snap=%+v want %+v", step, risk.SafeKinds[i], gotSnap, refSnap)
			}
			gotOrd, gotOK := engines[i].Order(id)
			if gotOK != refOK || gotOrd != refOrd {
				t.Fatalf("%s: %s order(%d)=(%+v,%t) want (%+v,%t)",
					step, risk.SafeKinds[i], id, gotOrd, gotOK, refOrd, refOK)
			}
		}
	}

	callAll := func(step string, id uint64, want bool, fn func(risk.Engine) bool) {
		t.Helper()
		for i, e := range engines {
			got := fn(e)
			if got != want {
				t.Fatalf("%s: %s returned %t, want %t", step, risk.SafeKinds[i], got, want)
			}
		}
		assertEqual(step, id)
	}

	// 1. Failed submit should not lock out orderID on clean retry.
	callAll("submit-too-large", 1, false, func(e risk.Engine) bool { return e.Submit(1, risk.Buy, 41) })
	callAll("submit-retry-fits", 1, true, func(e risk.Engine) bool { return e.Submit(1, risk.Buy, 30) })
	callAll("submit-dup-id", 1, false, func(e risk.Engine) bool { return e.Submit(1, risk.Buy, 5) })

	// 2. Partial fill + duplicate fill + stale out-of-order fill.
	callAll("fill-10", 1, true, func(e risk.Engine) bool { return e.OnFill(1, 10) })
	callAll("fill-dup-10", 1, true, func(e risk.Engine) bool { return e.OnFill(1, 10) })
	callAll("fill-stale-5", 1, true, func(e risk.Engine) bool { return e.OnFill(1, 5) })
	callAll("fill-over-orig", 1, false, func(e risk.Engine) bool { return e.OnFill(1, 31) })

	// 3. CancelRequest does NOT free headroom; CancelAck reconciles unseen fill (10->15) and frees 15.
	callAll("req-cancel", 1, true, func(e risk.Engine) bool { return e.RequestCancel(1) })
	callAll("req-cancel-dup", 1, true, func(e risk.Engine) bool { return e.RequestCancel(1) })
	// pos=20, openBuy=20 -> WorstLong=40, Buy(11) must still be refused!
	callAll("submit-blocked-during-cancel-pending", 2, false, func(e risk.Engine) bool { return e.Submit(2, risk.Buy, 11) })
	// CancelAck overtakes PartialFill(15): finalCumQty=15 -> pos=25, openBuy=0!
	callAll("cancel-ack-reconcile", 1, true, func(e risk.Engine) bool { return e.OnCancelAck(1, 15) })
	callAll("cancel-ack-dup", 1, true, func(e risk.Engine) bool { return e.OnCancelAck(1, 15) })
	callAll("cancel-ack-inconsistent", 1, false, func(e risk.Engine) bool { return e.OnCancelAck(1, 12) })
	// Delayed Fill(15) arrives after CancelAck: idempotent no-op.
	callAll("late-fill-after-cancel", 1, true, func(e risk.Engine) bool { return e.OnFill(1, 15) })
	callAll("bogus-fill-above-cancel", 1, false, func(e risk.Engine) bool { return e.OnFill(1, 20) })
	// Reject after fill/cancel must fail.
	callAll("reject-after-cancel", 1, false, func(e risk.Engine) bool { return e.OnReject(1) })

	// 4. Sell order crosses position from +25 to -35 (within MaxShort=40).
	callAll("submit-sell-60", 2, true, func(e risk.Engine) bool { return e.Submit(2, risk.Sell, 60) })
	callAll("submit-sell-blocked", 3, false, func(e risk.Engine) bool { return e.Submit(3, risk.Sell, 6) })
	callAll("fill-sell-full", 2, true, func(e risk.Engine) bool { return e.OnFill(2, 60) })
	callAll("cancel-after-filled", 2, false, func(e risk.Engine) bool { return e.RequestCancel(2) })
	callAll("cancel-ack-after-filled", 2, false, func(e risk.Engine) bool { return e.OnCancelAck(2, 50) })

	// 5. Exchange Reject before any fill + duplicate Reject.
	callAll("submit-buy-80", 3, true, func(e risk.Engine) bool { return e.Submit(3, risk.Buy, 80) })
	callAll("reject-order-3", 3, true, func(e risk.Engine) bool { return e.OnReject(3) })
	callAll("reject-order-3-dup", 3, true, func(e risk.Engine) bool { return e.OnReject(3) })
	callAll("fill-after-reject", 3, false, func(e risk.Engine) bool { return e.OnFill(3, 1) })

	// Final snapshot check: pos=-35, openBuy=0, openSell=0.
	wantSnap := risk.Snapshot{Pos: -35, OpenBuy: 0, OpenSell: 0, WorstLong: -35, WorstShort: -35}
	if got := engines[0].Snapshot(); got != wantSnap {
		t.Fatalf("final snap = %+v, want %+v", got, wantSnap)
	}
}

func TestApplyBatchEquivalence(t *testing.T) {
	ops := []risk.BatchOp{
		{Kind: risk.BatchSubmit, OrderID: 1, Side: risk.Buy, Qty: 10},
		{Kind: risk.BatchSubmit, OrderID: 2, Side: risk.Sell, Qty: 8},
		{Kind: risk.BatchSubmit, OrderID: 3, Side: risk.Buy, Qty: 6}, // exceeds MaxLong=15
		{Kind: risk.BatchOnFill, OrderID: 1, Qty: 4},
		{Kind: risk.BatchRequestCancel, OrderID: 1},
		{Kind: risk.BatchOnCancelAck, OrderID: 1, Qty: 6}, // reconciles 2 unseen fills, releases 4
		{Kind: risk.BatchOnFill, OrderID: 1, Qty: 6},      // stale duplicate after CancelAck
		{Kind: risk.BatchOnReject, OrderID: 2},
		{Kind: risk.BatchSubmit, OrderID: 3, Side: risk.Buy, Qty: 6}, // now fits (pos=6, headroom=9)
	}
	cfg := risk.Config{InitPos: 0, MaxLong: 15, MaxShort: 15, MaxOrders: 32}

	var refRes []bool
	var refSnap risk.Snapshot
	for i, kind := range risk.SafeKinds {
		e := risk.New(kind, cfg)
		res := make([]bool, len(ops))
		e.ApplyBatch(ops, res)
		snap := e.Snapshot()
		e.Close()
		if i == 0 {
			refRes = res
			refSnap = snap
		} else {
			for j := range ops {
				if res[j] != refRes[j] {
					t.Fatalf("%s op[%d]=%t want %t", kind, j, res[j], refRes[j])
				}
			}
			if snap != refSnap {
				t.Fatalf("%s snap=%+v want %+v", kind, snap, refSnap)
			}
		}
	}
	wantSnap := risk.Snapshot{Pos: 6, OpenBuy: 6, OpenSell: 0, WorstLong: 12, WorstShort: 6}
	if refSnap != wantSnap {
		t.Fatalf("batch snap=%+v want %+v", refSnap, wantSnap)
	}
}

func TestRejectionStormDoesNotExhaustTable(t *testing.T) {
	for _, kind := range risk.SafeKinds {
		t.Run(kind, func(t *testing.T) {
			// Tiny MaxOrders=16 table (32 physical slots in packed-cas, capped at 16 accepted).
			e := risk.New(kind, risk.Config{InitPos: 9, MaxLong: 10, MaxShort: 10, MaxOrders: 16})
			defer e.Close()

			// 1. Concurrent race for 1 lot of Buy headroom across 64 unique order IDs:
			// 1 must succeed, 63 must fail without leaking table tickets or slots.
			var accepted atomic.Int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range 64 {
				id := uint64(i + 1)
				wg.Go(func() {
					<-start
					if e.Submit(id, risk.Buy, 1) {
						accepted.Add(1)
					}
				})
			}
			close(start)
			wg.Wait()
			if accepted.Load() != 1 {
				t.Fatalf("%s: accepted %d Buy orders, want 1", kind, accepted.Load())
			}

			// 2. Flood 5,000 more rejected unique Buy IDs at the limit.
			for id := uint64(100); id < 5100; id++ {
				if e.Submit(id, risk.Buy, 1) {
					t.Fatalf("%s: unexpectedly accepted Buy id=%d at limit", kind, id)
				}
			}

			// 3. All 15 remaining table slots must still be usable for fitting Sell orders!
			for k := range 15 {
				sellID := uint64(10000 + k)
				if !e.Submit(sellID, risk.Sell, 1) {
					t.Fatalf("%s: fitting Sell #%d (id=%d) rejected after Buy rejection storm", kind, k+1, sellID)
				}
			}

			snap := e.Snapshot()
			if snap.Pos != 9 || snap.OpenBuy != 1 || snap.OpenSell != 15 {
				t.Fatalf("%s: unexpected snapshot %+v", kind, snap)
			}
		})
	}
}

func TestConcurrentDuplicateOrderIDRace(t *testing.T) {
	for _, kind := range risk.SafeKinds {
		t.Run(kind, func(t *testing.T) {
			e := risk.New(kind, risk.Config{InitPos: 0, MaxLong: 100, MaxShort: 100, MaxOrders: 32})
			defer e.Close()

			for round := range 20 {
				dupID := uint64(round + 1)
				var wins atomic.Int64
				var wg sync.WaitGroup
				start := make(chan struct{})
				for range 8 {
					wg.Go(func() {
						<-start
						if e.Submit(dupID, risk.Buy, 3) {
							wins.Add(1)
						}
					})
				}
				close(start)
				wg.Wait()
				if wins.Load() != 1 {
					t.Fatalf("%s round %d: duplicate ID accepted %d times, want 1", kind, round, wins.Load())
				}
			}

			// Exactly 20 distinct orders of 3 lots each = 60 openBuy, zero leaked reservation.
			snap := e.Snapshot()
			if snap.OpenBuy != 60 || snap.Pos != 0 {
				t.Fatalf("%s: accounting drift after duplicate-ID races: %+v", kind, snap)
			}
		})
	}
}

func TestConcurrentLifecycleStress(t *testing.T) {
	const (
		workers      = 16
		ordersPerWkr = 150
		maxLong      = int64(25)
		maxShort     = int64(25)
	)
	for _, kind := range risk.SafeKinds {
		t.Run(kind, func(t *testing.T) {
			cfg := risk.Config{
				InitPos:   0,
				MaxLong:   maxLong,
				MaxShort:  maxShort,
				MaxOrders: workers * ordersPerWkr,
			}
			e := risk.New(kind, cfg)
			defer e.Close()

			var exchPos atomic.Int64
			var done atomic.Bool
			var invariantErr atomic.Bool
			var wg sync.WaitGroup

			// Background observer continuously validates worst-case bounds mid-flight.
			wg.Go(func() {
				for !done.Load() {
					s := e.Snapshot()
					if s.OpenBuy < 0 || s.OpenSell < 0 ||
						s.WorstLong > maxLong || s.WorstShort < -maxShort ||
						s.Pos > maxLong || s.Pos < -maxShort {
						invariantErr.Store(true)
						return
					}
				}
			})

			var clientWG sync.WaitGroup
			for w := range workers {
				clientWG.Go(func() {
					rng := rand.New(rand.NewPCG(uint64(w+1), 0x9e3779b9))
					for k := range ordersPerWkr {
						id := uint64(w*ordersPerWkr + k + 1)
						side := risk.Buy
						if rng.IntN(2) == 1 {
							side = risk.Sell
						}
						qty := int64(rng.IntN(6) + 1)
						if !e.Submit(id, side, qty) {
							continue
						}

						// Simulate exchange execution + reordered/duplicated report delivery.
						outcome := rng.IntN(5)
						switch outcome {
						case 0: // Reject + duplicate reject
							if !e.OnReject(id) || !e.OnReject(id) {
								t.Errorf("%s: reject failed for %d", kind, id)
							}
						case 1: // Full fill + duplicate fill
							if !e.OnFill(id, qty) || !e.OnFill(id, qty) {
								t.Errorf("%s: full fill failed for %d", kind, id)
							}
							if side == risk.Buy {
								exchPos.Add(qty)
							} else {
								exchPos.Add(-qty)
							}
						case 2: // Partial fill + full fill + stale partial fill
							part := max(int64(1), qty/2)
							e.OnFill(id, part)
							e.OnFill(id, qty)
							e.OnFill(id, part) // stale out-of-order duplicate
							if side == risk.Buy {
								exchPos.Add(qty)
							} else {
								exchPos.Add(-qty)
							}
						case 3: // Concurrent CancelRequest + PartialFill + CancelAck overtaking Fill!
							part := int64(0)
							if qty > 1 {
								part = int64(rng.IntN(int(qty)))
							}
							var raceWG sync.WaitGroup
							raceWG.Go(func() { e.RequestCancel(id) })
							raceWG.Go(func() {
								if part > 0 {
									e.OnFill(id, part)
								}
							})
							raceWG.Go(func() { e.OnCancelAck(id, part) })
							raceWG.Wait()
							// Re-deliver CancelAck once more to test idempotency.
							if !e.OnCancelAck(id, part) {
								t.Errorf("%s: idempotent CancelAck failed for %d", kind, id)
							}
							if side == risk.Buy {
								exchPos.Add(part)
							} else {
								exchPos.Add(-part)
							}
						case 4: // CancelRequest loses race to full fill on exchange
							e.RequestCancel(id)
							if !e.OnFill(id, qty) {
								t.Errorf("%s: fill during cancel-pending failed for %d", kind, id)
							}
							if side == risk.Buy {
								exchPos.Add(qty)
							} else {
								exchPos.Add(-qty)
							}
						}
					}
				})
			}

			clientWG.Wait()
			done.Store(true)
			wg.Wait()

			if invariantErr.Load() {
				t.Fatalf("%s: mid-flight exposure bound violated!", kind)
			}
			snap := e.Snapshot()
			wantPos := exchPos.Load()
			if snap.Pos != wantPos || snap.OpenBuy != 0 || snap.OpenSell != 0 {
				t.Fatalf("%s: quiescent mismatch snap=%+v wantPos=%d", kind, snap, wantPos)
			}
			if snap.Pos > maxLong || snap.Pos < -maxShort {
				t.Fatalf("%s: true exchange position breached limits: %d", kind, snap.Pos)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Linearizability history checker over concurrent Submit(Buy) + Submit(Sell).
// ---------------------------------------------------------------------------

type histCall struct {
	id         uint64
	side       risk.Side
	qty        int64
	begin, end int64
	ok         bool
}

func checkLinearizable(h []histCall, used uint, pos, openBuy, openSell, maxLong, maxShort int64) bool {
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
		if !ready {
			continue
		}
		var fits bool
		nextOB, nextOS := openBuy, openSell
		if c.side == risk.Buy {
			fits = pos+openBuy+c.qty <= maxLong
			if fits {
				nextOB += c.qty
			}
		} else {
			fits = pos-openSell-c.qty >= -maxShort
			if fits {
				nextOS += c.qty
			}
		}
		if c.ok != fits {
			continue
		}
		if checkLinearizable(h, used|(1<<i), pos, nextOB, nextOS, maxLong, maxShort) {
			return true
		}
	}
	return false
}

func TestLinearizableConcurrentSubmits(t *testing.T) {
	// Self-test the oracle first: double Buy(8) under headroom 10 is NOT linearizable.
	if checkLinearizable([]histCall{
		{1, risk.Buy, 8, 1, 3, true},
		{2, risk.Buy, 8, 2, 4, true},
	}, 0, 90, 0, 0, 100, 100) {
		t.Fatal("oracle missed double Buy approval")
	}
	// Self-test: naive netting (Buy 8, Sell 8, Buy 8 under MaxLong=10, pos=0) is NOT linearizable.
	if checkLinearizable([]histCall{
		{1, risk.Buy, 8, 1, 2, true},
		{2, risk.Sell, 8, 3, 4, true},
		{3, risk.Buy, 8, 5, 6, true},
	}, 0, 0, 0, 0, 10, 10) {
		t.Fatal("oracle missed naive netting violation")
	}

	for _, kind := range risk.SafeKinds {
		for range 25 {
			e := risk.New(kind, risk.Config{InitPos: 0, MaxLong: 10, MaxShort: 10, MaxOrders: 32})
			h := []histCall{
				{id: 1, side: risk.Buy, qty: 4},
				{id: 2, side: risk.Sell, qty: 6},
				{id: 3, side: risk.Buy, qty: 7},
				{id: 4, side: risk.Sell, qty: 5},
				{id: 5, side: risk.Buy, qty: 3},
				{id: 6, side: risk.Sell, qty: 4},
			}
			var seq atomic.Int64
			var wg sync.WaitGroup
			for w := range 3 {
				wg.Go(func() {
					for _, idx := range []int{w, w + 3} {
						h[idx].begin = seq.Add(1)
						h[idx].ok = e.Submit(h[idx].id, h[idx].side, h[idx].qty)
						h[idx].end = seq.Add(1)
					}
				})
			}
			wg.Wait()
			snap := e.Snapshot()
			e.Close()

			if !checkLinearizable(h, 0, 0, 0, 0, 10, 10) {
				t.Fatalf("%s: non-linearizable history: %+v snap=%+v", kind, h, snap)
			}
			if snap.WorstLong > 10 || snap.WorstShort < -10 {
				t.Fatalf("%s: bound violated: %+v", kind, snap)
			}
		}
	}
}

func FuzzLifecycleEquivalence(f *testing.F) {
	f.Add([]byte{0, 1, 5, 2, 1, 3, 3, 1, 3, 2, 1, 3})
	f.Add([]byte{0, 1, 8, 1, 2, 8, 0, 3, 8, 4, 1, 0, 5, 2, 0})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 180 {
			data = data[:180]
		}
		cfg := risk.Config{InitPos: 0, MaxLong: 20, MaxShort: 20, MaxOrders: 64}
		engines := make([]risk.Engine, len(risk.SafeKinds))
		for i, k := range risk.SafeKinds {
			engines[i] = risk.New(k, cfg)
			defer engines[i].Close()
		}

		for i := 0; i+2 < len(data); i += 3 {
			op := data[i] % 6
			id := uint64(data[i+1]%16 + 1)
			val := int64(data[i+2] % 12)

			var want bool
			for idx, e := range engines {
				var got bool
				switch op {
				case 0:
					got = e.Submit(id, risk.Buy, val)
				case 1:
					got = e.Submit(id, risk.Sell, val)
				case 2:
					got = e.RequestCancel(id)
				case 3:
					got = e.OnFill(id, val)
				case 4:
					got = e.OnCancelAck(id, val)
				case 5:
					got = e.OnReject(id)
				}
				if idx == 0 {
					want = got
				} else if got != want {
					t.Fatalf("op=%d id=%d val=%d: %s got %t, want %t",
						op, id, val, risk.SafeKinds[idx], got, want)
				}
			}

			ref := engines[0].Snapshot()
			if ref.OpenBuy < 0 || ref.OpenSell < 0 || ref.WorstLong > 20 || ref.WorstShort < -20 {
				t.Fatalf("invariant broken: %+v", ref)
			}
			for idx := 1; idx < len(engines); idx++ {
				if got := engines[idx].Snapshot(); got != ref {
					t.Fatalf("%s snap=%+v != mutex snap=%+v", risk.SafeKinds[idx], got, ref)
				}
			}
		}
	})
}
