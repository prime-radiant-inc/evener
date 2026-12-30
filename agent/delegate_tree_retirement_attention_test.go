package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
)

// closedRetirementDelegateWithAttention appends and opens one attention item
// on an idle delegate, resolves it first when resolve is set, and closes the
// delegate's resumability. It returns the tree, the retirement controller and
// the delegate; the root closes with the test.
func closedRetirementDelegateWithAttention(t *testing.T, attentionID string, resolve bool) (*delegateTreeController, *RetirementController, delegateResult) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	t.Cleanup(func() { root.Close() })
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, attentionID+"-content"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	if resolve {
		if err := sub.sess.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err != nil {
			t.Fatal(err)
		}
	}
	plans, err := tree.CloseResumability(rootDelegateActor(root.ID()), d.DelegateID, "closure-sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatal(err)
	}
	return tree, c, d
}

// retirementDelegateWithPendingTranscriptAttention appends one attention item
// to a live idle delegate's transcript without opening it, so the transcript
// owes the item while the controller holds no wake for it.
func retirementDelegateWithPendingTranscriptAttention(t *testing.T, attentionID string) (*Session, *delegateTreeController, *RetirementController, delegateResult) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, attentionID+"-content"); err != nil {
		t.Fatal(err)
	}
	return root, tree, c, d
}

// The other direction of the closed-delegate rule: ignoring a closed
// delegate's wakes never lets unresolved attention in its transcript through,
// whether its runtime is resident or not.
func TestRetirementDelegateUnresolvedAttentionOfClosedDelegateBlocks(t *testing.T) {
	t.Parallel()
	_, c, _ := closedRetirementDelegateWithAttention(t, "attention-unresolved-at-closure", false)
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("unresolved attention of a closed delegate escaped: %+v %v", state, err)
	}
}

// The fold is the full read's witness for pending attention even when no
// in-memory wake exists, which is why the full read drops the wake check.
func TestRetirementDelegatePendingTranscriptAttentionWithoutWakeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c, d := retirementDelegateWithPendingTranscriptAttention(t, "attention-pending-no-wake")
	defer root.Close()
	// The store row is the whole witness now: there is no in-memory wake
	// mirror to be absent, and a pending unheld row always raises the flag.
	rows := pendingAttentionRowsForTest(t, tree, d.DelegateID)
	if len(rows) != 1 || rows[0].HeldThrough != 0 || !needsAttentionForTest(t, tree, d.DelegateID) {
		t.Fatalf("fixture = rows:%#v, want one pending unheld row raising NeedsAttention", rows)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		_ = c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("pending transcript attention without a wake escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending transcript attention lost its owner: %+v", state)
	}
}

// A closed delegate with pending transcript attention but no in-memory wake is
// the case that forbids skipping its fold: after a cold restore the projection
// rebuilds no wake for a closed delegate, and the transcript is the only
// witness.
func TestRetirementDelegatePendingTranscriptAttentionOfClosedDelegateWithoutWakeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c, d := retirementDelegateWithPendingTranscriptAttention(t, "attention-pending-closed-no-wake")
	defer root.Close()
	closeDelegateControllerResumability(t, tree, d.DelegateID, "closure-sentinel")
	tree.mu.Lock()
	wakes := len(attentionWakeIDsOf(tree, d.DelegateID))
	aggregate := tree.durable[d.DelegateID]
	closed := aggregate != nil && aggregate.Phase == delegatestore.PhaseClosed && !aggregate.Resumable
	tree.mu.Unlock()
	rows := pendingAttentionRowsForTest(t, tree, d.DelegateID)
	if !closed || len(rows) != 1 || rows[0].HeldThrough != 0 {
		t.Fatalf("fixture = wakes:%d closed:%t rows:%#v, want a closed delegate with the pending store row", wakes, closed, rows)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		_ = c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention of a closed delegate without a wake escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending attention of a closed delegate lost its owner: %+v", state)
	}
}

// The non-blocking read has no transcript folds, so it keeps the wake check as
// its in-memory proxy: a resumable delegate's wake reports, a closed
// delegate's retained wake stays quiet (Resumable alone proves not closed).
func TestRetirementNonBlockingEvidenceWakeScope(t *testing.T) {
	t.Parallel()
	const delegateID = "dlg_target"
	t.Run("closed delegate wake is quiet", func(t *testing.T) {
		t.Parallel()
		const attentionID = "attention-closed-wake-quiet"
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerIdle(t, c, delegateID, "")
		closeDelegateControllerResumability(t, c, delegateID, "closure-sentinel")
		if !c.noteDelegateAttention(delegateID, attentionID) {
			t.Fatal("fixture did not retain the closed delegate's wake")
		}
		for _, blocker := range c.retirementNonBlockingEvidenceRead(true) {
			if blocker.Category == "delegate" && blocker.DelegateID == delegateID {
				t.Fatalf("closed delegate's retained wake reported as a blocker: %+v", blocker)
			}
		}
	})
	t.Run("resumable delegate wake reports", func(t *testing.T) {
		t.Parallel()
		const attentionID = "attention-open-wake-reported"
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerIdle(t, c, delegateID, "")
		if !c.noteDelegateAttention(delegateID, attentionID) {
			t.Fatal("fixture did not note the wake")
		}
		found := false
		for _, blocker := range c.retirementNonBlockingEvidenceRead(true) {
			if blocker.Category == "delegate" && blocker.DelegateID == delegateID {
				found = true
			}
		}
		if !found {
			t.Fatal("a resumable delegate's noted wake disappeared from the non-blocking read")
		}
	})
}

