package delegatestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
)

var (
	// ErrDelegateExists is returned when an event creates a delegate that is
	// already in the state.
	ErrDelegateExists = errors.New("delegate already exists")
	// ErrDelegateNotFound is returned when an event names a delegate (or a
	// parent delegate) that is not in the state.
	ErrDelegateNotFound = errors.New("delegate does not exist")
)

func Fold(events []Event) (State, error) {
	state := make(State)
	for i, event := range events {
		if err := foldEvent(state, event, i+1, applyWithProjectionRevisions); err != nil {
			return nil, err
		}
	}
	return state, nil
}

// The state is unpublished; any failure discards it instead of rolling
// back a transaction by cloning every aggregate for every event.
func foldEvent(state State, event Event, want int, apply func(State, Event) error) error {
	if event.Seq != uint64(want) {
		return fmt.Errorf("delegate event sequence %d, want %d", event.Seq, want)
	}
	if err := validateEventEnvelope(event); err != nil {
		return fmt.Errorf("delegate event %d: %w", event.Seq, err)
	}
	if err := apply(state, event); err != nil {
		return fmt.Errorf("delegate event %d: %w", event.Seq, err)
	}
	return nil
}

func Apply(state State, event Event) error {
	if state == nil {
		return errors.New("delegate state is nil")
	}
	if err := validateEventEnvelope(event); err != nil {
		return err
	}

	// Only the aggregates the event can reach are cloned, diffed and, on a
	// rejected event, restored; every other aggregate keeps its pointer.
	// Callers may hand Apply a shallow copy of a state another reader still
	// holds (extendHistoricalDelegateFold), so an aggregate is never written
	// through the pointer the caller's state shares.
	touched := touchedDelegates(state, event)
	previous := make(map[string]*Aggregate, len(touched))
	before := make(map[string]publicProjection, len(touched))
	for _, id := range touched {
		aggregate, existed := state[id]
		if !existed {
			continue
		}
		if aggregate == nil {
			return fmt.Errorf("delegate %q aggregate is nil", id)
		}
		previous[id] = aggregate
		before[id] = aggregate.publicProjection()
		state[id] = cloneAggregate(aggregate)
	}
	if err := applyEvent(state, event); err != nil {
		for _, id := range touched {
			if aggregate, existed := previous[id]; existed {
				state[id] = aggregate
			} else {
				delete(state, id)
			}
		}
		return err
	}
	for _, id := range touched {
		aggregate := state[id]
		original, existed := previous[id]
		if !existed {
			aggregate.ProjectionRevision = 1
			continue
		}
		aggregate.ProjectionRevision = original.ProjectionRevision
		if !reflect.DeepEqual(before[id], aggregate.publicProjection()) {
			aggregate.ProjectionRevision++
		}
	}
	return nil
}

// applyWithProjectionRevisions mutates privately owned state after envelope
// validation. Apply owns a transaction copy; Fold owns its unpublished result.
// Only the aggregates the event can reach are projected, normalized and
// revisioned, exactly as Apply's touched-only transaction touches them; every
// other aggregate keeps its pointer, projection and revision untouched.
// Previous projections come from the state before the event: cloning may
// normalize caller-supplied empty descriptor slices, which itself changes the
// projection.
func applyWithProjectionRevisions(state State, event Event) error {
	touched := touchedDelegates(state, event)
	before := make(map[string]publicProjection, len(touched))
	for _, id := range touched {
		aggregate, existed := state[id]
		if !existed {
			continue
		}
		if aggregate == nil {
			return fmt.Errorf("delegate %q aggregate is nil", id)
		}
		before[id] = aggregate.publicProjection()
		// Preserve the empty-slice representation Apply's transaction copy gives
		// every aggregate it clones: pending_deliveries and pending_attention are
		// omitempty, so nil and empty serialize identically, but they differ under
		// reflect.DeepEqual.
		if aggregate.PendingDeliveries == nil {
			aggregate.PendingDeliveries = make([]PendingDelivery, 0)
		}
		if aggregate.PendingAttention == nil {
			aggregate.PendingAttention = make([]PendingAttention, 0)
		}
	}
	if err := applyEvent(state, event); err != nil {
		return err
	}
	for _, id := range touched {
		aggregate := state[id]
		previous, existed := before[id]
		if !existed {
			aggregate.ProjectionRevision = 1
			continue
		}
		if !reflect.DeepEqual(previous, aggregate.publicProjection()) {
			aggregate.ProjectionRevision++
		}
	}
	return nil
}

// touchedDelegates lists every aggregate applyEvent may write for event. Most
// events reach only their own delegate; resumability closure and a subtree
// stop request reach the target and its descendants; a subtree stop
// completion reaches the delegates the stop covered and any delegate holding a
// delivery one of them owns. The kinds that
// walk the whole state also list its nil entries, so Apply rejects them
// before an apply function dereferences one.
func touchedDelegates(state State, event Event) []string {
	switch event.Kind {
	case EventDelegateResumabilityClosed, EventDelegateSubtreeStopRequested:
		var ids []string
		for id, aggregate := range state {
			if aggregate == nil || isDelegateOrDescendant(state, id, event.DelegateID) {
				ids = append(ids, id)
			}
		}
		return ids
	case EventDelegateSubtreeStopCompleted:
		requestSeq := event.SubtreeStopCompleted.RequestSeq
		var ids []string
		for id, aggregate := range state {
			if aggregate == nil || aggregate.PendingStopSeq == requestSeq || holdsDeliveryOwnedByStop(state, aggregate, requestSeq) {
				ids = append(ids, id)
			}
		}
		return ids
	case EventDelegateAdmissionRecorded:
		// An admission receipt describes state outside the aggregate, so it
		// touches no delegate and bumps no projection revision.
		return nil
	default:
		return []string{event.DelegateID}
	}
}

// holdsDeliveryOwnedByStop reports whether a delivery pending on aggregate is
// owned by a delegate the stop request covers.
func holdsDeliveryOwnedByStop(state State, aggregate *Aggregate, requestSeq uint64) bool {
	return slices.ContainsFunc(aggregate.PendingDeliveries, func(delivery PendingDelivery) bool {
		owner := state[delivery.OwnerDelegateID]
		return owner != nil && owner.PendingStopSeq == requestSeq
	})
}

// eventKindSpec is the single per-kind description of a delegate journal
// event: how to see whether its payload is attached, how to deep-clone that
// payload, and how to apply it. validateEventEnvelope, cloneEvent and
// applyEvent all walk eventKindSpecs, so a new kind is one row here instead of
// an edit to five hand-kept lists.
//
// present is a bool rather than an any-returning accessor on purpose: a nil
// *Payload stored in any is a non-nil interface, and that shape would let a
// missing payload count as present and accept a foreign payload on a durable
// journal event.
type eventKindSpec struct {
	kind    EventKind
	present func(*Event) bool
	clone   func(dst, src *Event)
	apply   func(State, Event) error
}

