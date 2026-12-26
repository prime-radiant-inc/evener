package delegatestore

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestApplyNilState covers Apply with a nil state.
func TestApplyNilState(t *testing.T) {
	err := Apply(nil, Event{Kind: EventDelegateCreated, DelegateID: "x", Seq: 1})
	if err == nil || !strings.Contains(err.Error(), "nil") {
		t.Fatalf("expected nil state error, got %v", err)
	}
}

// TestApplyEventUnknownKind covers the default branch of applyEvent.
func TestApplyEventUnknownKind(t *testing.T) {
	state := make(State)
	err := Apply(state, Event{Kind: "unknown_kind", DelegateID: "x", Seq: 1})
	if err == nil || !strings.Contains(err.Error(), "unknown delegate event kind") {
		t.Fatalf("expected unknown kind error, got %v", err)
	}
}

// TestApplyCreatedAlreadyExists covers applyCreated when the delegate
// already exists.
func TestApplyCreatedAlreadyExists(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	err := Apply(state, createdEvent("dlg_a", ""))
	if !errors.Is(err, ErrDelegateExists) {
		t.Fatalf("expected already-exists error, got %v", err)
	}
}

// TestApplyCreatedParentMissing covers applyCreated when the parent does
// not exist.
func TestApplyCreatedParentMissing(t *testing.T) {
	state := make(State)
	evt := createdEvent("dlg_child", "dlg_nobody")
	evt.Seq = 1
	err := Apply(state, evt)
	if !errors.Is(err, ErrDelegateNotFound) {
		t.Fatalf("expected parent-missing error, got %v", err)
	}
}

// TestApplyRunStartedMissingDelegate covers applyRunStarted requireAggregate
// error.
func TestApplyRunStartedMissingDelegate(t *testing.T) {
	state := make(State)
	err := Apply(state, startedEvent("dlg_nobody", 1, TriggerInitial))
	if !errors.Is(err, ErrDelegateNotFound) {
		t.Fatalf("expected missing-delegate error, got %v", err)
	}
}

// TestApplyRunStartedWrongGeneration covers generation mismatch.
func TestApplyRunStartedWrongGeneration(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	err := Apply(state, startedEvent("dlg_a", 99, TriggerInitial))
	if err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("expected generation error, got %v", err)
	}
}

// TestApplyRunStartedInvalidTrigger covers invalid trigger.
func TestApplyRunStartedInvalidTrigger(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	err := Apply(state, startedEvent("dlg_a", 1, "bogus_trigger"))
	if err == nil || !strings.Contains(err.Error(), "invalid run trigger") {
		t.Fatalf("expected invalid trigger error, got %v", err)
	}
}

// TestApplyRunStartedZeroStartedAt covers zero start time.
func TestApplyRunStartedZeroStartedAt(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	evt := Event{
		Kind:       EventDelegateRunStarted,
		DelegateID: "dlg_a",
		RunStarted: &RunStarted{Generation: 1, Trigger: TriggerInitial},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "zero") {
		t.Fatalf("expected zero-time error, got %v", err)
	}
}

// TestApplyRunStartedNotIdle covers phase-not-idle.
func TestApplyRunStartedNotIdle(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	err := Apply(state, startedEvent("dlg_a", 2, TriggerInitial))
	if err == nil || !strings.Contains(err.Error(), "cannot start") {
		t.Fatalf("expected cannot-start error, got %v", err)
	}
}

// TestApplyTerminalPreparedNotRunning covers PhaseRunning check for
// terminal prepared when the delegate is not running.
// After a successful terminal-prepared, Phase=Settling; preparing again
// with the same generation hits the phase check.
func TestApplyTerminalPreparedNotRunning(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	if err := Apply(state, preparedEvent("dlg_a", 1, reportedPacket("ok"))); err != nil {
		t.Fatal(err)
	}
	// Phase is now Settling; preparing again with the same generation hits
	// the "cannot prepare terminal" phase check.
	err := Apply(state, preparedEvent("dlg_a", 1, reportedPacket("ok")))
	if err == nil || !strings.Contains(err.Error(), "cannot prepare terminal") {
		t.Fatalf("expected cannot-prepare error, got %v", err)
	}
}

// TestApplyTerminalPreparedBadPacket covers invalid terminal packet.
func TestApplyTerminalPreparedBadPacket(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	evt := preparedEvent("dlg_a", 1, TerminalPacket{Kind: "bad", Message: json.RawMessage(`"x"`)})
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "terminal packet") {
		t.Fatalf("expected terminal packet error, got %v", err)
	}
}

