package delegatestore

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNearestReachableAttentionAncestorLocked(t *testing.T) {
	t.Parallel()
	t.Run("empty parentID", func(t *testing.T) {
		if id := (State{}).NearestReachableAttentionAncestor(""); id != "" {
			t.Fatalf("expected empty, got %q", id)
		}
	})
	t.Run("direct parent reachable", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable: true,
				Phase:     PhaseIdle,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "dlg_parent" {
			t.Fatalf("expected dlg_parent, got %q", id)
		}
	})
	t.Run("parent not resumable", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable: false,
				Phase:     PhaseIdle,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for non-resumable parent, got %q", id)
		}
	})
	t.Run("parent not idle", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable: true,
				Phase:     PhaseRunning,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for non-idle parent, got %q", id)
		}
	})
	t.Run("parent has pending stop", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable:      true,
				Phase:          PhaseIdle,
				PendingStopSeq: 5,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for parent with pending stop, got %q", id)
		}
	})
	t.Run("nil parent aggregate", func(t *testing.T) {
		state := State{
			"dlg_parent": nil,
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for nil parent, got %q", id)
		}
	})
	t.Run("grandparent reachable", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable:  false,
				Phase:      PhaseClosed,
				Descriptor: Descriptor{ParentDelegateID: "dlg_grand"},
			},
			"dlg_grand": &Aggregate{
				Resumable: true,
				Phase:     PhaseIdle,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "dlg_grand" {
			t.Fatalf("expected dlg_grand, got %q", id)
		}
	})
	t.Run("chain all unreachable", func(t *testing.T) {
		state := State{
			"dlg_a": &Aggregate{
				Resumable:  false,
				Phase:      PhaseClosed,
				Descriptor: Descriptor{ParentDelegateID: "dlg_b"},
			},
			"dlg_b": &Aggregate{
				Resumable:  false,
				Phase:      PhaseClosed,
				Descriptor: Descriptor{ParentDelegateID: ""},
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_a")
		if id != "" {
			t.Fatalf("expected empty for all-unreachable chain, got %q", id)
		}
	})
}

// attentionQueuedEvent and attentionResolvedEvent build the two durable queue
// events the controller journals. They live here so every test in this file
// names the payload shape once.
func attentionQueuedEvent(delegateID, attentionID string, committed bool) Event {
	return Event{
		Kind:       EventDelegateAttentionQueued,
		DelegateID: delegateID,
		AttentionQueued: &AttentionQueued{
			AttentionID: attentionID,
			Committed:   committed,
		},
	}
}

func attentionResolvedEvent(delegateID, attentionID string) Event {
	return Event{
		Kind:              EventDelegateAttentionResolved,
		DelegateID:        delegateID,
		AttentionResolved: &AttentionResolved{AttentionID: attentionID},
	}
}

// attentionTestState folds events and asserts every step left the exported
// projection in agreement with the queue, the invariant every new arm must
// hold inside one Apply.
func attentionTestState(t *testing.T, events ...Event) State {
	t.Helper()
	for i := range events {
		events[i].Seq = uint64(i + 1)
	}
	state, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	for id, aggregate := range state {
		want := false
		for _, row := range aggregate.PendingAttention {
			if row.HeldThrough == 0 {
				want = true
				break
			}
		}
		want = want && AttentionProjectionEligible(state, id)
		if aggregate.NeedsAttention != want {
			t.Fatalf("delegate %s NeedsAttention=%t, queue holds %d rows, eligible=%t", id, aggregate.NeedsAttention, len(aggregate.PendingAttention), AttentionProjectionEligible(state, id))
		}
	}
	return state
}

func attentionRows(aggregate *Aggregate) []string {
	rows := make([]string, 0, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		rows = append(rows, row.AttentionID)
	}
	return rows
}

// TestPendingAttentionQueueIsIdempotentAndOutOfOrder pins the queue's two
// differences from PendingDeliveries: a repeated identity updates the row
// instead of appending, and a resolution removes a row from the middle of the
// queue.
func TestPendingAttentionQueueIsIdempotentAndOutOfOrder(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_one", ""),
		attentionQueuedEvent("dlg_one", "att_a", true),
		attentionQueuedEvent("dlg_one", "att_b", false),
		attentionQueuedEvent("dlg_one", "att_a", true),
	)
	aggregate := state["dlg_one"]
	if got := attentionRows(aggregate); !reflect.DeepEqual(got, []string{"att_a", "att_b"}) {
		t.Fatalf("queue = %v, want [att_a att_b]", got)
	}
	if !aggregate.PendingAttention[0].Committed || aggregate.PendingAttention[1].Committed {
		t.Fatalf("committed flags = %t,%t, want true,false", aggregate.PendingAttention[0].Committed, aggregate.PendingAttention[1].Committed)
	}
	if !aggregate.NeedsAttention {
		t.Fatal("queued attention did not raise NeedsAttention in the same Apply")
	}
	revision := aggregate.ProjectionRevision

	state = attentionTestState(t,
		createdEvent("dlg_one", ""),
		attentionQueuedEvent("dlg_one", "att_a", true),
		attentionQueuedEvent("dlg_one", "att_b", false),
		attentionQueuedEvent("dlg_one", "att_a", true),
		attentionResolvedEvent("dlg_one", "att_a"),
	)
	aggregate = state["dlg_one"]
	if got := attentionRows(aggregate); !reflect.DeepEqual(got, []string{"att_b"}) {
		t.Fatalf("queue after out-of-order resolve = %v, want [att_b]", got)
	}
	if !aggregate.NeedsAttention {
		t.Fatal("resolving one of two rows lowered NeedsAttention")
	}
	state = attentionTestState(t,
		createdEvent("dlg_one", ""),
		attentionQueuedEvent("dlg_one", "att_a", true),
		attentionQueuedEvent("dlg_one", "att_b", false),
		attentionQueuedEvent("dlg_one", "att_a", true),
		attentionResolvedEvent("dlg_one", "att_a"),
		attentionResolvedEvent("dlg_one", "att_b"),
		attentionResolvedEvent("dlg_one", "att_b"),
	)
	aggregate = state["dlg_one"]
	if len(aggregate.PendingAttention) != 0 || aggregate.NeedsAttention {
		t.Fatalf("empty queue projection = rows:%v needs:%t, want empty/false", attentionRows(aggregate), aggregate.NeedsAttention)
	}
	if aggregate.ProjectionRevision <= revision {
		t.Fatalf("projection revision %d did not advance past %d", aggregate.ProjectionRevision, revision)
	}
}