// clonePointee replaces *dst with a copy of *src's pointee when present. Kinds
// whose payload holds no nested mutable state use it so the "copy the struct
// and take its address" rule has one home.
func clonePointee[T any](dst, src **T) {
	if *src == nil {
		return
	}
	payload := **src
	*dst = &payload
}

// eventKindSpecs is every delegate journal event kind, in Event payload-field
// order.
var eventKindSpecs = []eventKindSpec{
	{
		kind:    EventDelegateCreated,
		present: func(event *Event) bool { return event.Created != nil },
		clone: func(dst, src *Event) {
			if src.Created != nil {
				dst.Created = &DelegateCreated{Descriptor: cloneDescriptor(src.Created.Descriptor)}
			}
		},
		apply: applyCreated,
	},
	{
		kind:    EventDelegateRunStarted,
		present: func(event *Event) bool { return event.RunStarted != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.RunStarted, &src.RunStarted) },
		apply:   applyRunStarted,
	},
	{
		kind:    EventDelegateTerminalPrepared,
		present: func(event *Event) bool { return event.TerminalPrepared != nil },
		clone: func(dst, src *Event) {
			if src.TerminalPrepared != nil {
				payload := *src.TerminalPrepared
				payload.Packet = *cloneTerminalPacket(&src.TerminalPrepared.Packet)
				dst.TerminalPrepared = &payload
			}
		},
		apply: applyTerminalPrepared,
	},
	{
		kind:    EventDelegateRunFinished,
		present: func(event *Event) bool { return event.RunFinished != nil },
		clone: func(dst, src *Event) {
			if src.RunFinished != nil {
				payload := *src.RunFinished
				payload.Outcome = *cloneOutcome(&src.RunFinished.Outcome)
				payload.Packet = cloneTerminalPacket(src.RunFinished.Packet)
				dst.RunFinished = &payload
			}
		},
		apply: applyRunFinished,
	},
	{
		kind:    EventDelegateResumabilityClosed,
		present: func(event *Event) bool { return event.ResumabilityClosed != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.ResumabilityClosed, &src.ResumabilityClosed) },
		apply:   applyResumabilityClosed,
	},
	{
		kind:    EventDelegateSubtreeStopRequested,
		present: func(event *Event) bool { return event.SubtreeStopRequested != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.SubtreeStopRequested, &src.SubtreeStopRequested) },
		apply:   applySubtreeStopRequested,
	},
	{
		kind:    EventDelegateSubtreeStopCompleted,
		present: func(event *Event) bool { return event.SubtreeStopCompleted != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.SubtreeStopCompleted, &src.SubtreeStopCompleted) },
		apply:   applySubtreeStopCompleted,
	},
	{
		kind:    EventDelegateDeliveryAcknowledged,
		present: func(event *Event) bool { return event.DeliveryAcknowledged != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.DeliveryAcknowledged, &src.DeliveryAcknowledged) },
		apply:   applyDeliveryAcknowledged,
	},
	{
		kind:    EventDelegateAttentionChanged,
		present: func(event *Event) bool { return event.AttentionChanged != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.AttentionChanged, &src.AttentionChanged) },
		apply:   applyAttentionChanged,
	},
	{
		kind:    EventDelegateUpdatePosted,
		present: func(event *Event) bool { return event.UpdatePosted != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.UpdatePosted, &src.UpdatePosted) },
		apply:   applyUpdatePosted,
	},
	{
		kind:    EventDelegateIntentStated,
		present: func(event *Event) bool { return event.IntentStated != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.IntentStated, &src.IntentStated) },
		apply:   applyIntentStated,
	},
	{
		kind:    EventDelegateAttentionHoldReleased,
		present: func(event *Event) bool { return event.AttentionHoldReleased != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.AttentionHoldReleased, &src.AttentionHoldReleased) },
		apply:   applyAttentionHoldReleased,
	},
	{
		kind:    EventDelegateAttentionQueued,
		present: func(event *Event) bool { return event.AttentionQueued != nil },
		clone: func(dst, src *Event) {
			clonePointee(&dst.AttentionQueued, &src.AttentionQueued)
			if dst.AttentionQueued != nil && dst.AttentionQueued.ReleaseHoldsThrough != nil {
				through := *dst.AttentionQueued.ReleaseHoldsThrough
				dst.AttentionQueued.ReleaseHoldsThrough = &through
			}
		},
		apply: applyAttentionQueued,
	},
	{
		kind:    EventDelegateAttentionResolved,
		present: func(event *Event) bool { return event.AttentionResolved != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.AttentionResolved, &src.AttentionResolved) },
		apply:   applyAttentionResolved,
	},
	{
		kind:    EventDelegateAttentionHeld,
		present: func(event *Event) bool { return event.AttentionHeld != nil },
		clone:   func(dst, src *Event) { clonePointee(&dst.AttentionHeld, &src.AttentionHeld) },
		apply:   applyAttentionHeld,
	},
	{
		kind:    EventDelegateAdmissionRecorded,
		present: func(event *Event) bool { return event.AdmissionRecorded != nil },
		clone: func(dst, src *Event) {
			if src.AdmissionRecorded != nil {
				payload := *src.AdmissionRecorded
				payload.Receipt = append([]byte(nil), src.AdmissionRecorded.Receipt...)
				dst.AdmissionRecorded = &payload
			}
		},
		apply: applyAdmissionRecorded,
	},
}

func eventKindSpecFor(kind EventKind) (eventKindSpec, bool) {
	for _, spec := range eventKindSpecs {
		if spec.kind == kind {
			return spec, true
		}
	}
	return eventKindSpec{}, false
}

func applyEvent(state State, event Event) error {
	spec, ok := eventKindSpecFor(event.Kind)
	if !ok {
		return fmt.Errorf("unknown delegate event kind %q", event.Kind)
	}
	return spec.apply(state, event)
}

func applyCreated(state State, event Event) error {
	if state[event.DelegateID] != nil {
		return fmt.Errorf("delegate %q: %w", event.DelegateID, ErrDelegateExists)
	}
	descriptor := cloneDescriptor(event.Created.Descriptor)
	if err := validateDescriptor(descriptor); err != nil {
		return fmt.Errorf("delegate_created: %w", err)
	}
	if descriptor.ParentDelegateID != "" && state[descriptor.ParentDelegateID] == nil {
		return fmt.Errorf("delegate_created: parent %q: %w", descriptor.ParentDelegateID, ErrDelegateNotFound)
	}
	state[event.DelegateID] = &Aggregate{
		CreatedAt:  event.TS,
		DelegateID: event.DelegateID,
		Descriptor: descriptor,
		Phase:      PhaseIdle,
		Resumable:  descriptor.Resumable,
	}
	if !descriptor.Resumable {
		state[event.DelegateID].Phase = PhaseClosed
	}
	return nil
}