// TestApplyRunFinishedInvalidOutcome covers invalid outcome status.
func TestApplyRunFinishedInvalidOutcome(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	pkt := reportedPacket("ok")
	err := Apply(state, finishedEvent("dlg_a", 1, "bogus", DispositionReported, "dlg_a/delivery/1", &pkt))
	if err == nil || !strings.Contains(err.Error(), "invalid outcome") {
		t.Fatalf("expected invalid outcome error, got %v", err)
	}
}

// TestApplyRunFinishedZeroEndedAt covers zero end time.
func TestApplyRunFinishedZeroEndedAt(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	pkt := reportedPacket("ok")
	evt := Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: "dlg_a",
		RunFinished: &RunFinished{
			Generation:  1,
			Outcome:     Outcome{Status: OutcomeCompleted},
			Disposition: DispositionReported,
			DeliveryID:  "dlg_a/delivery/1",
			Packet:      &pkt,
		},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "zero") {
		t.Fatalf("expected zero-time error, got %v", err)
	}
}

// TestApplyRunFinishedInvalidDisposition covers invalid disposition.
func TestApplyRunFinishedInvalidDisposition(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	pkt := reportedPacket("ok")
	err := Apply(state, finishedEvent("dlg_a", 1, OutcomeCompleted, "bogus_disposition", "dlg_a/delivery/1", &pkt))
	if err == nil || !strings.Contains(err.Error(), "invalid disposition") {
		t.Fatalf("expected invalid disposition error, got %v", err)
	}
}

// TestApplyRunFinishedNonExhaustedCarriesExhaustion covers validateOutcome
// for a non-exhausted outcome carrying exhaustion metadata.
func TestApplyRunFinishedNonExhaustedCarriesExhaustion(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	pkt := reportedPacket("ok")
	resumable := true
	evt := Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: "dlg_a",
		RunFinished: &RunFinished{
			Generation:  1,
			Outcome:     Outcome{Status: OutcomeCompleted, EndedAt: time.Now(), ExhaustionBudget: "tool_rounds", Resumable: &resumable},
			Disposition: DispositionReported,
			DeliveryID:  "dlg_a/delivery/1",
			Packet:      &pkt,
		},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "exhaustion metadata") {
		t.Fatalf("expected exhaustion-metadata error, got %v", err)
	}
}

// TestApplyRunFinishedExhaustedBadReason covers validateOutcome for
// tool_round budget with wrong reason.
func TestApplyRunFinishedExhaustedBadReason(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	pkt := reportedPacket("ok")
	resumable := true
	evt := Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: "dlg_a",
		RunFinished: &RunFinished{
			Generation:  1,
			Outcome:     Outcome{Status: OutcomeExhausted, EndedAt: time.Now(), ExhaustionBudget: ExhaustionBudgetToolRounds, ExhaustionLimit: 5, Resumable: &resumable, Reason: "wrong"},
			Disposition: DispositionTerminalError,
			DeliveryID:  "dlg_a/delivery/1",
			Packet:      &pkt,
		},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "tool-round exhaustion reason") {
		t.Fatalf("expected bad-reason error, got %v", err)
	}
}

// TestApplyRunFinishedExhaustedInvalidBudget covers validateOutcome for
// an unknown exhaustion budget.
func TestApplyRunFinishedExhaustedInvalidBudget(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial))
	pkt := reportedPacket("ok")
	resumable := true
	evt := Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: "dlg_a",
		RunFinished: &RunFinished{
			Generation:  1,
			Outcome:     Outcome{Status: OutcomeExhausted, EndedAt: time.Now(), ExhaustionBudget: "bogus_budget", ExhaustionLimit: 5, Resumable: &resumable, Reason: "tool_round_budget_exhausted"},
			Disposition: DispositionTerminalError,
			DeliveryID:  "dlg_a/delivery/1",
			Packet:      &pkt,
		},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "invalid exhaustion budget") {
		t.Fatalf("expected invalid budget error, got %v", err)
	}
}

// TestApplyRunFinishedStoppingObserverCallback covers the stopping branch
// observer-callback error.
func TestApplyRunFinishedStoppingObserverCallback(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), stopRequestedEvent("dlg_a"))
	pkt := stoppedPacket()
	evt := Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: "dlg_a",
		RunFinished: &RunFinished{
			Generation:                1,
			Outcome:                   Outcome{Status: OutcomeStopped, EndedAt: time.Now(), Reason: "stopped_by_parent"},
			Disposition:               DispositionTerminalError,
			ObserverCallbackDelivered: true,
			Packet:                    pkt,
		},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "observer callback") {
		t.Fatalf("expected observer-callback error, got %v", err)
	}
}

