---------------------------- MODULE RiskProtocol ----------------------------
EXTENDS Integers, FiniteSets

\* Formal model of the asynchronous pre-trade risk protocol between clients,
\* the risk engine, and an exchange communicating over a reordering, duplicating
\* network.
\*
\* Modes:
\*   "safe"                   : verified protocol (independent worst-case long/short
\*                              bounds, no release on RequestCancel, authoritative
\*                              finalCumQty reconciliation on CancelAck, idempotent
\*                              high-water-mark CumQty fills)
\*   "bug-naive-netting"      : negative control offsetting openBuy against openSell
\*   "bug-early-cancel"       : negative control releasing headroom on RequestCancel
\*   "bug-reorder-cancel-fill": negative control ignoring finalCumQty on CancelAck
\*
\* Scenarios:
\*   "lifecycle"   : 2 orders, all 16 (Side, Qty) combos in {Buy,Sell} x {1,2}, limits +/-2
\*   "netting"     : 3 orders <<Buy 2, Sell 2, Buy 2>>, limits +/-2
\*   "cancel-race" : 2 orders <<Buy 2, Buy 2>>, limits +/-2

CONSTANTS Mode, Scenario
ASSUME /\ Mode \in {"safe", "bug-naive-netting", "bug-early-cancel", "bug-reorder-cancel-fill"}
       /\ Scenario \in {"lifecycle", "netting", "cancel-race"}

Orders   == IF Scenario = "netting" THEN 1..3 ELSE 1..2
InitPos  == 0
MaxLong  == 2
MaxShort == 2

SideInputs ==
    IF Scenario = "lifecycle"   THEN [Orders -> {"Buy", "Sell"}]
    ELSE IF Scenario = "netting" THEN {<<"Buy", "Sell", "Buy">>}
    ELSE {<<"Buy", "Buy">>}

QtyInputs ==
    IF Scenario = "lifecycle" THEN [Orders -> 1..2]
    ELSE IF Scenario = "netting" THEN {<<2, 2, 2>>}
    ELSE {<<2, 2>>}

VARIABLES
    side,       \* immutable side per order ID
    qty,        \* immutable requested qty per order ID
    engStatus,  \* risk engine order state
    engFilled,  \* risk engine high-water mark of CumQty
    pos,        \* risk engine filled position
    openBuy,    \* risk engine reserved buy quantity
    openSell,   \* risk engine reserved sell quantity
    exchStatus, \* ground-truth exchange order state
    exchFilled, \* ground-truth exchange cumulative filled quantity
    exchPos,    \* ground-truth filled position at the exchange
    net         \* set of emitted ExecReports (models arbitrary reordering & duplication)

vars == <<side, qty, engStatus, engFilled, pos, openBuy, openSell,
          exchStatus, exchFilled, exchPos, net>>

Init ==
    /\ side \in SideInputs
    /\ qty \in QtyInputs
    /\ engStatus  = [o \in Orders |-> "None"]
    /\ engFilled  = [o \in Orders |-> 0]
    /\ pos        = InitPos
    /\ openBuy    = 0
    /\ openSell   = 0
    /\ exchStatus = [o \in Orders |-> "None"]
    /\ exchFilled = [o \in Orders |-> 0]
    /\ exchPos    = InitPos
    /\ net        = {}

Fits(o) ==
    IF Mode = "bug-naive-netting" THEN
        LET netExp == pos + openBuy - openSell IN
        IF side[o] = "Buy" THEN netExp + qty[o] <= MaxLong
                           ELSE netExp - qty[o] >= -MaxShort
    ELSE
        IF side[o] = "Buy" THEN pos + openBuy + qty[o] <= MaxLong
                           ELSE pos - openSell - qty[o] >= -MaxShort

\* Client submits order o once. If approved by the risk engine, it enters the exchange.
Submit(o) ==
    /\ engStatus[o] = "None"
    /\ Fits(o)
    /\ engStatus'  = [engStatus EXCEPT ![o] = "Open"]
    /\ exchStatus' = [exchStatus EXCEPT ![o] = "Open"]
    /\ openBuy'    = IF side[o] = "Buy"  THEN openBuy + qty[o]  ELSE openBuy
    /\ openSell'   = IF side[o] = "Sell" THEN openSell + qty[o] ELSE openSell
    /\ UNCHANGED <<side, qty, engFilled, pos, exchFilled, exchPos, net>>

\* Client requests cancellation of an open order.
\* Safe mode retains open exposure until CancelAck arrives from the exchange.
RequestCancel(o) ==
    /\ engStatus[o] = "Open"
    /\ engStatus' = [engStatus EXCEPT ![o] = "CancelPending"]
    /\ IF Mode = "bug-early-cancel" THEN
           LET rem == qty[o] - engFilled[o] IN
           /\ openBuy'  = IF side[o] = "Buy"  THEN openBuy - rem  ELSE openBuy
           /\ openSell' = IF side[o] = "Sell" THEN openSell - rem ELSE openSell
       ELSE
           UNCHANGED <<openBuy, openSell>>
    /\ UNCHANGED <<side, qty, engFilled, pos, exchStatus, exchFilled, exchPos, net>>

