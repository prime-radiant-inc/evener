package admission

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// StopSample is what a Stop's owner sampled about its live work before the
// store serializer ran. The serializer never waits on the owner's lock, so
// the reservation reads these facts and the snapshot, nothing else.
type StopSample struct {
	// Running reports that the owner is doing work a Stop ends: a native
	// session that is processing or holds work that resumes it without the
	// user (a requested compaction included), or a headless thread running a
	// prompt or holding an accepted input about to run.
	Running bool
	// Processing tells a continuation that has entered processing apart from
	// an idle owner that merely holds an accepted input waiting to run.
	Processing bool
	// ExecutionRunning and ExecutionTurnID name the execution actually in
	// flight. Its id is the turn the cancel ends; the durable slot can name a
	// reserved turn that has not started.
	ExecutionRunning bool
	ExecutionTurnID  string
}

// ReserveStop is the one reservation decision of a Stop, shared by the native
// session and the headless store: it journals the fence, parks the queue and
// pending steering, or journals the refusal. The caller runs it inside the
// store's reservation callback with a sample taken before the serializer, and
// commits whatever it decided.
//
// The Stop is refused while another is pending (its fence blocks the input
// store until it finalizes) and while the owner is quiesced.
//
// The fence records the durable name of the mutation this interrupt is
// actually cancelling, which is the name finalization and recovery match
// against. A claimed or recovered mutation keeps its pending name even
// when the execution runs under a fresh id (#5802), and a successor
// claimed between the sample and this reservation keeps its own
// name rather than inheriting the stale execution's.
//
// The durable slot answers differently only while a continuation runs
// beside an accepted-but-unrun start (processing, or idle at a
// communicate boundary with its execution not yet completed): an unnamed
// continuation owns no slot entry, so the start is a bystander the Stop
// must not retire. Name the execution when the sample already saw it;
// when admission has not registered one yet, name nothing. The empty
// target matches no pending execution, which is right -- cancelling the
// continuation ends the turn and the accepted input stays for its next
// run.
//
// The queue is parked from the moment the Stop is ACCEPTED, not when the
// fence finalizes. The claim this Stop cancels is returned to the queue by
// the runner on its way out and the drain loop is right behind it, so
// holding only at finalize leaves exactly the window a restart had (wms7).
//
// Pending steering is parked at the same moment, and only when there is
// steering to park (issue #174). Without the hold the steering rail stays
// OPEN after a Stop lands at a turn boundary and delivers the steer to the
// model anyway. The steer stays in PendingExecutions and SteeringOrder; it
// never moves storage, so its causal provenance is never at risk (issue
// #146, park in place). A hold armed over an empty rail catches nothing
// this Stop cancelled and everything the user steers afterwards: that
// steer is applied, then parked behind a gate only turn/start, turn/queue,
// drainAsSteer or promote can clear (issue #710). So the hold is assigned,
// never merely set: it is a total function of what is actually parked.
func ReserveStop(snapshot *mutationstore.Snapshot, record *mutationstore.Record, sample StopSample) {
	if snapshot.InterruptFence != nil {
		mutationstore.Reject(record, appwire.Conflict("turn interrupt is already pending"))
		return
	}
	if isQuiesced(sample.Running, snapshot.ActiveTurnID) {
		mutationstore.Reject(record, appwire.TurnNotRunning())
		return
	}
	target := snapshot.ActiveTurnID
	if (sample.Processing || sample.ExecutionRunning) && activeTurnIsUnrunReservation(snapshot) {
		target = ""
		if sample.ExecutionRunning && sample.ExecutionTurnID != "" &&
			!pendingTurnIsUnrunReservation(snapshot, sample.ExecutionTurnID) {
			target = sample.ExecutionTurnID
		}
	}
	record.StableTurnID = target
	record.ExecutionState = "interruptRequested"
	snapshot.InterruptFence = &mutationstore.InterruptFence{
		ClientMutationID: record.ClientMutationID,
		ExpectedTurnID:   target,
	}
	snapshot.QueueHeld = true
	snapshot.SteeringHeld = steeringPending(snapshot)
}

