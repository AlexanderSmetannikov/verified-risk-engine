package risk

import (
	"runtime"
	"sync"
	"sync/atomic"
)

type opKind uint8

const (
	opSubmit opKind = iota + 1
	opRequestCancel
	opOnFill
	opOnCancelAck
	opOnReject
	opBatch
	opSnapshot
	opOrder
)

type cmd struct {
	op       opKind
	orderID  uint64
	side     Side
	qty      int64
	batchOps []BatchOp
	batchOut []bool
}

type reply struct {
	ok    bool
	snap  Snapshot
	order OrderSnapshot
}

func applyCmd(core *riskCore, c cmd) reply {
	switch c.op {
	case opSubmit:
		return reply{ok: core.submit(c.orderID, c.side, c.qty)}
	case opRequestCancel:
		return reply{ok: core.requestCancel(c.orderID)}
	case opOnFill:
		return reply{ok: core.onFill(c.orderID, c.qty)}
	case opOnCancelAck:
		return reply{ok: core.onCancelAck(c.orderID, c.qty)}
	case opOnReject:
		return reply{ok: core.onReject(c.orderID)}
	case opBatch:
		core.applyBatch(c.batchOps, c.batchOut)
		return reply{ok: true}
	case opSnapshot:
		return reply{snap: core.snapshot()}
	case opOrder:
		o, ok := core.order(c.orderID)
		return reply{ok: ok, order: o}
	default:
		return reply{}
	}
}

// ---------------------------------------------------------------------------
// 1. ChannelWriter: idiomatic unbuffered Go channel single-owner baseline.
// ---------------------------------------------------------------------------

type chanRequest struct {
	cmd   cmd
	reply chan reply
}

type channelWriterEngine struct {
	inbox   chan chanRequest
	done    chan struct{}
	replies sync.Pool
}

func newChannelWriter(cfg Config) *channelWriterEngine {
	core := newRiskCore(cfg)
	e := &channelWriterEngine{
		inbox: make(chan chanRequest),
		done:  make(chan struct{}),
	}
	e.replies.New = func() any { return make(chan reply, 1) }
	go func() {
		defer close(e.done)
		for req := range e.inbox {
			req.reply <- applyCmd(&core, req.cmd)
		}
	}()
	return e
}

func (e *channelWriterEngine) call(c cmd) reply {
	ch := e.replies.Get().(chan reply)
	e.inbox <- chanRequest{cmd: c, reply: ch}
	res := <-ch
	e.replies.Put(ch)
	return res
}

