package risk

import (
	"sync"
	"sync/atomic"
)

// Negative-control implementations: each reproduces one real-world concurrency
// or protocol defect while remaining 100% clean under `go test -race`.
// Never use any of these engines in production.

// ---------------------------------------------------------------------------
// Bug 1: Split-atomic exposure (check-then-act AND torn multi-field fill update).
// ---------------------------------------------------------------------------

type bugSplitAtomicEngine struct {
	maxLong  int64
	maxShort int64
	pos      atomic.Int64
	openBuy  atomic.Int64
	openSell atomic.Int64

	mu     sync.Mutex
	orders map[uint64]*orderEntry

	// Optional deterministic scheduling hooks for witness tests only.
	afterCheck       func()
	betweenFillSteps func()
}

func newBugSplitAtomic(cfg Config) *bugSplitAtomicEngine {
	validateConfig(cfg)
	e := &bugSplitAtomicEngine{
		maxLong:  cfg.MaxLong,
		maxShort: cfg.MaxShort,
		orders:   make(map[uint64]*orderEntry),
	}
	e.pos.Store(cfg.InitPos)
	return e
}

func (e *bugSplitAtomicEngine) Submit(orderID uint64, side Side, qty int64) bool {
	if orderID == 0 || qty <= 0 || (side != Buy && side != Sell) {
		return false
	}
	// BUG A: Reads two separate atomics and commits in a separate atomic Add.
	pos := e.pos.Load()
	if side == Buy {
		if qty > (e.maxLong-pos)-e.openBuy.Load() {
			return false
		}
		if e.afterCheck != nil {
			e.afterCheck()
		}
		e.openBuy.Add(qty)
	} else {
		if qty > (pos+e.maxShort)-e.openSell.Load() {
			return false
		}
		if e.afterCheck != nil {
			e.afterCheck()
		}
		e.openSell.Add(qty)
	}
	e.mu.Lock()
	e.orders[orderID] = &orderEntry{id: orderID, side: side, origQty: qty, status: StatusOpen}
	e.mu.Unlock()
	return true
}

func (e *bugSplitAtomicEngine) RequestCancel(orderID uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, ok := e.orders[orderID]
	if !ok || (o.status != StatusOpen && o.status != StatusCancelPending) {
		return false
	}
	o.status = StatusCancelPending
	return true
}

func (e *bugSplitAtomicEngine) OnFill(orderID uint64, cumQty int64) bool {
	e.mu.Lock()
	o, ok := e.orders[orderID]
	if !ok || cumQty <= 0 || cumQty > o.origQty || o.status == StatusRejected || o.status == StatusCanceled {
		e.mu.Unlock()
		return false
	}
	if cumQty <= o.filledQty {
		e.mu.Unlock()
		return true
	}
	delta := cumQty - o.filledQty
	side := o.side
	o.filledQty = cumQty
	if cumQty == o.origQty {
		o.status = StatusFilled
	}
	e.mu.Unlock()

	// BUG B: Multi-field update split across two independent atomic counters.
	// Decrementing openBuy BEFORE incrementing pos creates a race-free window
	// where openBuy looks empty while pos has not yet risen.
	if side == Buy {
		e.openBuy.Add(-delta)
		if e.betweenFillSteps != nil {
			e.betweenFillSteps()
		}
		e.pos.Add(delta)
	} else {
		e.openSell.Add(-delta)
		if e.betweenFillSteps != nil {
			e.betweenFillSteps()
		}
		e.pos.Add(-delta)
	}
	return true
}

func (e *bugSplitAtomicEngine) OnCancelAck(orderID uint64, finalCumQty int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, ok := e.orders[orderID]
	if !ok || finalCumQty < 0 || finalCumQty >= o.origQty || finalCumQty < o.filledQty {
		return false
	}
	fillDelta := finalCumQty - o.filledQty
	rel := o.origQty - o.filledQty
	o.filledQty = finalCumQty
	o.status = StatusCanceled
	if o.side == Buy {
		e.openBuy.Add(-rel)
		e.pos.Add(fillDelta)
	} else {
		e.openSell.Add(-rel)
		e.pos.Add(-fillDelta)
	}
	return true
}

func (e *bugSplitAtomicEngine) OnReject(orderID uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, ok := e.orders[orderID]
	if !ok || o.filledQty != 0 {
		return false
	}
	o.status = StatusRejected
	if o.side == Buy {
		e.openBuy.Add(-o.origQty)
	} else {
		e.openSell.Add(-o.origQty)
	}
	return true
}

func (e *bugSplitAtomicEngine) ApplyBatch(ops []BatchOp, results []bool) {
	for i := range ops {
		op := ops[i]
		switch op.Kind {
		case BatchSubmit:
			results[i] = e.Submit(op.OrderID, op.Side, op.Qty)
		case BatchRequestCancel:
			results[i] = e.RequestCancel(op.OrderID)
		case BatchOnFill:
			results[i] = e.OnFill(op.OrderID, op.Qty)
		case BatchOnCancelAck:
			results[i] = e.OnCancelAck(op.OrderID, op.Qty)
		case BatchOnReject:
			results[i] = e.OnReject(op.OrderID)
		default:
			results[i] = false
		}
	}
}

func (e *bugSplitAtomicEngine) Snapshot() Snapshot {
	p, ob, os := e.pos.Load(), e.openBuy.Load(), e.openSell.Load()
	return Snapshot{Pos: p, OpenBuy: ob, OpenSell: os, WorstLong: p + ob, WorstShort: p - os}
}

