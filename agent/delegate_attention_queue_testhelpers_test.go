package agent

import (
	"context"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/llm"
)

// Test-only adapters and lifecycle fixtures for the delegate attention queue,
// drive and reporting suites. Production code drives the queue through the
// controller methods; these helpers keep unit tests that used to poke the
// deleted wake maps reading and writing the same durable rows.

// newAttentionDriveFixture builds the cold delegate fixture, scripts its
// provider with steps, and restores the supervision root into *root. The
// caller's root variable is set before any scripted step runs, so a step can
// reach the restored session.
func newAttentionDriveFixture(t *testing.T, root **Session, steps ...func(llm.Request) llm.Response) coldDelegateFixture {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps(steps)
	*root = restoreSupervisionRoot(t, fixture, nil)
	return fixture
}

// warmAttentionDelegate starts the fixture child's warm run through the served
// root and waits for that run to quiesce, returning the child.
func warmAttentionDelegate(t *testing.T, root *Session, fixture coldDelegateFixture) *subagent {
	t.Helper()
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	return sub
}

// attentionRunStarts counts the fixture delegate's generations its journal
// records as started by attention.
func attentionRunStarts(t *testing.T, fixture coldDelegateFixture) int {
	t.Helper()
	events, err := delegatestore.ReadEvents(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	starts := 0
	for _, event := range events {
		if event.Kind == delegatestore.EventDelegateRunStarted && event.DelegateID == fixture.delegateID &&
			event.RunStarted.Trigger == delegatestore.TriggerAttention {
			starts++
		}
	}
	return starts
}

func (c *delegateTreeController) noteDelegateAttentionForTest(delegateID, attentionID string) bool {
	if c == nil || delegateID == "" || attentionID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noteDelegateAttentionLockedForTest(delegateID, attentionID)
}

// noteDelegateAttentionLockedForTest is noteDelegateAttentionForTest for a
// caller that already holds c.mu.
func (c *delegateTreeController) noteDelegateAttentionLockedForTest(delegateID, attentionID string) bool {
	if c == nil || delegateID == "" || attentionID == "" {
		return false
	}
	if c.durable[delegateID] == nil {
		return false
	}
	if c.delegateAttentionCommittedLocked(delegateID, attentionID) {
		return false
	}
	if _, err := c.appendLocked(attentionQueuedEvent(delegateID, attentionID, true)); err != nil {
		return false
	}
	c.resetDelegateAttentionAttemptsLocked(delegateID)
	return true
}

// attentionWakeIDsForTest reads delegateID's durable queue IDs with the
// controller lock held.
func (c *delegateTreeController) attentionWakeIDsForTest(delegateID string) map[string]struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.delegateAttentionWakeIDsLocked(delegateID)
}

// attentionCommittedWakeIDsForTest reads the IDs whose durable row has already
// published a wake.
func (c *delegateTreeController) attentionCommittedWakeIDsForTest(delegateID string) map[string]struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		return nil
	}
	ids := make(map[string]struct{}, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		if row.Committed {
			ids[row.AttentionID] = struct{}{}
		}
	}
	return ids
}

// seedAttentionRowForTest appends one durable queue row through the journal, so
// tests that used to seed delegateAttentionState.wakeIDs directly exercise the
// same apply path production does.
func (c *delegateTreeController) seedAttentionRowForTest(delegateID, attentionID string, committed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.appendLocked(attentionQueuedEvent(delegateID, attentionID, committed))
}

// failingRequestAdapter serves its fakeAdapter's script but fails the request
// at index failAt (zero-based, counting every request) with err.
type failingRequestAdapter struct {
	*fakeAdapter
	failAt int
	err    error

	callsMu sync.Mutex
	calls   int
}

func (a *failingRequestAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.callsMu.Lock()
	call := a.calls
	a.calls++
	a.callsMu.Unlock()
	if call == a.failAt {
		return llm.Response{}, a.err
	}
	return a.fakeAdapter.Complete(ctx, req)
}
