package acpdelegate

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// journalChildCreation returns the created and run-started prelude.
func journalChildCreation(opts Options, childID, name, task string, now time.Time) []delegatestore.Event {
	childSessionID := identifier.MustNewSessionID()
	return []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: childID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: childSessionID,
				TranscriptRef:  "local:" + childSessionID,
				OwnerSessionID: opts.OwnerSessionID,
				Task:           task,
				AgentType:      "acp",
				ACPHarness:     "probe-harness",
				Name:           name,
				Resumable:      true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			DelegateID: childID,
			RunStarted: &delegatestore.RunStarted{
				Generation:   1,
				Trigger:      delegatestore.TriggerInitial,
				StartedAt:    now,
				ParentTurnID: "t_probe",
			},
		},
	}
}

// appendJournal commits one batch to the session's journal and closes it.
func appendJournal(t *testing.T, opts Options, events []delegatestore.Event) []delegatestore.Event {
	t.Helper()
	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(opts.StateDir, opts.OwnerSessionID))
	if err != nil {
		t.Fatalf("open the delegate journal: %v", err)
	}
	stamped, _, err := store.AppendBatch(delegatestore.State{}, events)
	if err != nil {
		_ = store.Close()
		t.Fatalf("append the journaled events: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the delegate journal: %v", err)
	}
	return stamped
}

// journalSettledChild journals one settled, acknowledged idle child.
func journalSettledChild(t *testing.T, opts Options, childID string) {
	t.Helper()
	now := time.Now()
	deliveryID := runDeliveryID(childID, 1)
	message, err := json.Marshal("the first report")
	if err != nil {
		t.Fatalf("encode the terminal packet: %v", err)
	}
	events := append(journalChildCreation(opts, childID, "settled-idle", "settle before the restart", now),
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: childID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message},
			},
		},
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateRunFinished,
			DelegateID: childID,
			RunFinished: &delegatestore.RunFinished{
				Generation:  1,
				Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: now},
				Disposition: delegatestore.DispositionReported,
				DeliveryID:  deliveryID,
			},
		},
		delegatestore.Event{
			Kind:                 delegatestore.EventDelegateDeliveryAcknowledged,
			DelegateID:           childID,
			DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{DeliveryID: deliveryID},
		},
	)
	appendJournal(t, opts, events)
}

// journalOpenRunUnderStop journals an open run whose stop never completed.
func journalOpenRunUnderStop(t *testing.T, opts Options, childID string) uint64 {
	t.Helper()
	events := append(journalChildCreation(opts, childID, "open-under-stop", "stop while running", time.Now()),
		delegatestore.Event{
			Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
			DelegateID:           childID,
			SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: childID},
		},
	)
	return appendJournal(t, opts, events)[2].Seq
}

// journalStrandedStop journals a stopped settlement without its completion.
func journalStrandedStop(t *testing.T, opts Options, childID string) uint64 {
	t.Helper()
	now := time.Now()
	finished, ack := stoppedRunEvents(childID, 1, delegatestore.OutcomeStopped, delegatestore.ReasonStoppedByParent, now)
	events := append(journalChildCreation(opts, childID, "stranded-stop", "stay put", now),
		delegatestore.Event{
			Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
			DelegateID:           childID,
			SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: childID},
		},
		finished,
		ack,
	)
	return appendJournal(t, opts, events)[2].Seq
}

// delegateEventsOfKind returns one delegate's events of one kind.
func delegateEventsOfKind(events []delegatestore.Event, childID string, kind delegatestore.EventKind) []delegatestore.Event {
	matched := []delegatestore.Event{}
	for _, event := range events {
		if event.DelegateID == childID && event.Kind == kind {
			matched = append(matched, event)
		}
	}
	return matched
}

// transitionErrorLog records the controller's OnError reports for a test.
type transitionErrorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *transitionErrorLog) add(err error) {
	l.mu.Lock()
	l.errs = append(l.errs, err)
	l.mu.Unlock()
}

func (l *transitionErrorLog) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.errs) == 0 {
		return "none"
	}
	return l.errs[len(l.errs)-1].Error()
}

// reopenReconciledController opens a prepared journal and releases its driver.
func reopenReconciledController(t *testing.T, opts Options, driver *gatedStopDriver) *Controller {
	t.Helper()
	c, err := New(opts)
	if err != nil {
		t.Fatalf("reopen the journal: %v", err)
	}
	t.Cleanup(func() {
		driver.releaseAll()
		if closeErr := c.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	})
	return c
}

