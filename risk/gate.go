// Package risk is a teaching model of one buy-side reservation epoch.
// Position and limit are immutable. There are no fills, sells, releases or retries
// by order ID. Never use the deliberately broken Naive gate to control real orders.
package risk

import (
	"sync"
	"sync/atomic"
)

// Gate is shared by concurrent clients. Close once, after all calls have returned.
// A successful reservation consumes q of the original (limit - position) budget.
// Reserved reports the committed total, not the current filled position.
type Gate interface {
	TryReserve(q int64) bool
	Reserved() int64
	Close()
}

const (
	Naive  = "naive"
	Mutex  = "mutex"
	CAS    = "cas"
	Writer = "writer"
)

// New panics on invalid configuration. This small model uses nonnegative int64 lots.
func New(kind string, position, limit int64) Gate {
	if position < 0 || limit < position {
		panic("require 0 <= position <= limit")
	}
	capacity := limit - position
	switch kind {
	case Naive:
		return &naiveGate{capacity: capacity}
	case Mutex:
		return &mutexGate{capacity: capacity}
	case CAS:
		return &casGate{capacity: capacity}
	case Writer:
		return newWriter(capacity)
	default:
		panic("unknown gate: " + kind)
	}
}

type naiveGate struct {
	capacity   int64
	reserved   atomic.Int64
	afterCheck func() // optional scheduling hook for the witness only
}

// Intentionally broken. The check and the update can observe different totals.
func (g *naiveGate) TryReserve(q int64) bool {
	if q <= 0 || q > g.capacity-g.reserved.Load() {
		return false
	}
	if g.afterCheck != nil {
		g.afterCheck()
	}
	g.reserved.Add(q)
	return true
}
func (g *naiveGate) Reserved() int64 { return g.reserved.Load() }
func (*naiveGate) Close()            {}

type mutexGate struct {
	mu                 sync.Mutex
	capacity, reserved int64
}

func (g *mutexGate) TryReserve(q int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if q <= 0 || q > g.capacity-g.reserved {
		return false
	}
	g.reserved += q
	return true
}
func (g *mutexGate) Reserved() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reserved
}
func (*mutexGate) Close() {}

type casGate struct {
	capacity int64
	reserved atomic.Int64
}

func (g *casGate) TryReserve(q int64) bool {
	if q <= 0 {
		return false
	}
	for {
		old := g.reserved.Load()
		// Check before adding. old+q fits in int64 whenever this passes.
		if q > g.capacity-old {
			return false
		}
		if g.reserved.CompareAndSwap(old, old+q) {
			return true
		}
		// A successful competitor invalidated our snapshot. Re-read and recheck.
	}
}
func (g *casGate) Reserved() int64 { return g.reserved.Load() }
func (*casGate) Close()            {}

type request struct {
	q     int64
	reply chan int64 // accepted quantity (0 on refusal) or total for a query
}
type writerGate struct {
	inbox   chan request
	done    chan struct{}
	replies sync.Pool
}

func newWriter(capacity int64) *writerGate {
	g := &writerGate{inbox: make(chan request), done: make(chan struct{})}
	g.replies.New = func() any { return make(chan int64, 1) }
	go func() {
		defer close(g.done)
		var total int64
		for r := range g.inbox {
			switch {
			case r.q == 0: // internal read, not a reservation
				r.reply <- total
			case r.q <= capacity-total:
				total += r.q
				r.reply <- r.q
			default:
				r.reply <- 0
			}
		}
	}()
	return g
}
func (g *writerGate) call(q int64) int64 {
	ch := g.replies.Get().(chan int64)
	g.inbox <- request{q: q, reply: ch}
	answer := <-ch
	g.replies.Put(ch) // no outstanding sends on this per-call channel
	return answer
}
func (g *writerGate) TryReserve(q int64) bool { return q > 0 && g.call(q) > 0 }
func (g *writerGate) Reserved() int64         { return g.call(0) }
func (g *writerGate) Close()                  { close(g.inbox); <-g.done }
