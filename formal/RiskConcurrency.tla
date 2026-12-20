--------------------------- MODULE RiskConcurrency ---------------------------
EXTENDS Integers, Sequences

\* Formal model of in-process Go concurrency architectures operating on coupled
\* multi-field state (pos, openBuy, openSell) and per-order slots.
\*
\* Modes:
\*   "bug-split-atomic" : separate atomic pos/openBuy/openSell registers (reproduces
\*                        BOTH split check-then-act AND torn multi-field OnFill!)
\*   "mutex"            : serialized critical section
\*   "packed-cas"       : faithfully models the TWO-STEP lock-free Go design:
\*                        (1) CAS per-order slot to claim exact (fillDelta, releaseTotal)
\*                        (2) separately CAS bit-packed <<pos, openBuy, openSell>> word
\*                        Verifies that arbitrary interleavings between steps (1) and (2)
\*                        still preserve WorstCaseBound, OpenNonNegative, PositionBound,
\*                        and QuiescentAccounting!
\*   "channel-writer"   : unbuffered rendezvous + single owner + buffered reply
\*   "batched-writer"   : multi-producer ring enqueue + batched single-owner drain
\*
\* Scenarios:
\*   "split-submit"     : pos=90, MaxLong=100; two concurrent Submit(Buy, 8)
\*   "torn-fill"        : pos=90, MaxLong=100, o1=Open Buy(8); concurrent OnFill(o1,8) + Submit(o2,Buy,8)
\*   "mixed-concurrent" : pos=0, MaxLong=4, MaxShort=4, o1=Open Buy(4);
\*                        concurrent OnFill(o1,2) + OnCancelAck(o1,2) + Submit(o2,Buy,3) + Submit(o3,Sell,4)
\*   "dup-submit-race"  : pos=0, MaxLong=6, MaxShort=6; two concurrent Submit(oid=1, Buy, 3) + Submit(oid=2, Buy, 3)

CONSTANTS Mode, Scenario
ASSUME /\ Mode \in {"bug-split-atomic", "mutex", "packed-cas", "channel-writer", "batched-writer"}
       /\ Scenario \in {"split-submit", "torn-fill", "mixed-concurrent", "dup-submit-race"}

InitPos  == IF Scenario \in {"mixed-concurrent", "dup-submit-race"} THEN 0 ELSE 90
MaxLong  == IF Scenario = "mixed-concurrent" THEN 4
            ELSE IF Scenario = "dup-submit-race" THEN 6 ELSE 100
MaxShort == MaxLong

\* Task descriptors:
\*   kind \in {"Submit", "Fill", "CancelAck"}
\*   oid  \in 1..3
\*   side \in {"Buy", "Sell"}
\*   val  : qty for Submit, cumQty for Fill, finalCumQty for CancelAck
Tasks ==
    IF Scenario = "split-submit" THEN
        << [kind |-> "Submit", oid |-> 1, side |-> "Buy", val |-> 8],
           [kind |-> "Submit", oid |-> 2, side |-> "Buy", val |-> 8] >>
    ELSE IF Scenario = "torn-fill" THEN
        << [kind |-> "Fill",   oid |-> 1, side |-> "Buy", val |-> 8],
           [kind |-> "Submit", oid |-> 2, side |-> "Buy", val |-> 8] >>
    ELSE IF Scenario = "dup-submit-race" THEN
        << [kind |-> "Submit", oid |-> 1, side |-> "Buy", val |-> 3],
           [kind |-> "Submit", oid |-> 1, side |-> "Buy", val |-> 3],
           [kind |-> "Submit", oid |-> 2, side |-> "Buy", val |-> 3] >>
    ELSE
        << [kind |-> "Fill",      oid |-> 1, side |-> "Buy",  val |-> 2],
           [kind |-> "CancelAck", oid |-> 1, side |-> "Buy",  val |-> 2],
           [kind |-> "Submit",    oid |-> 2, side |-> "Buy",  val |-> 3],
           [kind |-> "Submit",    oid |-> 3, side |-> "Sell", val |-> 4] >>

Workers == 1..Len(Tasks)
OrderIDs == 1..3

InitOpenBuy == IF Scenario \in {"split-submit", "dup-submit-race"} THEN 0
               ELSE IF Scenario = "torn-fill" THEN 8
               ELSE 4

