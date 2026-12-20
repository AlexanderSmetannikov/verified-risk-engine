package risk

import "sync/atomic"

// Bit-packed layout for lock-free multi-field exposure transitions:
//
//	exposure word (64 bits):
//	  bits  0..20 (21 bits unsigned): openBuy  in [0, 2_097_151]
//	  bits 21..41 (21 bits unsigned): openSell in [0, 2_097_151]
//	  bits 42..63 (22 bits biased):   pos + posBias, pos in [-2_097_152, +2_097_151]
//
// Because openBuy <= MaxLong - pos <= MaxLong + MaxShort (and symmetrically for
// openSell), enforcing MaxLong + MaxShort <= MaxPackedLimit guarantees that no
// legal risk state can ever overflow any bit field.
//
//	per-order state word (64 bits):
//	  bits  0..20 (21 bits): origQty
//	  bits 21..41 (21 bits): filledQty
//	  bits 42..44 ( 3 bits): internal status
//	  bits 45..46 ( 2 bits): side (Buy=1, Sell=2)
const (
	packedBits     = 21
	packedMask     = (uint64(1) << packedBits) - 1 // 2_097_151
	posBias        = int64(1) << packedBits        // 2_097_152
	MaxPackedLimit = int64(packedMask)             // max MaxLong + MaxShort
)

// Internal per-order status encodings in the packed order word.
const (
	psInstalling    uint64 = 0 // slot ID claimed after exposure reservation; state word being written
	psOpen          uint64 = 1
	psCancelPending uint64 = 2
	psFilled        uint64 = 3
	psCanceled      uint64 = 4
	psRejected      uint64 = 5
)

func packExposure(pos, openBuy, openSell int64) uint64 {
	return (uint64(pos+posBias) << 42) | (uint64(openSell) << 21) | uint64(openBuy)
}

func unpackExposure(w uint64) (pos, openBuy, openSell int64) {
	openBuy = int64(w & packedMask)
	openSell = int64((w >> 21) & packedMask)
	pos = int64(w>>42) - posBias
	return
}

func packOrder(side Side, status uint64, origQty, filledQty int64) uint64 {
	return (uint64(side) << 45) | (status << 42) | (uint64(filledQty) << 21) | uint64(origQty)
}

func unpackOrder(w uint64) (side Side, status uint64, origQty, filledQty int64) {
	origQty = int64(w & packedMask)
	filledQty = int64((w >> 21) & packedMask)
	status = (w >> 42) & 0x7
	side = Side((w >> 45) & 0x3)
	return
}

func toPublicStatus(st uint64) OrderStatus {
	switch st {
	case psOpen:
		return StatusOpen
	case psCancelPending:
		return StatusCancelPending
	case psFilled:
		return StatusFilled
	case psCanceled:
		return StatusCanceled
	case psRejected:
		return StatusRejected
	default:
		return StatusUnknown
	}
}

type packedOrderSlot struct {
	id    atomic.Uint64
	state atomic.Uint64
}

// packedCASEngine updates (pos, openBuy, openSell) in one hardware CAS instruction
// and serializes each accepted order's lifecycle via a second packed atomic word.
//
// Rejected Submit calls never allocate or dirty slots in the order table, so a
// rejection storm of unique order IDs cannot exhaust table capacity or degrade
// probing. Accepted orders remain recorded for the lifetime of the session to
// preserve ClOrdID uniqueness and late/duplicate ExecutionReport idempotency.
type packedCASEngine struct {
	maxLong   int64
	maxShort  int64
	maxOrders int64
	_         [104]byte // isolate read-only config from hot atomic cache lines (128B on arm64)
	exposure  atomic.Uint64
	_         [120]byte
	usedSlots atomic.Int64
	_         [120]byte
	slots     []packedOrderSlot
	mask      uint64
}

func newPackedCASEngine(cfg Config) *packedCASEngine {
	if uint64(cfg.MaxLong)+uint64(cfg.MaxShort) > uint64(MaxPackedLimit) {
		panic("risk: packed-cas requires MaxLong + MaxShort <= MaxPackedLimit (2097151)")
	}
	want := cfg.MaxOrders
	if want == 0 {
		want = 65536
	}
	capSlots := nextPow2(want * 2)
	e := &packedCASEngine{
		maxLong:   cfg.MaxLong,
		maxShort:  cfg.MaxShort,
		maxOrders: int64(capSlots / 2), // cap load factor at 50% for O(1) linear probing
		slots:     make([]packedOrderSlot, capSlots),
		mask:      uint64(capSlots - 1),
	}
	e.exposure.Store(packExposure(cfg.InitPos, 0, 0))
	return e
}

