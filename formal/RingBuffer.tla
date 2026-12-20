----------------------------- MODULE RingBuffer -----------------------------
EXTENDS Integers

\* Finite-state TLA+ model of batchedWriterEngine's lock-free synchronization
\* protocol in risk/writers.go:
\*   1. Vyukov bounded MPSC sequence-number ring with wrap-around (RingSize = 2,
\*      3 concurrent producers -> forces lap wrap-around on slot 1).
\*   2. Consumer store-then-load park/wake protocol (sleeping := 1, re-check
\*      slotSeq[head] = head + 1 \/ closed = 1 before blocking on wake).
\*   3. Per-call 3-state hybrid spin/park waiter handoff (Pending -> Parked -> Done).
\*   4. Graceful Close() after producers return.
\*
\* Modes:
\*   "safe"            : full store-then-load recheck before consumer parks
\*   "bug-lost-wakeup" : negative control omitting the post-sleeping:=1 recheck;
\*                       TLC finds a lost-wakeup deadlock!

CONSTANTS Mode
ASSUME Mode \in {"safe", "bug-lost-wakeup"}

RingSize  == 2
Producers == 1..3
Slots     == 1..RingSize

SlotIdx(pos) == (pos % RingSize) + 1

VARIABLES
    tail,           \* atomic producer ticket counter (0..3)
    head,           \* single-consumer cursor (0..3)
    slotSeq,        \* per-slot Vyukov sequence number
    slotOccupied,   \* ghost boolean tracking unread payload to detect overwrite
    slotWaiter,     \* producer ID stored in slot
    sleeping,       \* atomic flag: 1 when consumer intends to park / is parked
    closed,         \* atomic flag set by Close() after all producers finish
    wakeSig,        \* buffered(1) wake channel state (BOOLEAN)
    prodPC,         \* producer program counter
    myPos,          \* ticket claimed by each producer
    waiterState,    \* per-producer atomic waiter state: "Pending", "Parked", "Done"
    waiterCh,       \* per-producer buffered(1) waiter channel (BOOLEAN)
    replied,        \* ghost set/map of producers whose command was executed
    consPC          \* consumer program counter

vars == <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping, closed,
          wakeSig, prodPC, myPos, waiterState, waiterCh, replied, consPC>>

Init ==
    /\ tail         = 0
    /\ head         = 0
    /\ slotSeq      = [s \in Slots |-> s - 1] \* slot 1 -> 0, slot 2 -> 1
    /\ slotOccupied = [s \in Slots |-> FALSE]
    /\ slotWaiter   = [s \in Slots |-> 0]
    /\ sleeping     = 0
    /\ closed       = 0
    /\ wakeSig      = FALSE
    /\ prodPC       = [p \in Producers |-> "ready"]
    /\ myPos        = [p \in Producers |-> 0]
    /\ waiterState  = [p \in Producers |-> "Pending"]
    /\ waiterCh     = [p \in Producers |-> FALSE]
    /\ replied      = [p \in Producers |-> FALSE]
    /\ consPC       = "poll"

\* ----------------------- Producer Transitions -----------------------

\* pos := e.tail.Add(1) - 1
ProdClaimTicket(p) ==
    /\ prodPC[p] = "ready"
    /\ myPos'       = [myPos EXCEPT ![p] = tail]
    /\ tail'        = tail + 1
    /\ waiterState' = [waiterState EXCEPT ![p] = "Pending"]
    /\ prodPC'      = [prodPC EXCEPT ![p] = "wait_slot"]
    /\ UNCHANGED <<head, slotSeq, slotOccupied, slotWaiter, sleeping, closed,
                   wakeSig, waiterCh, replied, consPC>>

