package delegatestore

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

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

// TestApplyRejectsInvalidEvents holds one row per validation the folded
// one-case Apply tests rejected, keeping the checks each old test made.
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
