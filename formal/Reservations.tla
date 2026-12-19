----------------------------- MODULE Reservations -----------------------------
EXTENDS Integers, Sequences
CONSTANTS Mode, Scenario
ASSUME /\ Mode \in {"naive","mutex","cas","writer"}
       /\ Scenario \in {"pair","grid"}

\* Each ID performs exactly one buy request. The grid consists of all 4^3
\* ordered triples. Quantities are positive and fixed for the entire execution.
N        == IF Scenario = "pair" THEN 2 ELSE 3
Clients  == 1..N
Position == IF Scenario = "pair" THEN 90 ELSE 0
Limit    == IF Scenario = "pair" THEN 100 ELSE 4
Capacity == Limit - Position
Inputs   == IF Scenario = "pair" THEN {<<8,8>>} ELSE [Clients -> 1..4]

VARIABLES qty, pc, seen, owner, total
vars == <<qty, pc, seen, owner, total>>

Init ==
    /\ qty \in Inputs
    /\ pc = [i \in Clients |-> "ready"]
    /\ seen = [i \in Clients |-> 0]
    /\ owner = 0
    /\ total = 0

Fits(i) == qty[i] <= Capacity - total
Set(i,s) == pc' = [pc EXCEPT ![i] = s]

\* Naive and CAS share the same initial read and decision.
Read(i) ==
    /\ pc[i] = "ready"
    /\ Set(i, IF Fits(i) THEN "checked" ELSE "no")
    /\ seen' = [seen EXCEPT ![i] = total]
    /\ UNCHANGED <<qty, owner, total>>

\* Atomic add uses the CURRENT value. It need not match the observed value.
Add(i) ==
    /\ pc[i] = "checked"
    /\ total' = total + qty[i]
    /\ Set(i,"yes")
    /\ UNCHANGED <<qty, seen, owner>>

CompareSwap(i) ==
    /\ pc[i] = "checked"
    /\ IF total = seen[i]
          THEN Add(i)
          ELSE /\ Set(i,"ready")
               /\ UNCHANGED <<qty, seen, owner, total>>

\* Only one caller can cross the lock boundary. The owner decides inside.
Lock(i) ==
    /\ pc[i] = "ready" /\ owner = 0
    /\ owner' = i /\ Set(i,"locked")
    /\ UNCHANGED <<qty, seen, total>>
CommitAndUnlock(i) ==
    /\ pc[i] = "locked" /\ owner = i
    /\ total' = IF Fits(i) THEN total + qty[i] ELSE total
    /\ Set(i,IF Fits(i) THEN "yes" ELSE "no")
    /\ owner' = 0
    /\ UNCHANGED <<qty, seen>>

\* The inbox is unbuffered. Any ready sender may rendezvous with the writer.
\* A buffered reply can be collected even after the next request commits.
Offer(i) ==
    /\ pc[i] = "ready" /\ Set(i,"sending")
    /\ UNCHANGED <<qty, seen, owner, total>>
Handle(i) ==
    /\ pc[i] = "sending"
    /\ total' = IF Fits(i) THEN total + qty[i] ELSE total
    /\ Set(i, IF Fits(i) THEN "sentYes" ELSE "sentNo")
    /\ UNCHANGED <<qty, seen, owner>>
Receive(i) ==
    /\ pc[i] \in {"sentYes","sentNo"}
    /\ Set(i,IF pc[i] = "sentYes" THEN "yes" ELSE "no")
    /\ UNCHANGED <<qty, seen, owner, total>>

Step(i) == CASE Mode = "naive"  -> Read(i) \/ Add(i)
             [] Mode = "cas"    -> Read(i) \/ CompareSwap(i)
             [] Mode = "mutex"  -> Lock(i) \/ CommitAndUnlock(i)
             [] Mode = "writer" -> Offer(i) \/ Handle(i) \/ Receive(i)
Done == \A i \in Clients : pc[i] \in {"yes","no"}
Next == (\E i \in Clients : Step(i)) \/ (Done /\ UNCHANGED vars)

\* Three slots suffice for both finite scenarios. Count replies in flight too.
Credit(i) == IF i \notin Clients THEN 0
             ELSE IF pc[i] \in {"yes","sentYes"} THEN qty[i] ELSE 0
Accounting == total = Credit(1) + Credit(2) + Credit(3)
NoFalseRefusal == \A i \in Clients : pc[i] \in {"no","sentNo"} => ~Fits(i)
CapacityBound == 0 <= total /\ Position + total <= Limit
=============================================================================

