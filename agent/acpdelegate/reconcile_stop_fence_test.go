package acpdelegate

import (
	"context"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// journalStrandedStop writes one child whose permanent stop reached the
// journal but never completed: the subtree stop request and the stopped run
// settlement are durable, and the completion a worker writes after teardown
// is missing because the worker restarted inside the stop window. It returns
// the stamped request sequence the missing completion must name.
func journalStrandedStop(t *testing.T, opts Options, childID string) uint64 {
	t.Helper()
	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(opts.StateDir, opts.OwnerSessionID))
	if err != nil {
		t.Fatalf("open the delegate journal: %v", err)
	}
	childSessionID := identifier.MustNewSessionID()
	now := time.Now()
	finished, ack := stoppedRunEvents(childID, 1, delegatestore.OutcomeStopped, delegatestore.ReasonStoppedByParent, now)
	stamped, _, err := store.AppendBatch(delegatestore.State{}, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: childID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: childSessionID,
				TranscriptRef:  "local:" + childSessionID,
				OwnerSessionID: opts.OwnerSessionID,
				Task:           "stay put",
				AgentType:      "acp",
				ACPHarness:     "probe-harness",
				Name:           "stranded-stop",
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
		{
			Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
			DelegateID:           childID,
			SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: childID},
		},
		finished,
		ack,
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("journal the stranded stop: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the delegate journal: %v", err)
	}
	return stamped[2].Seq
}

// delegateEventsOfKind returns the loaded journal's events of one kind for one
// delegate.
func delegateEventsOfKind(events []delegatestore.Event, childID string, kind delegatestore.EventKind) []delegatestore.Event {
	matched := []delegatestore.Event{}
	for _, event := range events {
		if event.DelegateID == childID && event.Kind == kind {
			matched = append(matched, event)
		}
	}
	return matched
}

// TestReconcileCompletesAStrandedStopFence pins the restart repair for a stop
// that was in flight when the worker died: reconciliation must finish the
// fence the dead worker never completed, closing resumability for the parent's
// stop and clearing the pending sequence, so the journal's one-pending-stop
// invariant stops blocking every later stop of the session.
func TestReconcileCompletesAStrandedStopFence(t *testing.T) {
	driver := newGatedStopDriver()
	opts := controllerOptions(t, driver)
	var reportedMu sync.Mutex
	var reported []error
	opts.OnError = func(err error) {
		reportedMu.Lock()
		reported = append(reported, err)
		reportedMu.Unlock()
	}
	strandedID := identifier.MustNewDelegateID()
	requestSeq := journalStrandedStop(t, opts, strandedID)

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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.Reconcile(ctx)

	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load the reconciled journal: %v", err)
	}
	closed := delegateEventsOfKind(events, strandedID, delegatestore.EventDelegateResumabilityClosed)
	if len(closed) != 1 {
		t.Fatalf("reconciliation journaled %d resumability closures for the stranded stop, want exactly 1", len(closed))
	}
	if got := closed[0].ResumabilityClosed.Reason; got != delegatestore.ReasonStoppedByParent {
		t.Fatalf("reconciliation closure reason = %q, want %q", got, delegatestore.ReasonStoppedByParent)
	}
	completed := delegateEventsOfKind(events, strandedID, delegatestore.EventDelegateSubtreeStopCompleted)
	if len(completed) != 1 {
		t.Fatalf("reconciliation journaled %d subtree stop completions, want exactly 1", len(completed))
	}
	if got := completed[0].SubtreeStopCompleted.RequestSeq; got != requestSeq {
		t.Fatalf("completed subtree stop request_seq = %d, want the pending %d", got, requestSeq)
	}

	c.mu.Lock()
	aggregate := c.state[strandedID]
	pending := uint64(0)
	phase := delegatestore.Phase("")
	resumable := false
	if aggregate != nil {
		pending, phase, resumable = aggregate.PendingStopSeq, aggregate.Phase, aggregate.Resumable
	}
	c.mu.Unlock()
	if aggregate == nil {
		t.Fatalf("reconciled journal holds no aggregate for %q", strandedID)
	}
	if pending != 0 {
		t.Fatalf("stranded child still carries pending stop %d after reconciliation", pending)
	}
	if phase != delegatestore.PhaseClosed || resumable {
		t.Fatalf("stranded child = phase %q resumable %t after reconciliation, want closed and not resumable", phase, resumable)
	}

	// The session's later stops must be admitted again: the one-pending-stop
	// invariant no longer sees the stranded sequence.
	late := startGated(t, c, driver, "req-reconcile-late-stop")
	if _, err := c.StopChild(ctx, late.ChildID, 0); err != nil {
		t.Fatalf("stop of a later child after a stranded stop: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		events, err := c.store.Load()
		if err != nil {
			t.Fatalf("load the journal during the later stop: %v", err)
		}
		if len(delegateEventsOfKind(events, late.ChildID, delegatestore.EventDelegateSubtreeStopRequested)) == 1 {
			break
		}
		if time.Now().After(deadline) {
			reportedMu.Lock()
			last := "none"
			if len(reported) > 0 {
				last = reported[len(reported)-1].Error()
			}
			reportedMu.Unlock()
			t.Fatalf("stop of a later child never committed its subtree stop request (last reported error: %s)", last)
		}
		time.Sleep(5 * time.Millisecond)
	}
	driver.release(late.ChildID)
	waitChildPhase(t, c, late.ChildID, delegatestore.PhaseClosed)

	// The stopped child is permanently closed, so a fresh permanent stop reads
	// as already closed rather than as an error.
	again, err := c.StopChild(ctx, strandedID, 0)
	if err != nil {
		t.Fatalf("repeated stop of the stranded child: %v", err)
	}
	if again.Outcome != StopOutcomeAlreadyClosed || again.Status != string(delegatestore.PhaseClosed) {
		t.Fatalf("repeated stop of the stranded child = %+v, want already_closed", again)
	}
}
