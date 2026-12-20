// Package risk implements a single-instrument pre-trade position-limit gate.
//
// A gate enforces worst-case long and short position bounds across an order's
// asynchronous lifecycle (Submit, RequestCancel, OnFill, OnCancelAck, OnReject)
// under concurrent callers and duplicating or reordered exchange reports:
//
//	WorstLong  = Pos + OpenBuy  <= MaxLong
//	WorstShort = Pos - OpenSell >= -MaxShort
//
// Accepted orders remain recorded for the session epoch to enforce ClOrdID
// uniqueness and idempotency of late or duplicate execution reports; rejected
// Submit attempts consume zero order-table slots. Price collars, notional/margin
// checks, order amend/replace, multi-instrument netting, and crash recovery are
// outside the scope of this component.
//
// Four concurrency designs implement the same Engine interface:
//   - Mutex:         sync.Mutex protecting full int64 limits and dynamic order table
//   - PackedCAS:     lock-free bit-packed uint64 exposure + bounded lock-free order table
//   - ChannelWriter: single-owner goroutine over an unbuffered Go channel
//   - BatchedWriter: single-owner goroutine over a lock-free Vyukov MPSC ring buffer
//
// Separate negative-control implementations in bugs.go intentionally omit one
// safety rule each; all pass `go test -race` while breaching exposure limits.
package risk

import (
	"math"
	"sync"
)

// Side is the direction of an order.
type Side uint8

const (
	Buy Side = iota + 1
	Sell
)

func (s Side) String() string {
	switch s {
	case Buy:
		return "BUY"
	case Sell:
		return "SELL"
	default:
		return "UNKNOWN"
	}
}

// OrderStatus tracks the lifecycle state of an accepted order.
type OrderStatus uint8

const (
	StatusUnknown OrderStatus = iota
	StatusOpen
	StatusCancelPending
	StatusFilled
	StatusCanceled
	StatusRejected
)

func (s OrderStatus) String() string {
	switch s {
	case StatusOpen:
		return "OPEN"
	case StatusCancelPending:
		return "CANCEL_PENDING"
	case StatusFilled:
		return "FILLED"
	case StatusCanceled:
		return "CANCELED"
	case StatusRejected:
		return "REJECTED"
	default:
		return "UNKNOWN"
	}
}

// Engine kind identifiers.
const (
	Mutex         = "mutex"
	PackedCAS     = "packed-cas"
	ChannelWriter = "channel-writer"
	BatchedWriter = "batched-writer"
)

// SafeKinds lists all verified Engine implementations.
var SafeKinds = []string{Mutex, PackedCAS, ChannelWriter, BatchedWriter}

// Config configures immutable position limits and capacity hints for an Engine.
type Config struct {
	InitPos   int64 // initial filled position, required: -MaxShort <= InitPos <= MaxLong
	MaxLong   int64 // maximum long position, required: >= 0
	MaxShort  int64 // maximum short magnitude, required: >= 0
	MaxOrders int   // expected unique order IDs (pre-sizes order table; default 65536)
}

// Snapshot reports a consistent point-in-time account exposure view.
type Snapshot struct {
	Pos        int64
	OpenBuy    int64
	OpenSell   int64
	WorstLong  int64 // Pos + OpenBuy
	WorstShort int64 // Pos - OpenSell
}

// OrderSnapshot reports the recorded state of a single accepted order.
type OrderSnapshot struct {
	ID        uint64
	Side      Side
	OrigQty   int64
	FilledQty int64
	Remaining int64
	Status    OrderStatus
}

// BatchOpKind selects an order lifecycle action inside ApplyBatch.
type BatchOpKind uint8

const (
	BatchSubmit BatchOpKind = iota + 1
	BatchRequestCancel
	BatchOnFill
	BatchOnCancelAck
	BatchOnReject
)

// BatchOp describes one command in a gateway frame submitted via ApplyBatch.
type BatchOp struct {
	Kind    BatchOpKind
	OrderID uint64
	Side    Side
	Qty     int64 // qty for Submit, cumQty for OnFill, finalCumQty for OnCancelAck
}