// isQuiesced is the one answer to "has this owner stopped doing anything",
// and it is the precondition every session-scoped control mutation consults.
// Control mutations name no turn, so an id the client happens to hold is
// never the question; whether there is work to act on is.
//
// It takes TWO facts because there is a window where each is false on its
// own and the owner is nonetheless working:
//
//   - running: the owner has entered processing, or has work queued that
//     will resume it without the user.
//   - claimedTurnID: a turn accepted by turn/start and claimed by the
//     drain loop, which has not completed. Between the claim and processing
//     lies every turn's PRE-TURN WORK, and throughout it an owner can
//     still report itself settled while the daemon reports the thread
//     active (kata vewa).
//
// The two facts are sampled separately, and must be: the running fact
// reaches for locks the mutation-store serializer may never wait on, so it
// cannot be read from inside the serialized callback that reads the
// snapshot. The daemon's own status projection is this same predicate
// projected onto what it can see, so the status the wire publishes, the
// capabilities beside it, and the precondition that decides whether a Stop
// lands cannot disagree.
func isQuiesced(running bool, claimedTurnID string) bool {
	return !running && strings.TrimSpace(claimedTurnID) == ""
}

// activeTurnIsUnrunReservation reports whether the durable active turn names
// a mutation that was accepted but never claimed: the reserved slot an
// unnamed continuation runs beside. A claimed or incorporated mutation owns
// the slot as the turn that is running, even when recovery runs it under a
// fresh execution id, and its pending name is the one finalization must
// match.
func activeTurnIsUnrunReservation(snapshot *mutationstore.Snapshot) bool {
	return pendingTurnIsUnrunReservation(snapshot, snapshot.ActiveTurnID)
}

// pendingTurnIsUnrunReservation reports whether turnID names a mutation that
// was accepted but never claimed. Such a pending execution has not started,
// so a Stop must not retire it as the turn it cancelled.
func pendingTurnIsUnrunReservation(snapshot *mutationstore.Snapshot, turnID string) bool {
	if turnID == "" {
		return false
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.TurnID == turnID {
			return pending.ExecutionState == "accepted"
		}
	}
	return false
}

// steeringPending reports whether the durable store holds steering that
// could still be delivered, which is the steering a Stop has something to
// park: daemon steering, or a client steer accepted in the store until its
// transcript append is recorded (FinalizeSteering). A steer is pending from
// its acceptance until that record, a turn appending it included: if the
// append fails the steer is still deliverable and still needs parking, and
// once it lands the steer is gone and ReconcileSteering releases a hold that
// named it.
func steeringPending(snapshot *mutationstore.Snapshot) bool {
	if len(snapshot.DaemonSteering) > 0 {
		return true
	}
	for _, id := range snapshot.SteeringOrder {
		if pending, ok := snapshot.PendingExecutions[id]; ok && pending.ExecutionState == "accepted" {
			return true
		}
	}
	return false
}

// InterruptResponseFromRecord rebuilds the response a settled Stop replays.
// The receipt's projection state comes from the record, so the durable
// record and the serialized receipt are the same fact.
func InterruptResponseFromRecord(
	record mutationstore.Record,
	disposition appwire.MutationDisposition,
) (appwire.TurnInterruptResponse, error) {
	var response appwire.TurnInterruptResponse
	if err := mutationstore.ReplayResult(record, &response); err != nil {
		return response, err
	}
	response.Receipt.Disposition = disposition
	response.Receipt.ProjectionState = record.ProjectionState
	return response, nil
}

