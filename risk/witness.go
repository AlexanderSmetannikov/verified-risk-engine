package risk

import "sync"

// WitnessResult summarizes one deterministic scenario executed against an engine.
type WitnessResult struct {
	Scenario    string
	EngineKind  string
	Limit       int64
	ExchPos     int64 // true filled position at the simulated exchange
	Snap        Snapshot
	LimitBreach bool // true if WorstLong > Limit, ExchPos > Limit, or ExchPos != Snap.Pos at quiescence
}

// RunSplitAtomicWitness reproduces the classic check-then-act breach:
// InitPos=90, MaxLong=100, two concurrent Buy(8) submits.
// Under BugSplitAtomic, a barrier pauses both callers after the atomic Load and before atomic Add.
func RunSplitAtomicWitness(kind string) WitnessResult {
	cfg := Config{InitPos: 90, MaxLong: 100, MaxShort: 100, MaxOrders: 64}
	var e Engine
	if kind == "bug-split-atomic" {
		b := newBugSplitAtomic(cfg)
		var checked sync.WaitGroup
		checked.Add(2)
		b.afterCheck = func() { checked.Done(); checked.Wait() }
		e = b
	} else {
		e = New(kind, cfg)
	}
	defer e.Close()

	start := make(chan struct{})
	ok := make([]bool, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			<-start
			ok[i] = e.Submit(uint64(i+1), Buy, 8)
		})
	}
	close(start)
	wg.Wait()

	// Exchange fills every accepted order.
	exchPos := int64(90)
	for i := range 2 {
		if ok[i] {
			exchPos += 8
		}
	}
	snap := e.Snapshot()
	return WitnessResult{
		Scenario:    "split-atomic-submit",
		EngineKind:  kind,
		Limit:       100,
		ExchPos:     exchPos,
		Snap:        snap,
		LimitBreach: snap.WorstLong > 100 || exchPos > 100,
	}
}

// RunTornFillWitness reproduces a multi-field split-atomic race during a Fill:
// InitPos=90, MaxLong=100, Order 1 (Buy 8) is open.
// Order 1 fills on the exchange while Order 2 (Buy 8) arrives concurrently.
// Under BugSplitAtomic, OnFill decrements openBuy before incrementing pos, letting
// Order 2 observe (pos=90, openBuy=0) and slip through, pushing WorstLong to 106.
func RunTornFillWitness(kind string) WitnessResult {
	cfg := Config{InitPos: 90, MaxLong: 100, MaxShort: 100, MaxOrders: 64}
	var e Engine
	enterGap := make(chan struct{})
	leaveGap := make(chan struct{})
	isBug := kind == "bug-split-atomic"
	if isBug {
		b := newBugSplitAtomic(cfg)
		b.betweenFillSteps = func() {
			close(enterGap)
			<-leaveGap
		}
		e = b
	} else {
		e = New(kind, cfg)
	}
	defer e.Close()

	if !e.Submit(1, Buy, 8) {
		panic("initial order must fit")
	}

	var ok2 bool
	var wg sync.WaitGroup
	wg.Go(func() {
		e.OnFill(1, 8)
	})
	if isBug {
		<-enterGap
		ok2 = e.Submit(2, Buy, 8)
		close(leaveGap)
		wg.Wait()
	} else {
		wg.Go(func() {
			ok2 = e.Submit(2, Buy, 8)
		})
		wg.Wait()
	}

	exchPos := int64(98) // Order 1 filled
	if ok2 {
		exchPos += 8 // Order 2 also fills if accepted
	}
	snap := e.Snapshot()
	return WitnessResult{
		Scenario:    "torn-multi-field-fill",
		EngineKind:  kind,
		Limit:       100,
		ExchPos:     exchPos,
		Snap:        snap,
		LimitBreach: snap.WorstLong > 100 || exchPos > 100,
	}
}

