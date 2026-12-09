---------------------------- MODULE StreamSteer ----------------------------
EXTENDS Naturals, Sequences, FiniteSets
CONSTANTS MaxSteers, BugResendPending, BugDropOnDisconnect
VARIABLES s

vars == <<s>>
SteerIDs == {"S1", "S2"}
Item(k, id) == [kind |-> k, id |-> id]
SeqContainsID(seq, id) == \E i \in 1..Len(seq) : seq[i] = id
HistorySteerIDs(seq) == {seq[i].id : i \in {j \in 1..Len(seq) : seq[j].kind = "Steer"}}
AllSteers(seq) == [i \in 1..Len(seq) |-> Item("Steer", seq[i])]

(* Bounded model of session-pinned Responses WebSocket live steering.
   Steers ("S1", "S2") are sent one in-flight steer at a time across
   streaming_prose, streaming_tool_calls, socket_drop, steer_failed, and
   user_stop, followed by Round N+1 over chained_ws, unchained_ws, or
   full_replay_sse. Steers admitted during streaming_part2 stay queued until
   Part 2 commits. *)
Init == s = [
    phase |-> "streaming_prose", wsConnected |-> TRUE, admitted |-> <<>>,
    pending |-> <<>>, inFlight |-> <<>>, serverPrepended |-> <<>>,
    heldByStop |-> <<>>, localHistory |-> <<>>, modelPerceived |-> <<>>,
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

(* Branch C: response.steer.failed rolls uncommitted steer back to front of pending. *)
SteerFailed ==
    /\ s.wsConnected /\ Len(s.inFlight) > 0
    /\ s.phase \in {"streaming_prose", "streaming_tool_calls"}
    /\ s' = [s EXCEPT !.pending = <<Head(s.inFlight)>> \o @, !.inFlight = Tail(@)]

(* Branch A: response.incomplete(reason:"steered") + continuation response.created. *)
SteerIncompleteAndContinue(u) ==
    /\ s.wsConnected /\ s.phase = "streaming_prose" /\ Len(s.inFlight) > 0
    /\ u \in 1..2
    /\ s' = [s EXCEPT !.phase = "streaming_part2", !.part1Usage = u]

(* Continuation commits [Part1, Steer(s), Part2]. Context meter uses Part2 only;
   Part1 usage is billed to cumBilled only. *)
CommitPart2(u, nextPhase) ==
    /\ s.wsConnected /\ s.phase = "streaming_part2" /\ u \in 3..4
    /\ nextPhase \in {"done", "streaming_tool_calls"}
    /\ LET part1 == <<Item("AssistantPart1", "")>>
           steers == AllSteers(s.inFlight)
           part2 == <<Item("AssistantPart2", "")>>
           added == part1 \o steers \o part2 IN
       s' = [s EXCEPT !.phase = nextPhase, !.inFlight = <<>>,
                       !.localHistory = @ \o added, !.modelPerceived = @ \o added,
                       !.part1Usage = 0, !.contextMeter = u,
                       !.lastTokens = u, !.cumBilled = @ + s.part1Usage + u]

(* Normal prose completion with no uncommitted in-flight steers. *)
CompleteProseNormal(u) ==
    /\ s.wsConnected /\ s.phase = "streaming_prose" /\ Len(s.inFlight) = 0
    /\ u \in 1..2
    /\ LET fin == <<Item("AssistantFinal", "")>> IN
       s' = [s EXCEPT !.phase = "done", !.localHistory = @ \o fin,
                       !.modelPerceived = @ \o fin, !.contextMeter = u,
                       !.lastTokens = u, !.cumBilled = @ + u]

(* Model emits function_call items directly in Round N. *)
EnterToolCalls ==
    /\ s.wsConnected /\ s.phase = "streaming_prose" /\ Len(s.inFlight) = 0
    /\ s' = [s EXCEPT !.phase = "streaming_tool_calls"]

(* Branch B: server accepts steer as steer.pending for next previous_response_id. *)
SteerPendingOnToolCalls ==
    /\ s.wsConnected /\ s.phase = "streaming_tool_calls" /\ Len(s.inFlight) > 0
    /\ s' = [s EXCEPT !.serverPrepended = @ \o <<Head(s.inFlight)>>,
                       !.inFlight = Tail(@)]