// FinalizeInterrupt settles the fence a Stop left: every user turn naming
// the cancelled turn is retired as interrupted, and pending client steering
// goes through ReconcileSteering with stopping set: a steer the transcript
// holds (recorded, the caller's sample of the in-flight set) is finalized,
// and every other is parked, the way a queued message a Stop returns is
// (wms7) -- a steer the cancelled turn never recorded, whether a carrier
// claim it landed on before the carrier drained it or an append that failed
// under it, is still accepted in the store and waits for the user's next
// run. Steering entries are never retired here.
//
// It reports whether it put a claimed queue entry back on the queue. The
// caller owns the reflection that makes that message visible, because only
// the caller knows whether the queue may be woken: a Stop parks the queue, so
// the interrupt path reflects the returned message without waking it.
//
// It is a pure function of the snapshot: everything it needs about live work
// is sampled by the caller BEFORE the store serializer and handed in. The
// serializer never waits on the owner's lock, and the transcript scan that
// would take it is exactly such a wait. recorded answers the terminal state
// of a steer the transcript holds, or "" for one it does not, and
// claimedRecorded names the claimed queue entries whose user turn the
// transcript already holds.
func FinalizeInterrupt(
	snapshot *mutationstore.Snapshot,
	threadID string,
	recorded func(string) string,
	claimedRecorded map[string]bool,
) (returned bool, err error) {
	fence := snapshot.InterruptFence
	if fence == nil {
		return false, nil
	}
	record, ok := snapshot.Journal[fence.ClientMutationID]
	if !ok {
		return false, fmt.Errorf("interrupt fence %q has no journal record", fence.ClientMutationID)
	}
	ReconcileSteering(snapshot, recorded, true)
	for id, pending := range snapshot.PendingExecutions {
		if pending.TurnID != fence.ExpectedTurnID {
			continue
		}
		if slices.Contains(snapshot.SteeringOrder, id) {
			continue
		}
		target, ok := snapshot.Journal[id]
		if !ok {
			return false, fmt.Errorf("interrupt target %q has no journal record", id)
		}
		// A queue entry claimed and never incorporated did not run: the Stop
		// cancelled a turn that recorded nothing. Retiring it as interrupted
		// would drop a durably accepted message (and its turn id would pin
		// ActiveTurnID), so it goes back to the queue the way turn completion
		// returns a claimed queue turn a cancellation ended. The queue is held
		// by this Stop, so the returned message waits rather than auto-running.
		//
		// "claimed" alone does not mean "never recorded": the user-input turn
		// is written to the transcript before its incorporation mark, so a mark
		// that failed leaves a claimed execution whose turn is already on disk.
		// Requeueing that one would append and run it twice. The transcript
		// itself decides -- not the store's mark, which is exactly what failed --
		// and a recorded claim falls through to the interrupted retirement
		// below. The fact is sampled by the caller, outside this serializer.
		if pending.Method == mutationstore.MethodQueue && pending.ExecutionState == "claimed" &&
			!claimedRecorded[id] {
			if returnErr := ReturnClaimedQueued(snapshot, id, pending, &target); returnErr != nil {
				return false, returnErr
			}
			target.ExecutionState = "accepted"
			snapshot.Journal[id] = target
			snapshot.QueueRevision++
			returned = true
			continue
		}
		target.OperationState = mutationstore.OperationTerminal
		target.ExecutionState = "interrupted"
		// reflected, not removed, and the choice is deliberate. An interrupt
		// ends the turn these inputs were accepted into; it does not un-accept
		// them, and the transcript keeps whatever they produced before the
		// cancel landed. removed means "this input is gone, drop your optimistic
		// copy and show nothing", which would be a lie about input the owner
		// did act on. Both states retire the optimistic copy the same way in the
		// browser, so nothing observable pins this today -- the difference is
		// what the daemon is asserting, and it is asserting the input was
		// incorporated.
		target.ProjectionState = appwire.MutationProjectionReflected
		target.Payload = nil
		snapshot.Journal[id] = target
		delete(snapshot.PendingExecutions, id)
		delete(snapshot.BudgetReservations, id)
	}
	record.StableTurnID = fence.ExpectedTurnID
	response := appwire.TurnInterruptResponse{
		Receipt: mutationstore.Receipt(threadID, record, appwire.MutationDispositionApplied, mutationstore.AcceptedProjection(record.Method)),
	}
	result, err := json.Marshal(response)
	if err != nil {
		return returned, err
	}
	record.OperationState = mutationstore.OperationTerminal
	record.ExecutionState = "interrupted"
	// The durable record and the serialized receipt above come from the same
	// helper. InterruptResponseFromRecord overwrites the deserialized receipt
	// with this field on every replay, so a literal here would make the
	// receipt's own projection state dead and let the two drift silently.
	record.ProjectionState = mutationstore.AcceptedProjection(record.Method)
	record.Payload = nil
	record.Result = result
	snapshot.Journal[fence.ClientMutationID] = record
	snapshot.ActiveTurnID = ""
	snapshot.InterruptFence = nil
	return returned, nil
}