InitOrders ==
    IF Scenario \in {"split-submit", "dup-submit-race"} THEN
        [o \in OrderIDs |-> [st |-> "None", side |-> "Buy", orig |-> 0, filled |-> 0]]
    ELSE
        [o \in OrderIDs |->
            IF o = 1 THEN [st |-> "Open", side |-> "Buy", orig |-> InitOpenBuy, filled |-> 0]
            ELSE [st |-> "None", side |-> "Buy", orig |-> 0, filled |-> 0]]

VARIABLES
    pos, openBuy, openSell,
    orders,
    pc,          \* per-worker program counter
    seenExp,     \* per-worker snapshot <<pos, openBuy, openSell>>
    pendDelta,   \* per-worker claimed <<fillDelta, relTotal>> for two-step packed-cas
    lockOwner,   \* 0 = free, i = worker holding mutex
    ring,        \* sequence of worker IDs enqueued in MPSC ring (batched-writer)
    result       \* per-worker boolean outcome

vars == <<pos, openBuy, openSell, orders, pc, seenExp, pendDelta, lockOwner, ring, result>>

Init ==
    /\ pos       = InitPos
    /\ openBuy   = InitOpenBuy
    /\ openSell  = 0
    /\ orders    = InitOrders
    /\ pc        = [w \in Workers |-> "ready"]
    /\ seenExp   = [w \in Workers |-> <<0, 0, 0>>]
    /\ pendDelta = [w \in Workers |-> <<0, 0>>]
    /\ lockOwner = 0
    /\ ring      = <<>>
    /\ result    = [w \in Workers |-> FALSE]

Fits(s, q, p, ob, os) ==
    IF s = "Buy" THEN p + ob + q <= MaxLong
                 ELSE p - os - q >= -MaxShort

\* Atomic domain application of one worker's task on (pos, openBuy, openSell, orders).
ExecTask(w, p, ob, os, ords) ==
    LET t == Tasks[w]
        o == t.oid
        rec == ords[o]
    IN
    IF t.kind = "Submit" THEN
        IF rec.st = "None" /\ Fits(t.side, t.val, p, ob, os) THEN
            [ok |-> TRUE,
             p  |-> p,
             ob |-> IF t.side = "Buy"  THEN ob + t.val ELSE ob,
             os |-> IF t.side = "Sell" THEN os + t.val ELSE os,
             ords |-> [ords EXCEPT ![o] = [st |-> "Open", side |-> t.side, orig |-> t.val, filled |-> 0]]]
        ELSE
            [ok |-> FALSE, p |-> p, ob |-> ob, os |-> os, ords |-> ords]
    ELSE IF t.kind = "Fill" THEN
        IF rec.st = "Open" /\ t.val > rec.filled /\ t.val <= rec.orig THEN
            LET d == t.val - rec.filled
                nst == IF t.val = rec.orig THEN "Filled" ELSE "Open"
            IN
            [ok |-> TRUE,
             p  |-> IF rec.side = "Buy" THEN p + d ELSE p - d,
             ob |-> IF rec.side = "Buy"  THEN ob - d ELSE ob,
             os |-> IF rec.side = "Sell" THEN os - d ELSE os,
             ords |-> [ords EXCEPT ![o].filled = t.val, ![o].st = nst]]
        ELSE IF rec.st \in {"Open", "Filled", "Canceled"} /\ t.val <= rec.filled THEN
            [ok |-> TRUE, p |-> p, ob |-> ob, os |-> os, ords |-> ords]
        ELSE
            [ok |-> FALSE, p |-> p, ob |-> ob, os |-> os, ords |-> ords]
    ELSE \* CancelAck
        IF rec.st = "Open" /\ t.val >= rec.filled /\ t.val < rec.orig THEN
            LET fd  == t.val - rec.filled
                rel == rec.orig - rec.filled
            IN
            [ok |-> TRUE,
             p  |-> IF rec.side = "Buy" THEN p + fd ELSE p - fd,
             ob |-> IF rec.side = "Buy"  THEN ob - rel ELSE ob,
             os |-> IF rec.side = "Sell" THEN os - rel ELSE os,
             ords |-> [ords EXCEPT ![o].filled = t.val, ![o].st = "Canceled"]]
        ELSE IF rec.st = "Canceled" /\ t.val = rec.filled THEN
            [ok |-> TRUE, p |-> p, ob |-> ob, os |-> os, ords |-> ords]
        ELSE
            [ok |-> FALSE, p |-> p, ob |-> ob, os |-> os, ords |-> ords]