// TestApplyRunFinishedCompletedNoAction covers the completed_no_action
// disposition path, which ends with Phase=Idle for a resumable delegate.
func TestApplyRunFinishedCompletedNoAction(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerAttention))
	evt := Event{
		Kind:       EventDelegateRunFinished,
		DelegateID: "dlg_a",
		RunFinished: &RunFinished{
			Generation:  1,
			Outcome:     Outcome{Status: OutcomeCompleted, EndedAt: time.Now()},
			Disposition: DispositionCompletedNoAction,
		},
	}
	if err := Apply(state, evt); err != nil {
		t.Fatalf("completed_no_action finish failed: %v", err)
	}
	if state["dlg_a"].Phase != PhaseIdle {
		t.Fatalf("phase = %s, want Idle after completed_no_action", state["dlg_a"].Phase)
	}
}

// TestApplyResumabilityClosedEmptyReason covers the empty-reason check.
func TestApplyResumabilityClosedEmptyReason(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	evt := Event{
		Kind:               EventDelegateResumabilityClosed,
		DelegateID:         "dlg_a",
		ResumabilityClosed: &ResumabilityClosed{Reason: ""},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "reason is empty") {
		t.Fatalf("expected empty-reason error, got %v", err)
	}
}

// TestApplyResumabilityClosedAlreadyClosed covers the already-closed check.
func TestApplyResumabilityClosedAlreadyClosed(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	evt1 := Event{
		Kind:               EventDelegateResumabilityClosed,
		DelegateID:         "dlg_a",
		ResumabilityClosed: &ResumabilityClosed{Reason: "done"},
	}
	if err := Apply(state, evt1); err != nil {
		t.Fatal(err)
	}
	err := Apply(state, evt1)
	if err == nil || !strings.Contains(err.Error(), "already closed") {
		t.Fatalf("expected already-closed error, got %v", err)
	}
}

// TestApplySubtreeStopRequestedAlreadyPending covers the pending-stop
// check.
func TestApplySubtreeStopRequestedAlreadyPending(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), createdEvent("dlg_b", "dlg_a"), stopRequestedEvent("dlg_a"))
	// The second stop request must have a non-zero Seq to pass the
	// event.Seq==0 guard in applySubtreeStopRequested.
	evt := stopRequestedEvent("dlg_b")
	evt.Seq = 4
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected already-exists error, got %v", err)
	}
}

// TestApplySubtreeStopCompletedNoMembers covers the pending-stop-sequence
// mismatch. The no-members check at fold.go:313-314 is
// unreachable: if target.PendingStopSeq == RequestSeq, the target itself
// is always a covered member.
func TestApplySubtreeStopCompletedNoMembers(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""))
	// Complete a stop that was never requested.
	evt := Event{
		Kind:                 EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_a",
		SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 99},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "pending stop sequence") {
		t.Fatalf("expected pending-stop-sequence error, got %v", err)
	}
}

// TestApplySubtreeStopCompletedRunStillOpen covers the run-open check.
func TestApplySubtreeStopCompletedRunStillOpen(t *testing.T) {
	state := applyEvents(t, createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), stopRequestedEvent("dlg_a"))
	evt := Event{
		Kind:                 EventDelegateSubtreeStopCompleted,
		DelegateID:           "dlg_a",
		SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 3},
	}
	err := Apply(state, evt)
	if err == nil || !strings.Contains(err.Error(), "still open") {
		t.Fatalf("expected still-open error, got %v", err)
	}
}

// TestValidateFinishPacketBadPacket covers the nil-packet and
// bad-packet paths in validateFinishPacket.
func TestValidateFinishPacketBadPacket(t *testing.T) {
	aggregate := &Aggregate{DelegateID: "dlg_a", Trigger: TriggerInitial}
	// Disposition is not CompletedNoAction, so packet is required.
	err := validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionReported, DeliveryID: "x"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no terminal packet") {
		t.Fatalf("expected no-packet error, got %v", err)
	}
	// Bad packet.
	badPkt := &TerminalPacket{Kind: "bad", Message: json.RawMessage(`"x"`)}
	err = validateFinishPacket(aggregate, &RunFinished{Disposition: DispositionReported, DeliveryID: "x"}, badPkt)
	if err == nil || !strings.Contains(err.Error(), "finish packet") {
		t.Fatalf("expected finish-packet error, got %v", err)
	}
}

