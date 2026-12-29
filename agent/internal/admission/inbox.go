// Package admission owns a session's accepted input and steering: the
// in-memory queues, which steers are in flight, whether a failed attempt
// parked pending steering, the turn ownership of daemon-added steering and the
// arrival marks a quota wait compares. The session keeps admission, lock
// coordination, Stop, ordering, persistence and publication; it calls these
// operations under its own lock.
package admission

import (
	"iter"
	"maps"
	"slices"

	"primeradiant.com/evener/agent/events"
)

// Inbox holds the in-memory input and steering queues and what the session
// knows about them. The session's mutex guards every field; the methods here
// take no lock of their own.
//
// Image is the session's image attachment payload. The inbox carries and
// counts images and never inspects them.
type Inbox[Image any] struct {
	// steeringQueue holds daemon- and client-authored steering waiting for a
	// drain, in arrival order. Each entry's turnOwner, when set, is paired
	// with visionTurnOwners so the turn that added it can take it back.
	steeringQueue []Steering[Image]
	// steeringInFlight holds the client steers PopSteering has taken out of
	// steeringQueue whose incorporation the store has not yet recorded
	// (the session finalizes one after the transcript append lands). The
	// store keeps such a steer accepted until then, so
	// ReflectClientSteering must not put it back in the queue. The value is
	// "" while the append is in flight, and the steer's terminal state --
	// "incorporated", or "failed" for a skill selection that could not be
	// prepared -- once the transcript holds it and only the store's write
	// failed: recorded, and marked at the input's settle, the next wake, a
	// Stop or restore.
	steeringInFlight map[string]string
	// steeringParked is set when an attempt to run pending user steering
	// failed short of the model -- the append refused, the failure record
	// refused, the carrier claim's write refused -- and cleared by the next
	// wake sender (an accepted client mutation, attach, a store write that
	// landed). While set, a wake the daemon had already buffered before the
	// failure stands down instead of spending a second attempt on the same
	// steer, and no autonomous turn runs while the steer is queued
	// (SteeringParkedNow gates the drain ladder's notification and goal
	// rungs, a deferred continuation and the entry gate for a
	// daemon-started notification or continuation) so nothing drains it
	// under a turn id that is not its receipt's.
	steeringParked bool
	// visionTurnOwners lists the owners of turn-owned steering entries
	// still in steeringQueue; empty when none.
	visionTurnOwners []*TurnOwner
	// inputQueue holds messages submitted while a turn is in flight, to run
	// as a fresh user turn once the active turn completes or, when the
	// session collapses them, as one steering message sent to that turn.
	// Each entry carries text plus any attached images so the composer can
	// queue image-bearing messages alongside text.
	inputQueue []Input[Image]
	// steerArrivals counts accepted user steering and steerArrivalsDrained
	// is its value as the latest steering drain began, so a wait can tell a
	// steer that may not be in its request.
	steerArrivals        uint64
	steerArrivalsDrained uint64
}

// AppendSteering adds entry at the tail of the steering queue.
func (in *Inbox[Image]) AppendSteering(entry Steering[Image]) {
	in.steeringQueue = append(in.steeringQueue, entry)
}

// AppendTurnOwnedSteering adds entry at the tail of the steering queue on
// behalf of owner, so the turn that owns it can take it back.
func (in *Inbox[Image]) AppendTurnOwnedSteering(entry Steering[Image], owner *TurnOwner) {
	entry.turnOwner = owner
	in.steeringQueue = append(in.steeringQueue, entry)
	in.visionTurnOwners = append(in.visionTurnOwners, owner)
}

// PrependSteering puts entries at the head of the steering queue, in order.
func (in *Inbox[Image]) PrependSteering(entries []Steering[Image]) {
	in.steeringQueue = append(append([]Steering[Image]{}, entries...), in.steeringQueue...)
}

// ReplaceSteering makes entries the whole steering queue, as a restore from
// a persisted queue does. Entries removed by the replacement take their turn
// ownership with them.
func (in *Inbox[Image]) ReplaceSteering(entries []Steering[Image]) {
	in.steeringQueue = entries
	in.visionTurnOwners = nil
}