\* Exchange executes a partial or full fill on an open order and emits a Fill report.
ExchangeFill(o, delta) ==
    /\ exchStatus[o] = "Open"
    /\ delta \in 1..(qty[o] - exchFilled[o])
    /\ LET newCum == exchFilled[o] + delta IN
       /\ exchFilled' = [exchFilled EXCEPT ![o] = newCum]
       /\ exchStatus' = [exchStatus EXCEPT ![o] = IF newCum = qty[o] THEN "Filled" ELSE "Open"]
       /\ exchPos'    = IF side[o] = "Buy" THEN exchPos + delta ELSE exchPos - delta
       /\ net'        = net \cup {[type |-> "Fill", id |-> o, cum |-> newCum]}
    /\ UNCHANGED <<side, qty, engStatus, engFilled, pos, openBuy, openSell>>

\* Exchange cancels an open order (solicited or unsolicited) and emits CancelAck(finalCumQty).
ExchangeCancel(o) ==
    /\ exchStatus[o] = "Open"
    /\ exchFilled[o] < qty[o]
    /\ exchStatus' = [exchStatus EXCEPT ![o] = "Canceled"]
    /\ net'        = net \cup {[type |-> "CancelAck", id |-> o, cum |-> exchFilled[o]]}
    /\ UNCHANGED <<side, qty, engStatus, engFilled, pos, openBuy, openSell, exchFilled, exchPos>>

\* Exchange rejects an untouched order before any fill.
ExchangeReject(o) ==
    /\ exchStatus[o] = "Open"
    /\ exchFilled[o] = 0
    /\ exchStatus' = [exchStatus EXCEPT ![o] = "Rejected"]
    /\ net'        = net \cup {[type |-> "Reject", id |-> o, cum |-> 0]}
    /\ UNCHANGED <<side, qty, engStatus, engFilled, pos, openBuy, openSell, exchFilled, exchPos>>

\* Deliver any Fill report from net (reordering & duplicate delivery allowed because net is a set).
DeliverFill(m) ==
    /\ m \in net
    /\ m.type = "Fill"
    /\ LET o == m.id IN
       IF m.cum <= engFilled[o] THEN
           \* Duplicate or stale out-of-order fill: idempotent no-op.
           UNCHANGED vars
       ELSE IF engStatus[o] \in {"Open", "CancelPending"} THEN
           LET delta      == m.cum - engFilled[o]
               skipOpen   == (Mode = "bug-early-cancel" /\ engStatus[o] = "CancelPending")
           IN
           /\ engFilled' = [engFilled EXCEPT ![o] = m.cum]
           /\ engStatus' = [engStatus EXCEPT ![o] = IF m.cum = qty[o] THEN "Filled" ELSE @]
           /\ pos'       = IF side[o] = "Buy" THEN pos + delta ELSE pos - delta
           /\ openBuy'   = IF side[o] = "Buy"  /\ ~skipOpen THEN openBuy - delta  ELSE openBuy
           /\ openSell'  = IF side[o] = "Sell" /\ ~skipOpen THEN openSell - delta ELSE openSell
           /\ UNCHANGED <<side, qty, exchStatus, exchFilled, exchPos, net>>
       ELSE IF Mode = "bug-reorder-cancel-fill" /\ engStatus[o] = "Canceled" THEN
           \* Delayed fill arriving after buggy CancelAck already released open exposure.
           LET delta == m.cum - engFilled[o] IN
           /\ engFilled' = [engFilled EXCEPT ![o] = m.cum]
           /\ pos'       = IF side[o] = "Buy" THEN pos + delta ELSE pos - delta
           /\ UNCHANGED <<side, qty, engStatus, openBuy, openSell, exchStatus, exchFilled, exchPos, net>>
       ELSE
           UNCHANGED vars

\* Deliver CancelAck(finalCumQty) from net (may overtake an earlier Fill report!).
DeliverCancelAck(m) ==
    /\ m \in net
    /\ m.type = "CancelAck"
    /\ LET o == m.id IN
       IF engStatus[o] = "Canceled" THEN
           UNCHANGED vars \* duplicate CancelAck
       ELSE IF engStatus[o] \in {"Open", "CancelPending"} THEN
           IF Mode = "bug-reorder-cancel-fill" THEN
               \* BUG: Ignores m.cum and frees locally known remaining quantity.
               LET rem == qty[o] - engFilled[o] IN
               /\ engStatus' = [engStatus EXCEPT ![o] = "Canceled"]
               /\ openBuy'   = IF side[o] = "Buy"  THEN openBuy - rem  ELSE openBuy
               /\ openSell'  = IF side[o] = "Sell" THEN openSell - rem ELSE openSell
               /\ UNCHANGED <<side, qty, engFilled, pos, exchStatus, exchFilled, exchPos, net>>
           ELSE
               \* SAFE: Reconcile any unseen fill up to m.cum and release entire remaining open qty.
               LET fillDelta == m.cum - engFilled[o]
                   relTotal  == qty[o] - engFilled[o]
                   skipOpen  == (Mode = "bug-early-cancel" /\ engStatus[o] = "CancelPending")
               IN
               /\ fillDelta >= 0
               /\ engFilled' = [engFilled EXCEPT ![o] = m.cum]
               /\ engStatus' = [engStatus EXCEPT ![o] = "Canceled"]
               /\ pos'       = IF side[o] = "Buy" THEN pos + fillDelta ELSE pos - fillDelta
               /\ openBuy'   = IF side[o] = "Buy"  /\ ~skipOpen THEN openBuy - relTotal  ELSE openBuy
               /\ openSell'  = IF side[o] = "Sell" /\ ~skipOpen THEN openSell - relTotal ELSE openSell
               /\ UNCHANGED <<side, qty, exchStatus, exchFilled, exchPos, net>>
       ELSE
           UNCHANGED vars