// RunNaiveNettingWitness reproduces the open-buy/open-sell netting defect:
// InitPos=0, MaxLong=100, MaxShort=100.
// Submit Buy(80), Submit Sell(80), Submit Buy(80).
// Exchange fills BOTH Buy orders while Sell(80) rests unfilled -> true pos hits 160.
func RunNaiveNettingWitness(kind string) WitnessResult {
	cfg := Config{InitPos: 0, MaxLong: 100, MaxShort: 100, MaxOrders: 64}
	var e Engine
	if kind == "bug-naive-netting" {
		e = newBugNaiveNetting(cfg)
	} else {
		e = New(kind, cfg)
	}
	defer e.Close()

	ok1 := e.Submit(1, Buy, 80)
	ok2 := e.Submit(2, Sell, 80)
	ok3 := e.Submit(3, Buy, 80)

	exchPos := int64(0)
	if ok1 {
		e.OnFill(1, 80)
		exchPos += 80
	}
	if ok3 {
		e.OnFill(3, 80)
		exchPos += 80
	}
	// Order 2 (Sell 80) remains resting on the book; price moved away.
	_ = ok2
	snap := e.Snapshot()
	return WitnessResult{
		Scenario:    "naive-netting",
		EngineKind:  kind,
		Limit:       100,
		ExchPos:     exchPos,
		Snap:        snap,
		LimitBreach: snap.WorstLong > 100 || snap.Pos > 100 || exchPos > 100,
	}
}

// RunEarlyCancelWitness reproduces premature budget release on RequestCancel:
// InitPos=0, MaxLong=100. Submit Buy(80), RequestCancel(1), Submit Buy(80).
// Exchange already matched Order 1 before cancel arrived, then fills Order 2 -> pos hits 160.
func RunEarlyCancelWitness(kind string) WitnessResult {
	cfg := Config{InitPos: 0, MaxLong: 100, MaxShort: 100, MaxOrders: 64}
	var e Engine
	if kind == "bug-early-cancel" {
		e = newBugEarlyCancel(cfg)
	} else {
		e = New(kind, cfg)
	}
	defer e.Close()

	ok1 := e.Submit(1, Buy, 80)
	e.RequestCancel(1)
	ok2 := e.Submit(2, Buy, 80)

	exchPos := int64(0)
	if ok1 {
		e.OnFill(1, 80)
		exchPos += 80
	}
	if ok2 {
		e.OnFill(2, 80)
		exchPos += 80
	}
	snap := e.Snapshot()
	return WitnessResult{
		Scenario:    "early-cancel-release",
		EngineKind:  kind,
		Limit:       100,
		ExchPos:     exchPos,
		Snap:        snap,
		LimitBreach: snap.WorstLong > 100 || snap.Pos > 100 || exchPos > 100,
	}
}

// RunReorderCancelFillWitness reproduces CancelAck overtaking PartialFill on the network:
// InitPos=0, MaxLong=100. Submit Buy(80).
// Exchange executes PartialFill(40) then CancelAck(finalCumQty=40), but network delivers
// CancelAck FIRST. Trader immediately submits Buy(80). Then delayed Fill(40) arrives.
// Safe engines reconcile finalCumQty=40 on CancelAck, reject Buy(80), and ignore stale Fill(40).
func RunReorderCancelFillWitness(kind string) WitnessResult {
	cfg := Config{InitPos: 0, MaxLong: 100, MaxShort: 100, MaxOrders: 64}
	var e Engine
	if kind == "bug-reorder-cancel-fill" {
		e = newBugReorderCancelFill(cfg)
	} else {
		e = New(kind, cfg)
	}
	defer e.Close()

	if !e.Submit(1, Buy, 80) {
		panic("initial order must fit")
	}
	e.RequestCancel(1)

	// Network delivers CancelAck(finalCumQty=40) BEFORE the earlier PartialFill(40).
	e.OnCancelAck(1, 40)
	ok2 := e.Submit(2, Buy, 80)
	// Delayed PartialFill(40) arrives late.
	e.OnFill(1, 40)

	exchPos := int64(40)
	if ok2 {
		e.OnFill(2, 80)
		exchPos += 80
	}
	snap := e.Snapshot()
	return WitnessResult{
		Scenario:    "reordered-cancel-fill",
		EngineKind:  kind,
		Limit:       100,
		ExchPos:     exchPos,
		Snap:        snap,
		LimitBreach: snap.WorstLong > 100 || snap.Pos > 100 || exchPos > 100 || snap.Pos != exchPos,
	}
}