func (e *packedCASEngine) lookupSlot(orderID uint64) *packedOrderSlot {
	if orderID == 0 {
		return nil
	}
	idx := hashSlot(orderID, e.mask)
	for range len(e.slots) {
		s := &e.slots[idx]
		id := s.id.Load()
		if id == orderID {
			return s
		}
		if id == 0 {
			return nil
		}
		idx = (idx + 1) & e.mask
	}
	return nil
}

func (e *packedCASEngine) fits(side Side, qty, pos, openBuy, openSell int64) bool {
	if side == Buy {
		return qty <= (e.maxLong-pos)-openBuy
	}
	return qty <= (pos+e.maxShort)-openSell
}

func (e *packedCASEngine) reserveTableTicket() bool {
	for {
		u := e.usedSlots.Load()
		if u >= e.maxOrders {
			return false
		}
		if e.usedSlots.CompareAndSwap(u, u+1) {
			return true
		}
	}
}

// installAcceptedSlot inserts an order whose exposure has already been reserved.
// Returns false only if a concurrent caller raced the exact same duplicate orderID.
func (e *packedCASEngine) installAcceptedSlot(orderID uint64, side Side, qty int64) bool {
	openState := packOrder(side, psOpen, qty, 0)
	idx := hashSlot(orderID, e.mask)
	for range len(e.slots) {
		s := &e.slots[idx]
		id := s.id.Load()
		if id == orderID {
			return false
		}
		if id == 0 {
			if s.id.CompareAndSwap(0, orderID) {
				s.state.Store(openState)
				return true
			}
			if s.id.Load() == orderID {
				return false
			}
		}
		idx = (idx + 1) & e.mask
	}
	return false
}

func (e *packedCASEngine) Submit(orderID uint64, side Side, qty int64) bool {
	if orderID == 0 || qty <= 0 || qty > MaxPackedLimit || (side != Buy && side != Sell) {
		return false
	}
	// 1. Read-only fast path: reject sequential duplicate IDs or insufficient headroom
	// without writing to memory or invalidating shared cache lines.
	pos0, ob0, os0 := unpackExposure(e.exposure.Load())
	if !e.fits(side, qty, pos0, ob0, os0) {
		return false
	}
	if e.lookupSlot(orderID) != nil {
		return false
	}

	// 2. Reserve capacity in the fixed-size open-addressing table (load factor <= 50%).
	if !e.reserveTableTicket() {
		return false
	}

	// 3. Atomically re-check worst-case headroom and commit reservation on packed exposure.
	for {
		oldWord := e.exposure.Load()
		pos, openBuy, openSell := unpackExposure(oldWord)
		if !e.fits(side, qty, pos, openBuy, openSell) {
			e.usedSlots.Add(-1)
			return false
		}
		var newWord uint64
		if side == Buy {
			newWord = packExposure(pos, openBuy+qty, openSell)
		} else {
			newWord = packExposure(pos, openBuy, openSell+qty)
		}
		if e.exposure.CompareAndSwap(oldWord, newWord) {
			break
		}
	}

	// 4. Publish accepted order slot. Roll back only if a concurrent Submit raced the same orderID.
	if !e.installAcceptedSlot(orderID, side, qty) {
		e.applyExposureDelta(side, 0, qty)
		e.usedSlots.Add(-1)
		return false
	}
	return true
}

func (e *packedCASEngine) RequestCancel(orderID uint64) bool {
	slot := e.lookupSlot(orderID)
	if slot == nil {
		return false
	}
	for {
		oldWord := slot.state.Load()
		side, status, origQty, filledQty := unpackOrder(oldWord)
		switch status {
		case psOpen:
			newWord := packOrder(side, psCancelPending, origQty, filledQty)
			if slot.state.CompareAndSwap(oldWord, newWord) {
				return true
			}
		case psCancelPending:
			return true
		default:
			return false
		}
	}
}