func applyRunStarted(state State, event Event) error {
	aggregate, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	payload := event.RunStarted
	if payload.Generation != aggregate.Generation+1 {
		return fmt.Errorf("delegate %q run generation %d, want %d", event.DelegateID, payload.Generation, aggregate.Generation+1)
	}
	if !appwire.DelegateLifecycle().CanTransition(string(aggregate.Phase), string(PhaseRunning)) {
		return fmt.Errorf("delegate %q phase %q cannot start", event.DelegateID, aggregate.Phase)
	}
	if !aggregate.Resumable {
		return fmt.Errorf("delegate %q is not resumable", event.DelegateID)
	}
	if aggregate.PendingStopSeq != 0 {
		return fmt.Errorf("delegate %q belongs to pending subtree stop %d", event.DelegateID, aggregate.PendingStopSeq)
	}
	if !validRunTrigger(payload.Trigger) {
		return fmt.Errorf("delegate %q has invalid run trigger %q", event.DelegateID, payload.Trigger)
	}
	if payload.StartedAt.IsZero() {
		return fmt.Errorf("delegate %q run start time is zero", event.DelegateID)
	}
	aggregate.Generation = payload.Generation
	aggregate.Trigger = payload.Trigger
	aggregate.Phase = PhaseRunning
	aggregate.CurrentRunOpen = true
	aggregate.InlineOnly = payload.InlineOnly
	aggregate.OwnerCellID = payload.OwnerCellID
	aggregate.OwnerCallID = payload.OwnerCallID
	aggregate.PreparedTerminal = nil
	aggregate.RunStartedAt = payload.StartedAt
	aggregate.LatestActivityAt = payload.StartedAt
	// A new generation starts with an empty line; the words of the run that
	// just ended never carry into the resumed run (the spec's per-generation
	// discipline).
	aggregate.LatestIntent = ""
	if payload.Trigger != TriggerAttention {
		// An explicit send is a newer event than any stop that quieted a row:
		// its generation presents the delegate's pending attention, so every
		// hold this delegate carried ends with the send.
		releaseAttentionHolds(aggregate)
	}
	// The start itself settles the projection the queue derives: a generation
	// that carries no rows presents what the transcript already resolved, so a
	// stale boolean from a pre-queue journal cannot outlive its start.
	recomputeNeedsAttention(state, event.DelegateID)
	return nil
}

func applyTerminalPrepared(state State, event Event) error {
	aggregate, err := requireExactOpenRun(state, event.DelegateID, event.TerminalPrepared.Generation)
	if err != nil {
		return err
	}
	if !appwire.DelegateLifecycle().CanTransition(string(aggregate.Phase), string(PhaseSettling)) {
		return fmt.Errorf("delegate %q phase %q cannot prepare terminal", event.DelegateID, aggregate.Phase)
	}
	if err := validateTerminalPacket(event.TerminalPrepared.Packet); err != nil {
		return fmt.Errorf("delegate %q terminal packet: %w", event.DelegateID, err)
	}
	aggregate.PreparedTerminal = cloneTerminalPacket(&event.TerminalPrepared.Packet)
	aggregate.Phase = PhaseSettling
	return nil
}

func applyRunFinished(state State, event Event) error {
	payload := event.RunFinished
	aggregate, err := requireExactOpenRun(state, event.DelegateID, payload.Generation)
	if err != nil {
		return err
	}
	if aggregate.Phase != PhaseRunning && aggregate.Phase != PhaseSettling && aggregate.Phase != PhaseStopping {
		return fmt.Errorf("delegate %q phase %q cannot finish", event.DelegateID, aggregate.Phase)
	}
	target := PhaseIdle
	if !aggregate.Resumable {
		target = PhaseClosed
	}
	if !appwire.DelegateLifecycle().CanTransition(string(aggregate.Phase), string(target)) {
		return fmt.Errorf("delegate %q phase %q cannot finish", event.DelegateID, aggregate.Phase)
	}
	if !validOutcomeStatus(payload.Outcome.Status) {
		return fmt.Errorf("delegate %q has invalid outcome %q", event.DelegateID, payload.Outcome.Status)
	}
	if err := validateOutcome(payload.Outcome); err != nil {
		return fmt.Errorf("delegate %q outcome: %w", event.DelegateID, err)
	}
	if payload.Outcome.EndedAt.IsZero() {
		return fmt.Errorf("delegate %q finish time is zero", event.DelegateID)
	}
	if !validDisposition(payload.Disposition) {
		return fmt.Errorf("delegate %q has invalid disposition %q", event.DelegateID, payload.Disposition)
	}

	stopping := aggregate.Phase == PhaseStopping
	packet := payload.Packet
	if packet == nil && aggregate.PreparedTerminal != nil {
		packet = aggregate.PreparedTerminal
	}
	if stopping {
		if payload.ObserverCallbackDelivered {
			return fmt.Errorf("delegate %q stopped finish cannot report observer callback", event.DelegateID)
		}
		outcome := payload.Outcome
		outcome.Status = OutcomeStopped
		outcome.Reason = ReasonStoppedByParent
		if !ownerCoveredByStop(state, aggregate) && !aggregate.InlineOnly {
			if payload.Packet == nil || payload.Packet.Kind != PacketTerminalError {
				// Bare, with no stopped outcome: changing it changes what old events fold to (#3114).
				packet = &TerminalPacket{Kind: PacketTerminalError, Message: json.RawMessage(`"stopped by parent"`)}
			}
			if err := validateTerminalPacket(*packet); err != nil {
				return fmt.Errorf("delegate %q stopped finish packet: %w", event.DelegateID, err)
			}
			if err := appendDelivery(aggregate, payload.DeliveryID, payload.Generation, packet); err != nil {
				return err
			}
		}
		aggregate.LatestOutcome = cloneOutcome(&outcome)
	} else {
		if err := validateFinishPacket(aggregate, payload, packet); err != nil {
			return err
		}
		outcome := payload.Outcome
		aggregate.LatestOutcome = cloneOutcome(&outcome)
		if payload.Disposition != DispositionCompletedNoAction && !payload.ObserverCallbackDelivered {
			if err := appendDelivery(aggregate, payload.DeliveryID, payload.Generation, packet); err != nil {
				return err
			}
		}
		aggregate.PreparedTerminal = nil
		if aggregate.Resumable {
			aggregate.Phase = PhaseIdle
		} else {
			aggregate.Phase = PhaseClosed
		}
	}
	aggregate.CurrentRunOpen = false
	aggregate.LatestActivityAt = payload.Outcome.EndedAt
	// The generation settled: retire its intent with the outcome, so the
	// frame field and the read field agree on a settled row.
	aggregate.LatestIntent = ""
	aggregate.LatestPacket = cloneTerminalPacket(packet)
	recomputeNeedsAttention(state, event.DelegateID)
	return nil
}