// TestPendingAttentionLifecycleRecomputesProjection drives the stop, close and
// resumability arms through the same helper: each one ends eligibility and
// lowers NeedsAttention in the same Apply that moves the lifecycle state, while
// the queue rows stay for the stop's own resolution.
func TestPendingAttentionLifecycleRecomputesProjection(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_stop", ""),
		attentionQueuedEvent("dlg_stop", "att_one", true),
		stopRequestedEvent("dlg_stop"),
	)
	aggregate := state["dlg_stop"]
	if aggregate.Phase != PhaseStopping || aggregate.NeedsAttention {
		t.Fatalf("stopping projection = phase:%v needs:%t, want %v/false", aggregate.Phase, aggregate.NeedsAttention, PhaseStopping)
	}
	if got := attentionRows(aggregate); !reflect.DeepEqual(got, []string{"att_one"}) {
		t.Fatalf("stop request dropped the queued row: %v", got)
	}

	state = attentionTestState(t,
		createdEvent("dlg_closed", ""),
		attentionQueuedEvent("dlg_closed", "att_one", true),
		stopRequestedEvent("dlg_closed"),
		Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_closed", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 3}},
		Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_closed", ResumabilityClosed: &ResumabilityClosed{Reason: "closed"}},
	)
	aggregate = state["dlg_closed"]
	if aggregate.NeedsAttention || aggregate.Resumable {
		t.Fatalf("closed projection = needs:%t resumable:%t, want false/false", aggregate.NeedsAttention, aggregate.Resumable)
	}
	if got := attentionRows(aggregate); !reflect.DeepEqual(got, []string{"att_one"}) {
		t.Fatalf("close dropped the queued row: %v", got)
	}
	// A queued event after the close still folds, and the projection stays
	// lowered because eligibility, not the queue length, decides it.
	state = attentionTestState(t,
		createdEvent("dlg_closed", ""),
		stopRequestedEvent("dlg_closed"),
		Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_closed", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 2}},
		Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_closed", ResumabilityClosed: &ResumabilityClosed{Reason: "closed"}},
		attentionQueuedEvent("dlg_closed", "att_late", true),
	)
	if state["dlg_closed"].NeedsAttention {
		t.Fatal("a row queued after close raised NeedsAttention")
	}
}