\* ---------------------------------------------------------------------------
\* 1. BugSplitAtomic: separate atomic pos, openBuy, openSell (no combined CAS).
\* ---------------------------------------------------------------------------
SplitSubmitCheck(w) ==
    /\ Tasks[w].kind = "Submit"
    /\ pc[w] = "ready"
    /\ LET t == Tasks[w] IN
       IF Fits(t.side, t.val, pos, openBuy, openSell) THEN
           pc' = [pc EXCEPT ![w] = "checked"]
       ELSE
           /\ pc' = [pc EXCEPT ![w] = "done"]
           /\ result' = [result EXCEPT ![w] = FALSE]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, seenExp, pendDelta, lockOwner, ring>>
    /\ (pc'[w] = "checked" => UNCHANGED result)

SplitSubmitAdd(w) ==
    /\ Tasks[w].kind = "Submit"
    /\ pc[w] = "checked"
    /\ LET t == Tasks[w] IN
       /\ openBuy'  = IF t.side = "Buy"  THEN openBuy + t.val  ELSE openBuy
       /\ openSell' = IF t.side = "Sell" THEN openSell + t.val ELSE openSell
       /\ orders'   = [orders EXCEPT ![t.oid] = [st |-> "Open", side |-> t.side, orig |-> t.val, filled |-> 0]]
       /\ result'   = [result EXCEPT ![w] = TRUE]
       /\ pc'       = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<pos, seenExp, pendDelta, lockOwner, ring>>

SplitFillDecOpen(w) ==
    /\ Tasks[w].kind = "Fill"
    /\ pc[w] = "ready"
    /\ LET t == Tasks[w]
           rec == orders[t.oid]
           d == t.val - rec.filled
       IN
       /\ rec.st = "Open" /\ d > 0
       /\ orders'    = [orders EXCEPT ![t.oid].filled = t.val, ![t.oid].st = IF t.val = rec.orig THEN "Filled" ELSE "Open"]
       /\ openBuy'   = IF rec.side = "Buy"  THEN openBuy - d  ELSE openBuy
       /\ openSell'  = IF rec.side = "Sell" THEN openSell - d ELSE openSell
       /\ pendDelta' = [pendDelta EXCEPT ![w] = <<d, 0>>]
       /\ pc'        = [pc EXCEPT ![w] = "fill_pos"]
    /\ UNCHANGED <<pos, seenExp, lockOwner, ring, result>>

SplitFillIncPos(w) ==
    /\ Tasks[w].kind = "Fill"
    /\ pc[w] = "fill_pos"
    /\ LET rec == orders[Tasks[w].oid]
           d   == pendDelta[w][1]
       IN
       /\ pos'    = IF rec.side = "Buy" THEN pos + d ELSE pos - d
       /\ result' = [result EXCEPT ![w] = TRUE]
       /\ pc'     = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<openBuy, openSell, orders, seenExp, pendDelta, lockOwner, ring>>

\* ---------------------------------------------------------------------------
\* 2. Mutex: acquire lock, execute atomically, unlock.
\* ---------------------------------------------------------------------------
MutexLock(w) ==
    /\ pc[w] = "ready" /\ lockOwner = 0
    /\ lockOwner' = w
    /\ pc' = [pc EXCEPT ![w] = "locked"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, seenExp, pendDelta, ring, result>>

MutexExecUnlock(w) ==
    /\ pc[w] = "locked" /\ lockOwner = w
    /\ LET r == ExecTask(w, pos, openBuy, openSell, orders) IN
       /\ pos' = r.p /\ openBuy' = r.ob /\ openSell' = r.os /\ orders' = r.ords
       /\ result' = [result EXCEPT ![w] = r.ok]
       /\ lockOwner' = 0
       /\ pc' = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<seenExp, pendDelta, ring>>

\* ---------------------------------------------------------------------------
\* 3. PackedCAS: faithful multi-step lock-free model matching risk/packed_cas.go.
\*    Step A (Submit): fast read-only check -> CAS packed exposure -> install slot
\*                     (or roll back reserved exposure if concurrent duplicate oid won).
\*    Step B (Fill/CancelAck): CAS per-order slot -> SEPARATE CAS packed exposure!
\* ---------------------------------------------------------------------------
CASSubmitRead(w) ==
    /\ Tasks[w].kind = "Submit"
    /\ pc[w] = "ready"
    /\ LET t == Tasks[w] IN
       IF orders[t.oid].st = "None" /\ Fits(t.side, t.val, pos, openBuy, openSell) THEN
           /\ seenExp' = [seenExp EXCEPT ![w] = <<pos, openBuy, openSell>>]
           /\ pc'      = [pc EXCEPT ![w] = "cas_submit"]
           /\ UNCHANGED result
       ELSE
           \* Rejected submit exits without touching orders table!
           /\ result'  = [result EXCEPT ![w] = FALSE]
           /\ pc'      = [pc EXCEPT ![w] = "done"]
           /\ UNCHANGED seenExp
    /\ UNCHANGED <<pos, openBuy, openSell, orders, pendDelta, lockOwner, ring>>

CASSubmitCommit(w) ==
    /\ Tasks[w].kind = "Submit"
    /\ pc[w] = "cas_submit"
    /\ LET t == Tasks[w] IN
       IF <<pos, openBuy, openSell>> = seenExp[w] THEN
           /\ openBuy'  = IF t.side = "Buy"  THEN openBuy + t.val  ELSE openBuy
           /\ openSell' = IF t.side = "Sell" THEN openSell + t.val ELSE openSell
           /\ pc'       = [pc EXCEPT ![w] = "publish_slot"]
           /\ UNCHANGED <<orders, result>>
       ELSE
           \* Snapshot stale: loop back to re-read packed exposure.
           /\ pc' = [pc EXCEPT ![w] = "ready"]
           /\ UNCHANGED <<openBuy, openSell, orders, result>>
    /\ UNCHANGED <<pos, seenExp, pendDelta, lockOwner, ring>>

CASSubmitPublish(w) ==
    /\ Tasks[w].kind = "Submit"
    /\ pc[w] = "publish_slot"
    /\ LET t == Tasks[w] IN
       IF orders[t.oid].st = "None" THEN
           /\ orders'    = [orders EXCEPT ![t.oid] = [st |-> "Open", side |-> t.side, orig |-> t.val, filled |-> 0]]
           /\ result'    = [result EXCEPT ![w] = TRUE]
           /\ pc'        = [pc EXCEPT ![w] = "done"]
           /\ UNCHANGED pendDelta
       ELSE
           \* Concurrent caller raced the exact same duplicate orderID: roll back reserved qty.
           /\ pendDelta' = [pendDelta EXCEPT ![w] = <<0, t.val>>]
           /\ pc'        = [pc EXCEPT ![w] = "rollback_read"]
           /\ UNCHANGED <<orders, result>>
    /\ UNCHANGED <<pos, openBuy, openSell, seenExp, lockOwner, ring>>

CASRollbackRead(w) ==
    /\ pc[w] = "rollback_read"
    /\ seenExp' = [seenExp EXCEPT ![w] = <<pos, openBuy, openSell>>]
    /\ pc'      = [pc EXCEPT ![w] = "rollback_swap"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, pendDelta, lockOwner, ring, result>>

CASRollbackSwap(w) ==
    /\ pc[w] = "rollback_swap"
    /\ IF <<pos, openBuy, openSell>> = seenExp[w] THEN
           LET t   == Tasks[w]
               rel == pendDelta[w][2]
           IN
           /\ openBuy'   = IF t.side = "Buy"  THEN openBuy - rel  ELSE openBuy
           /\ openSell'  = IF t.side = "Sell" THEN openSell - rel ELSE openSell
           /\ pendDelta' = [pendDelta EXCEPT ![w] = <<0, 0>>]
           /\ result'    = [result EXCEPT ![w] = FALSE]
           /\ pc'        = [pc EXCEPT ![w] = "done"]
       ELSE
           /\ pc' = [pc EXCEPT ![w] = "rollback_read"]
           /\ UNCHANGED <<openBuy, openSell, pendDelta, result>>
    /\ UNCHANGED <<pos, orders, seenExp, lockOwner, ring>>

\* Fill / CancelAck Step 1: atomic CAS on per-order packed slot claims exact delta.
CASOrderSlot(w) ==
    /\ Tasks[w].kind \in {"Fill", "CancelAck"}
    /\ pc[w] = "ready"
    /\ LET t   == Tasks[w]
           rec == orders[t.oid]
       IN
       IF t.kind = "Fill" THEN
           IF rec.st = "Open" /\ t.val > rec.filled /\ t.val <= rec.orig THEN
               LET d == t.val - rec.filled
                   nst == IF t.val = rec.orig THEN "Filled" ELSE "Open"
               IN
               /\ orders'    = [orders EXCEPT ![t.oid].filled = t.val, ![t.oid].st = nst]
               /\ pendDelta' = [pendDelta EXCEPT ![w] = <<d, d>>]
               /\ pc'        = [pc EXCEPT ![w] = "cas_delta_read"]
               /\ UNCHANGED result
           ELSE
               /\ result' = [result EXCEPT ![w] = (rec.st \in {"Open", "Filled", "Canceled"} /\ t.val <= rec.filled)]
               /\ pc'     = [pc EXCEPT ![w] = "done"]
               /\ UNCHANGED <<orders, pendDelta>>
       ELSE \* CancelAck
           IF rec.st = "Open" /\ t.val >= rec.filled /\ t.val < rec.orig THEN
               LET fd  == t.val - rec.filled
                   rel == rec.orig - rec.filled
               IN
               /\ orders'    = [orders EXCEPT ![t.oid].filled = t.val, ![t.oid].st = "Canceled"]
               /\ pendDelta' = [pendDelta EXCEPT ![w] = <<fd, rel>>]
               /\ pc'        = [pc EXCEPT ![w] = "cas_delta_read"]
               /\ UNCHANGED result
           ELSE
               /\ result' = [result EXCEPT ![w] = (rec.st = "Canceled" /\ t.val = rec.filled)]
               /\ pc'     = [pc EXCEPT ![w] = "done"]
               /\ UNCHANGED <<orders, pendDelta>>
    /\ UNCHANGED <<pos, openBuy, openSell, seenExp, lockOwner, ring>>

\* Fill / CancelAck Step 2a: read packed exposure word.
CASDeltaRead(w) ==
    /\ pc[w] = "cas_delta_read"
    /\ seenExp' = [seenExp EXCEPT ![w] = <<pos, openBuy, openSell>>]
    /\ pc'      = [pc EXCEPT ![w] = "cas_delta_swap"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, pendDelta, lockOwner, ring, result>>

\* Fill / CancelAck Step 2b: CAS packed exposure word (retries if stale).
CASDeltaSwap(w) ==
    /\ pc[w] = "cas_delta_swap"
    /\ IF <<pos, openBuy, openSell>> = seenExp[w] THEN
           LET side == orders[Tasks[w].oid].side
               fd   == pendDelta[w][1]
               rel  == pendDelta[w][2]
           IN
           /\ pos'       = IF side = "Buy" THEN pos + fd ELSE pos - fd
           /\ openBuy'   = IF side = "Buy"  THEN openBuy - rel  ELSE openBuy
           /\ openSell'  = IF side = "Sell" THEN openSell - rel ELSE openSell
           /\ pendDelta' = [pendDelta EXCEPT ![w] = <<0, 0>>]
           /\ result'    = [result EXCEPT ![w] = TRUE]
           /\ pc'        = [pc EXCEPT ![w] = "done"]
       ELSE
           /\ pc' = [pc EXCEPT ![w] = "cas_delta_read"]
           /\ UNCHANGED <<pos, openBuy, openSell, pendDelta, result>>
    /\ UNCHANGED <<orders, seenExp, lockOwner, ring>>

\* ---------------------------------------------------------------------------
\* 4. ChannelWriter: unbuffered offer -> owner applies -> buffered reply collected.
\* ---------------------------------------------------------------------------
ChanOffer(w) ==
    /\ pc[w] = "ready"
    /\ pc' = [pc EXCEPT ![w] = "sending"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, seenExp, pendDelta, lockOwner, ring, result>>

ChanHandle(w) ==
    /\ pc[w] = "sending"
    /\ LET r == ExecTask(w, pos, openBuy, openSell, orders) IN
       /\ pos' = r.p /\ openBuy' = r.ob /\ openSell' = r.os /\ orders' = r.ords
       /\ result' = [result EXCEPT ![w] = r.ok]
       /\ pc' = [pc EXCEPT ![w] = "replied"]
    /\ UNCHANGED <<seenExp, pendDelta, lockOwner, ring>>

ChanRecv(w) ==
    /\ pc[w] = "replied"
    /\ pc' = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, seenExp, pendDelta, lockOwner, ring, result>>

\* ---------------------------------------------------------------------------
\* 5. BatchedWriter: lock-free MPSC ring enqueue + single-owner batched drain.
\* ---------------------------------------------------------------------------
RingEnqueue(w) ==
    /\ pc[w] = "ready"
    /\ ring' = Append(ring, w)
    /\ pc'   = [pc EXCEPT ![w] = "queued"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, seenExp, pendDelta, lockOwner, result>>

\* Single owner pops head of ring (draining up to all queued items sequentially).
RingDrainOne ==
    /\ Len(ring) > 0
    /\ LET w == Head(ring)
           r == ExecTask(w, pos, openBuy, openSell, orders)
       IN
       /\ ring' = Tail(ring)
       /\ pos' = r.p /\ openBuy' = r.ob /\ openSell' = r.os /\ orders' = r.ords
       /\ result' = [result EXCEPT ![w] = r.ok]
       /\ pc' = [pc EXCEPT ![w] = "replied"]
    /\ UNCHANGED <<seenExp, pendDelta, lockOwner>>

RingCollect(w) ==
    /\ pc[w] = "replied"
    /\ pc' = [pc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<pos, openBuy, openSell, orders, seenExp, pendDelta, lockOwner, ring, result>>

Done == \A w \in Workers : pc[w] = "done"

Step ==
    CASE Mode = "bug-split-atomic" ->
            \E w \in Workers : SplitSubmitCheck(w) \/ SplitSubmitAdd(w) \/ SplitFillDecOpen(w) \/ SplitFillIncPos(w)
      [] Mode = "mutex" ->
            \E w \in Workers : MutexLock(w) \/ MutexExecUnlock(w)
      [] Mode = "packed-cas" ->
            \E w \in Workers : CASSubmitRead(w) \/ CASSubmitCommit(w) \/ CASSubmitPublish(w)
                            \/ CASRollbackRead(w) \/ CASRollbackSwap(w)
                            \/ CASOrderSlot(w) \/ CASDeltaRead(w) \/ CASDeltaSwap(w)
      [] Mode = "channel-writer" ->
            \E w \in Workers : ChanOffer(w) \/ ChanHandle(w) \/ ChanRecv(w)
      [] Mode = "batched-writer" ->
            RingDrainOne \/ (\E w \in Workers : RingEnqueue(w) \/ RingCollect(w))

Next == Step \/ (Done /\ UNCHANGED vars)

\* ----------------------- Invariants -----------------------

WorstCaseBound ==
    /\ openBuy >= 0
    /\ openSell >= 0
    /\ pos + openBuy <= MaxLong
    /\ pos - openSell >= -MaxShort
    /\ -MaxShort <= pos
    /\ pos <= MaxLong

SlotOpenBuy(o) ==
    IF orders[o].st = "Open" /\ orders[o].side = "Buy" THEN orders[o].orig - orders[o].filled ELSE 0

SlotOpenSell(o) ==
    IF orders[o].st = "Open" /\ orders[o].side = "Sell" THEN orders[o].orig - orders[o].filled ELSE 0

SlotPosDelta(o) ==
    IF orders[o].st = "None" THEN 0
    ELSE IF orders[o].side = "Buy" THEN orders[o].filled ELSE -orders[o].filled

\* At quiescence (all worker calls returned), global packed exposure matches per-order table exactly.
QuiescentAccounting ==
    Done => /\ openBuy  = SlotOpenBuy(1) + SlotOpenBuy(2) + SlotOpenBuy(3)
            /\ openSell = SlotOpenSell(1) + SlotOpenSell(2) + SlotOpenSell(3)
            /\ pos      = InitPos + SlotPosDelta(1) + SlotPosDelta(2) + SlotPosDelta(3)
=============================================================================