func applyResumabilityClosed(state State, event Event) error {
	if err := closeResumability(state, event); err != nil {
		return err
	}
	for id := range state {
		if isDelegateOrDescendant(state, id, event.DelegateID) {
			recomputeNeedsAttention(state, id)
		}
	}
	return nil
}

func closeResumability(state State, event Event) error {
	aggregate, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	if event.ResumabilityClosed.Reason == "" {
		return fmt.Errorf("delegate %q resumability close reason is empty", event.DelegateID)
	}
	if !aggregate.Resumable {
		return fmt.Errorf("delegate %q resumability is already closed", event.DelegateID)
	}
	aggregate.Resumable = false
	aggregate.NotResumableReason = event.ResumabilityClosed.Reason
	if aggregate.Phase == PhaseIdle {
		aggregate.Phase = PhaseClosed
	}
	return nil
}

func applySubtreeStopRequested(state State, event Event) error {
	return requestSubtreeStop(state, event, touchedDelegates(state, event))
}

func requestSubtreeStop(state State, event Event, members []string) error {
	if event.Seq == 0 {
		return errors.New("delegate subtree stop request sequence is zero")
	}
	payload := event.SubtreeStopRequested
	if payload.TargetDelegateID != event.DelegateID {
		return fmt.Errorf("delegate subtree stop target %q does not match delegate %q", payload.TargetDelegateID, event.DelegateID)
	}
	if _, err := requireAggregate(state, payload.TargetDelegateID); err != nil {
		return err
	}
	for _, id := range members {
		if seq := state[id].PendingStopSeq; seq != 0 {
			return fmt.Errorf("pending subtree stop %d already exists", seq)
		}
	}
	for _, id := range members {
		aggregate := state[id]
		aggregate.PendingStopSeq = event.Seq
		aggregate.PendingStopAt = event.TS
		if appwire.DelegateLifecycle().CanTransition(string(aggregate.Phase), string(PhaseStopping)) ||
			!appwire.DelegateLifecycle().HasState(string(aggregate.Phase)) {
			aggregate.Phase = PhaseStopping
		}
		recomputeNeedsAttention(state, id)
	}
	return nil
}

func applySubtreeStopCompleted(state State, event Event) error {
	payload := event.SubtreeStopCompleted
	if payload.RequestSeq == 0 {
		return errors.New("delegate subtree stop completion request sequence is zero")
	}
	target, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	if target.PendingStopSeq != payload.RequestSeq {
		return fmt.Errorf("delegate %q pending stop sequence %d, want %d", event.DelegateID, target.PendingStopSeq, payload.RequestSeq)
	}
	covered := make(map[string]bool)
	for id, aggregate := range state {
		if aggregate.PendingStopSeq != payload.RequestSeq {
			continue
		}
		if aggregate.CurrentRunOpen {
			return fmt.Errorf("delegate %q current run is still open", id)
		}
		covered[id] = true
	}
	if len(covered) == 0 {
		return fmt.Errorf("delegate subtree stop %d has no members", payload.RequestSeq)
	}

	for _, aggregate := range state {
		// Any other aggregate is shared with the accepted state, and the filter
		// below works in place.
		if !holdsDeliveryOwnedByStop(state, aggregate, payload.RequestSeq) {
			continue
		}
		kept := aggregate.PendingDeliveries[:0]
		for _, delivery := range aggregate.PendingDeliveries {
			if covered[delivery.OwnerDelegateID] {
				continue
			}
			kept = append(kept, delivery)
		}
		aggregate.PendingDeliveries = kept
	}
	for id := range covered {
		aggregate := state[id]
		aggregate.PendingStopSeq = 0
		aggregate.PendingStopAt = time.Time{}
		aggregate.PreparedTerminal = nil
		if aggregate.Resumable {
			aggregate.Phase = PhaseIdle
		} else {
			aggregate.Phase = PhaseClosed
		}
		recomputeNeedsAttention(state, id)
	}
	return nil
}

func applyDeliveryAcknowledged(state State, event Event) error {
	aggregate, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	deliveryID := event.DeliveryAcknowledged.DeliveryID
	if deliveryID == "" {
		return fmt.Errorf("delegate %q delivery acknowledgement id is empty", event.DelegateID)
	}
	if len(aggregate.PendingDeliveries) == 0 || aggregate.PendingDeliveries[0].DeliveryID != deliveryID {
		return fmt.Errorf("delegate %q delivery %q is not the pending head", event.DelegateID, deliveryID)
	}
	aggregate.PendingDeliveries = append([]PendingDelivery(nil), aggregate.PendingDeliveries[1:]...)
	return nil
}

func applyAttentionChanged(state State, event Event) error {
	aggregate, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	aggregate.NeedsAttention = event.AttentionChanged.NeedsAttention
	return nil
}

// applyAttentionHoldReleased records that a newer event ended the quiet a
// settled stop at payload.Generation held. The record names a settled
// generation, never one an open run is still writing or one that has not
// settled yet. A wake admitted while a successor run is open supersedes the
// generation before that run, so that generation is accepted and the open one
// is refused. A delivery's claim also carries the generation it was admitted
// in, and a later run can settle before the acknowledgment lands, so an older
// settled generation is accepted too: the field is monotonic, so every newer
// stop's quiet stays outside the record and stands. A stop that settles the
// open generation afterwards is still newer evidence than the wake, and its
// quiet must stand.
func applyAttentionHoldReleased(state State, event Event) error {
	payload := event.AttentionHoldReleased
	aggregate, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	settled := aggregate.SettledGeneration()
	if payload.Generation == 0 || settled == 0 {
		return fmt.Errorf("delegate %q attention hold release names no generation", event.DelegateID)
	}
	if payload.Generation > settled {
		return fmt.Errorf("delegate %q attention hold release names generation %d, which is newer than the settled generation", event.DelegateID, payload.Generation)
	}
	if payload.Generation > aggregate.AttentionHoldReleasedGeneration {
		aggregate.AttentionHoldReleasedGeneration = payload.Generation
	}
	return nil
}