// ReconcileSteering is the one place that settles the durable state of
// client steering no turn is delivering: a Stop's finalization and a restore
// call it. A steer has one durable state, accepted, from its acceptance
// until FinalizeSteering records that its transcript append landed; the
// transcript is the only record of delivery, so there is nothing here to
// return or re-arm. recorded answers the terminal state the transcript's
// entry for a steer stands for, or "" for a steer it does not hold, and must
// come from a sample taken outside the store's serializer, never a
// transcript scan inside it. What the rules do:
//
//	0  a steer the transcript holds is retired to the terminal state its
//	   entry stands for -- "incorporated" for a steering turn, "failed" for
//	   a skill selection that could not be prepared: its append landed and
//	   only the store's write did not (a process that died in between, at
//	   restore; a store that refused the write, in this process).
//	1  an order entry with no pending execution is dropped: a remnant of a
//	   finalization that retired the steer (every retiring path nils the
//	   journal payload, so there is no input to rebuild it from). Left, it
//	   would sit at the head of the order and refuse the steering pop for
//	   everything behind it.
//	2  a Stop parks every accepted steer, the way a queued message a Stop
//	   returns is parked (wms7): the user's next run carries it. Restore is
//	   not a Stop and parks nothing.
//	H  a hold naming no pending steer is released. A Stop arms the hold for
//	   whatever was pending at its acceptance; the steer a cancelled carrier
//	   appended in time is gone by finalization, and a hold naming nothing
//	   swallows the next steer the user sends (#710). Release only, never
//	   arm.
//
// The active-turn slot is not this function's: a carrier claim the process
// died under is released at load by the owner's recovery, and in this
// process by the claimant's own deferred release.
func ReconcileSteering(snapshot *mutationstore.Snapshot, recorded func(clientMutationID string) string, stopping bool) {
	for _, id := range slices.Clone(snapshot.SteeringOrder) {
		if _, ok := snapshot.PendingExecutions[id]; !ok {
			RemoveSteeringOrder(snapshot, id)
		} else if state := recorded(id); state != "" {
			FinalizeSteering(snapshot, id, state)
		}
	}
	pending := steeringPending(snapshot)
	if stopping && pending {
		snapshot.SteeringHeld = true
	}
	if !pending {
		snapshot.SteeringHeld = false
	}
}

// ReconcileRecoveredSteering applies transcript steering evidence to a
// recovered snapshot: an order entry with no pending execution is dropped, a
// pending steer whose evidence records a terminal state is finalized, and
// daemon steering whose entry the transcript records is removed. recorded
// returns the terminal state ("failed" or "incorporated") for a mutation or
// daemon steering id; an absent or empty state leaves it pending. Holds are left
// as they were. Daemon steering has no journal record: a transcript row proves
// it reached the harness, so it is not delivered a second time.
func ReconcileRecoveredSteering(snapshot *mutationstore.Snapshot, recorded func(string) string) {
	for _, id := range slices.Clone(snapshot.SteeringOrder) {
		if _, ok := snapshot.PendingExecutions[id]; !ok {
			RemoveSteeringOrder(snapshot, id)
			continue
		}
		if state := recorded(id); state != "" {
			FinalizeSteering(snapshot, id, state)
		}
	}
	snapshot.DaemonSteering = slices.DeleteFunc(snapshot.DaemonSteering, func(entry mutationstore.DaemonSteering) bool {
		return recorded(entry.ID) != ""
	})
}