\* Wait for slot.seq.Load() == pos, write payload, publish slot.seq.Store(pos + 1).
ProdPublishSlot(p) ==
    /\ prodPC[p] = "wait_slot"
    /\ LET pos == myPos[p]
           s   == SlotIdx(pos)
       IN
       /\ slotSeq[s] = pos
       /\ slotOccupied' = [slotOccupied EXCEPT ![s] = TRUE]
       /\ slotWaiter'   = [slotWaiter   EXCEPT ![s] = p]
       /\ slotSeq'      = [slotSeq      EXCEPT ![s] = pos + 1]
       /\ prodPC'       = [prodPC       EXCEPT ![p] = "check_wake"]
    /\ UNCHANGED <<tail, head, sleeping, closed, wakeSig, myPos,
                   waiterState, waiterCh, replied, consPC>>

\* if e.sleeping.Load() != 0 { non-blocking send to e.wake }
ProdNotifyWake(p) ==
    /\ prodPC[p] = "check_wake"
    /\ wakeSig' = IF sleeping /= 0 THEN TRUE ELSE wakeSig
    /\ prodPC'  = [prodPC EXCEPT ![p] = "spin_or_park"]
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   closed, myPos, waiterState, waiterCh, replied, consPC>>

\* Fast spin observes waiterState == "Done" directly without touching waiterCh.
ProdSpinHit(p) ==
    /\ prodPC[p] = "spin_or_park"
    /\ waiterState[p] = "Done"
    /\ prodPC' = [prodPC EXCEPT ![p] = "done"]
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   closed, wakeSig, myPos, waiterState, waiterCh, replied, consPC>>

\* w.state.CompareAndSwap(waitPending, waitParked)
ProdParkOnWaiter(p) ==
    /\ prodPC[p] = "spin_or_park"
    /\ IF waiterState[p] = "Pending" THEN
           /\ waiterState' = [waiterState EXCEPT ![p] = "Parked"]
           /\ prodPC'      = [prodPC      EXCEPT ![p] = "wait_ch"]
       ELSE \* CAS failed because consumer already swapped waitDone!
           /\ prodPC'      = [prodPC      EXCEPT ![p] = "done"]
           /\ UNCHANGED waiterState
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   closed, wakeSig, myPos, waiterCh, replied, consPC>>

\* <-w.ch
ProdRecvWaiter(p) ==
    /\ prodPC[p] = "wait_ch"
    /\ waiterCh[p] = TRUE
    /\ waiterCh' = [waiterCh EXCEPT ![p] = FALSE]
    /\ prodPC'   = [prodPC   EXCEPT ![p] = "done"]
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   closed, wakeSig, myPos, waiterState, replied, consPC>>

\* ----------------------- Consumer Transitions -----------------------

\* Drain one ready slot, advance sequence by RingSize, and complete waiter.
ConsProcessOne ==
    /\ consPC = "poll"
    /\ LET s == SlotIdx(head) IN
       /\ slotSeq[s] = head + 1
       /\ LET p    == slotWaiter[s]
              prev == waiterState[p]
          IN
          /\ slotOccupied' = [slotOccupied EXCEPT ![s] = FALSE]
          /\ slotWaiter'   = [slotWaiter   EXCEPT ![s] = 0]
          /\ slotSeq'      = [slotSeq      EXCEPT ![s] = head + RingSize]
          /\ head'         = head + 1
          /\ replied'      = [replied      EXCEPT ![p] = TRUE]
          /\ waiterState'  = [waiterState  EXCEPT ![p] = "Done"]
          /\ waiterCh'     = [waiterCh     EXCEPT ![p] = IF prev = "Parked" THEN TRUE ELSE @]
    /\ UNCHANGED <<tail, sleeping, closed, wakeSig, prodPC, myPos, consPC>>

\* Ring appears empty: check closed or prepare to park.
ConsObserveEmpty ==
    /\ consPC = "poll"
    /\ LET s == SlotIdx(head) IN
       /\ slotSeq[s] /= head + 1
       /\ IF closed /= 0 THEN
              consPC' = "recheck_close"
          ELSE
              consPC' = "set_sleeping"
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   closed, wakeSig, prodPC, myPos, waiterState, waiterCh, replied>>