// Engine is safe for concurrent use by multiple client and drop-copy goroutines.
// Call Close once after all callers have finished.
type Engine interface {
	Submit(orderID uint64, side Side, qty int64) bool
	RequestCancel(orderID uint64) bool
	OnFill(orderID uint64, cumQty int64) bool
	OnCancelAck(orderID uint64, finalCumQty int64) bool
	OnReject(orderID uint64) bool
	// ApplyBatch executes a slice of operations in order, writing each boolean
	// outcome into results (len(results) must be >= len(ops)).
	ApplyBatch(ops []BatchOp, results []bool)
	Snapshot() Snapshot
	Order(orderID uint64) (OrderSnapshot, bool)
	Close()
}

// validateConfig checks Config preconditions and panics on invalid settings.
func validateConfig(cfg Config) {
	if cfg.MaxLong < 0 || cfg.MaxShort < 0 {
		panic("risk: require MaxLong >= 0 and MaxShort >= 0")
	}
	if cfg.InitPos > cfg.MaxLong || cfg.InitPos < -cfg.MaxShort {
		panic("risk: require -MaxShort <= InitPos <= MaxLong")
	}
	if cfg.MaxOrders < 0 {
		panic("risk: require MaxOrders >= 0")
	}
}

// New constructs a verified Engine of the requested kind.
func New(kind string, cfg Config) Engine {
	validateConfig(cfg)
	switch kind {
	case Mutex:
		return newMutexEngine(cfg)
	case PackedCAS:
		return newPackedCASEngine(cfg)
	case ChannelWriter:
		return newChannelWriter(cfg)
	case BatchedWriter:
		return newBatchedWriter(cfg)
	default:
		panic("risk: unknown engine kind: " + kind)
	}
}

// orderEntry is a flat open-addressed order slot used by riskCore.
// Sharing the same flat table design across Mutex, ChannelWriter, and BatchedWriter
// ensures benchmarks compare synchronization architectures rather than Go map hashing.
type orderEntry struct {
	id        uint64
	origQty   int64
	filledQty int64
	side      Side
	status    OrderStatus
}

const fibMul64 uint64 = 11400714819323198485

func nextPow2(n int) int {
	p := 16
	for p < n {
		p <<= 1
	}
	return p
}

func hashSlot(id uint64, mask uint64) uint64 {
	return ((id * fibMul64) >> 32) & mask
}

// riskCore implements the sequential pre-trade risk state machine.
// Callers must serialize access via a mutex or single-writer goroutine.
type riskCore struct {
	maxLong  int64
	maxShort int64
	pos      int64
	openBuy  int64
	openSell int64

	slots []orderEntry
	mask  uint64
	count int
	grow  int
}

func newRiskCore(cfg Config) riskCore {
	want := cfg.MaxOrders
	if want == 0 {
		want = 64
	}
	capSlots := nextPow2(want * 2)
	return riskCore{
		maxLong:  cfg.MaxLong,
		maxShort: cfg.MaxShort,
		pos:      cfg.InitPos,
		slots:    make([]orderEntry, capSlots),
		mask:     uint64(capSlots - 1),
		grow:     capSlots * 6 / 10,
	}
}

func (c *riskCore) growTable() {
	old := c.slots
	newCap := len(old) * 2
	c.slots = make([]orderEntry, newCap)
	c.mask = uint64(newCap - 1)
	c.grow = newCap * 6 / 10
	for i := range old {
		e := old[i]
		if e.id == 0 {
			continue
		}
		idx := hashSlot(e.id, c.mask)
		for c.slots[idx].id != 0 {
			idx = (idx + 1) & c.mask
		}
		c.slots[idx] = e
	}
}

func (c *riskCore) lookup(orderID uint64) *orderEntry {
	if orderID == 0 {
		return nil
	}
	idx := hashSlot(orderID, c.mask)
	for {
		e := &c.slots[idx]
		if e.id == orderID {
			return e
		}
		if e.id == 0 {
			return nil
		}
		idx = (idx + 1) & c.mask
	}
}