func requireAttentionTarget(state State, event Event) (*Aggregate, error) {
	if event.Kind == EventDelegateAttentionQueued && event.AttentionQueued.AttentionID == "" {
		return nil, fmt.Errorf("delegate %q attention queue id is empty", event.DelegateID)
	}
	if event.Kind == EventDelegateAttentionResolved && event.AttentionResolved.AttentionID == "" {
		return nil, fmt.Errorf("delegate %q attention resolution id is empty", event.DelegateID)
	}
	return requireAggregate(state, event.DelegateID)
}

// applyAttentionQueued adds or updates one pending attention row. The row's
// identity keys it: queuing an existing id marks it committed, but never
// duplicates it. A committed row is a fresh wake, which is newer evidence than
// every stop that quieted a row, so it clears the delegate's holds.
func applyAttentionQueued(state State, event Event) error {
	aggregate, err := requireAttentionTarget(state, event)
	if err != nil {
		return err
	}
	payload := event.AttentionQueued
	if row := pendingAttentionRow(aggregate, payload.AttentionID); row != nil {
		row.Committed = row.Committed || payload.Committed
	} else {
		aggregate.PendingAttention = append(aggregate.PendingAttention, PendingAttention{
			AttentionID: payload.AttentionID,
			Committed:   payload.Committed,
		})
	}
	// A queued id is pending again, so the two sets stay disjoint even under an
	// arbitrary replay (a resolve before its queue event, or a requeue after a
	// resolution).
	delete(aggregate.ResolvedAttention, payload.AttentionID)
	if payload.Committed {
		if payload.ReleaseHoldsThrough == nil {
			releaseAttentionHolds(aggregate)
		} else {
			releaseAttentionHoldsThrough(aggregate, *payload.ReleaseHoldsThrough)
		}
	}
	recomputeNeedsAttention(state, event.DelegateID)
	return nil
}

// applyAttentionHeld stamps or releases the user-stop quiet on a delegate's
// pending rows. A row outside the queue is a no-op: the stop raced a
// resolution, and a hold on nothing must not resurrect it.
func applyAttentionHeld(state State, event Event) error {
	payload := event.AttentionHeld
	aggregate, err := requireAggregate(state, event.DelegateID)
	if err != nil {
		return err
	}
	if payload.AttentionID == "" {
		return fmt.Errorf("delegate %q attention hold id is empty", event.DelegateID)
	}
	if payload.Generation == 0 {
		return fmt.Errorf("delegate %q attention hold names no generation", event.DelegateID)
	}
	if row := pendingAttentionRow(aggregate, payload.AttentionID); row != nil && row.HeldThrough < payload.Generation {
		row.HeldThrough = payload.Generation
	}
	recomputeNeedsAttention(state, event.DelegateID)
	return nil
}

// applyAdmissionRecorded validates an ACP admission receipt. The receipt is a
// durable record of an admission the aggregate does not model, so it needs no
// delegate aggregate and writes no state.
func applyAdmissionRecorded(_ State, event Event) error {
	payload := event.AdmissionRecorded
	switch {
	case payload.Operation == "":
		return fmt.Errorf("delegate %q admission operation is empty", event.DelegateID)
	case payload.Key == "":
		return fmt.Errorf("delegate %q admission key is empty", event.DelegateID)
	case payload.Digest == "":
		return fmt.Errorf("delegate %q admission digest is empty", event.DelegateID)
	}
	return nil
}

// releaseAttentionHolds clears every hold on the delegate's queue.
func releaseAttentionHolds(aggregate *Aggregate) {
	for i := range aggregate.PendingAttention {
		row := &aggregate.PendingAttention[i]
		row.HeldThrough = 0
	}
}

// releaseAttentionHoldsThrough clears the holds an older wake supersedes: a
// row held at or below the claim-time settled generation. A newer stop's hold
// stands, so a deferred delivery acknowledged after that stop cannot present
// the row the stop withheld.
func releaseAttentionHoldsThrough(aggregate *Aggregate, through uint64) {
	for i := range aggregate.PendingAttention {
		row := &aggregate.PendingAttention[i]
		if row.HeldThrough != 0 && row.HeldThrough <= through {
			row.HeldThrough = 0
		}
	}
}

// applyAttentionResolved removes one attention row by identity, whatever its
// position in the queue. A resolution replayed after the row is gone is a
// no-op: the durable transcript resolution and the queue removal can land in
// separate batches, and replay must fold both the same way.
func applyAttentionResolved(state State, event Event) error {
	aggregate, err := requireAttentionTarget(state, event)
	if err != nil {
		return err
	}
	payload := event.AttentionResolved
	removePendingAttention(aggregate, payload.AttentionID)
	if aggregate.ResolvedAttention == nil {
		aggregate.ResolvedAttention = make(map[string]struct{})
	}
	aggregate.ResolvedAttention[payload.AttentionID] = struct{}{}
	recomputeNeedsAttention(state, event.DelegateID)
	return nil
}

// pendingAttentionRow returns the queued row with attentionID, or nil.
func pendingAttentionRow(aggregate *Aggregate, attentionID string) *PendingAttention {
	for i := range aggregate.PendingAttention {
		if aggregate.PendingAttention[i].AttentionID == attentionID {
			return &aggregate.PendingAttention[i]
		}
	}
	return nil
}

// removePendingAttention drops attentionID's row in place, keeping the queue's
// arrival order for every other row.
func removePendingAttention(aggregate *Aggregate, attentionID string) {
	kept := make([]PendingAttention, 0, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		if row.AttentionID == attentionID {
			continue
		}
		kept = append(kept, row)
	}
	aggregate.PendingAttention = kept
}

// recomputeNeedsAttention is the one projection of a delegate's pending
// attention queue. Every arm that changes PendingAttention — the queue's own
// events, the hold events and every lifecycle arm that ends eligibility —
// calls it, so the exported NeedsAttention flag can never disagree with the
// queue and the lifecycle state it is read with. Only an unheld row is
// runnable work: a stop-held row stays queued for a later release but raises
// no wake, so a delegate whose every row is quiet reads idle. Delegatestore
// cannot see the parent chain of the whole tree from one aggregate, so the
// walk lives here beside the flag it decides.
func recomputeNeedsAttention(state State, delegateID string) {
	aggregate := state[delegateID]
	if aggregate == nil {
		return
	}
	aggregate.NeedsAttention = hasUnheldPendingAttention(aggregate) && AttentionProjectionEligible(state, delegateID)
}

// hasUnheldPendingAttention reports whether aggregate holds a row an automatic
// drive may select. A stop-held row is queued but quiet.
func hasUnheldPendingAttention(aggregate *Aggregate) bool {
	if aggregate == nil {
		return false
	}
	for _, row := range aggregate.PendingAttention {
		if row.HeldThrough == 0 {
			return true
		}
	}
	return false
}