func (e *channelWriterEngine) Submit(orderID uint64, side Side, qty int64) bool {
	return e.call(cmd{op: opSubmit, orderID: orderID, side: side, qty: qty}).ok
}
func (e *channelWriterEngine) RequestCancel(orderID uint64) bool {
	return e.call(cmd{op: opRequestCancel, orderID: orderID}).ok
}
func (e *channelWriterEngine) OnFill(orderID uint64, cumQty int64) bool {
	return e.call(cmd{op: opOnFill, orderID: orderID, qty: cumQty}).ok
}
func (e *channelWriterEngine) OnCancelAck(orderID uint64, finalCumQty int64) bool {
	return e.call(cmd{op: opOnCancelAck, orderID: orderID, qty: finalCumQty}).ok
}
func (e *channelWriterEngine) OnReject(orderID uint64) bool {
	return e.call(cmd{op: opOnReject, orderID: orderID}).ok
}
func (e *channelWriterEngine) ApplyBatch(ops []BatchOp, results []bool) {
	// Unbatched single-writer baseline: each operation performs its own unbuffered channel round-trip.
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
func (e *channelWriterEngine) Snapshot() Snapshot {
	return e.call(cmd{op: opSnapshot}).snap
}
func (e *channelWriterEngine) Order(orderID uint64) (OrderSnapshot, bool) {
	r := e.call(cmd{op: opOrder, orderID: orderID})
	return r.order, r.ok
}
func (e *channelWriterEngine) Close() {
	close(e.inbox)
	<-e.done
}

// ---------------------------------------------------------------------------
// 2. BatchedWriter: lock-free Vyukov MPSC ring buffer + batched single owner.
// ---------------------------------------------------------------------------

const (
	ringSize  = 1024 // power of 2; fits comfortably in L1/L2 cache
	ringMask  = ringSize - 1
	batchMax  = 64
	waitSpins = 16
	idleSpins = 16
)

// waiterState coordinates zero-alloc hybrid spin-then-park completion handoff.
const (
	waitPending uint32 = 0
	waitParked  uint32 = 1
	waitDone    uint32 = 2
)

type batchWaiter struct {
	state atomic.Uint32
	_     [124]byte // keep waiter state off the reply payload cache line (128B on arm64)
	res   reply
	ch    chan struct{}
}

type ringSlot struct {
	seq    atomic.Uint64
	cmd    cmd
	waiter *batchWaiter
	_      [32]byte // pad slot to 128 bytes (exact arm64 cache line / two x86-64 lines)
}

type batchedWriterEngine struct {
	tail     atomic.Uint64
	_        [120]byte // 128-byte cache-line isolation between producers and consumer
	head     uint64    // owned exclusively by the single consumer goroutine
	_        [120]byte
	sleeping atomic.Uint32
	closed   atomic.Uint32
	_        [120]byte

	ring    [ringSize]ringSlot
	wake    chan struct{}
	done    chan struct{}
	waiters sync.Pool
}

func newBatchedWriter(cfg Config) *batchedWriterEngine {
	core := newRiskCore(cfg)
	e := &batchedWriterEngine{
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}
	for i := range ringSize {
		e.ring[i].seq.Store(uint64(i))
	}
	e.waiters.New = func() any {
		return &batchWaiter{ch: make(chan struct{}, 1)}
	}
	go e.run(&core)
	return e
}

func (e *batchedWriterEngine) run(core *riskCore) {
	defer close(e.done)
	idle := 0
	for {
		processed := 0
		for processed < batchMax {
			slot := &e.ring[e.head&ringMask]
			if slot.seq.Load() != e.head+1 {
				break
			}
			c := slot.cmd
			w := slot.waiter
			slot.waiter = nil
			// Release slot for the next lap of producers before replying.
			slot.seq.Store(e.head + ringSize)
			e.head++

			w.res = applyCmd(core, c)
			if w.state.Swap(waitDone) == waitParked {
				w.ch <- struct{}{}
			}
			processed++
		}
		if processed > 0 {
			idle = 0
			continue
		}
		if e.closed.Load() != 0 {
			// Re-check once after seeing closed so no already-enqueued command is lost.
			if e.ring[e.head&ringMask].seq.Load() == e.head+1 {
				continue
			}
			return
		}
		idle++
		if idle < idleSpins {
			continue
		}
		if idle < idleSpins+8 {
			runtime.Gosched()
			continue
		}
		// Park safely using store-then-load check under Go's sequential atomic order.
		e.sleeping.Store(1)
		if e.ring[e.head&ringMask].seq.Load() == e.head+1 || e.closed.Load() != 0 {
			e.sleeping.Store(0)
			idle = 0
			continue
		}
		<-e.wake
		e.sleeping.Store(0)
		idle = 0
	}
}

func (e *batchedWriterEngine) enqueue(c cmd, w *batchWaiter) {
	pos := e.tail.Add(1) - 1
	slot := &e.ring[pos&ringMask]
	spins := 0
	for slot.seq.Load() != pos {
		spins++
		if spins&31 == 0 {
			runtime.Gosched()
		}
	}
	slot.cmd = c
	slot.waiter = w
	slot.seq.Store(pos + 1)

	if e.sleeping.Load() != 0 {
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
}

func (e *batchedWriterEngine) call(c cmd) reply {
	w := e.waiters.Get().(*batchWaiter)
	w.state.Store(waitPending)
	e.enqueue(c, w)

	// Fast spin covers sub-microsecond uncontended/batched turnaround without parking.
	for range waitSpins {
		if w.state.Load() == waitDone {
			res := w.res
			e.waiters.Put(w)
			return res
		}
	}
	if w.state.CompareAndSwap(waitPending, waitParked) {
		<-w.ch
	}
	res := w.res
	e.waiters.Put(w)
	return res
}

func (e *batchedWriterEngine) Submit(orderID uint64, side Side, qty int64) bool {
	return e.call(cmd{op: opSubmit, orderID: orderID, side: side, qty: qty}).ok
}
func (e *batchedWriterEngine) RequestCancel(orderID uint64) bool {
	return e.call(cmd{op: opRequestCancel, orderID: orderID}).ok
}
func (e *batchedWriterEngine) OnFill(orderID uint64, cumQty int64) bool {
	return e.call(cmd{op: opOnFill, orderID: orderID, qty: cumQty}).ok
}
func (e *batchedWriterEngine) OnCancelAck(orderID uint64, finalCumQty int64) bool {
	return e.call(cmd{op: opOnCancelAck, orderID: orderID, qty: finalCumQty}).ok
}
func (e *batchedWriterEngine) OnReject(orderID uint64) bool {
	return e.call(cmd{op: opOnReject, orderID: orderID}).ok
}
func (e *batchedWriterEngine) ApplyBatch(ops []BatchOp, results []bool) {
	if len(ops) == 0 {
		return
	}
	e.call(cmd{op: opBatch, batchOps: ops, batchOut: results})
}
func (e *batchedWriterEngine) Snapshot() Snapshot {
	return e.call(cmd{op: opSnapshot}).snap
}
func (e *batchedWriterEngine) Order(orderID uint64) (OrderSnapshot, bool) {
	r := e.call(cmd{op: opOrder, orderID: orderID})
	return r.order, r.ok
}
func (e *batchedWriterEngine) Close() {
	e.closed.Store(1)
	select {
	case e.wake <- struct{}{}:
	default:
	}
	<-e.done
}