func (c *riskCore) fitsBuy(qty int64) bool {
	// Exact unsigned headroom works across the entire int64 range without overflow.
	maxLongMinusPos := uint64(c.maxLong) - uint64(c.pos)
	headroom := maxLongMinusPos - uint64(c.openBuy)
	return uint64(qty) <= headroom && uint64(qty) <= uint64(math.MaxInt64)-uint64(c.openBuy)
}

func (c *riskCore) fitsSell(qty int64) bool {
	// Two's complement unsigned addition yields exact distance pos - (-MaxShort).
	posPlusMaxShort := uint64(c.pos) + uint64(c.maxShort)
	headroom := posPlusMaxShort - uint64(c.openSell)
	return uint64(qty) <= headroom && uint64(qty) <= uint64(math.MaxInt64)-uint64(c.openSell)
}

func (c *riskCore) submit(orderID uint64, side Side, qty int64) bool {
	if orderID == 0 || qty <= 0 || (side != Buy && side != Sell) {
		return false
	}
	if c.count >= c.grow {
		c.growTable()
	}
	idx := hashSlot(orderID, c.mask)
	for {
		e := &c.slots[idx]
		if e.id == orderID {
			return false // duplicate order ID
		}
		if e.id == 0 {
			if side == Buy {
				if !c.fitsBuy(qty) {
					return false
				}
				c.openBuy += qty
			} else {
				if !c.fitsSell(qty) {
					return false
				}
				c.openSell += qty
			}
			*e = orderEntry{
				id:      orderID,
				origQty: qty,
				side:    side,
				status:  StatusOpen,
			}
			c.count++
			return true
		}
		idx = (idx + 1) & c.mask
	}
}

func (c *riskCore) requestCancel(orderID uint64) bool {
	e := c.lookup(orderID)
	if e == nil {
		return false
	}
	switch e.status {
	case StatusOpen:
		// Intentionally do NOT release open exposure until CancelAck arrives.
		e.status = StatusCancelPending
		return true
	case StatusCancelPending:
		return true
	default:
		return false
	}
}

func (c *riskCore) onFill(orderID uint64, cumQty int64) bool {
	e := c.lookup(orderID)
	if e == nil || cumQty <= 0 || cumQty > e.origQty {
		return false
	}
	if e.status == StatusRejected {
		return false
	}
	if cumQty <= e.filledQty {
		// Duplicate or stale out-of-order fill report: safe idempotent no-op.
		return true
	}
	if e.status == StatusCanceled {
		// Exchange cannot report fills exceeding authoritative CancelAck finalCumQty.
		return false
	}
	delta := cumQty - e.filledQty
	e.filledQty = cumQty
	if cumQty == e.origQty {
		e.status = StatusFilled
	}
	if e.side == Buy {
		c.pos += delta
		c.openBuy -= delta
	} else {
		c.pos -= delta
		c.openSell -= delta
	}
	return true
}

func (c *riskCore) onCancelAck(orderID uint64, finalCumQty int64) bool {
	e := c.lookup(orderID)
	if e == nil || finalCumQty < 0 || finalCumQty >= e.origQty {
		return false
	}
	if e.status == StatusCanceled {
		return finalCumQty == e.filledQty
	}
	if e.status != StatusOpen && e.status != StatusCancelPending {
		return false
	}
	if finalCumQty < e.filledQty {
		return false
	}
	fillDelta := finalCumQty - e.filledQty
	releaseTotal := e.origQty - e.filledQty // fillDelta + canceled remainder
	e.filledQty = finalCumQty
	e.status = StatusCanceled
	if e.side == Buy {
		c.pos += fillDelta
		c.openBuy -= releaseTotal
	} else {
		c.pos -= fillDelta
		c.openSell -= releaseTotal
	}
	return true
}