// RemoveTurnOwnedSteering removes the steering entries whose turn owners a
// turn registered and forgets that list. It reports whether it had owners to
// remove, which is when the caller owes the queue snapshot.
func (in *Inbox[Image]) RemoveTurnOwnedSteering() bool {
	if len(in.visionTurnOwners) == 0 {
		return false
	}
	owners := make(map[*TurnOwner]struct{}, len(in.visionTurnOwners))
	for _, owner := range in.visionTurnOwners {
		owners[owner] = struct{}{}
	}
	filtered := in.steeringQueue[:0]
	for _, entry := range in.steeringQueue {
		if _, ok := owners[entry.turnOwner]; !ok {
			filtered = append(filtered, entry)
		}
	}
	in.steeringQueue = filtered
	in.visionTurnOwners = nil
	return true
}

// ClearTurnOwnedSteering forgets the registered turn owners and leaves the
// queue as it is.
func (in *Inbox[Image]) ClearTurnOwnedSteering() {
	in.visionTurnOwners = nil
}

// TurnOwnerCount is the number of queued steering entries a turn owns.
func (in *Inbox[Image]) TurnOwnerCount() int {
	return len(in.visionTurnOwners)
}

// DrainSteering takes every queued steering entry and starts a new drain for
// the quota wait's arrival mark.
func (in *Inbox[Image]) DrainSteering() []Steering[Image] {
	in.NoteSteeringDrain()
	if len(in.steeringQueue) == 0 {
		return nil
	}
	out := append([]Steering[Image]{}, in.steeringQueue...)
	in.steeringQueue = nil
	return out
}

// SteeringSnapshot copies the steering queue for a caller that releases the
// session lock before using it. An empty queue yields nil.
func (in *Inbox[Image]) SteeringSnapshot() []Steering[Image] {
	return slices.Clone(in.steeringQueue)
}

// SteeringDepth is the number of queued steering entries.
func (in *Inbox[Image]) SteeringDepth() int {
	return len(in.steeringQueue)
}

// PopSteering selects and removes the first queued steering entry that holds
// does not keep, leaving held entries queued in their order. A client steer
// is marked in flight before it is consumed.
func (in *Inbox[Image]) PopSteering(holds Holds) (Steering[Image], bool) {
	head := slices.IndexFunc(in.steeringQueue, func(msg Steering[Image]) bool { return !holds.Keep(msg) })
	if head < 0 {
		return Steering[Image]{}, false
	}
	entry := in.steeringQueue[head]
	if head == 0 {
		in.steeringQueue = in.steeringQueue[1:]
	} else {
		in.steeringQueue = slices.Delete(in.steeringQueue, head, head+1)
	}
	if entry.ClientMutationID != "" {
		if in.steeringInFlight == nil {
			in.steeringInFlight = map[string]string{}
		}
		in.steeringInFlight[entry.ClientMutationID] = ""
	}
	return entry, true
}

// SteeringLanded ends a client steer's in-flight window.
func (in *Inbox[Image]) SteeringLanded(clientMutationID string) {
	delete(in.steeringInFlight, clientMutationID)
}

// MarkSteeringRecorded notes that an in-flight steer's transcript append
// landed and only the store's write did not.
func (in *Inbox[Image]) MarkSteeringRecorded(clientMutationID, terminalState string) {
	in.steeringInFlight[clientMutationID] = terminalState
}

// InFlightState reports whether a client steer is in flight and, once its
// transcript append landed, its terminal state.
func (in *Inbox[Image]) InFlightState(clientMutationID string) (state string, inFlight bool) {
	state, inFlight = in.steeringInFlight[clientMutationID]
	return state, inFlight
}

// InFlightSnapshot copies every in-flight steer and its state.
func (in *Inbox[Image]) InFlightSnapshot() map[string]string {
	return maps.Clone(in.steeringInFlight)
}

// RecordedSteeringAwaitingMark samples the in-flight steers whose transcript
// append landed and whose terminal state awaits a store write. The ids come
// first and the states map each to its terminal state.
func (in *Inbox[Image]) RecordedSteeringAwaitingMark() (ids []string, states map[string]string) {
	states = map[string]string{}
	for id, state := range in.steeringInFlight {
		if state != "" {
			states[id] = state
			ids = append(ids, id)
		}
	}
	return ids, states
}

func (in *Inbox[Image]) ParkSteering() {
	in.steeringParked = true
}