// TestIsDelegateOrDescendantNilAggregate covers the nil-aggregate return
// in isDelegateOrDescendant.
func TestIsDelegateOrDescendantNilAggregate(t *testing.T) {
	state := State{"dlg_a": nil}
	if isDelegateOrDescendant(state, "dlg_a", "dlg_b") {
		t.Fatal("expected false for nil aggregate in state")
	}
}

// TestValidOutcomeStatusDefault covers the default branch.
func TestValidOutcomeStatusDefault(t *testing.T) {
	if validOutcomeStatus("bogus") {
		t.Fatal("expected bogus status to be invalid")
	}
}

// TestFoldSequenceMismatch covers Fold's sequence check.
func TestFoldSequenceMismatch(t *testing.T) {
	evt := createdEvent("dlg_a", "")
	evt.Seq = 99
	_, err := Fold([]Event{evt})
	if err == nil || !strings.Contains(err.Error(), "sequence") {
		t.Fatalf("expected sequence error, got %v", err)
	}
}

// TestApplyRejectsInvalidEvents covers every validation Apply performs before
// changing state, each row naming the event shape it refuses.
func TestApplyRejectsInvalidEvents(t *testing.T) {
	resumable := true
	reported := reportedPacket("ok")
	stopped := stoppedPacket()
	parentMissing := createdEvent("dlg_child", "dlg_nobody")
	parentMissing.Seq = 1
	pendingStop := stopRequestedEvent("dlg_b")
	pendingStop.Seq = 4
	closed := Event{
		Kind:               EventDelegateResumabilityClosed,
		DelegateID:         "dlg_a",
		ResumabilityClosed: &ResumabilityClosed{Reason: "done"},
	}
	createdWithRunStarted := createdEvent("dlg_alpha", "")
	createdWithRunStarted.RunStarted = &RunStarted{Generation: 1, Trigger: TriggerOwnerInput}
	createdSetup := []Event{createdEvent("dlg_a", "")}
	startedSetup := []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial)}
	tests := []struct {
		name           string
		state          State
		setup          []Event
		event          Event
		want           string
		wantIs         error
		wantEmptyState bool
	}{
		{
			name:  "nil state",
			event: Event{Kind: EventDelegateCreated, DelegateID: "x", Seq: 1},
			want:  "nil",
		},
		{
			name:  "unknown event kind",
			state: State{},
			event: Event{Kind: "unknown_kind", DelegateID: "x", Seq: 1},
			want:  "unknown delegate event kind",
		},
		{
			name:   "created delegate already exists",
			setup:  createdSetup,
			event:  createdEvent("dlg_a", ""),
			wantIs: ErrDelegateExists,
		},
		{
			name:   "created delegate parent missing",
			state:  State{},
			event:  parentMissing,
			wantIs: ErrDelegateNotFound,
		},
		{
			name:   "run started delegate missing",
			state:  State{},
			event:  startedEvent("dlg_nobody", 1, TriggerInitial),
			wantIs: ErrDelegateNotFound,
		},
		{
			name:  "run started wrong generation",
			setup: createdSetup,
			event: startedEvent("dlg_a", 99, TriggerInitial),
			want:  "generation",
		},
		{
			name:  "run started invalid trigger",
			setup: createdSetup,
			event: startedEvent("dlg_a", 1, "bogus_trigger"),
			want:  "invalid run trigger",
		},
		{
			name:  "run started zero started at",
			setup: createdSetup,
			event: Event{
				Kind:       EventDelegateRunStarted,
				DelegateID: "dlg_a",
				RunStarted: &RunStarted{Generation: 1, Trigger: TriggerInitial},
			},
			want: "zero",
		},
		{
			name:  "run started while not idle",
			setup: startedSetup,
			event: startedEvent("dlg_a", 2, TriggerInitial),
			want:  "cannot start",
		},
		{
			name:  "terminal prepared while not running",
			setup: []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), preparedEvent("dlg_a", 1, reportedPacket("ok"))},
			event: preparedEvent("dlg_a", 1, reportedPacket("ok")),
			want:  "cannot prepare terminal",
		},
		{
			name:  "terminal prepared bad packet",
			setup: startedSetup,
			event: preparedEvent("dlg_a", 1, TerminalPacket{Kind: "bad", Message: json.RawMessage(`"x"`)}),
			want:  "terminal packet",
		},
		{
			name:  "run finished invalid outcome",
			setup: startedSetup,
			event: finishedEvent("dlg_a", 1, "bogus", DispositionReported, "dlg_a/delivery/1", &reported),
			want:  "invalid outcome",
		},
		{
			name:  "run finished zero ended at",
			setup: startedSetup,
			event: Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_a",
				RunFinished: &RunFinished{
					Generation:  1,
					Outcome:     Outcome{Status: OutcomeCompleted},
					Disposition: DispositionReported,
					DeliveryID:  "dlg_a/delivery/1",
					Packet:      &reported,
				},
			},
			want: "zero",
		},
		{
			name:  "run finished invalid disposition",
			setup: startedSetup,
			event: finishedEvent("dlg_a", 1, OutcomeCompleted, "bogus_disposition", "dlg_a/delivery/1", &reported),
			want:  "invalid disposition",
		},
		{
			name:  "run finished non-exhausted carries exhaustion metadata",
			setup: startedSetup,
			event: Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_a",
				RunFinished: &RunFinished{
					Generation:  1,
					Outcome:     Outcome{Status: OutcomeCompleted, EndedAt: time.Now(), ExhaustionBudget: "tool_rounds", Resumable: &resumable},
					Disposition: DispositionReported,
					DeliveryID:  "dlg_a/delivery/1",
					Packet:      &reported,
				},
			},
			want: "exhaustion metadata",
		},
		{
			name:  "run finished exhausted bad reason",
			setup: startedSetup,
			event: Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_a",
				RunFinished: &RunFinished{
					Generation:  1,
					Outcome:     Outcome{Status: OutcomeExhausted, EndedAt: time.Now(), ExhaustionBudget: ExhaustionBudgetToolRounds, ExhaustionLimit: 5, Resumable: &resumable, Reason: "wrong"},
					Disposition: DispositionTerminalError,
					DeliveryID:  "dlg_a/delivery/1",
					Packet:      &reported,
				},
			},
			want: "tool-round exhaustion reason",
		},
		{
			name:  "run finished exhausted invalid budget",
			setup: startedSetup,
			event: Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_a",
				RunFinished: &RunFinished{
					Generation:  1,
					Outcome:     Outcome{Status: OutcomeExhausted, EndedAt: time.Now(), ExhaustionBudget: "bogus_budget", ExhaustionLimit: 5, Resumable: &resumable, Reason: "tool_round_budget_exhausted"},
					Disposition: DispositionTerminalError,
					DeliveryID:  "dlg_a/delivery/1",
					Packet:      &reported,
				},
			},
			want: "invalid exhaustion budget",
		},
		{
			name:  "run finished stopping observer callback",
			setup: []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), stopRequestedEvent("dlg_a")},
			event: Event{
				Kind:       EventDelegateRunFinished,
				DelegateID: "dlg_a",
				RunFinished: &RunFinished{
					Generation:                1,
					Outcome:                   Outcome{Status: OutcomeStopped, EndedAt: time.Now(), Reason: "stopped_by_parent"},
					Disposition:               DispositionTerminalError,
					ObserverCallbackDelivered: true,
					Packet:                    stopped,
				},
			},
			want: "observer callback",
		},
		{
			name:  "resumability closed empty reason",
			setup: createdSetup,
			event: Event{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_a", ResumabilityClosed: &ResumabilityClosed{Reason: ""}},
			want:  "reason is empty",
		},
		{
			name:  "resumability closed already closed",
			setup: []Event{createdEvent("dlg_a", ""), closed},
			event: closed,
			want:  "already closed",
		},
		{
			name:  "subtree stop requested already pending",
			setup: []Event{createdEvent("dlg_a", ""), createdEvent("dlg_b", "dlg_a"), stopRequestedEvent("dlg_a")},
			event: pendingStop,
			want:  "already exists",
		},
		{
			name:  "subtree stop completed pending sequence mismatch",
			setup: createdSetup,
			event: Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_a", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 99}},
			want:  "pending stop sequence",
		},
		{
			name:  "subtree stop completed run still open",
			setup: []Event{createdEvent("dlg_a", ""), startedEvent("dlg_a", 1, TriggerInitial), stopRequestedEvent("dlg_a")},
			event: Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_a", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 3}},
			want:  "still open",
		},
		{
			name:           "created event carrying run_started payload",
			state:          State{},
			event:          createdWithRunStarted,
			want:           "payload",
			wantEmptyState: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			if tc.setup != nil {
				state = applyEvents(t, tc.setup...)
			}
			err := Apply(state, tc.event)
			if tc.wantIs != nil {
				if !errors.Is(err, tc.wantIs) {
					t.Fatalf("Apply error = %v, want %v", err, tc.wantIs)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Apply error = %v, want %q", err, tc.want)
			}
			if tc.wantEmptyState && len(state) != 0 {
				t.Fatalf("state mutated after rejected payload: %#v", state)
			}
		})
	}
}