// TestPendingAttentionAncestorFenceCoversDescendants pins the ancestor half of
// the projection: a closed ancestor lowers its descendants' flags in the same
// Apply, without discarding their rows.
func TestPendingAttentionAncestorFenceCoversDescendants(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		attentionQueuedEvent("dlg_child", "att_child", true),
		Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_parent", ResumabilityClosed: &ResumabilityClosed{Reason: "closed"}},
	)
	child := state["dlg_child"]
	if child.NeedsAttention || !child.Resumable {
		t.Fatalf("fenced child projection = needs:%t resumable:%t, want false/true", child.NeedsAttention, child.Resumable)
	}
	if got := attentionRows(child); !reflect.DeepEqual(got, []string{"att_child"}) {
		t.Fatalf("fence dropped the child's row: %v", got)
	}
}

// TestLegacyAttentionEventsStillLoadAndFold keeps the read-only compatibility
// contract: a journal written before the durable queue carries
// delegate_attention_changed and delegate_attention_hold_released, and a
// current binary must still decode it (DisallowUnknownFields) and fold the same
// projection it wrote.
func TestLegacyAttentionEventsStillLoadAndFold(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	log := "{\"version\":1}\n" +
		"{\"events\":[" +
		"{\"kind\":\"delegate_created\",\"seq\":1,\"delegate_id\":\"dlg_legacy\",\"created\":{\"descriptor\":{\"child_session_id\":\"child_legacy\",\"transcript_ref\":\"local:child_legacy\",\"owner_session_id\":\"root\",\"task\":\"legacy task\",\"agent_type\":\"general\",\"tool_name_ceiling\":[\"communicate\"],\"resumable\":true}}}," +
		"{\"kind\":\"delegate_run_started\",\"seq\":2,\"delegate_id\":\"dlg_legacy\",\"run_started\":{\"generation\":1,\"trigger\":\"owner_input\",\"started_at\":\"2026-01-01T00:00:00Z\"}}," +
		"{\"kind\":\"delegate_terminal_prepared\",\"seq\":3,\"delegate_id\":\"dlg_legacy\",\"terminal_prepared\":{\"generation\":1,\"packet\":{\"kind\":\"reported\",\"message\":\"done\"}}}," +
		"{\"kind\":\"delegate_run_finished\",\"seq\":4,\"delegate_id\":\"dlg_legacy\",\"run_finished\":{\"generation\":1,\"outcome\":{\"status\":\"completed\",\"ended_at\":\"2026-01-01T00:00:01Z\"},\"disposition\":\"reported\",\"delivery_id\":\"dlg_legacy/delivery/1\"}}," +
		"{\"kind\":\"delegate_attention_changed\",\"seq\":5,\"delegate_id\":\"dlg_legacy\",\"attention_changed\":{\"needs_attention\":true}}," +
		"{\"kind\":\"delegate_attention_hold_released\",\"seq\":6,\"delegate_id\":\"dlg_legacy\",\"attention_hold_released\":{\"generation\":1}}" +
		"]}\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy journal: %v", err)
	}
	events, err := store.Load()
	if err != nil {
		_ = store.Close()
		t.Fatalf("Load legacy journal: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	state, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold legacy journal: %v", err)
	}
	aggregate := state["dlg_legacy"]
	if aggregate == nil {
		t.Fatal("legacy delegate missing from folded state")
	}
	if !aggregate.NeedsAttention {
		t.Fatal("legacy needs_attention event folded false")
	}
	if aggregate.AttentionHoldReleasedGeneration != 1 {
		t.Fatalf("legacy hold release floor = %d, want 1", aggregate.AttentionHoldReleasedGeneration)
	}
	// The legacy boolean stays readable but is not a row: a later queue change
	// re-derives the projection from the durable queue alone.
	queued := attentionQueuedEvent("dlg_legacy", "att_new", true)
	queued.Seq = events[len(events)-1].Seq + 1
	next, err := Fold(append(events, queued))
	if err != nil {
		t.Fatalf("Fold with queued row: %v", err)
	}
	if got := attentionRows(next["dlg_legacy"]); !reflect.DeepEqual(got, []string{"att_new"}) {
		t.Fatalf("queue after legacy fold = %v, want [att_new]", got)
	}
}

