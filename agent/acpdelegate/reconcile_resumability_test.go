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

// journalSettledChild journals one child whose first generation completed and
// whose delivery was acknowledged, so a reload finds a settled idle child.
func journalSettledChild(t *testing.T, opts Options, childID string) {
	t.Helper()
	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(opts.StateDir, opts.OwnerSessionID))
	if err != nil {
		t.Fatalf("open the delegate journal: %v", err)
	}
	now := time.Now()
	childSessionID := identifier.MustNewSessionID()
	deliveryID := runDeliveryID(childID, 1)
	message, err := json.Marshal("the first report")
	if err != nil {
		_ = store.Close()
		t.Fatalf("encode the terminal packet: %v", err)
	}
	_, _, err = store.AppendBatch(delegatestore.State{}, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: childID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: childSessionID,
				TranscriptRef:  "local:" + childSessionID,
				OwnerSessionID: opts.OwnerSessionID,
				Task:           "settle before the restart",
				AgentType:      "acp",
				ACPHarness:     "probe-harness",
				Name:           "settled-idle",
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
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: childID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message},
			},
		},
		{
			Kind:       delegatestore.EventDelegateRunFinished,
			DelegateID: childID,
			RunFinished: &delegatestore.RunFinished{
				Generation:  1,
				Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: now},
				Disposition: delegatestore.DispositionReported,
				DeliveryID:  deliveryID,
			},
		},
		{
			Kind:                 delegatestore.EventDelegateDeliveryAcknowledged,
			DelegateID:           childID,
			DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{DeliveryID: deliveryID},
		},
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("journal the settled run: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the delegate journal: %v", err)
	}
}

// journalOpenRunUnderStop journals one child whose generation is still open
// when a permanent stop request reached the journal, so a reload finds an open
// run under a stop fence the dead worker never completed. It answers the
// stamped request sequence the missing completion must name.
func journalOpenRunUnderStop(t *testing.T, opts Options, childID string) uint64 {
	t.Helper()
	store, err := delegatestore.Open(schema.SessionDelegateJournalPath(opts.StateDir, opts.OwnerSessionID))
	if err != nil {
		t.Fatalf("open the delegate journal: %v", err)
	}
	childSessionID := identifier.MustNewSessionID()
	now := time.Now()
	stamped, _, err := store.AppendBatch(delegatestore.State{}, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: childID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: childSessionID,
				TranscriptRef:  "local:" + childSessionID,
				OwnerSessionID: opts.OwnerSessionID,
				Task:           "stop while running",
				AgentType:      "acp",
				ACPHarness:     "probe-harness",
				Name:           "open-under-stop",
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
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("journal the open run under a stop: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the delegate journal: %v", err)
	}
	return stamped[2].Seq
}

// TestReconcileClosesResumabilityForASettledNonResumableChild pins the reload
// repair for a settled, idle child its harness cannot resume: reconciliation
// closes the child's resumability with no_resume, so a later follow-up refuses
// instead of respawning a session the harness can never re-enter.
func TestReconcileClosesResumabilityForASettledNonResumableChild(t *testing.T) {
	driver := newGatedStopDriver()
	opts := controllerOptions(t, driver)
	childID := identifier.MustNewDelegateID()
	journalSettledChild(t, opts, childID)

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
	closed := delegateEventsOfKind(events, childID, delegatestore.EventDelegateResumabilityClosed)
	if len(closed) != 1 {
		t.Fatalf("reconciliation journaled %d resumability closures for the settled idle child, want exactly 1", len(closed))
	}
	if got := closed[0].ResumabilityClosed.Reason; got != noResumeReason {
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

// TestReconcileCompletesAnOpenRunUnderAPendingStop pins the reload repair for
// an open run whose permanent stop was journaled but never completed: the
// stranded fence completes with stopped_by_parent, the pending sequence clears,
// and a later stop is admitted again.
func TestReconcileCompletesAnOpenRunUnderAPendingStop(t *testing.T) {
	driver := newGatedStopDriver()
	opts := controllerOptions(t, driver)
	var reportedMu sync.Mutex
	var reported []error
	opts.OnError = func(err error) {
		reportedMu.Lock()
		reported = append(reported, err)
		reportedMu.Unlock()
	}
	childID := identifier.MustNewDelegateID()
	requestSeq := journalOpenRunUnderStop(t, opts, childID)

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
	completed := delegateEventsOfKind(events, childID, delegatestore.EventDelegateSubtreeStopCompleted)
	if len(completed) != 1 {
		t.Fatalf("reconciliation journaled %d subtree stop completions for the open run under a stop, want exactly 1", len(completed))
	}
	if got := completed[0].SubtreeStopCompleted.RequestSeq; got != requestSeq {
		t.Fatalf("completed subtree stop request_seq = %d, want the pending %d", got, requestSeq)
	}
	closed := delegateEventsOfKind(events, childID, delegatestore.EventDelegateResumabilityClosed)
	if len(closed) != 1 {
		t.Fatalf("reconciliation journaled %d resumability closures for the open run under a stop, want exactly 1", len(closed))
	}
	if got := closed[0].ResumabilityClosed.Reason; got != delegatestore.ReasonStoppedByParent {
		t.Fatalf("reconciliation closure reason = %q, want %q", got, delegatestore.ReasonStoppedByParent)
	}

	c.mu.Lock()
	aggregate := c.state[childID]
	pending := uint64(0)
	resumable := false
	if aggregate != nil {
		pending, resumable = aggregate.PendingStopSeq, aggregate.Resumable
	}
	c.mu.Unlock()
	if aggregate == nil {
		t.Fatalf("reconciled journal holds no aggregate for %q", childID)
	}
	if pending != 0 {
		t.Fatalf("open run under a stop still carries pending stop %d after reconciliation", pending)
	}
	if resumable {
		t.Fatalf("open run under a stop reports resumable after reconciliation, want the fence's closure")
	}

	// The session's later stops must be admitted again: the one-pending-stop
	// invariant no longer sees the stranded sequence.
	late := startGated(t, c, driver, "req-open-stop-late")
	if _, err := c.StopChild(ctx, late.ChildID, 0); err != nil {
		t.Fatalf("stop of a later child after an open run under a stop: %v", err)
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
}
