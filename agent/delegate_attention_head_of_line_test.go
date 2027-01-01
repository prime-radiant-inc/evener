package agent

import (
	"os"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// newAttentionSelectionController builds the delegate controller the head-of-line
// selection tests share, with turn budget for several delegates to take turns.
func newAttentionSelectionController(t *testing.T) *delegateTreeController {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	return c
}

// pickDelegateAttention runs one drive selection and releases its restore
// hold, returning the delegate picked.
func pickDelegateAttention(t *testing.T, c *delegateTreeController) string {
	t.Helper()
	id, _, pending := c.selectDelegateAttentionWake()
	if !pending {
		t.Fatal("no delegate selected")
	}
	c.releaseAttentionRestoreHold(id)
	return id
}

// Delegates owing attention take turns: the drive picks one it has not
// picked yet, else the one it picked longest ago, so a delegate whose
// restore keeps failing cannot hold every sibling's attention behind it.
func TestAFailingDelegateDoesNotStarveItsSiblings(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	for _, id := range []string{"dlg_a", "dlg_b", "dlg_c"} {
		seedDelegateControllerIdle(t, c, id, "")
		if !c.noteDelegateAttention(id, "delegate:"+id) {
			t.Fatalf("note %s attention", id)
		}
	}
	var picks []string
	for range 5 {
		picks = append(picks, pickDelegateAttention(t, c))
	}
	if want := []string{"dlg_a", "dlg_b", "dlg_c", "dlg_a", "dlg_b"}; !slices.Equal(picks, want) {
		t.Fatalf("picks = %v, want each delegate in turn %v", picks, want)
	}
	// A delegate that stops owing attention leaves the line; owing again, it
	// is new and goes first.
	c.forgetDelegateAttention("dlg_a", "delegate:dlg_a")
	if !c.noteDelegateAttention("dlg_a", "delegate:dlg_a-again") {
		t.Fatal("note dlg_a attention again")
	}
	if id, _, _ := c.nextIdleDelegateAttention(); id != "dlg_a" {
		t.Fatalf("after dlg_a owes afresh, next = %s, want dlg_a", id)
	}
}

// The drive's selection takes the delegate's turn, failed restore or not.
func TestAFailedRestoreTakesTheDelegatesTurn(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}
	root.drivePendingDelegateAttention()
	c := root.delegateController
	c.mu.Lock()
	state := c.attention[fenced.grandchildDelegateID]
	taken := state != nil && state.driveTurn != 0
	c.mu.Unlock()
	if !taken {
		t.Fatal("a failed restore left the delegate at the front of the line")
	}
}

// Fairness can't depend on how a pass ends. A delegate whose restore
// succeeds but whose attention stays owed (its drive declined: the child was
// busy) would, if success put it back at the front, be picked every pass
// and starve a sibling whose restore failed, which then never reaches the
// give-up limit either. Every selection moves the picked delegate to the back
// of the line, so eligible delegates take turns whatever each pass did.
func TestEverySelectionTakesItsTurnSoNoDelegateMonopolizesTheDrive(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	for _, id := range []string{"dlg_a", "dlg_b"} {
		seedDelegateControllerIdle(t, c, id, "")
		if !c.noteDelegateAttention(id, "delegate:"+id) {
			t.Fatalf("note %s attention", id)
		}
	}
	var picks []string
	for range 4 {
		id := pickDelegateAttention(t, c)
		if id == "dlg_b" {
			// dlg_b restores fine but its attention stays owed.
			c.delegateAttentionRestored(id)
		}
		picks = append(picks, id)
	}
	if want := []string{"dlg_a", "dlg_b", "dlg_a", "dlg_b"}; !slices.Equal(picks, want) {
		t.Fatalf("picks = %v, want the two to alternate %v", picks, want)
	}
}

// A child's cold restore first makes each non-resident ancestor resident, and
// it can do that only for an idle one (idleDelegateRestoreCommit). A parent
// that is running without a resident runtime (after a restart, until its
// generation is recovered) makes every restore of the child fail target_busy.
// So a child whose chain can't be made resident waits, neither selected nor
// runnable but still pending, until its parent is resident or idle.
func TestAChildWaitsWhileItsParentIsRunningWithoutARuntime(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	if !c.noteDelegateAttention("dlg_child", "delegate:dlg_child") {
		t.Fatal("note child attention")
	}

	if delegateID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("selected %s while its parent runs with no resident runtime; its restore can only fail", delegateID)
	}
	if c.hasRunnableDelegateAttention() {
		t.Fatal("attention under a non-resident running parent reads as runnable, so the drive keeps attempting it")
	}
	if !c.hasPendingDelegateAttention() {
		t.Fatal("the child's attention stopped reading as pending; the retry must keep waiting for the parent")
	}

	// Once the parent's runtime is resident, the child restores under it.
	c.mu.Lock()
	c.live["dlg_parent"].runtime = &Session{}
	c.mu.Unlock()
	if delegateID, _, pending := c.nextIdleDelegateAttention(); !pending || delegateID != "dlg_child" {
		t.Fatalf("with the parent resident: selected %q pending=%t, want dlg_child", delegateID, pending)
	}
}

// An idle, non-resident parent is no obstacle: the child's restore restores it
// first.
func TestAChildUnderAnIdleColdParentIsSelected(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	if !c.noteDelegateAttention("dlg_child", "delegate:dlg_child") {
		t.Fatal("note child attention")
	}
	if delegateID, _, pending := c.nextIdleDelegateAttention(); !pending || delegateID != "dlg_child" {
		t.Fatalf("under an idle cold parent: selected %q pending=%t, want dlg_child", delegateID, pending)
	}
}

// The walk continues past an idle ancestor: an idle parent can be restored,
// but not under a grandparent that is running without a resident runtime, so
// the grandchild waits for the grandparent the same way. Once the
// grandparent is resident, the chain restores and the grandchild is selected.
func TestAGrandchildWaitsWhileItsGrandparentIsRunningWithoutARuntime(t *testing.T) {
	t.Parallel()
	c := newAttentionSelectionController(t)
	seedDelegateControllerRunning(t, c, "dlg_grandparent", "")
	seedDelegateControllerIdle(t, c, "dlg_parent", "dlg_grandparent")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	if !c.noteDelegateAttention("dlg_child", "delegate:dlg_child") {
		t.Fatal("note child attention")
	}

	if delegateID, _, pending := c.nextIdleDelegateAttention(); pending {
		t.Fatalf("selected %s under a grandparent running with no resident runtime; its restore can only fail", delegateID)
	}
	if c.hasRunnableDelegateAttention() {
		t.Fatal("attention under a non-resident running grandparent reads as runnable")
	}
	if !c.hasPendingDelegateAttention() {
		t.Fatal("the child's attention stopped reading as pending; the retry must keep waiting")
	}

	c.mu.Lock()
	c.live["dlg_grandparent"].runtime = &Session{}
	c.mu.Unlock()
	if delegateID, _, pending := c.nextIdleDelegateAttention(); !pending || delegateID != "dlg_child" {
		t.Fatalf("with the grandparent resident: selected %q pending=%t, want dlg_child", delegateID, pending)
	}
}