ConsRecheckClose ==
    /\ consPC = "recheck_close"
    /\ LET s == SlotIdx(head) IN
       IF slotSeq[s] = head + 1 THEN
           consPC' = "poll"
       ELSE
           consPC' = "stopped"
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   closed, wakeSig, prodPC, myPos, waiterState, waiterCh, replied>>

\* e.sleeping.Store(1)
ConsSetSleeping ==
    /\ consPC = "set_sleeping"
    /\ sleeping' = 1
    /\ consPC'   = IF Mode = "bug-lost-wakeup" THEN "parked" ELSE "recheck_before_park"
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, closed,
                   wakeSig, prodPC, myPos, waiterState, waiterCh, replied>>

\* Store-then-load fence check: if a producer published or Close() ran before
\* sleeping:=1 became visible, abort parking and return to poll.
ConsRecheckBeforePark ==
    /\ consPC = "recheck_before_park"
    /\ LET s == SlotIdx(head) IN
       IF slotSeq[s] = head + 1 \/ closed /= 0 THEN
           /\ sleeping' = 0
           /\ consPC'   = "poll"
       ELSE
           /\ consPC'   = "parked"
           /\ UNCHANGED sleeping
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, closed,
                   wakeSig, prodPC, myPos, waiterState, waiterCh, replied>>

\* <-e.wake; e.sleeping.Store(0)
ConsWakeUp ==
    /\ consPC = "parked"
    /\ wakeSig = TRUE
    /\ wakeSig'  = FALSE
    /\ sleeping' = 0
    /\ consPC'   = "poll"
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, closed,
                   prodPC, myPos, waiterState, waiterCh, replied>>

\* ----------------------- Close() Transition -----------------------

\* Caller invokes Close() once all producer calls have returned.
InvokeClose ==
    /\ closed = 0
    /\ \A p \in Producers : prodPC[p] = "done"
    /\ closed'  = 1
    /\ wakeSig' = TRUE
    /\ UNCHANGED <<tail, head, slotSeq, slotOccupied, slotWaiter, sleeping,
                   prodPC, myPos, waiterState, waiterCh, replied, consPC>>

Terminated ==
    /\ \A p \in Producers : prodPC[p] = "done"
    /\ consPC = "stopped"

Next ==
    \/ (\E p \in Producers :
            \/ ProdClaimTicket(p)
            \/ ProdPublishSlot(p)
            \/ ProdNotifyWake(p)
            \/ ProdSpinHit(p)
            \/ ProdParkOnWaiter(p)
            \/ ProdRecvWaiter(p))
    \/ ConsProcessOne
    \/ ConsObserveEmpty
    \/ ConsRecheckClose
    \/ ConsSetSleeping
    \/ ConsRecheckBeforePark
    \/ ConsWakeUp
    \/ InvokeClose
    \/ (Terminated /\ UNCHANGED vars)

\* ----------------------- Invariants -----------------------

\* 1. No unread slot is ever eligible to be overwritten by a lap-ahead producer.
NoSlotOverwrite ==
    \A s \in Slots : slotOccupied[s] => (slotSeq[s] = head + 1 \/ slotSeq[s] > head + 1)
    /\ \A p \in Producers :
           (prodPC[p] = "wait_slot" /\ slotSeq[SlotIdx(myPos[p])] = myPos[p])
           => ~slotOccupied[SlotIdx(myPos[p])]

\* 2. No producer parked on waiterCh can ever miss its wakeup signal.
NoMissedWaiterWakeup ==
    \A p \in Producers :
        ~(prodPC[p] = "wait_ch" /\ waiterState[p] = "Done" /\ waiterCh[p] = FALSE)

\* 3. Once consumer stops, every producer call was processed and ring is drained.
CleanShutdown ==
    (consPC = "stopped") =>
        /\ head = tail
        /\ \A p \in Producers : replied[p] = TRUE
        /\ \A s \in Slots : slotOccupied[s] = FALSE
=============================================================================