func (c *riskCore) onReject(orderID uint64) bool {
	e := c.lookup(orderID)
	if e == nil {
		return false
	}
	if e.status == StatusRejected {
		return true
	}
	if (e.status != StatusOpen && e.status != StatusCancelPending) || e.filledQty != 0 {
		return false
	}
	e.status = StatusRejected
	if e.side == Buy {
		c.openBuy -= e.origQty
	} else {
		c.openSell -= e.origQty
	}
	return true
}

func (c *riskCore) applyBatchOp(op BatchOp) bool {
	switch op.Kind {
	case BatchSubmit:
		return c.submit(op.OrderID, op.Side, op.Qty)
	case BatchRequestCancel:
		return c.requestCancel(op.OrderID)
	case BatchOnFill:
		return c.onFill(op.OrderID, op.Qty)
	case BatchOnCancelAck:
		return c.onCancelAck(op.OrderID, op.Qty)
	case BatchOnReject:
		return c.onReject(op.OrderID)
	default:
		return false
	}
}

func (c *riskCore) applyBatch(ops []BatchOp, results []bool) {
	for i := range ops {
		results[i] = c.applyBatchOp(ops[i])
	}
}

func (c *riskCore) snapshot() Snapshot {
	return Snapshot{
		Pos:        c.pos,
		OpenBuy:    c.openBuy,
		OpenSell:   c.openSell,
		WorstLong:  c.pos + c.openBuy,
		WorstShort: c.pos - c.openSell,
	}
}

func (c *riskCore) order(orderID uint64) (OrderSnapshot, bool) {
	e := c.lookup(orderID)
	if e == nil {
		return OrderSnapshot{}, false
	}
	rem := int64(0)
	if e.status == StatusOpen || e.status == StatusCancelPending {
		rem = e.origQty - e.filledQty
	}
	return OrderSnapshot{
		ID:        e.id,
		Side:      e.side,
		OrigQty:   e.origQty,
		FilledQty: e.filledQty,
		Remaining: rem,
		Status:    e.status,
	}, true
}

// mutexEngine serializes riskCore behind a single sync.Mutex.
type mutexEngine struct {
	mu   sync.Mutex
	core riskCore
}

func newMutexEngine(cfg Config) *mutexEngine {
	return &mutexEngine{core: newRiskCore(cfg)}
}

func (e *mutexEngine) Submit(orderID uint64, side Side, qty int64) bool {
	e.mu.Lock()
	ok := e.core.submit(orderID, side, qty)
	e.mu.Unlock()
	return ok
}

func (e *mutexEngine) RequestCancel(orderID uint64) bool {
	e.mu.Lock()
	ok := e.core.requestCancel(orderID)
	e.mu.Unlock()
	return ok
}

func (e *mutexEngine) OnFill(orderID uint64, cumQty int64) bool {
	e.mu.Lock()
	ok := e.core.onFill(orderID, cumQty)
	e.mu.Unlock()
	return ok
}

func (e *mutexEngine) OnCancelAck(orderID uint64, finalCumQty int64) bool {
	e.mu.Lock()
	ok := e.core.onCancelAck(orderID, finalCumQty)
	e.mu.Unlock()
	return ok
}

func (e *mutexEngine) OnReject(orderID uint64) bool {
	e.mu.Lock()
	ok := e.core.onReject(orderID)
	e.mu.Unlock()
	return ok
}

func (e *mutexEngine) ApplyBatch(ops []BatchOp, results []bool) {
	e.mu.Lock()
	e.core.applyBatch(ops, results)
	e.mu.Unlock()
}

func (e *mutexEngine) Snapshot() Snapshot {
	e.mu.Lock()
	s := e.core.snapshot()
	e.mu.Unlock()
	return s
}

func (e *mutexEngine) Order(orderID uint64) (OrderSnapshot, bool) {
	e.mu.Lock()
	o, ok := e.core.order(orderID)
	e.mu.Unlock()
	return o, ok
}

func (*mutexEngine) Close() {}