// AttentionProjectionEligible reports whether a delegate can still present
// pending attention: it is resumable, not stopping or closed, and no ancestor
// is permanently closed. A transient ancestor stop covers a descendant through
// its own PendingStopSeq instead.
func AttentionProjectionEligible(state State, delegateID string) bool {
	aggregate := state[delegateID]
	if aggregate == nil || !aggregate.Resumable || aggregate.PendingStopSeq != 0 || aggregate.Phase == PhaseClosed || aggregate.Phase == PhaseStopping {
		return false
	}
	seen := make(map[string]struct{})
	for ancestorID := aggregate.Descriptor.ParentDelegateID; ancestorID != ""; {
		if _, duplicate := seen[ancestorID]; duplicate {
			return false
		}
		seen[ancestorID] = struct{}{}
		ancestor := state[ancestorID]
		if ancestor == nil || !ancestor.Resumable {
			return false
		}
		ancestorID = ancestor.Descriptor.ParentDelegateID
	}
	return true
}

func applyUpdatePosted(state State, event Event) error {
	payload := event.UpdatePosted
	if event.Seq == 0 {
		return fmt.Errorf("delegate %q update sequence is zero", event.DelegateID)
	}
	aggregate, err := requireExactOpenRun(state, event.DelegateID, payload.Generation)
	if err != nil {
		return err
	}
	// Settling means the generation's report is prepared and nothing may land
	// behind it; stopping means a stop owns the generation.
	if aggregate.Phase != PhaseRunning {
		return fmt.Errorf("delegate %q phase %q cannot post an update", event.DelegateID, aggregate.Phase)
	}
	if strings.TrimSpace(payload.Message) == "" {
		return fmt.Errorf("delegate %q update message is empty", event.DelegateID)
	}
	message, err := json.Marshal(payload.Message)
	if err != nil {
		return fmt.Errorf("delegate %q update message: %w", event.DelegateID, err)
	}
	return queueDelivery(aggregate, UpdateDeliveryID(event.DelegateID, event.Seq), payload.Generation,
		&TerminalPacket{Kind: PacketUpdate, Message: message})
}

// applyIntentStated records a running generation's newest tool-call intent.
// It mirrors applyUpdatePosted's open-run guard with one deliberate
// divergence: an empty Intent folds as the turn-start clear, where
// applyUpdatePosted rejects empty payloads.
func applyIntentStated(state State, event Event) error {
	payload := event.IntentStated
	aggregate, err := requireExactOpenRun(state, event.DelegateID, payload.Generation)
	if err != nil {
		return err
	}
	if aggregate.Phase != PhaseRunning {
		return fmt.Errorf("delegate %q phase %q cannot state intent", event.DelegateID, aggregate.Phase)
	}
	aggregate.LatestIntent = payload.Intent
	return nil
}

// UpdateDeliveryID names the pending delivery a delegate_update_posted event
// queues. The event's journal sequence is unique for the life of the journal,
// so the receiver's attention id for an update never repeats.
func UpdateDeliveryID(delegateID string, seq uint64) string {
	return fmt.Sprintf("%s/update/%d", delegateID, seq)
}

// IsUpdateDeliveryID reports whether deliveryID names an update's delivery,
// the shape UpdateDeliveryID builds, rather than a generation's report.
// Classifying by id shape is safe because ids are minted only by
// UpdateDeliveryID and delegateDeliveryID, and the fuzz invariant pins each
// kind's shape.
func IsUpdateDeliveryID(deliveryID string) bool {
	delegateID, seq, ok := strings.Cut(deliveryID, "/update/")
	if !ok || delegateID == "" {
		return false
	}
	_, err := strconv.ParseUint(seq, 10, 64)
	return err == nil
}

func validateEventEnvelope(event Event) error {
	if event.DelegateID == "" {
		return fmt.Errorf("delegate event %q has empty delegate id", event.Kind)
	}
	count := 0
	known := false
	matching := false
	for _, spec := range eventKindSpecs {
		present := spec.present(&event)
		if present {
			count++
		}
		if spec.kind == event.Kind {
			known = true
			matching = present
		}
	}
	if !known {
		return fmt.Errorf("unknown delegate event kind %q", event.Kind)
	}
	if count != 1 || !matching {
		return fmt.Errorf("delegate event %q payload does not match kind", event.Kind)
	}
	return nil
}

func validateDescriptor(descriptor Descriptor) error {
	switch {
	case descriptor.ChildSessionID == "":
		return errors.New("child session id is empty")
	case descriptor.TranscriptRef == "":
		return errors.New("transcript ref is empty")
	case descriptor.OwnerSessionID == "":
		return errors.New("owner session id is empty")
	case descriptor.Task == "":
		return errors.New("task is empty")
	case descriptor.AgentType == "":
		return errors.New("agent type is empty")
	case len(descriptor.ResultSchema) > 0 && !json.Valid(descriptor.ResultSchema):
		return errors.New("result schema is not valid JSON")
	case descriptor.Config.ShareTasksWithChildren && descriptor.SharedTaskStoreOwnerSessionID == "":
		return errors.New("shared task store owner session id is empty")
	case !descriptor.Config.ShareTasksWithChildren && descriptor.SharedTaskStoreOwnerSessionID != "":
		return errors.New("shared task store owner requires task sharing")
	}
	if err := validateSandboxConfigProjection(descriptor); err != nil {
		return err
	}
	// An ACP harness owns its child's tool surface, so the native ceiling and
	// its result tool do not apply.
	if descriptor.ACPHarness != "" {
		return nil
	}
	return validateToolNameCeiling(descriptor)
}

func validateSandboxConfigProjection(descriptor Descriptor) error {
	snapshot := descriptor.Sandbox
	mode := descriptor.Config.Sandbox
	network := descriptor.Config.SandboxNet
	if snapshot == nil {
		if mode != "" || network != nil {
			return errors.New("sandbox snapshot is nil but config projection is nonempty")
		}
		return nil
	}
	if mode == "" && network == nil {
		return errors.New("sandbox snapshot requires a config projection")
	}
	if snapshot.Mode != mode {
		return fmt.Errorf("sandbox mode %q does not match config mode %q", snapshot.Mode, mode)
	}
	if (snapshot.Network == nil) != (network == nil) || snapshot.Network != nil && *snapshot.Network != *network {
		return errors.New("sandbox network does not match config network")
	}
	return nil
}