// assertLaterStopAdmitted proves a repaired fence admits a later stop.
func assertLaterStopAdmitted(ctx context.Context, t *testing.T, c *Controller, d *gatedStopDriver, reported *transitionErrorLog, requestID string) {
	t.Helper()
	late := startGated(t, c, d, requestID)
	if _, err := c.StopChild(ctx, late.ChildID, 0); err != nil {
		t.Fatalf("stop of a later child after a repaired fence: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(delegateEventsOfKind(loadJournal(t, c), late.ChildID, delegatestore.EventDelegateSubtreeStopRequested)) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("stop of a later child never committed its subtree stop request (last reported error: %s)", reported.last())
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.release(late.ChildID)
	waitChildPhase(t, c, late.ChildID, delegatestore.PhaseClosed)
}

// TestReconcileClosesResumabilityForASettledNonResumableChild: reconciliation
// closes a settled idle child's resumability with no_resume.
func TestReconcileClosesResumabilityForASettledNonResumableChild(t *testing.T) {
	t.Parallel()
	driver := newGatedStopDriver()
	opts := controllerOptions(t, driver)
	childID := identifier.MustNewDelegateID()
	journalSettledChild(t, opts, childID)

	c := reopenReconciledController(t, opts, driver)
	c.Reconcile(testContext(t))

	closed := soleEvent(t, c, childID, delegatestore.EventDelegateResumabilityClosed)
	if got := closed.ResumabilityClosed.Reason; got != noResumeReason {
		t.Fatalf("reconciliation closure reason = %q, want %q", got, noResumeReason)
	}
	c.mu.Lock()
	aggregate := c.state[childID]
	resumable := aggregate != nil && aggregate.Resumable
	phase := delegatestore.Phase("")
	if aggregate != nil {
		phase = aggregate.Phase
	}
	c.mu.Unlock()
	if resumable {
		t.Fatalf("settled idle child phase %q reports resumable after reconciliation, want its resumability closed", phase)
	}
}

// TestReconcileCompletesAStrandedStopFence: a stop fence the dead worker never
// completed is finished with stopped_by_parent, its pending sequence clears,
// and later stops are admitted again. The journal may hold an open run under
// the stop or the stopped run's settlement without the completion.
func TestReconcileCompletesAStrandedStopFence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, requestID string
		journal         func(*testing.T, Options, string) uint64
		repeatStop      bool
	}{
		{"open run under a pending stop", "req-open-stop-late", journalOpenRunUnderStop, false},
		{"stranded stop fence", "req-reconcile-late-stop", journalStrandedStop, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			driver := newGatedStopDriver()
			opts := controllerOptions(t, driver)
			reported := &transitionErrorLog{}
			opts.OnError = reported.add
			childID := identifier.MustNewDelegateID()
			requestSeq := tc.journal(t, opts, childID)

			c := reopenReconciledController(t, opts, driver)
			ctx := testContext(t)
			c.Reconcile(ctx)

			completed := soleEvent(t, c, childID, delegatestore.EventDelegateSubtreeStopCompleted)
			if got := completed.SubtreeStopCompleted.RequestSeq; got != requestSeq {
				t.Fatalf("completed subtree stop request_seq = %d, want the pending %d", got, requestSeq)
			}
			closed := soleEvent(t, c, childID, delegatestore.EventDelegateResumabilityClosed)
			if got := closed.ResumabilityClosed.Reason; got != delegatestore.ReasonStoppedByParent {
				t.Fatalf("reconciliation closure reason = %q, want %q", got, delegatestore.ReasonStoppedByParent)
			}

			c.mu.Lock()
			aggregate := c.state[childID]
			pending := uint64(0)
			phase := delegatestore.Phase("")
			resumable := false
			if aggregate != nil {
				pending, phase, resumable = aggregate.PendingStopSeq, aggregate.Phase, aggregate.Resumable
			}
			c.mu.Unlock()
			if aggregate == nil {
				t.Fatalf("reconciled journal holds no aggregate for %q", childID)
			}
			if pending != 0 {
				t.Fatalf("%s still carries pending stop %d after reconciliation", tc.name, pending)
			}
			if resumable {
				t.Fatalf("%s reports resumable after reconciliation, want the fence's closure", tc.name)
			}
			if phase != delegatestore.PhaseClosed {
				t.Fatalf("%s phase = %q after reconciliation, want %q", tc.name, phase, delegatestore.PhaseClosed)
			}

			// The one-pending-stop invariant no longer sees the stranded sequence.
			assertLaterStopAdmitted(ctx, t, c, driver, reported, tc.requestID)

			if tc.repeatStop {
				// A fresh stop reads as already closed.
				again, err := c.StopChild(ctx, childID, 0)
				if err != nil {
					t.Fatalf("repeated stop of the stranded child: %v", err)
				}
				if again.Outcome != StopOutcomeAlreadyClosed || again.Status != string(delegatestore.PhaseClosed) {
					t.Fatalf("repeated stop of the stranded child = %+v, want already_closed", again)
				}
			}
		})
	}
}