// applyExposureDelta atomically updates (pos, openBuy, openSell) for a settled
// fill and/or cancel/reject release that was already claimed on the order slot.
//
// Because Buy fills add (+d, -d, 0) and Sell fills add (-d, 0, -d), and cancels
// only subtract from openBuy/openSell, every committed delta preserves worst-case
// bounds and non-negativity regardless of interleaving order with other CASes.
func (e *packedCASEngine) applyExposureDelta(side Side, fillDelta, releaseTotal int64) {
	if fillDelta == 0 && releaseTotal == 0 {
		return
	}
	for {
		oldWord := e.exposure.Load()
		pos, openBuy, openSell := unpackExposure(oldWord)
		if side == Buy {
			pos += fillDelta
			openBuy -= releaseTotal
		} else {
			pos -= fillDelta
			openSell -= releaseTotal
		}
		newWord := packExposure(pos, openBuy, openSell)
		if e.exposure.CompareAndSwap(oldWord, newWord) {
			return
		}
	}
}

func (e *packedCASEngine) OnFill(orderID uint64, cumQty int64) bool {
	if cumQty <= 0 {
		return false
	}
	slot := e.lookupSlot(orderID)
	if slot == nil {
		return false
	}
	for {
		oldWord := slot.state.Load()
		side, status, origQty, filledQty := unpackOrder(oldWord)
		if status == psInstalling || status == psRejected {
			return false
		}
		if cumQty > origQty {
			return false
		}
		if cumQty <= filledQty {
			return true // idempotent duplicate or stale fill
		}
		if status == psCanceled {
			return false
		}
		newStatus := status
		if cumQty == origQty {
			newStatus = psFilled
		}
		newWord := packOrder(side, newStatus, origQty, cumQty)
		if slot.state.CompareAndSwap(oldWord, newWord) {
			delta := cumQty - filledQty
			e.applyExposureDelta(side, delta, delta)
			return true
		}
	}
}

func (e *packedCASEngine) OnCancelAck(orderID uint64, finalCumQty int64) bool {
	if finalCumQty < 0 {
		return false
	}
	slot := e.lookupSlot(orderID)
	if slot == nil {
		return false
	}
	for {
		oldWord := slot.state.Load()
		side, status, origQty, filledQty := unpackOrder(oldWord)
		if status == psInstalling {
			return false
		}
		if finalCumQty >= origQty {
			return false
		}
		if status == psCanceled {
			return finalCumQty == filledQty
		}
		if status != psOpen && status != psCancelPending {
			return false
		}
		if finalCumQty < filledQty {
			return false
		}
		newWord := packOrder(side, psCanceled, origQty, finalCumQty)
		if slot.state.CompareAndSwap(oldWord, newWord) {
			fillDelta := finalCumQty - filledQty
			releaseTotal := origQty - filledQty
			e.applyExposureDelta(side, fillDelta, releaseTotal)
			return true
		}
	}
}

func (e *packedCASEngine) OnReject(orderID uint64) bool {
	slot := e.lookupSlot(orderID)
	if slot == nil {
		return false
	}
	for {
		oldWord := slot.state.Load()
		side, status, origQty, filledQty := unpackOrder(oldWord)
		if status == psInstalling {
			return false
		}
		if status == psRejected {
			return true
		}
		if (status != psOpen && status != psCancelPending) || filledQty != 0 {
			return false
		}
		newWord := packOrder(side, psRejected, origQty, 0)
		if slot.state.CompareAndSwap(oldWord, newWord) {
			e.applyExposureDelta(side, 0, origQty)
			return true
		}
	}
}

func (e *packedCASEngine) ApplyBatch(ops []BatchOp, results []bool) {
	// Lock-free CAS executes each operation individually on its order slot + packed exposure word.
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

func (e *packedCASEngine) Snapshot() Snapshot {
	pos, openBuy, openSell := unpackExposure(e.exposure.Load())
	return Snapshot{
		Pos:        pos,
		OpenBuy:    openBuy,
		OpenSell:   openSell,
		WorstLong:  pos + openBuy,
		WorstShort: pos - openSell,
	}
}

func (e *packedCASEngine) Order(orderID uint64) (OrderSnapshot, bool) {
	slot := e.lookupSlot(orderID)
	if slot == nil {
		return OrderSnapshot{}, false
	}
	side, status, origQty, filledQty := unpackOrder(slot.state.Load())
	pub := toPublicStatus(status)
	if pub == StatusUnknown {
		return OrderSnapshot{}, false
	}
	rem := int64(0)
	if pub == StatusOpen || pub == StatusCancelPending {
		rem = origQty - filledQty
	}
	return OrderSnapshot{
		ID:        orderID,
		Side:      side,
		OrigQty:   origQty,
		FilledQty: filledQty,
		Remaining: rem,
		Status:    pub,
	}, true
}

func (*packedCASEngine) Close() {}