(* Round N finishes tool calls; [AssistantToolCalls, ToolOutputs] commit while
   serverPrepended steers stay in pending store until Round N+1 settles or Stop. *)
CompleteToolRound(u) ==
    /\ s.wsConnected /\ s.phase = "streaming_tool_calls" /\ Len(s.inFlight) = 0
    /\ u \in 1..2
    /\ LET tc == <<Item("AssistantToolCalls", ""), Item("ToolOutputs", "")>> IN
       s' = [s EXCEPT !.phase = "round_n_plus_1_ready",
                       !.localHistory = @ \o tc,
                       !.modelPerceived = @ \o tc,
                       !.contextMeter = u, !.lastTokens = u, !.cumBilled = @ + u]

(* Round N+1 dispatch:
   - chained_ws: uses previous_response_id on owning socket; omits serverPrepended
     from wire delta unless BugResendPending=TRUE.
   - unchained_ws / full_replay_sse: sends full history without chaining anchor
     (e.g. continuation=off or after socket drop), including serverPrepended. *)
DispatchRoundNPlus1(mode, u) ==
    /\ s.phase = "round_n_plus_1_ready" /\ u \in 3..4
    /\ (mode \in {"chained_ws", "unchained_ws"} => s.wsConnected)
    /\ LET wireDelta == IF mode = "chained_ws"
                        THEN IF BugResendPending
                             THEN s.serverPrepended \o s.pending
                             ELSE s.pending
                        ELSE s.serverPrepended \o s.pending
           serverPrepend == IF mode = "chained_ws" THEN s.serverPrepended ELSE <<>>
           perceivedSteers == AllSteers(serverPrepend \o wireDelta)
           localSteers == AllSteers(s.serverPrepended \o s.pending)
           newLocal == localSteers \o <<Item("AssistantFinal", "")>>
           finalItem == <<Item("AssistantFinal", "")>> IN
       s' = [s EXCEPT !.phase = "done", !.pending = <<>>, !.serverPrepended = <<>>,
                       !.localHistory = @ \o newLocal,
                       !.modelPerceived = @ \o perceivedSteers \o finalItem,
                       !.contextMeter = u, !.lastTokens = u, !.cumBilled = @ + u]

(* Socket drop/stall: before Round N commits, rollback uncommitted steers in
   FIFO order unless BugDropOnDisconnect=TRUE; after tool round commits, forces full_replay_sse. *)
SocketDrop ==
    /\ s.wsConnected /\ s.phase # "done"
    /\ IF s.phase = "round_n_plus_1_ready"
       THEN s' = [s EXCEPT !.wsConnected = FALSE]
       ELSE LET rolledBack == IF BugDropOnDisconnect THEN <<>>
                              ELSE s.serverPrepended \o s.inFlight IN
            s' = [s EXCEPT !.wsConnected = FALSE, !.phase = "done",
                            !.pending = rolledBack \o @,
                            !.inFlight = <<>>, !.serverPrepended = <<>>]

(* Branch C: user Stop rolls back uncommitted steers in FIFO order and parks in heldByStop. *)
UserStop ==
    /\ s.phase # "done"
    /\ LET parked == s.serverPrepended \o s.inFlight \o s.pending IN
       s' = [s EXCEPT !.phase = "done", !.heldByStop = @ \o parked,
                       !.pending = <<>>, !.inFlight = <<>>, !.serverPrepended = <<>>]

Done == /\ s.phase = "done" /\ UNCHANGED vars

Next ==
    AdmitSteer \/ SendSteer \/ SteerFailed \/ EnterToolCalls
    \/ SteerPendingOnToolCalls \/ SocketDrop \/ UserStop \/ Done
    \/ (\E u \in 1..2 : SteerIncompleteAndContinue(u) \/ CompleteProseNormal(u) \/ CompleteToolRound(u))
    \/ (\E u \in 3..4, p \in {"done", "streaming_tool_calls"} : CommitPart2(u, p))
    \/ (\E m \in {"chained_ws", "unchained_ws", "full_replay_sse"}, u \in 3..4 : DispatchRoundNPlus1(m, u))

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ s.phase \in {"streaming_prose", "streaming_tool_calls", "streaming_part2",
                    "round_n_plus_1_ready", "done"}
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
