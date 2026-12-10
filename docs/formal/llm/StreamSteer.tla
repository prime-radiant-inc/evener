---------------------------- MODULE StreamSteer ----------------------------
EXTENDS Naturals, Sequences, FiniteSets
CONSTANTS MaxSteers, BugResendPending, BugDropOnDisconnect
VARIABLES s

vars == <<s>>
Item(k, id) == [kind |-> k, id |-> id]
SeqContainsID(seq, id) == \E i \in 1..Len(seq) : seq[i] = id
HistorySteerIDs(seq) == {seq[i].id : i \in {j \in 1..Len(seq) : seq[j].kind = "Steer"}}
AllSteers(seq) == [i \in 1..Len(seq) |-> Item("Steer", seq[i])]

(* Bounded model of session-pinned Responses WebSocket live steering.
   Steers ("S1", "S2") are sent one in-flight steer at a time across
   streaming_prose, streaming_tool_calls, socket_drop, steer_failed,
   user_stop, and Round N+1 dispatch/settlement (chained_ws, unchained_ws,
   or full_replay_sse). *)
Init == s = [
    phase |-> "streaming_prose", wsConnected |-> TRUE, admitted |-> <<>>,
    pending |-> <<>>, inFlight |-> <<>>, serverPrepended |-> <<>>,
    heldByStop |-> <<>>, localHistory |-> <<>>, modelPerceived |-> <<>>,
    r2Mode |-> "", r2Pending |-> <<>>, r2Steers |-> <<>>, r2Local |-> <<>>,
    part1Usage |-> 0, contextMeter |-> 0, cumBilled |-> 0, lastTokens |-> 0
]

AdmitSteer ==
    /\ s.phase # "done" /\ Len(s.admitted) < MaxSteers
    /\ LET id == IF Len(s.admitted) = 0 THEN "S1" ELSE "S2" IN
       s' = [s EXCEPT !.admitted = Append(@, id), !.pending = Append(@, id)]

SendSteer ==
    /\ s.wsConnected /\ Len(s.pending) > 0 /\ Len(s.inFlight) = 0
    /\ s.phase \in {"streaming_prose", "streaming_tool_calls"}
    /\ s' = [s EXCEPT !.pending = Tail(@), !.inFlight = Append(@, Head(s.pending))]

SteerFailed ==
    /\ s.wsConnected /\ Len(s.inFlight) > 0
    /\ s.phase \in {"streaming_prose", "streaming_tool_calls"}
    /\ s' = [s EXCEPT !.pending = <<Head(s.inFlight)>> \o @, !.inFlight = Tail(@)]

SteerIncompleteAndContinue(u) ==
    /\ s.wsConnected /\ s.phase = "streaming_prose" /\ Len(s.inFlight) > 0
    /\ u \in 1..2
    /\ s' = [s EXCEPT !.phase = "streaming_part2", !.part1Usage = u]

CommitPart2(u, nextPhase) ==
    /\ s.wsConnected /\ s.phase = "streaming_part2" /\ u \in 3..4
    /\ nextPhase \in {"done", "streaming_tool_calls"}
    /\ LET added == <<Item("AssistantPart1", "")>> \o AllSteers(s.inFlight)
                    \o <<Item("AssistantPart2", "")>> IN
       s' = [s EXCEPT !.phase = nextPhase, !.inFlight = <<>>,
                       !.localHistory = @ \o added, !.modelPerceived = @ \o added,
                       !.part1Usage = 0, !.contextMeter = u,
                       !.lastTokens = u, !.cumBilled = @ + s.part1Usage + u]

CompleteProseNormal(u) ==
    /\ s.wsConnected /\ s.phase = "streaming_prose" /\ Len(s.inFlight) = 0
    /\ u \in 1..2
    /\ LET fin == <<Item("AssistantFinal", "")>> IN
       s' = [s EXCEPT !.phase = "done", !.localHistory = @ \o fin,
                       !.modelPerceived = @ \o fin, !.contextMeter = u,
                       !.lastTokens = u, !.cumBilled = @ + u]

EnterToolCalls ==
    /\ s.wsConnected /\ s.phase = "streaming_prose" /\ Len(s.inFlight) = 0
    /\ s' = [s EXCEPT !.phase = "streaming_tool_calls"]