\* Deliver exchange Reject report from net.
DeliverReject(m) ==
    /\ m \in net
    /\ m.type = "Reject"
    /\ LET o == m.id IN
       IF engStatus[o] = "Rejected" THEN
           UNCHANGED vars
       ELSE IF engStatus[o] \in {"Open", "CancelPending"} /\ engFilled[o] = 0 THEN
           LET skipOpen == (Mode = "bug-early-cancel" /\ engStatus[o] = "CancelPending") IN
           /\ engStatus' = [engStatus EXCEPT ![o] = "Rejected"]
           /\ openBuy'   = IF side[o] = "Buy"  /\ ~skipOpen THEN openBuy - qty[o]  ELSE openBuy
           /\ openSell'  = IF side[o] = "Sell" /\ ~skipOpen THEN openSell - qty[o] ELSE openSell
           /\ UNCHANGED <<side, qty, engFilled, pos, exchStatus, exchFilled, exchPos, net>>
       ELSE
           UNCHANGED vars

Next ==
    \/ \E o \in Orders :
           \/ Submit(o)
           \/ RequestCancel(o)
           \/ \E d \in 1..qty[o] : ExchangeFill(o, d)
           \/ ExchangeCancel(o)
           \/ ExchangeReject(o)
    \/ \E m \in net :
           \/ DeliverFill(m)
           \/ DeliverCancelAck(m)
           \/ DeliverReject(m)
    \/ UNCHANGED vars

\* ----------------------- Invariants -----------------------

ActiveBuyRem(o) ==
    IF o \in Orders /\ side[o] = "Buy" /\ engStatus[o] \in {"Open", "CancelPending"}
    THEN qty[o] - engFilled[o] ELSE 0

ActiveSellRem(o) ==
    IF o \in Orders /\ side[o] = "Sell" /\ engStatus[o] \in {"Open", "CancelPending"}
    THEN qty[o] - engFilled[o] ELSE 0

FilledDelta(o) ==
    IF o \notin Orders THEN 0
    ELSE IF side[o] = "Buy" THEN engFilled[o] ELSE -engFilled[o]

\* 1. Ground-truth exchange filled position NEVER exceeds risk limits.
TrueExchangeBound ==
    /\ -MaxShort <= exchPos
    /\ exchPos <= MaxLong

\* 2. Risk engine worst-case exposure bounds always hold.
WorstCaseBound ==
    /\ openBuy >= 0
    /\ openSell >= 0
    /\ pos + openBuy <= MaxLong
    /\ pos - openSell >= -MaxShort

\* 3. Even mid-flight with delayed/reordered reports, the engine's worst-case
\*    envelope strictly dominates the true exchange position on both sides.
ConservativeEnvelope ==
    /\ exchPos <= pos + openBuy
    /\ exchPos >= pos - openSell

\* 4. Internal accounting exactly matches per-order records.
Accounting ==
    /\ openBuy  = ActiveBuyRem(1) + ActiveBuyRem(2) + ActiveBuyRem(3)
    /\ openSell = ActiveSellRem(1) + ActiveSellRem(2) + ActiveSellRem(3)
    /\ pos      = InitPos + FilledDelta(1) + FilledDelta(2) + FilledDelta(3)

ReportApplied(m) ==
    \/ (m.type = "Fill"      /\ engFilled[m.id] >= m.cum)
    \/ (m.type = "CancelAck" /\ engStatus[m.id] = "Canceled")
    \/ (m.type = "Reject"    /\ engStatus[m.id] = "Rejected")

AllSettled ==
    /\ \A o \in Orders : exchStatus[o] \in {"None", "Filled", "Canceled", "Rejected"}
    /\ \A m \in net : ReportApplied(m)

\* 5. Once all exchange orders are terminal and emitted reports delivered,
\*    engine position equals true exchange position with zero leaked open qty.
QuiescentSync ==
    AllSettled => (pos = exchPos /\ openBuy = 0 /\ openSell = 0)
=============================================================================