func (in *Inbox[Image]) UnparkSteering() {
	in.steeringParked = false
}

// SteeringParkedNow reports whether parked steering still waits in the
// queue.
func (in *Inbox[Image]) SteeringParkedNow(askPending bool) bool {
	return in.steeringParked && in.HasPendingUserSteering(askPending)
}

// NoteSteerArrival records one accepted user steer for a waiting quota call.
func (in *Inbox[Image]) NoteSteerArrival() {
	in.steerArrivals++
}

// NoteSteeringDrain records that a steering drain begins: user steering
// accepted before now is in the drain, already delivered, or parked by a
// Stop.
func (in *Inbox[Image]) NoteSteeringDrain() {
	in.steerArrivalsDrained = in.steerArrivals
}

// SteerArrivedSinceDrain reports whether user steering arrived after the
// latest steering drain began.
func (in *Inbox[Image]) SteerArrivedSinceDrain() bool {
	return in.steerArrivals != in.steerArrivalsDrained
}

// DaemonSteeringPrefix snapshots the daemon-authored prefix of the steering
// queue, which ends before its first client steer.
func (in *Inbox[Image]) DaemonSteeringPrefix() []Steering[Image] {
	daemon := make([]Steering[Image], 0, len(in.steeringQueue))
	for _, msg := range in.steeringQueue {
		if msg.ClientMutationID != "" {
			break
		}
		daemon = append(daemon, msg)
	}
	return daemon
}

// ReflectClientSteering rebuilds the steering queue from its daemon-authored
// entries and the accepted client steers the store holds, keeping daemon
// entries ahead of the client steers in the store's order.
func (in *Inbox[Image]) ReflectClientSteering(client []Steering[Image]) {
	daemon := in.steeringQueue[:0]
	for _, entry := range in.steeringQueue {
		if entry.ClientMutationID == "" {
			daemon = append(daemon, entry)
		}
	}
	for _, entry := range client {
		// A steer a turn has popped and is appending is accepted in the
		// store until its incorporation lands; it is not back in the queue.
		if _, inFlight := in.steeringInFlight[entry.ClientMutationID]; !inFlight {
			daemon = append(daemon, entry)
		}
	}
	in.steeringQueue = daemon
}

// PendingSchemaKeys yields, newest entry first, the deferred-tool schema
// disclosure keys each queued steering carries. Iteration may stop early.
func (in *Inbox[Image]) PendingSchemaKeys() iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		for i := range slices.Backward(in.steeringQueue) {
			if !yield(in.steeringQueue[i].SchemaDisclosureKeys) {
				return
			}
		}
	}
}

// HasPendingUserSteering reports whether any queued steering came from the
// human rather than the daemon, or from another session while askPending is
// false. Only that kind justifies starting a turn to carry it.
func (in *Inbox[Image]) HasPendingUserSteering(askPending bool) bool {
	for _, msg := range in.steeringQueue {
		if msg.Source == events.SteeringSourceUser {
			return true
		}
		if msg.Source == events.SteeringSourcePeer && !askPending {
			return true
		}
	}
	return false
}

// AppendInput adds entry at the tail of the input queue.
func (in *Inbox[Image]) AppendInput(entry Input[Image]) {
	in.inputQueue = append(in.inputQueue, entry)
}

// PrependInput puts entry at the head of the input queue.
func (in *Inbox[Image]) PrependInput(entry Input[Image]) {
	in.inputQueue = append([]Input[Image]{entry}, in.inputQueue...)
}

// ReflectClientInput makes entries the whole input queue, as the durable
// client-mutation projection reflected into a live session does.
func (in *Inbox[Image]) ReflectClientInput(entries []Input[Image]) {
	in.inputQueue = entries
}

// InputDepth is the number of queued inputs.
func (in *Inbox[Image]) InputDepth() int {
	return len(in.inputQueue)
}

// HasQueued reports whether any input or steering entry is queued.
func (in *Inbox[Image]) HasQueued() bool {
	return len(in.inputQueue) != 0 || len(in.steeringQueue) != 0
}

// InputsSnapshot copies the input queue. An empty queue yields nil.
func (in *Inbox[Image]) InputsSnapshot() []Input[Image] {
	return slices.Clone(in.inputQueue)
}
