package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// newDrainHoldController returns an empty delegate tree controller for a case
// that seeds durable rows directly.
func newDrainHoldController(delegateChildren map[string]map[string]struct{}) *delegateTreeController {
	return &delegateTreeController{
		durable:          delegatestore.State{},
		delegateChildren: delegateChildren,
		live:             map[string]*delegateLiveState{},
	}
}

// seedRunningHoldDelegate adds a delegate running generation one under parentID.
func seedRunningHoldDelegate(c *delegateTreeController, id, parentID, childSessionID string) {
	aggregate := tallyAggregate(id, "", true)
	aggregate.Generation = 1
	aggregate.Descriptor.ParentDelegateID = parentID
	aggregate.Descriptor.ChildSessionID = childSessionID
	c.durable[id] = aggregate
}

// A delegate with no drain hold outstanding must not
// publish a hold-only update when it enters or leaves its drain with nothing to
// hold on: the row cannot move, so the emit only makes an open activity view
// reread it. Once the controller has observed a hold, leaving the drain must
// still publish the clear so a loaded row retracts the wait.
func TestDelegateHoldPublicationSkipsClearSampleWithNoOutstandingHold(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	tree.s.sendersWG.Wait()
	c := tree.c
	parentID := tree.parent.DelegateID
	runtimeID := tree.parentRuntime.ID()

	// Nothing holds this delegate, and nothing ever did: the publication the
	// drain entry and exit make must be a no-op.
	c.mu.Lock()
	delete(c.holdSamples, parentID)
	delete(c.publishedHoldSamples, parentID)
	c.mu.Unlock()
	drainPendingEvents(tree.s)
	c.publishDelegateHold(runtimeID, parentID)
	if got := drainRootDelegateUpdates(tree.s, parentID); len(got) != 0 {
		t.Fatalf("a clear hold with no outstanding hold published %d update(s): %+v", len(got), got)
	}

	// A hold a read handed out is outstanding. The read must not be the reason
	// a later drain exit stays silent: a row loaded during the read carries the
	// wait, and only the clear publication retracts it.
	c.mu.Lock()
	if _, err := c.appendLocked(delegateControllerRunStartedEvent(tree.grandchildID, 2, delegatestore.TriggerOwnerInput, time.Now().UTC())); err != nil {
		c.mu.Unlock()
		t.Fatalf("reopen grandchild: %v", err)
	}
	tree.parentRuntime.drainHeld.Store(true)
	sample, _ := c.drainHoldForDelegateLocked(parentID)
	c.mu.Unlock()
	if !sample.heldSubagents || sample.subagentCount != 1 {
		t.Fatalf("sampled hold = %+v, want the reopened grandchild", sample)
	}
	drainPendingEvents(tree.s)
	tree.parentRuntime.drainHeld.Store(false)
	c.publishDelegateHold(runtimeID, parentID)
	cleared := drainRootDelegateUpdates(tree.s, parentID)
	if len(cleared) != 1 {
		t.Fatalf("leaving a drain whose hold the controller sampled published %d update(s), want the clear: %+v",
			len(cleared), cleared)
	}
	if cleared[0].DrainHeldBySubagents || cleared[0].RunningSubagentCount != 0 {
		t.Fatalf("clear update still reports the hold: %+v", cleared[0])
	}
}

// The drain's hold sample must agree with the drain's own liveness walk about
// an abandoned branch: treeHasOutstandingWorkBesidesOwnJobs skips a child the
// drain gave up on, so the "waiting on N subagents" count must not keep
// including it. The mark is generation-scoped, and a later revive clears it.
func TestDrainHoldSampleSkipsDrainAbandonedDescendant(t *testing.T) {
	t.Parallel()
	c := newDrainHoldController(map[string]map[string]struct{}{
		"hold-parent": {"hold-one": {}, "hold-two": {}},
	})
	for _, id := range []string{"hold-one", "hold-two"} {
		seedRunningHoldDelegate(c, id, "hold-parent", "child-"+id[len("hold-"):])
	}
	c.durable["hold-parent"] = tallyAggregate("hold-parent", "", true)
	s := &Session{delegateController: c}
	s.drainHeld.Store(true)
	c.live["hold-parent"] = &delegateLiveState{runtime: s}

	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 2 {
		t.Fatalf("hold sample before any abandonment = %+v, want both descendants", got)
	}

	// One descendant is abandoned at its running generation: the wait is now
	// the sibling alone.
	s.recordDrainAbandonedChild("child-one", "hold-one", 1, "test")
	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 1 {
		t.Fatalf("hold sample after abandoning one descendant = %+v, want only the sibling", got)
	}
	// The stamp is generation-scoped: once the delegate starts a newer run, the
	// old stamp no longer speaks for it and its branch counts again.
	s.recordDrainAbandonedChild("child-two", "hold-two", 1, "test")
	if got := c.sampleDrainHoldLocked("hold-parent"); got.subagentCount != 0 || got.heldSubagents {
		t.Fatalf("hold sample after abandoning both descendants = %+v, want no subagent wait", got)
	}
	c.durable["hold-one"].Generation = 2
	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 1 {
		t.Fatalf("hold sample after a newer run under the abandoned delegate = %+v, want that branch back", got)
	}

	// A revive clears the stamp and both branches count again.
	s.clearDrainAbandonedDelegate("hold-one")
	s.clearDrainAbandonedDelegate("hold-two")
	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 2 {
		t.Fatalf("hold sample after the revive cleared the stamps = %+v, want both descendants", got)
	}
}

// The abandonment's publication must seed the ancestor join from the abandoned
// row itself: its immediate parent may be mid-turn with no hold of its own, and
// the parked grandparent's count would otherwise keep the stale branch until
// some unrelated frame corrected it.
func TestDrainAbandonmentPublishesTheAbandonedRowForTheAncestorJoin(t *testing.T) {
	t.Parallel()
	c := newDrainHoldController(map[string]map[string]struct{}{
		"hold-grandparent": {"hold-parent": {}},
		"hold-parent":      {"hold-child": {}},
	})
	seedRunningHoldDelegate(c, "hold-parent", "hold-grandparent", "parent-session")
	seedRunningHoldDelegate(c, "hold-child", "hold-parent", "child-session")
	c.durable["hold-grandparent"] = tallyAggregate("hold-grandparent", "", true)

	grandparent := &Session{id: "grandparent-session"}
	grandparent.drainHeld.Store(true)
	c.live["hold-grandparent"] = &delegateLiveState{runtime: grandparent}
	// The immediate parent is mid-turn: no hold of its own to publish.
	parent := &Session{id: "parent-session", owningDelegateID: "hold-parent", delegateController: c}
	c.live["hold-parent"] = &delegateLiveState{runtime: parent}
	var published []delegateUpdatePlan
	c.emitUpdate = func(plan delegateUpdatePlan) {
		published = append(published, plan)
	}

	if got := c.sampleDrainHoldLocked("hold-grandparent"); !got.heldSubagents || got.subagentCount != 2 {
		t.Fatalf("hold sample before the abandonment = %+v, want both descendants", got)
	}
	parent.recordDrainAbandonedChild("child-session", "hold-child", 1, "test")
	if got := c.sampleDrainHoldLocked("hold-grandparent"); !got.heldSubagents || got.subagentCount != 1 {
		t.Fatalf("hold sample after the abandonment = %+v, want only the parent branch", got)
	}
	if len(published) != 1 || len(published[0].rows) != 1 || published[0].rows[0].id != "hold-child" {
		t.Fatalf("abandonment published %+v, want one plan seeded from the abandoned row", published)
	}
}