func attentionHeldEvent(delegateID, attentionID string, generation uint64) Event {
	return Event{
		Kind:       EventDelegateAttentionHeld,
		DelegateID: delegateID,
		AttentionHeld: &AttentionHeld{
			AttentionID: attentionID,
			Generation:  generation,
		},
	}
}

// TestAttentionHeldLowersProjectionAndKeepsRow pins the stop quiet: a held row
// stays durably queued with its stamp, but it raises no NeedsAttention and is
// not runnable work.
func TestAttentionHeldLowersProjectionAndKeepsRow(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_one", true),
		attentionHeldEvent("dlg_hold", "att_one", 3),
	)
	aggregate := state["dlg_hold"]
	if got := attentionRows(aggregate); !reflect.DeepEqual(got, []string{"att_one"}) {
		t.Fatalf("held row left the queue: %v", got)
	}
	if aggregate.PendingAttention[0].HeldThrough != 3 {
		t.Fatalf("HeldThrough = %d, want 3", aggregate.PendingAttention[0].HeldThrough)
	}
	if aggregate.NeedsAttention {
		t.Fatal("held row raised NeedsAttention")
	}
	// A second hold at an older generation never lowers the newer stamp.
	state = attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_one", true),
		attentionHeldEvent("dlg_hold", "att_one", 3),
		attentionHeldEvent("dlg_hold", "att_one", 2),
	)
	if got := state["dlg_hold"].PendingAttention[0].HeldThrough; got != 3 {
		t.Fatalf("HeldThrough after older hold = %d, want 3", got)
	}
}

// TestAttentionHeldReleasesOnFreshWake pins that a committed wake is newer
// evidence than any stop: it clears every hold on the delegate and the row
// becomes runnable again.
func TestAttentionHeldReleasesOnFreshWake(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_one", true),
		attentionQueuedEvent("dlg_hold", "att_two", true),
		attentionHeldEvent("dlg_hold", "att_one", 2),
		attentionHeldEvent("dlg_hold", "att_two", 2),
		attentionQueuedEvent("dlg_hold", "att_three", true),
	)
	aggregate := state["dlg_hold"]
	if !aggregate.NeedsAttention {
		t.Fatal("fresh committed wake did not restore NeedsAttention")
	}
	for _, row := range aggregate.PendingAttention {
		if row.HeldThrough != 0 {
			t.Fatalf("row %s still held through %d after fresh wake", row.AttentionID, row.HeldThrough)
		}
	}
}