// FinalizeSteering retires a steer the transcript holds to its terminal
// state -- "incorporated" for a steering turn, "failed" for a recorded
// selection failure -- and takes it out of the pending executions and the
// steering order. The owner's write at the transcript append and the
// steering table's marking of what the transcript already holds share it.
func FinalizeSteering(snapshot *mutationstore.Snapshot, clientMutationID, terminalState string) {
	record := snapshot.Journal[clientMutationID]
	record.OperationState = mutationstore.OperationTerminal
	record.ExecutionState = terminalState
	record.ProjectionState = appwire.MutationProjectionReflected
	mutationstore.SettlePeerMessagePayloadHash(&record)
	record.Payload = nil
	snapshot.Journal[clientMutationID] = record
	delete(snapshot.PendingExecutions, clientMutationID)
	RemoveSteeringOrder(snapshot, clientMutationID)
}

// RemoveSteeringOrder takes clientMutationID out of the steering order, or
// does nothing when the order does not name it.
func RemoveSteeringOrder(snapshot *mutationstore.Snapshot, clientMutationID string) {
	for i, id := range snapshot.SteeringOrder {
		if id == clientMutationID {
			snapshot.SteeringOrder = append(snapshot.SteeringOrder[:i], snapshot.SteeringOrder[i+1:]...)
			return
		}
	}
}

// ReturnClaimedQueued puts a claimed queue entry back the way its pop found
// it: at the head of the input queue, holding the turn budget the claim
// consumed, and no longer naming a running turn.
//
// It runs from several places and each is load-bearing. At startup it
// recovers a claim whose process died. At turn completion and a Stop's
// finalization it recovers a claim whose turn returned before incorporating
// anything -- which is what a cancelled context does, and a Stop is what
// cancels it. Without them, the message leaves the queue, never runs, and its
// turn id pins ActiveTurnID for the life of the process, so no steer gets a
// carrier and no turn of the daemon's own gets a name (katas e519 + nss1).
//
// The record goes back to the not-yet-visible projection a fresh queue entry
// starts in, not the reflected state a genuine incorporation earns: nothing
// was written to the transcript, so a client told "reflected" would drop its
// optimistic copy with nothing authoritative to replace it. Callers own the
// queue revision and the runtime reflection: both must reflect afterwards,
// since the process-local copy is what the queue depth and the queued-input
// wake read, so a message returned only here would be durably present and
// invisible.
func ReturnClaimedQueued(
	snapshot *mutationstore.Snapshot,
	clientMutationID string,
	pending appwire.PendingMutation,
	record *mutationstore.Record,
) error {
	if len(pending.QueueEntryIDs) != 1 {
		return fmt.Errorf("claimed queue mutation %q has %d queue entry IDs", clientMutationID, len(pending.QueueEntryIDs))
	}
	snapshot.InputQueue = append([]mutationstore.QueueEntry{{
		// The journal record is the durable author: the pending entry's copy
		// is empty after a restart until the codec restores it, but promotion
		// reads the queue entry, so a returned claim must keep the author.
		Actor:            record.Actor,
		ID:               pending.QueueEntryIDs[0],
		ClientMutationID: clientMutationID,
		Input:            mutationstore.CloneInput(pending.Input),
		Files:            slices.Clone(record.Files),
	}}, snapshot.InputQueue...)
	if snapshot.AcceptedTurns > 0 {
		snapshot.AcceptedTurns--
	}
	snapshot.BudgetReservations[clientMutationID] = mutationstore.BudgetReservation{TurnID: pending.TurnID, Slots: 1}
	delete(snapshot.PendingExecutions, clientMutationID)
	if snapshot.ActiveTurnID == pending.TurnID {
		snapshot.ActiveTurnID = ""
	}
	record.ProjectionState = mutationstore.AcceptedProjection(record.Method)
	return nil
}
