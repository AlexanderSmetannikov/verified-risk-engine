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
	psReserving     uint64 = 0 // slot ID claimed; exposure CAS not yet committed
	psOpen          uint64 = 1
	psCancelPending uint64 = 2
	psFilled        uint64 = 3
	psCanceled      uint64 = 4
	psRejected      uint64 = 5
	psSubmitFailed  uint64 = 6 // risk check failed; ID may be retried cleanly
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
// and serializes each order's lifecycle via a second packed atomic word.
//
// Trade-off vs Mutex:
//   - Pro: completely lock-free, zero allocations on hot path, high multi-core throughput.
//   - Con: fixed pre-allocated order table capacity and MaxLong + MaxShort <= 2_097_151.
type packedCASEngine struct {
	maxLong  int64
	maxShort int64
	_        [112]byte // isolate read-only limits from hot atomic exposure cache line (128B on arm64)
	exposure atomic.Uint64
	_        [120]byte // isolate hot exposure word from order table header
	slots    []packedOrderSlot
	mask     uint64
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
		maxLong:  cfg.MaxLong,
		maxShort: cfg.MaxShort,
		slots:    make([]packedOrderSlot, capSlots),
		mask:     uint64(capSlots - 1),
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

// claimSlot reserves a slot in psReserving state for orderID.
// Returns nil if orderID is already active/in-flight/terminal or table is full.
func (e *packedCASEngine) claimSlot(orderID uint64) *packedOrderSlot {
	idx := hashSlot(orderID, e.mask)
	for range len(e.slots) {
		s := &e.slots[idx]
		id := s.id.Load()
		if id == 0 {
			if s.id.CompareAndSwap(0, orderID) {
				// state is already 0 == psReserving
				return s
			}
			id = s.id.Load()
		}
		if id == orderID {
			// Allow clean retry only if a previous Submit with this ID failed risk checks.
			for {
				st := s.state.Load()
				_, status, _, _ := unpackOrder(st)
				if status != psSubmitFailed {
					return nil
				}
				if s.state.CompareAndSwap(st, psReserving) {
					return s
				}
			}
		}
		idx = (idx + 1) & e.mask
	}
	return nil
}

func (e *packedCASEngine) Submit(orderID uint64, side Side, qty int64) bool {
	if orderID == 0 || qty <= 0 || qty > MaxPackedLimit || (side != Buy && side != Sell) {
		return false
	}
	slot := e.claimSlot(orderID)
	if slot == nil {
		return false
	}
	// Atomically check worst-case headroom and reserve qty on the packed exposure word.
	for {
		oldWord := e.exposure.Load()
		pos, openBuy, openSell := unpackExposure(oldWord)
		var newWord uint64
		if side == Buy {
			if qty > (e.maxLong-pos)-openBuy {
				slot.state.Store(packOrder(0, psSubmitFailed, 0, 0))
				return false
			}
			newWord = packExposure(pos, openBuy+qty, openSell)
		} else {
			if qty > (pos+e.maxShort)-openSell {
				slot.state.Store(packOrder(0, psSubmitFailed, 0, 0))
				return false
			}
			newWord = packExposure(pos, openBuy, openSell+qty)
		}
		if e.exposure.CompareAndSwap(oldWord, newWord) {
			slot.state.Store(packOrder(side, psOpen, qty, 0))
			return true
		}
	}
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
		if status == psReserving || status == psSubmitFailed || status == psRejected {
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
		if status == psReserving || status == psSubmitFailed {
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
		if status == psReserving || status == psSubmitFailed {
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