func TestRetirementDelegateAttentionSourceRefusal(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	cold := retirementIdleDelegate(t, root)
	if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
		t.Fatal(err)
	}
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	const attentionID = "attention-original-sentinel"
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "attention-content-sentinel"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := transcriptPath(root.stateDir, d.ChildSessionID)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tree.mu.Lock()
	generation := tree.durable[d.DelegateID].Generation
	_, pending := attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	tree.mu.Unlock()
	if !pending {
		t.Fatal("original attention source was not populated")
	}
	finish := retirementPauseColdClaim(t, c, schema.SessionMetaPath(root.stateDir, cold.ChildSessionID))
	defer finish()
	added, blocker, _, emit, err := tree.tryOpenDelegateAttention(d.DelegateID, attentionID)
	if !errors.Is(err, ErrRetirementUnavailable) || added || blocker != nil || emit {
		t.Fatalf("populated attention entry not refused: added=%v emit=%v %v", added, emit, err)
	}
	tree.mu.Lock()
	_, pending = attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	exact := tree.durable[d.DelegateID].Generation == generation
	tree.mu.Unlock()
	if !pending || !exact {
		t.Fatal("refusal lost original attention source/generation")
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("refusal changed original attention events: %v", err)
	}
	preserved, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, preserved) {
		t.Fatalf("refusal changed original attention transcript: %v", err)
	}
	finish()
	if !root.driveDelegateAttention(sub) {
		t.Fatal("real attention owner did not accept original source")
	}
	retirementSettleDelegate(t, root, d)
	if rows := pendingAttentionRowsForTest(t, tree, d.DelegateID); len(rows) != 0 {
		t.Fatalf("original attention was not settled: rows=%#v", rows)
	}
	tree.mu.Lock()
	current := tree.durable[d.DelegateID].Generation
	tree.mu.Unlock()
	if current != generation+1 {
		t.Fatalf("attention owner generation = %d, original=%d", current, generation)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled attention source blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

// The eligibility direction of the same owner: while the original attention
// source is pending the tree must deny a claim, and only the real owner's
// settlement of that exact source restores eligibility.
func TestRetirementDelegateAttentionPendingBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	sub := root.subagents.get(d.ChildSessionID)
	const attentionID = "attention-pending-sentinel"
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "attention-pending-content"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	tree.mu.Lock()
	_, pending := attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	tree.mu.Unlock()
	if !pending {
		t.Fatal("original attention source was not populated")
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending attention lost its original owner: %+v", state)
	}
	if !root.driveDelegateAttention(sub) {
		t.Fatal("real attention owner did not accept original source")
	}
	retirementSettleDelegate(t, root, d)
	if rows := pendingAttentionRowsForTest(t, tree, d.DelegateID); len(rows) != 0 {
		t.Fatalf("original attention was not settled: rows=%#v", rows)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled attention blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

// retirementEvidence must answer whether a delegate owes unheld attention while
// it still holds c.mu: FinishGeneration mutates the same durable aggregate under
// that lock. An unheld row blocks retirement on open and closed delegates; a
// stop-held or journal-resolved row does not.
func TestRetirementEvidenceSnapshotsUnheldAttentionUnderLock(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	open := retirementIdleDelegate(t, root)
	closed := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	tree.durable[closed.DelegateID].Phase = delegatestore.PhaseClosed
	tree.mu.Unlock()
	defer func() {
		tree.mu.Lock()
		tree.durable[closed.DelegateID].Phase = delegatestore.PhaseIdle
		tree.mu.Unlock()
	}()
	blocked := func(blockers []RetirementBlocker) bool {
		return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool {
			return b.Category == "delegate" && (b.DelegateID == open.DelegateID || b.DelegateID == closed.DelegateID)
		})
	}
	attentionIDs := make(map[string]string, 2)
	for _, d := range []delegateResult{open, closed} {
		attentionID := "attention-retirement-" + d.DelegateID
		sub := root.subagents.get(d.ChildSessionID)
		if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "unheld "+d.DelegateID); err != nil {
			t.Fatalf("append attention for %s: %v", d.DelegateID, err)
		}
		attentionIDs[d.DelegateID] = attentionID
	}
	blockers, _, err := tree.retirementEvidence()
	if err != nil {
		t.Fatalf("retirementEvidence: %v", err)
	}
	if !blocked(blockers) {
		t.Fatalf("unheld attention on open and closed delegates did not block retirement: %+v", blockers)
	}
	// The stop holds one row quiet; the journal resolution spends the other.
	tree.mu.Lock()
	_, err = tree.appendLocked(attentionHeldEvent(open.DelegateID, attentionIDs[open.DelegateID], 1))
	tree.mu.Unlock()
	if err != nil {
		t.Fatalf("hold the open delegate's row: %v", err)
	}
	if err := tree.forgetDelegateAttention(closed.DelegateID, attentionIDs[closed.DelegateID]); err != nil {
		t.Fatalf("resolve the closed delegate's row: %v", err)
	}
	blockers, _, err = tree.retirementEvidence()
	if err != nil {
		t.Fatalf("retirementEvidence after settlement: %v", err)
	}
	if blocked(blockers) {
		t.Fatalf("held or resolved attention still blocked retirement: %+v", blockers)
	}

	// A concurrent FinishGeneration mutates the same durable aggregate. Reading
	// the queue without the controller lock is a data race; this phase fails
	// under -race before the snapshot is taken under the lock.
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	const raceDelegates = 32
	for i := range raceDelegates {
		seedDelegateControllerRunning(t, c, fmt.Sprintf("dlg_race_%d", i), "")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_, _, _ = c.retirementEvidence()
			}
		}
	})
	for i := range raceDelegates {
		lease := delegateLease{delegateID: fmt.Sprintf("dlg_race_%d", i), generation: 1}
		if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("FinishGeneration %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}