func validateToolNameCeiling(descriptor Descriptor) error {
	if len(descriptor.ToolNameCeiling) == 0 {
		return errors.New("tool name ceiling is empty")
	}
	resultToolName := descriptor.Config.ResultToolName
	if resultToolName == "" {
		resultToolName = "communicate"
	}
	containsResultTool := false
	for i, name := range descriptor.ToolNameCeiling {
		switch {
		case name == "":
			return errors.New("tool name ceiling contains an empty name")
		case name == "*":
			return fmt.Errorf("tool name ceiling contains wildcard %q", name)
		case i > 0 && descriptor.ToolNameCeiling[i-1] == name:
			return fmt.Errorf("tool name ceiling contains duplicate %q", name)
		case i > 0 && descriptor.ToolNameCeiling[i-1] > name:
			return errors.New("tool name ceiling is not sorted")
		}
		containsResultTool = containsResultTool || name == resultToolName
	}
	if !containsResultTool {
		return fmt.Errorf("tool name ceiling omits result tool %q", resultToolName)
	}
	return nil
}

func validateTerminalPacket(packet TerminalPacket) error {
	if packet.Kind != PacketReported && packet.Kind != PacketTerminalError {
		return fmt.Errorf("invalid kind %q", packet.Kind)
	}
	if len(packet.Message) == 0 || !json.Valid(packet.Message) {
		return errors.New("message is not valid JSON")
	}
	if len(packet.StructuredResult) > 0 && !json.Valid(packet.StructuredResult) {
		return errors.New("structured result is not valid JSON")
	}
	if len(packet.StructuredResult) > MaxTerminalStructuredResultBytes {
		return fmt.Errorf("structured result exceeds %d bytes", MaxTerminalStructuredResultBytes)
	}
	if len(packet.Metadata) > 0 && !json.Valid(packet.Metadata) {
		return errors.New("metadata is not valid JSON")
	}
	return nil
}

func validateFinishPacket(aggregate *Aggregate, finish *RunFinished, packet *TerminalPacket) error {
	if finish.Disposition == DispositionCompletedNoAction {
		if aggregate.Trigger != TriggerAttention {
			return fmt.Errorf("delegate %q completed_no_action requires attention trigger", aggregate.DelegateID)
		}
		if finish.Outcome.Status != OutcomeCompleted {
			return fmt.Errorf("delegate %q completed_no_action outcome is %q", aggregate.DelegateID, finish.Outcome.Status)
		}
		if finish.DeliveryID != "" || finish.Packet != nil || aggregate.PreparedTerminal != nil {
			return fmt.Errorf("delegate %q completed_no_action cannot carry terminal delivery", aggregate.DelegateID)
		}
		return nil
	}
	if packet == nil {
		return fmt.Errorf("delegate %q finish has no terminal packet", aggregate.DelegateID)
	}
	if err := validateTerminalPacket(*packet); err != nil {
		return fmt.Errorf("delegate %q finish packet: %w", aggregate.DelegateID, err)
	}
	if finish.Disposition == DispositionReported && packet.Kind != PacketReported {
		return fmt.Errorf("delegate %q reported finish has packet kind %q", aggregate.DelegateID, packet.Kind)
	}
	if finish.Disposition == DispositionTerminalError && packet.Kind != PacketTerminalError {
		return fmt.Errorf("delegate %q terminal-error finish has packet kind %q", aggregate.DelegateID, packet.Kind)
	}
	if finish.ObserverCallbackDelivered {
		if aggregate.Trigger != TriggerAttention || aggregate.PreparedTerminal == nil || finish.Disposition != DispositionReported || finish.DeliveryID != "" || finish.Packet != nil {
			return fmt.Errorf("delegate %q observer callback finish is not an attention-triggered prepared report", aggregate.DelegateID)
		}
		return nil
	}
	if finish.DeliveryID == "" {
		return fmt.Errorf("delegate %q finish delivery id is empty", aggregate.DelegateID)
	}
	return nil
}

func appendDelivery(aggregate *Aggregate, deliveryID string, generation uint64, packet *TerminalPacket) error {
	if deliveryID == "" || packet == nil {
		return fmt.Errorf("delegate %q finish requires delivery id and packet", aggregate.DelegateID)
	}
	wantID := fmt.Sprintf("%s/delivery/%d", aggregate.DelegateID, generation)
	if deliveryID != wantID {
		return fmt.Errorf("delegate %q delivery id %q, want %q", aggregate.DelegateID, deliveryID, wantID)
	}
	return queueDelivery(aggregate, deliveryID, generation, packet)
}

// queueDelivery appends a pending delivery to the delegate's FIFO under an id
// not already queued.
func queueDelivery(aggregate *Aggregate, deliveryID string, generation uint64, packet *TerminalPacket) error {
	for _, pending := range aggregate.PendingDeliveries {
		if pending.DeliveryID == deliveryID {
			return fmt.Errorf("delegate %q delivery %q already exists", aggregate.DelegateID, deliveryID)
		}
	}
	aggregate.PendingDeliveries = append(aggregate.PendingDeliveries, PendingDelivery{
		DeliveryID:      deliveryID,
		Generation:      generation,
		OwnerDelegateID: aggregate.Descriptor.ParentDelegateID,
		InlineOnly:      aggregate.InlineOnly,
		Packet:          *cloneTerminalPacket(packet),
	})
	return nil
}

func requireAggregate(state State, id string) (*Aggregate, error) {
	aggregate := state[id]
	if aggregate == nil {
		return nil, fmt.Errorf("delegate %q: %w", id, ErrDelegateNotFound)
	}
	return aggregate, nil
}

func requireExactOpenRun(state State, id string, generation uint64) (*Aggregate, error) {
	aggregate, err := requireAggregate(state, id)
	if err != nil {
		return nil, err
	}
	if generation != aggregate.Generation {
		return nil, fmt.Errorf("delegate %q generation %d is stale; current generation is %d", id, generation, aggregate.Generation)
	}
	if !aggregate.CurrentRunOpen {
		return nil, fmt.Errorf("delegate %q generation %d is already finished", id, generation)
	}
	return aggregate, nil
}

func ownerCoveredByStop(state State, aggregate *Aggregate) bool {
	ownerID := aggregate.Descriptor.ParentDelegateID
	return ownerID != "" && state[ownerID] != nil && state[ownerID].PendingStopSeq == aggregate.PendingStopSeq
}

func isDelegateOrDescendant(state State, id, target string) bool {
	for current := id; current != ""; {
		if current == target {
			return true
		}
		aggregate := state[current]
		if aggregate == nil {
			return false
		}
		current = aggregate.Descriptor.ParentDelegateID
	}
	return false
}

func validRunTrigger(trigger RunTrigger) bool {
	return trigger == TriggerInitial || trigger == TriggerOwnerInput || trigger == TriggerAttention
}

func validOutcomeStatus(status OutcomeStatus) bool {
	return status.Valid()
}