SteerPendingOnToolCalls ==
    /\ s.wsConnected /\ s.phase = "streaming_tool_calls" /\ Len(s.inFlight) > 0
    /\ s' = [s EXCEPT !.serverPrepended = @ \o <<Head(s.inFlight)>>, !.inFlight = Tail(@)]

CompleteToolRound(u) ==
    /\ s.wsConnected /\ s.phase = "streaming_tool_calls" /\ Len(s.inFlight) = 0
    /\ u \in 1..2
    /\ LET tc == <<Item("AssistantToolCalls", ""), Item("ToolOutputs", "")>> IN
       s' = [s EXCEPT !.phase = "round_n_plus_1_ready",
                       !.localHistory = @ \o tc, !.modelPerceived = @ \o tc,
                       !.contextMeter = u, !.lastTokens = u, !.cumBilled = @ + u]

(* Dispatch Round N+1 while keeping dispatched steers unretired until SettleRoundNPlus1. *)
DispatchRoundNPlus1(mode) ==
    /\ s.phase = "round_n_plus_1_ready"
    /\ (mode \in {"chained_ws", "unchained_ws"} => s.wsConnected)
    /\ LET wireDelta == IF mode = "chained_ws"
                        THEN IF BugResendPending THEN s.serverPrepended \o s.pending
                             ELSE s.pending
                        ELSE s.serverPrepended \o s.pending
           serverPrepend == IF mode = "chained_ws" THEN s.serverPrepended ELSE <<>> IN
       s' = [s EXCEPT !.phase = "streaming_round_n_plus_1", !.r2Mode = mode,
                       !.r2Pending = s.pending, !.pending = <<>>,
                       !.r2Steers = AllSteers(serverPrepend \o wireDelta),
                       !.r2Local = AllSteers(s.serverPrepended \o s.pending)]

(* Commit TurnSteering and retire dispatched steers once Round N+1 settles; steers
   admitted mid-Round-N+1 remain in s.pending. *)
SettleRoundNPlus1(u) ==
    /\ s.phase = "streaming_round_n_plus_1" /\ u \in 3..4
    /\ (s.r2Mode \in {"chained_ws", "unchained_ws"} => s.wsConnected)
    /\ LET fin == <<Item("AssistantFinal", "")>> IN
       s' = [s EXCEPT !.phase = "done", !.serverPrepended = <<>>,
                       !.r2Mode = "", !.r2Pending = <<>>, !.r2Steers = <<>>, !.r2Local = <<>>,
                       !.localHistory = @ \o s.r2Local \o fin,
                       !.modelPerceived = @ \o s.r2Steers \o fin,
                       !.contextMeter = u, !.lastTokens = u, !.cumBilled = @ + u]

(* Socket drop: before Round N commits, rollback uncommitted steers; during
   Round N+1 streaming, return to round_n_plus_1_ready for full_replay_sse unless
   BugDropOnDisconnect drops serverPrepended. *)
SocketDrop ==
    /\ s.wsConnected /\ s.phase # "done"
    /\ IF s.phase = "round_n_plus_1_ready"
       THEN s' = [s EXCEPT !.wsConnected = FALSE]
       ELSE IF s.phase = "streaming_round_n_plus_1"
       THEN IF BugDropOnDisconnect
            THEN s' = [s EXCEPT !.wsConnected = FALSE, !.phase = "done",
                            !.pending = s.r2Pending \o @, !.serverPrepended = <<>>,
                            !.r2Mode = "", !.r2Pending = <<>>, !.r2Steers = <<>>, !.r2Local = <<>>]
            ELSE s' = [s EXCEPT !.wsConnected = FALSE, !.phase = "round_n_plus_1_ready",
                            !.pending = (s.serverPrepended \o s.r2Pending) \o @, !.serverPrepended = <<>>,
                            !.r2Mode = "", !.r2Pending = <<>>, !.r2Steers = <<>>, !.r2Local = <<>>]
       ELSE LET rolledBack == IF BugDropOnDisconnect THEN <<>>
                              ELSE s.serverPrepended \o s.inFlight IN
            s' = [s EXCEPT !.wsConnected = FALSE, !.phase = "done",
                            !.pending = rolledBack \o @, !.inFlight = <<>>, !.serverPrepended = <<>>]