// TestAttentionQueuedBoundedReleaseKeepsANewerHold pins the deferred-delivery
// release: an acknowledgment whose claim sampled settled generation 1 releases
// only the holds at or below 1. A stop that settled generation 2 while the
// acknowledgment was deferred keeps its hold, so the stopped report stays out
// while the newly queued deferred row enters unheld.
func TestAttentionQueuedBoundedReleaseKeepsANewerHold(t *testing.T) {
	t.Parallel()
	through := uint64(1)
	state := attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_old", true),
		attentionQueuedEvent("dlg_hold", "att_new", true),
		attentionHeldEvent("dlg_hold", "att_old", 1),
		attentionHeldEvent("dlg_hold", "att_new", 2),
		Event{
			Kind:       EventDelegateAttentionQueued,
			DelegateID: "dlg_hold",
			AttentionQueued: &AttentionQueued{
				AttentionID:         "att_deferred",
				Committed:           true,
				ReleaseHoldsThrough: &through,
			},
		},
	)
	aggregate := state["dlg_hold"]
	holds := make(map[string]uint64, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		holds[row.AttentionID] = row.HeldThrough
	}
	if holds["att_old"] != 0 {
		t.Fatalf("att_old held through %d after a release through 1, want released", holds["att_old"])
	}
	if holds["att_new"] != 2 {
		t.Fatalf("att_new held through %d after a release through 1, want the newer hold kept at 2", holds["att_new"])
	}
	if holds["att_deferred"] != 0 {
		t.Fatalf("att_deferred held through %d, want the newly queued row unheld", holds["att_deferred"])
	}
	if !aggregate.NeedsAttention {
		t.Fatal("NeedsAttention = false, want the newly queued unheld row to raise it")
	}
}

// TestAttentionHeldDoesNotResurrectResolvedRow pins that a hold racing a
// resolution is a no-op: it never re-adds a row the queue no longer holds.
func TestAttentionHeldDoesNotResurrectResolvedRow(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_one", true),
		attentionResolvedEvent("dlg_hold", "att_one"),
		attentionHeldEvent("dlg_hold", "att_one", 2),
	)
	aggregate := state["dlg_hold"]
	if len(aggregate.PendingAttention) != 0 || aggregate.NeedsAttention {
		t.Fatalf("hold resurrected a resolved row: %v needs=%t", attentionRows(aggregate), aggregate.NeedsAttention)
	}
}

// TestAttentionHeldRejectsZeroGeneration pins the fold's validation: a hold
// names a settled generation, never zero.
func TestAttentionHeldRejectsZeroGeneration(t *testing.T) {
	t.Parallel()
	events := []Event{
		createdEvent("dlg_hold", ""),
		attentionHeldEvent("dlg_hold", "att_one", 0),
	}
	for i := range events {
		events[i].Seq = uint64(i + 1)
	}
	if _, err := Fold(events); err == nil {
		t.Fatal("Fold accepted a hold with generation zero")
	}
}

// TestAttentionResolvedSetStaysDisjointFromTheQueue pins the folded memory a
// cold restore needs: a resolution records its id even after the row is gone,
// and a later queue of the same id takes it back out, so the two sets can never
// both name one attention row.
func TestAttentionResolvedSetStaysDisjointFromTheQueue(t *testing.T) {
	t.Parallel()
	state := attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_one", true),
		attentionResolvedEvent("dlg_hold", "att_one"),
	)
	aggregate := state["dlg_hold"]
	if _, ok := aggregate.ResolvedAttention["att_one"]; !ok {
		t.Fatalf("resolved set = %v, want att_one recorded", aggregate.ResolvedAttention)
	}
	if len(aggregate.PendingAttention) != 0 {
		t.Fatalf("resolved row stayed queued: %v", attentionRows(aggregate))
	}
	// A requeue of the same id (a redelivery) leaves the resolved set.
	state = attentionTestState(t,
		createdEvent("dlg_hold", ""),
		attentionQueuedEvent("dlg_hold", "att_one", true),
		attentionResolvedEvent("dlg_hold", "att_one"),
		attentionQueuedEvent("dlg_hold", "att_one", true),
	)
	aggregate = state["dlg_hold"]
	if _, ok := aggregate.ResolvedAttention["att_one"]; ok {
		t.Fatalf("requeued id stayed resolved: %v", aggregate.ResolvedAttention)
	}
	if got := attentionRows(aggregate); !reflect.DeepEqual(got, []string{"att_one"}) {
		t.Fatalf("requeued row = %v, want att_one pending", got)
	}
}