func validateOutcome(outcome Outcome) error {
	if outcome.Status != OutcomeExhausted {
		if outcome.ExhaustionBudget != "" || outcome.ExhaustionLimit != 0 || outcome.Resumable != nil {
			return errors.New("non-exhausted outcome carries exhaustion metadata")
		}
		return nil
	}
	if outcome.ExhaustionLimit <= 0 {
		return errors.New("exhaustion limit must be positive")
	}
	if outcome.Resumable == nil {
		return errors.New("exhausted outcome omits resumability")
	}
	switch outcome.ExhaustionBudget {
	case ExhaustionBudgetToolRounds:
		if outcome.Reason != "tool_round_budget_exhausted" {
			return fmt.Errorf("tool-round exhaustion reason is %q", outcome.Reason)
		}
		if !*outcome.Resumable {
			return errors.New("tool-round exhaustion is not resumable")
		}
	case ExhaustionBudgetServerContinuations:
		if outcome.Reason != "server_continuation_budget_exhausted" {
			return fmt.Errorf("server-continuation exhaustion reason is %q", outcome.Reason)
		}
		if !*outcome.Resumable {
			return errors.New("server-continuation exhaustion is not resumable")
		}
	case ExhaustionBudgetTurns:
		if outcome.Reason != "turn_budget_exhausted" {
			return fmt.Errorf("turn exhaustion reason is %q", outcome.Reason)
		}
		if *outcome.Resumable {
			return errors.New("turn exhaustion is resumable")
		}
	default:
		return fmt.Errorf("invalid exhaustion budget %q", outcome.ExhaustionBudget)
	}
	return nil
}

func validDisposition(disposition RunDisposition) bool {
	return disposition == DispositionReported || disposition == DispositionTerminalError || disposition == DispositionCompletedNoAction
}

type publicProjection struct {
	Descriptor         Descriptor
	Phase              Phase
	Resumable          bool
	NotResumableReason string
	NeedsAttention     bool
	LatestActivityAt   string
	LatestIntent       string
	LatestOutcome      *Outcome
}

func (aggregate *Aggregate) publicProjection() publicProjection {
	return publicProjection{
		Descriptor:         aggregate.Descriptor,
		Phase:              aggregate.Phase,
		Resumable:          aggregate.Resumable,
		NotResumableReason: aggregate.NotResumableReason,
		NeedsAttention:     aggregate.NeedsAttention,
		LatestActivityAt:   aggregate.LatestActivityAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		LatestIntent:       aggregate.LatestIntent,
		LatestOutcome:      cloneOutcome(aggregate.LatestOutcome),
	}
}

// shareState returns a state that Apply can advance while state stays as it is:
// Apply copies an aggregate before writing to it, so the two share the rest.
func shareState(state State) (State, error) {
	shared := make(State, len(state))
	for id, aggregate := range state {
		if aggregate == nil {
			return nil, fmt.Errorf("delegate %q aggregate is nil", id)
		}
		shared[id] = aggregate
	}
	return shared, nil
}

func cloneAggregate(aggregate *Aggregate) *Aggregate {
	clone := *aggregate
	clone.Descriptor = cloneDescriptor(aggregate.Descriptor)
	clone.PreparedTerminal = cloneTerminalPacket(aggregate.PreparedTerminal)
	clone.LatestOutcome = cloneOutcome(aggregate.LatestOutcome)
	clone.LatestPacket = cloneTerminalPacket(aggregate.LatestPacket)
	clone.PendingDeliveries = make([]PendingDelivery, len(aggregate.PendingDeliveries))
	for i := range aggregate.PendingDeliveries {
		clone.PendingDeliveries[i] = aggregate.PendingDeliveries[i]
		clone.PendingDeliveries[i].Packet = *cloneTerminalPacket(&aggregate.PendingDeliveries[i].Packet)
	}
	clone.PendingAttention = make([]PendingAttention, len(aggregate.PendingAttention))
	copy(clone.PendingAttention, aggregate.PendingAttention)
	if aggregate.ResolvedAttention != nil {
		clone.ResolvedAttention = make(map[string]struct{}, len(aggregate.ResolvedAttention))
		for id := range aggregate.ResolvedAttention {
			clone.ResolvedAttention[id] = struct{}{}
		}
	}
	return &clone
}

func cloneDescriptor(descriptor Descriptor) Descriptor {
	clone := descriptor
	clone.TaskTemplates = append([]task.TaskTemplate(nil), descriptor.TaskTemplates...)
	clone.ToolNameCeiling = append([]string(nil), descriptor.ToolNameCeiling...)
	clone.CeilingReachabilityExcluded = append([]string(nil), descriptor.CeilingReachabilityExcluded...)
	clone.FrozenSkillNames = append([]string(nil), descriptor.FrozenSkillNames...)
	clone.FrozenSkillBodies = append([]string(nil), descriptor.FrozenSkillBodies...)
	// FrozenSkillPreload is all immutable string fields, so copying the slice's
	// backing array deep-copies every element.
	clone.FrozenSkillMetadata = append([]schema.FrozenSkillPreload(nil), descriptor.FrozenSkillMetadata...)
	clone.ResultSchema = append(json.RawMessage(nil), descriptor.ResultSchema...)
	clone.ExplicitToolGrants = append([]string(nil), descriptor.ExplicitToolGrants...)
	clone.Config = descriptor.Config.Clone()
	clone.Provenance = provenance.Clone(descriptor.Provenance)
	if descriptor.Sandbox != nil {
		sandbox := *descriptor.Sandbox
		sandbox.DenylistAdd = append([]string(nil), descriptor.Sandbox.DenylistAdd...)
		sandbox.DenylistRemove = append([]string(nil), descriptor.Sandbox.DenylistRemove...)
		sandbox.ExtraWritableRoots = append([]string(nil), descriptor.Sandbox.ExtraWritableRoots...)
		sandbox.ExtraReadRoots = append([]string(nil), descriptor.Sandbox.ExtraReadRoots...)
		if descriptor.Sandbox.Network != nil {
			network := *descriptor.Sandbox.Network
			sandbox.Network = &network
		}
		clone.Sandbox = &sandbox
	}
	return clone
}

func cloneTerminalPacket(packet *TerminalPacket) *TerminalPacket {
	if packet == nil {
		return nil
	}
	clone := *packet
	clone.Message = append(json.RawMessage(nil), packet.Message...)
	clone.StructuredResult = append(json.RawMessage(nil), packet.StructuredResult...)
	clone.Warnings = append([]string(nil), packet.Warnings...)
	clone.Metadata = append(json.RawMessage(nil), packet.Metadata...)
	if packet.StructuredResultValid != nil {
		valid := *packet.StructuredResultValid
		clone.StructuredResultValid = &valid
	}
	return &clone
}

func cloneOutcome(outcome *Outcome) *Outcome {
	if outcome == nil {
		return nil
	}
	clone := *outcome
	if outcome.Resumable != nil {
		resumable := *outcome.Resumable
		clone.Resumable = &resumable
	}
	return &clone
}