(* Stop parks pending and un-settled steers in heldByStop without recording TurnSteering. *)
UserStop ==
    /\ s.phase # "done"
    /\ LET parked == s.serverPrepended \o s.r2Pending \o s.inFlight \o s.pending IN
       s' = [s EXCEPT !.phase = "done", !.heldByStop = @ \o parked,
                       !.pending = <<>>, !.inFlight = <<>>, !.serverPrepended = <<>>,
                       !.r2Mode = "", !.r2Pending = <<>>, !.r2Steers = <<>>, !.r2Local = <<>>]

Done == /\ s.phase = "done" /\ UNCHANGED vars

Next ==
    AdmitSteer \/ SendSteer \/ SteerFailed \/ EnterToolCalls
    \/ SteerPendingOnToolCalls \/ SocketDrop \/ UserStop \/ Done
    \/ (\E u \in 1..2 : SteerIncompleteAndContinue(u) \/ CompleteProseNormal(u) \/ CompleteToolRound(u))
    \/ (\E u \in 3..4, p \in {"done", "streaming_tool_calls"} : CommitPart2(u, p))
    \/ (\E m \in {"chained_ws", "unchained_ws", "full_replay_sse"} : DispatchRoundNPlus1(m))
    \/ (\E u \in 3..4 : SettleRoundNPlus1(u))

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ s.phase \in {"streaming_prose", "streaming_tool_calls", "streaming_part2",
                    "round_n_plus_1_ready", "streaming_round_n_plus_1", "done"}
    /\ s.wsConnected \in BOOLEAN
    /\ BugResendPending \in BOOLEAN /\ BugDropOnDisconnect \in BOOLEAN
    /\ Len(s.admitted) <= MaxSteers
    /\ s.contextMeter \in 0..4 /\ s.lastTokens \in 0..4 /\ s.cumBilled \in 0..12

NoLostSteer == s.phase = "done" =>
    \A i \in 1..Len(s.admitted) :
        LET id == s.admitted[i] IN
        \/ id \in HistorySteerIDs(s.modelPerceived)
        \/ SeqContainsID(s.pending, id)
        \/ SeqContainsID(s.heldByStop, id)

LocalMatchesPerceived ==
    s.phase = "done" => HistorySteerIDs(s.localHistory) = HistorySteerIDs(s.modelPerceived)

AtMostOnceDelivery ==
    \A i, j \in 1..Len(s.modelPerceived) :
        (i # j /\ s.modelPerceived[i].kind = "Steer" /\ s.modelPerceived[j].kind = "Steer")
        => s.modelPerceived[i].id # s.modelPerceived[j].id

CausalOrderPreserved ==
    /\ \A i \in 1..Len(s.modelPerceived) :
        s.modelPerceived[i].kind = "AssistantPart1" =>
            \E k, p2 \in (i+1)..Len(s.modelPerceived) :
                /\ i < k /\ k < p2
                /\ s.modelPerceived[k].kind = "Steer"
                /\ s.modelPerceived[p2].kind = "AssistantPart2"
    /\ \A i \in 1..Len(s.modelPerceived) :
        s.modelPerceived[i].kind = "Steer" =>
            LET beforePart2 == \E p1, p2 \in 1..Len(s.modelPerceived) :
                    p1 < i /\ i < p2
                    /\ s.modelPerceived[p1].kind = "AssistantPart1"
                    /\ s.modelPerceived[p2].kind = "AssistantPart2"
                afterTools == \E to \in 1..Len(s.modelPerceived) :
                    to < i /\ s.modelPerceived[to].kind = "ToolOutputs"
            IN beforePart2 \/ afterTools
    /\ \A i, j \in 1..Len(s.modelPerceived) :
        (s.modelPerceived[i].kind = "Steer" /\ s.modelPerceived[j].kind = "Steer"
         /\ s.modelPerceived[i].id = "S1" /\ s.modelPerceived[j].id = "S2")
        => i < j

ContextMeterMatchesLatest == s.contextMeter = s.lastTokens
=============================================================================