func (e *bugSplitAtomicEngine) Order(orderID uint64) (OrderSnapshot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	o, ok := e.orders[orderID]
	if !ok {
		return OrderSnapshot{}, false
	}
	rem := int64(0)
	if o.status == StatusOpen || o.status == StatusCancelPending {
		rem = o.origQty - o.filledQty
	}
	return OrderSnapshot{ID: o.id, Side: o.side, OrigQty: o.origQty, FilledQty: o.filledQty, Remaining: rem, Status: o.status}, true
}

func (*bugSplitAtomicEngine) Close() {}

// ---------------------------------------------------------------------------
// Bug 2: Naive netting (offsets open buys with open sells instead of worst-case bounds).
// ---------------------------------------------------------------------------

type bugNaiveNettingEngine struct {
	mutexEngine
}

func newBugNaiveNetting(cfg Config) *bugNaiveNettingEngine {
	validateConfig(cfg)
	return &bugNaiveNettingEngine{mutexEngine: *newMutexEngine(cfg)}
}

func (e *bugNaiveNettingEngine) Submit(orderID uint64, side Side, qty int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if orderID == 0 || qty <= 0 || (side != Buy && side != Sell) || e.core.lookup(orderID) != nil {
		return false
	}
	// BUG: Checks net (pos + openBuy - openSell) instead of independent worst-case sides.
	// If buys fill while resting sells do not, filled position exceeds MaxLong.
	net := e.core.pos + e.core.openBuy - e.core.openSell
	if side == Buy {
		if net+qty > e.core.maxLong {
			return false
		}
		e.core.openBuy += qty
	} else {
		if net-qty < -e.core.maxShort {
			return false
		}
		e.core.openSell += qty
	}
	if e.core.count >= e.core.grow {
		e.core.growTable()
	}
	idx := hashSlot(orderID, e.core.mask)
	for e.core.slots[idx].id != 0 {
		idx = (idx + 1) & e.core.mask
	}
	e.core.slots[idx] = orderEntry{id: orderID, origQty: qty, side: side, status: StatusOpen}
	e.core.count++
	return true
}

// ---------------------------------------------------------------------------
// Bug 3: Premature cancel release (frees risk headroom on RequestCancel before CancelAck).
// ---------------------------------------------------------------------------

type bugEarlyCancelEngine struct {
	mutexEngine
}

func newBugEarlyCancel(cfg Config) *bugEarlyCancelEngine {
	validateConfig(cfg)
	return &bugEarlyCancelEngine{mutexEngine: *newMutexEngine(cfg)}
}

func (e *bugEarlyCancelEngine) RequestCancel(orderID uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o := e.core.lookup(orderID)
	if o == nil || o.status != StatusOpen {
		return false
	}
	// BUG: Releases open headroom immediately on CancelRequest, before the exchange confirms!
	rem := o.origQty - o.filledQty
	if o.side == Buy {
		e.core.openBuy -= rem
	} else {
		e.core.openSell -= rem
	}
	o.status = StatusCancelPending
	return true
}

func (e *bugEarlyCancelEngine) OnFill(orderID uint64, cumQty int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o := e.core.lookup(orderID)
	if o == nil || cumQty <= o.filledQty || cumQty > o.origQty {
		return false
	}
	delta := cumQty - o.filledQty
	wasPending := o.status == StatusCancelPending
	o.filledQty = cumQty
	if cumQty == o.origQty {
		o.status = StatusFilled
	}
	if o.side == Buy {
		e.core.pos += delta
		if !wasPending {
			e.core.openBuy -= delta
		}
	} else {
		e.core.pos -= delta
		if !wasPending {
			e.core.openSell -= delta
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Bug 4: Naive CancelAck without finalCumQty reconciliation (broken under reordering).
// ---------------------------------------------------------------------------

type bugReorderCancelFillEngine struct {
	mutexEngine
}

func newBugReorderCancelFill(cfg Config) *bugReorderCancelFillEngine {
	validateConfig(cfg)
	return &bugReorderCancelFillEngine{mutexEngine: *newMutexEngine(cfg)}
}

func (e *bugReorderCancelFillEngine) OnCancelAck(orderID uint64, _ int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o := e.core.lookup(orderID)
	if o == nil || (o.status != StatusOpen && o.status != StatusCancelPending) {
		return false
	}
	// BUG: Ignores authoritative finalCumQty and releases all locally-known remaining qty.
	// If CancelAck overtakes a PartialFill on the network, headroom is freed prematurely
	// and the true filled exposure is lost until (or if) the delayed fill arrives.
	rem := o.origQty - o.filledQty
	o.status = StatusCanceled
	if o.side == Buy {
		e.core.openBuy -= rem
	} else {
		e.core.openSell -= rem
	}
	return true
}

func (e *bugReorderCancelFillEngine) OnFill(orderID uint64, cumQty int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	o := e.core.lookup(orderID)
	if o == nil || cumQty <= 0 || cumQty > o.origQty {
		return false
	}
	if cumQty <= o.filledQty {
		return true
	}
	delta := cumQty - o.filledQty
	alreadyCanceled := o.status == StatusCanceled
	o.filledQty = cumQty
	if !alreadyCanceled && cumQty == o.origQty {
		o.status = StatusFilled
	}
	if o.side == Buy {
		e.core.pos += delta
		if !alreadyCanceled {
			e.core.openBuy -= delta
		}
	} else {
		e.core.pos -= delta
		if !alreadyCanceled {
			e.core.openSell -= delta
		}
	}
	return true
}
