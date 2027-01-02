package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/internal/testwait"
)

func TestRetirementExternalClaimFencesEvidence(t *testing.T) {
	t.Parallel()
	c, _ := newAckRetirementController(t)
	blocked := []RetirementBlocker{{Category: "turn"}}
	if err := c.AttachExternalRoot(nil, func() []RetirementBlocker {
		if _, err := c.BeginMutation("", "input"); !errors.Is(err, ErrRetirementUnavailable) {
			t.Fatalf("mutation during evidence: %v", err)
		}
		return blocked
	}); err != nil {
		t.Fatal(err)
	}
	if snapshot := c.Snapshot(); len(snapshot.Blockers) != 0 {
		t.Fatalf("snapshot before claim: %+v", snapshot)
	}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, blocked) {
		t.Fatalf("blocked claim = %p, %+v, %v", claim, snapshot, err)
	}
	blocked = nil
	release, err := c.BeginMutation("", "input")
	if err != nil {
		t.Fatal(err)
	}
	if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
		t.Fatalf("claim during mutation = %p, %v", claim, err)
	}
	release()
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle claim = %p, %v", claim, err)
	}
	if _, err := c.Prepare(t.Context(), claim); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("native preparation of a sessionless claim: %v", err)
	}
	if err := c.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("commit after abort: %v", err)
	}
}

func TestRetirementExternalClaimIncludesSessionEvidence(t *testing.T) {
	t.Parallel()
	c, _ := newAckRetirementController(t)
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	root.getOrCreateGoalStore().Set("finish the job", time.Now())
	if err := c.AttachExternalRoot(root, func() []RetirementBlocker {
		return []RetirementBlocker{{Category: "turn", SessionID: root.ID()}}
	}); err != nil {
		t.Fatal(err)
	}
	want := []RetirementBlocker{{Category: "autonomous", SessionID: root.ID()}, {Category: "turn", SessionID: root.ID()}}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, want) {
		t.Fatalf("combined evidence = %p, %+v, %v", claim, snapshot, err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, want[:1]) {
		t.Fatalf("native evidence = %p, %+v, %v", claim, snapshot, err)
	}
}

// Removing the active-operation barrier would let a claim overtake admitted input.
func TestRetirementAdmissionWinsWithoutWaiting(t *testing.T) {
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	release, err := c.BeginMutation(root.ID(), "input")
	if err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil || state.Phase != "resident" || len(state.Blockers) == 0 {
		t.Fatalf("admitted input was not a blocker: claim=%v state=%+v", claim, state)
	}
	release()
	release() // release is idempotent, including concurrent cancellation.
	claim, _, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	if _, err := c.BeginMutation(root.ID(), "input"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("claim-first admission: %v", err)
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	release, err = c.BeginMutation(root.ID(), "input")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func retirementTestController(t *testing.T) (*RetirementController, *Session) {
	t.Helper()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(root.Close)
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return c, root
}

// A borrowed handler must finish before teardown, but must not delay Commit or
// allow new admission after Commit. Releasing twice must not drain other readers.
func TestRetirementBorrowedReadersDrainAfterCommit(t *testing.T) {
	t.Parallel()
	c, root := retirementTestController(t)
	release, err := c.Borrow()
	if err != nil {
		t.Fatal(err)
	}
	readerHeld := make(chan struct{})
	finishRead := make(chan struct{})
	readerFinished := make(chan struct{})
	go func() {
		close(readerHeld)
		<-finishRead
		release()
		release()
		close(readerFinished)
	}()
	<-readerHeld
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim with reader: %v %v", claim, err)
	}
	preparingRelease, err := c.Borrow()
	if err != nil {
		t.Fatalf("preparing read: %v", err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BeginMutation(root.ID(), "input"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("mutation after commit: %v", err)
	}
	if _, err := c.Borrow(); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("borrow after commit: %v", err)
	}
	// An already-expired context proves the drain is still pending without a sleep.
	expired, cancel := context.WithDeadline(context.Background(), time.Time{})
	defer cancel()
	if err := c.DrainReaders(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain held reader: %v", err)
	}
	close(finishRead)
	<-readerFinished
	if err := c.DrainReaders(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("duplicate release drained second reader: %v", err)
	}
	var releases sync.WaitGroup
	for range 8 {
		releases.Go(preparingRelease)
	}
	releases.Wait()
	drained := make(chan error, 1)
	go func() { drained <- c.DrainReaders(context.Background()) }()
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Phase; got != "retiring" {
		t.Fatalf("phase = %q", got)
	}
}

// Holding outer work while a claim attempts to win must not prevent nested
// admission. Duplicate blocker projection must not collapse the actual leases.
func TestRetirementNestedMutationsKeepIndependentLeases(t *testing.T) {
	t.Parallel()
	c, root := retirementTestController(t)
	outer, err := c.BeginMutation(root.ID(), "input")
	if err != nil {
		t.Fatal(err)
	}
	claimAttempted := make(chan struct{})
	go func() {
		defer close(claimAttempted)
		if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
			t.Errorf("claim during outer lease: %v %v", claim, err)
		}
	}()
	<-claimAttempted
	inner, err := c.BeginMutation(root.ID(), "input")
	if err != nil {
		t.Fatal(err)
	}
	third, err := c.BeginMutation(root.ID(), "admission")
	if err != nil {
		t.Fatal(err)
	}
	want := []RetirementBlocker{{Category: "admission", SessionID: root.ID()}, {Category: "input", SessionID: root.ID()}}
	state := c.Snapshot()
	if !reflect.DeepEqual(state.Blockers, want) {
		t.Fatalf("sorted distinct blockers: got %+v want %+v", state.Blockers, want)
	}
	state.Blockers[0].Category = "corrupt"
	if got := c.Snapshot().Blockers; !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot aliases controller: %+v", got)
	}
	var releases sync.WaitGroup
	for range 8 {
		releases.Go(outer)
	}
	releases.Wait()
	third()
	if claim, state, err := c.TryClaim(true); err != nil || claim != nil || len(state.Blockers) != 1 || state.Blockers[0].Category != "input" {
		t.Fatalf("outer release lost inner lease: %v %+v %v", claim, state, err)
	}
	inner()
	if claim, _, err := c.TryClaim(true); err != nil || claim == nil {
		t.Fatalf("claim after all releases: %v %v", claim, err)
	}
}

// TestRetirementSettledBlockerIsNotReportedAsCurrent is the regression test
// for the cached-blocker defect: a refused claim's blockers are evidence for
// that attempt, not controller state that outlives it. Once the obligation
// settles, a status snapshot must not keep presenting the old refusal as
// current evidence.
func TestRetirementSettledBlockerIsNotReportedAsCurrent(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	// A queued input is an evidence obligation that is not an admission lease:
	// it forces the full evidence path (rather than the len(c.active) early
	// return) without any live BeginMutation blocker to mask it.
	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	// Settle the obligation.
	root.mu.Lock()
	root.inbox.ReflectClientInput(nil)
	root.mu.Unlock()

	if snap := c.Snapshot(); hasRetirementBlocker(snap.Blockers, "input") {
		t.Fatalf("settled input blocker still reported as current: %+v", snap.Blockers)
	}
}

func hasRetirementBlocker(blockers []RetirementBlocker, category string) bool {
	for _, blocker := range blockers {
		if blocker.Category == category {
			return true
		}
	}
	return false
}

func hasRetirementBlockerFor(blockers []RetirementBlocker, category, sessionID string) bool {
	for _, blocker := range blockers {
		if blocker.Category == category && blocker.SessionID == sessionID {
			return true
		}
	}
	return false
}

// TestRetirementEarlyReturnDoesNotPresentResolvedBlocker is the regression test
// for the stale early-return snapshot: a refused claim's blockers are evidence
// for that attempt, not controller state that a later attempt inherits. When a
// subsequent TryClaim early-returns while work is admitted, it must present the
// live obligation set — not an obligation that has since resolved. The Hub
// resident UI renders RetirementSnapshot.Blockers verbatim, so the observable
// consequence is asserted on the returned snapshot content.
func TestRetirementEarlyReturnDoesNotPresentResolvedBlocker(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	// A queued input is a real evidence obligation (not an admission lease), so
	// the first attempt runs the full evidence path and refuses.
	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	// The obligation resolves without any further claim attempt.
	root.mu.Lock()
	root.inbox.ReflectClientInput(nil)
	root.mu.Unlock()

	// Admitted work forces the next manual attempt down the early-return gate
	// (len(c.active) != 0) instead of re-running evidence.
	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if hasRetirementBlocker(snapshot.Blockers, "input") {
		t.Fatalf("early return re-presented a resolved obligation: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlocker(snapshot.Blockers, "turn") {
		t.Fatalf("early return dropped the live obligation: %+v", snapshot.Blockers)
	}
}

// A refusal recorded against one root must not surface for a later root. Refusal
// evidence belongs to the attempt that produced it and to the generation it was
// read against; AttachRoot changes the generation, so a new root's snapshot must
// present only the new root's current obligations — never the previous root's
// stale refusal (roborev r12, the different-generation/root leak).
func TestRetirementEarlyReturnDoesNotLeakPreviousRootRefusal(t *testing.T) {
	t.Parallel()
	first := newQueuePersistTestSession(t, t.TempDir())
	defer first.Close()
	c := retirementEvidenceController(t, first)

	// A queued input is a real evidence obligation that is not an admission
	// lease, so the first attempt runs the full evidence path and refuses.
	first.mu.Lock()
	first.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	first.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	// Publish a new root. The first root's refusal must not follow it.
	second := newQueuePersistTestSession(t, t.TempDir())
	defer second.Close()
	if err := c.AttachRoot(second); err != nil {
		t.Fatal(err)
	}

	// Admitted work on the new root forces the next manual attempt down the
	// early-return gate instead of re-running evidence.
	release, err := c.BeginMutation(second.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if hasRetirementBlocker(snapshot.Blockers, "input") {
		t.Fatalf("previous root's refusal leaked into the new root: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlocker(snapshot.Blockers, "turn") {
		t.Fatalf("new root's live obligation missing: %+v", snapshot.Blockers)
	}
	for _, blocker := range snapshot.Blockers {
		if blocker.SessionID == first.ID() {
			t.Fatalf("snapshot presents an obligation owned by the previous root: %+v", snapshot.Blockers)
		}
	}
}

// TestRetirementEarlyReturnReportsFreshNonLeaseObligation pins the property the
// two early-return regression tests above leave unpinned: they assert the absence
// of a stale "input" blocker plus the presence of "turn", but "turn" comes from
// the BeginMutation active lease, so they pass even if the fresh non-blocking
// read were removed. Here a queued input is a live non-lease obligation on the
// current root, held while admitted work forces the early-return gate: the
// snapshot must contain both that fresh "input" blocker and the live "turn" lease.
func TestRetirementEarlyReturnReportsFreshNonLeaseObligation(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	// Admitted work forces the next manual attempt down the early-return gate
	// (len(c.active) != 0) instead of re-running full evidence.
	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	// A queued input is an obligation with no lease behind it: only the fresh
	// non-blocking read can surface it, and the lease alone cannot satisfy the
	// assertion below.
	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("early return admitted a claim: %+v", snapshot)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "input", root.ID()) {
		t.Fatalf("early return dropped the fresh non-lease obligation: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "turn", root.ID()) {
		t.Fatalf("early return dropped the live lease: %+v", snapshot.Blockers)
	}
}

// TestRetirementEarlyReturnKeepsTheLeaseThatRefusedIt pins the #3009 load
// flake's root: the pre-evidence early return builds its snapshot from the
// non-blocking read plus a fresh c.active, so a lease that releases between the
// admission predicate and that fresh read disappears and the refusal presents no
// obligation at all. Under load the retirement-attention test hit exactly that
// with the just-resumed attention-retry lease, reading an empty "missing
// notification evidence" snapshot. The lease the claim was refused for must
// survive the read.
func TestRetirementEarlyReturnKeepsTheLeaseThatRefusedIt(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	// Admitted work forces the early return (len(c.active) != 0) instead of a
	// full evidence read.
	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Release the lease inside the snapshot's non-blocking evidence read: the
	// exact interleaving, present at the predicate and gone when the snapshot is
	// assembled.
	c.evidenceGate = func() { release() }

	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("early return admitted a claim: %+v", snapshot)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "turn", root.ID()) {
		t.Fatalf("early-return snapshot lost the lease that refused it: %+v", snapshot.Blockers)
	}

	// Second case: the lease stays held, so it is captured under the predicate
	// and read again from c.active when the snapshot is assembled. The sort +
	// slices.Compact in snapshotWithBlockersLocked must collapse the two copies
	// to one, or every ordinary refusal would double-report its lease.
	c.evidenceGate = nil
	holds, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer holds()
	claim, snapshot, err = c.TryClaim(true)
	if err != nil {
		t.Fatalf("held-lease claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("held lease admitted a claim: %+v", snapshot)
	}
	var turns int
	for _, blocker := range snapshot.Blockers {
		if blocker.Category == "turn" && blocker.SessionID == root.ID() {
			turns++
		}
	}
	if turns != 1 {
		t.Fatalf("early-return snapshot reported the refusing lease %d times, want 1: %+v", turns, snapshot.Blockers)
	}
}

// TestRetirementClaimSnapshotDoesNotMixSwappedRootEvidence drives the real
// root-swap race: TryClaim captures the root and releases c.mu for the
// non-blocking evidence read, and AttachRoot can replace the root and advance the
// generation inside that window. The snapshot must never combine a blocker read
// from the previous root with the new root's live leases. The gate holds the
// claim attempt inside its evidence read (after the capture, before the relock),
// so the swap is ordered strictly between them rather than raced; the assertion is
// on snapshot content, not on any call count.
func TestRetirementClaimSnapshotDoesNotMixSwappedRootEvidence(t *testing.T) {
	t.Parallel()
	first := newQueuePersistTestSession(t, t.TempDir())
	defer first.Close()
	c := retirementEvidenceController(t, first)
	second := newQueuePersistTestSession(t, t.TempDir())
	defer second.Close()

	// A queued input on the old root is a fresh non-lease obligation: the
	// evidence read returns an "input" blocker attributed to first.
	first.mu.Lock()
	first.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	first.mu.Unlock()

	// The old root's admitted lease forces the early-return gate.
	releaseOld, err := c.BeginMutation(first.ID(), "admission")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOld()

	entered := make(chan struct{})
	resume := make(chan struct{})
	c.evidenceGate = func() {
		close(entered)
		<-resume
	}

	type claimResult struct {
		snapshot RetirementSnapshot
		err      error
	}
	result := make(chan claimResult, 1)
	go func() {
		_, snapshot, err := c.TryClaim(true)
		result <- claimResult{snapshot, err}
	}()

	// The gate only runs after TryClaim has captured (root, generation) and
	// dropped c.mu, so once it is entered the swap below is ordered after the
	// capture. AttachRoot then succeeds because c.mu is free.
	<-entered
	if err := c.AttachRoot(second); err != nil {
		t.Fatalf("attach during evidence read: %v", err)
	}
	// A lease admitted on the new root after the swap is the new root's live work.
	releaseNew, err := c.BeginMutation(second.ID(), "turn")
	if err != nil {
		t.Fatalf("admit on new root: %v", err)
	}
	defer releaseNew()
	// Let the evidence read finish; it still reads the captured old root, then
	// claimSnapshotCurrent relocks and combines.
	close(resume)

	got := <-result
	if got.err != nil {
		t.Fatalf("early-return claim: %v", got.err)
	}
	var staleInput, newLease bool
	for _, blocker := range got.snapshot.Blockers {
		if blocker.Category == "input" && blocker.SessionID == first.ID() {
			staleInput = true
		}
		if blocker.Category == "turn" && blocker.SessionID == second.ID() {
			newLease = true
		}
	}
	if staleInput && newLease {
		t.Fatalf("snapshot mixed the previous root's evidence with the new root's leases: %+v", got.snapshot.Blockers)
	}
	if staleInput {
		t.Fatalf("snapshot presented evidence read from the replaced root: %+v", got.snapshot.Blockers)
	}
	if !newLease {
		t.Fatalf("snapshot dropped the new root's live lease: %+v", got.snapshot.Blockers)
	}
}

// TestRetirementNonBlockingEvidenceFailsClosedOnOwnerContention pins the
// fail-closed placeholder: when the owner mutex is held (as it is across a
// durable delegate-store append), the non-blocking read cannot inspect the owner
// state, which carries non-lease-backed obligations. It must report that it could
// not be read rather than reporting the tree clear. The placeholder must not name
// a delegate it never inspected.
func TestRetirementNonBlockingEvidenceFailsClosedOnOwnerContention(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	// Hold the owner mutex for the duration of the attempt, the way an append
	// that owns c.mu does in production.
	tree.mu.Lock()
	_, snapshot, err := c.TryClaim(true)
	tree.mu.Unlock()
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "delegate", root.ID()) {
		t.Fatalf("owner contention reported the tree clear: %+v", snapshot.Blockers)
	}
	for _, blocker := range snapshot.Blockers {
		if blocker.Category == "delegate" && blocker.DelegateID != "" {
			t.Fatalf("placeholder named a delegate it never read: %+v", snapshot.Blockers)
		}
	}
}

// A preparation belongs to one root generation, not just a preparing phase.
// Deliberately invalidate each private identity component to exercise the exact
// claim check independently of pointer equality (ordinary callers cannot edit it).
func TestRetirementRejectsInvalidClaimIdentity(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"commit", "abort"} {
		for _, invalid := range []string{"nil", "copy", "controller", "root", "generation", "committed", "finished"} {
			t.Run(operation+"/"+invalid, func(t *testing.T) {
				c, root := retirementTestController(t)
				claim, _, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %v %v", claim, err)
				}
				candidate := claim
				c.mu.Lock()
				switch invalid {
				case "nil":
					candidate = nil
				case "copy":
					copied := *claim
					candidate = &copied
				case "controller":
					claim.controller = nil
				case "root":
					claim.root = nil
				case "generation":
					claim.generation++
				case "committed":
					claim.committed = true
				case "finished":
					claim.finished = true
				}
				c.mu.Unlock()
				if operation == "commit" {
					err = c.Commit(candidate)
				} else {
					err = c.Abort(candidate, "prepare_failed")
				}
				if !errors.Is(err, ErrRetirementUnavailable) {
					t.Fatalf("accepted %s claim: %v", invalid, err)
				}
				if got := c.Snapshot().Phase; got != "preparing" {
					t.Fatalf("invalid claim changed phase: %q", got)
				}
				if _, err := c.BeginMutation(root.ID(), "input"); !errors.Is(err, ErrRetirementUnavailable) {
					t.Fatalf("invalid claim reopened admission: %v", err)
				}
			})
		}
	}
}

// Reusing an old claim after a root swap must not abort or commit a newer claim.
func TestRetirementRootSwapRejectsStaleClaims(t *testing.T) {
	t.Parallel()
	c, first := retirementTestController(t)
	old, _, err := c.TryClaim(true)
	if err != nil || old == nil {
		t.Fatalf("old claim: %v %v", old, err)
	}
	if err := c.Abort(old, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	release, err := c.BeginMutation(first.ID(), "admission")
	if err != nil {
		t.Fatal(err)
	}
	second := newQueuePersistTestSession(t, t.TempDir())
	defer second.Close()
	if err := c.AttachRoot(second); err != nil {
		t.Fatal(err)
	}
	if second.retirementController.Load() != c {
		t.Fatal("new root missing controller")
	}
	if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
		t.Fatalf("swap lease bypassed: %v %v", claim, err)
	}
	release()
	current, _, err := c.TryClaim(true)
	if err != nil || current == nil {
		t.Fatalf("current claim: %v %v", current, err)
	}
	if current.root != second || current.generation <= old.generation {
		t.Fatal("claim retained stale root generation")
	}
	if err := c.Commit(old); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("stale commit: %v", err)
	}
	if err := c.Abort(old, "prepare_failed"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("stale abort: %v", err)
	}
	if claim, _, err := c.TryClaim(true); claim != nil || !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("concurrent claim: %v %v", claim, err)
	}
	if err := c.AttachRoot(first); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("swap during preparation: %v", err)
	}
	if err := c.Commit(current); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(current); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("double commit: %v", err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatalf("zero-reader drain: %v", err)
	}
}

// A failed drain or release after Commit must never restore a mutable resident.
func TestRetirementFailureAfterCommitCannotAbort(t *testing.T) {
	t.Parallel()
	c, root := retirementTestController(t)
	release, err := c.Borrow()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Time{})
	defer cancel()
	if err := c.DrainReaders(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain: %v", err)
	}
	for _, failure := range []string{"reader_drain_failed", "release_failed", "prepare_failed"} {
		if err := c.Abort(claim, failure); !errors.Is(err, ErrRetirementUnavailable) {
			t.Fatalf("abort %s: %v", failure, err)
		}
	}
	state := c.Snapshot()
	if state.Phase != "retiring" || state.Failure != "reader_drain_failed" {
		t.Fatalf("failed drain state: %+v", state)
	}
	if _, err := c.BeginMutation(root.ID(), "input"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("mutation: %v", err)
	}
	if err := c.AttachRoot(root); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("attach: %v", err)
	}
	release()
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Phase; got != "retiring" {
		t.Fatalf("successful retry reopened phase: %s", got)
	}
}

// Raw preparation errors must never enter the observable machine-category field.
func TestRetirementAbortBoundsFailure(t *testing.T) {
	t.Parallel()
	c, _ := retirementTestController(t)
	for _, tc := range []struct{ input, want string }{
		{"prepare_failed", "prepare_failed"}, {"release_failed", "release_failed"},
		{"reader_drain_failed", "reader_drain_failed"}, {"", ""},
		{"private prompt at /private/path", "prepare_failed"},
	} {
		claim, _, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("claim: %v %v", claim, err)
		}
		if err := c.Abort(claim, tc.input); err != nil {
			t.Fatal(err)
		}
		state := c.Snapshot()
		if state.Phase != "resident" || state.Failure != tc.want || !state.EligibleSince.IsZero() || !state.Deadline.IsZero() {
			t.Fatalf("abort state: %+v want failure %q", state, tc.want)
		}
		if err := c.Abort(claim, tc.input); !errors.Is(err, ErrRetirementUnavailable) {
			t.Fatalf("double abort: %v", err)
		}
	}
}

// Missing roots cannot prove eligibility, and another process controller cannot
// steal admission authority from an already-attached Session.
func TestRetirementRootAttachmentFailsClosed(t *testing.T) {
	t.Parallel()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if claim, state, err := c.TryClaim(true); err != nil || claim != nil || state.Phase != "resident" ||
		!reflect.DeepEqual(state.Blockers, []RetirementBlocker{{Category: "unsupported"}}) {
		t.Fatalf("rootless claim: %v %+v %v", claim, state, err)
	}
	if err := c.AttachRoot(nil); err == nil {
		t.Fatal("accepted nil root")
	}
	if err := c.AttachExternalRoot(nil, nil); err == nil {
		t.Fatal("accepted external root without evidence")
	}
	owner, root := retirementTestController(t)
	if err := c.AttachRoot(root); err == nil {
		t.Fatal("stole another controller's root")
	}
	if root.retirementController.Load() != owner {
		t.Fatal("replaced root's admission authority")
	}
	if claim, _, err := c.TryClaim(true); claim != nil || err != nil {
		t.Fatalf("failed attachment published root: %v %v", claim, err)
	}
	if err := c.DrainReaders(context.Background()); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("drain before commit: %v", err)
	}
}

// Publication and claim creation must linearize together: a winning attach is
// captured by the claim; a winning claim leaves the rejected root untouched.
func TestRetirementAttachRootRacesClaim(t *testing.T) {
	t.Parallel()
	for range 16 {
		c, first := retirementTestController(t)
		second := newQueuePersistTestSession(t, t.TempDir())
		t.Cleanup(second.Close)
		start := make(chan struct{})
		attached := make(chan error, 1)
		go func() { <-start; attached <- c.AttachRoot(second) }()
		type result struct {
			claim *RetirementClaim
			err   error
		}
		claimed := make(chan result, 1)
		go func() { <-start; claim, _, err := c.TryClaim(true); claimed <- result{claim, err} }()
		close(start)
		attachErr, claimResult := <-attached, <-claimed
		if claimResult.err != nil || claimResult.claim == nil {
			t.Fatalf("claim: %+v", claimResult)
		}
		if attachErr == nil {
			if claimResult.claim.root != second || second.retirementController.Load() != c {
				t.Fatal("claim missed published root")
			}
		} else {
			if !errors.Is(attachErr, ErrRetirementUnavailable) {
				t.Fatal(attachErr)
			}
			if claimResult.claim.root != first || second.retirementController.Load() != nil {
				t.Fatal("rejected attachment changed root identity")
			}
		}
		if err := c.Commit(claimResult.claim); err != nil {
			t.Fatal(err)
		}
	}
}

// Zero disables automatic retirement even if an eligible interval was recorded;
// positive timeouts require an existing, due interval. Establishing proof of that
// interval belongs to the later predicate/timer task, not this primitive.
func TestRetirementAutomaticClaimRequiresDueInterval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		eligible  bool
		advance   time.Duration
		wantClaim bool
	}{
		{"disabled", 0, true, time.Hour, false},
		{"unknown", time.Hour, false, time.Hour, false},
		{"not_due", time.Hour, true, time.Minute, false},
		{"due", time.Hour, true, time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			c, err := NewRetirementController(tc.timeout, clk)
			if err != nil {
				t.Fatal(err)
			}
			root := newQueuePersistTestSession(t, t.TempDir())
			defer root.Close()
			if err := c.AttachRoot(root); err != nil {
				t.Fatal(err)
			}
			if tc.eligible {
				c.eligibleSince = clk.Now()
			}
			clk.Advance(tc.advance)
			claim, state, err := c.TryClaim(false)
			if err != nil || (claim != nil) != tc.wantClaim {
				t.Fatalf("automatic claim: %v %+v %v", claim, state, err)
			}
			if state.Timeout != tc.timeout {
				t.Fatalf("timeout = %s", state.Timeout)
			}
			if tc.timeout == 0 || !tc.eligible {
				if !state.Deadline.IsZero() {
					t.Fatalf("unexpected deadline: %v", state.Deadline)
				}
			} else if want := time.Unix(4600, 0).UTC(); !state.Deadline.Equal(want) {
				t.Fatalf("deadline = %v want %v", state.Deadline, want)
			}
		})
	}
}

// Invalid configuration must not silently enable an unusable timer/controller.
func TestRetirementRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		timeout time.Duration
		clk     RetirementClock
	}{
		{-time.Second, clock.Real()}, {time.Hour, nil},
	} {
		if c, err := NewRetirementController(tc.timeout, tc.clk); err == nil || c != nil {
			t.Fatalf("accepted config: %v %v", c, err)
		}
	}
}

// Unknown categories stay bounded, passive reads/notifications do not reset
// eligibility, and a new mutation does reset it and notifies without blocking.
func TestRetirementChangesAndEligibilityReset(t *testing.T) {
	t.Parallel()
	c, root := retirementTestController(t)
	for range 8 {
		c.Changed()
	}
	select {
	case <-c.changed:
	default:
		t.Fatal("missing change notification")
	}
	select {
	case <-c.changed:
		t.Fatal("notifications did not coalesce")
	default:
	}
	eligible := time.Unix(1000, 0).UTC()
	c.eligibleSince = eligible
	releaseRead, err := c.Borrow()
	if err != nil {
		t.Fatal(err)
	}
	c.Changed()
	releaseRead()
	if state := c.Snapshot(); !state.EligibleSince.Equal(eligible) {
		t.Fatalf("passive read reset interval: %+v", state)
	}
	release, err := c.BeginMutation(root.ID(), "private input text")
	if err != nil {
		t.Fatal(err)
	}
	state := c.Snapshot()
	if !state.EligibleSince.IsZero() || !state.Deadline.IsZero() || !reflect.DeepEqual(state.Blockers, []RetirementBlocker{{Category: "unsupported", SessionID: root.ID()}}) {
		t.Fatalf("mutation state: %+v", state)
	}
	<-c.changed
	release()
	select {
	case <-c.changed:
	default:
		t.Fatal("missing release notification")
	}
	c.eligibleSince = eligible
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	if !c.Snapshot().EligibleSince.IsZero() {
		t.Fatal("root publication retained old interval")
	}
}

// Every category a caller actually passes must survive into the blocker; an
// unlisted value is reported as "unsupported", so a missing entry makes real
// work read as unknown. Unknown values stay bounded, which
// TestRetirementChangesAndEligibilityReset already pins with free text.
func TestRetirementBeginMutationPreservesCallerCategories(t *testing.T) {
	t.Parallel()
	c, root := retirementTestController(t)
	for _, category := range []string{
		"turn", "input", "autonomous", "question", "job", "watch", "delegate",
		"environment", "persistence", "admission", "notification",
		"delegate_drive", "delegate_delivery", "delegate_restore",
	} {
		release, err := c.BeginMutation(root.ID(), category)
		if err != nil {
			t.Fatalf("BeginMutation(%q): %v", category, err)
		}
		var found bool
		for _, blocker := range c.Snapshot().Blockers {
			if blocker.Category == category && blocker.SessionID == root.ID() {
				found = true
			}
		}
		release()
		if !found {
			t.Fatalf("category %q was reported as unsupported instead of the real obligation", category)
		}
	}
}

// startReportingRetirementRun drives Run with a consumer and collects every
// attempt Run reports, so a test can see which outcomes reached the log.
func startReportingRetirementRun(t *testing.T, ctrl *RetirementController, consume func(context.Context, *RetirementClaim) error) chan RetirementAttempt {
	t.Helper()
	reports := make(chan RetirementAttempt, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		_ = ctrl.Run(ctx, consume, func(attempt RetirementAttempt) { reports <- attempt })
	}()
	return reports
}

func awaitRetirementReport(t *testing.T, reports chan RetirementAttempt) RetirementAttempt {
	t.Helper()
	select {
	case attempt := <-reports:
		return attempt
	case <-time.After(10 * time.Second):
		t.Fatal("no retirement attempt reported")
		return RetirementAttempt{}
	}
}

// awaitLastAttemptAt tripwire-polls until the snapshot's last attempt is the
// one made at at and Run has re-established eligibility from that same
// instant. Run reports an attempt before recording it, so any report it
// produced is already in the channel; and waiting for the re-armed interval
// keeps a later Advance from landing before Run re-evaluates, which would
// start the next interval late and make the next tick early.
func awaitLastAttemptAt(t *testing.T, ctrl *RetirementController, at time.Time) *RetirementAttempt {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		snap := ctrl.Snapshot()
		if last := snap.LastAttempt; last != nil && last.At.Equal(at) && snap.EligibleSince.Equal(at) {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot = %+v, want the attempt at %v and eligibility re-established then", snap, at)
		}
		time.Sleep(time.Millisecond)
	}
}

func assertNoRetirementReport(t *testing.T, reports chan RetirementAttempt) {
	t.Helper()
	select {
	case attempt := <-reports:
		t.Fatalf("unexpected report of an unchanged outcome: %+v", attempt)
	default:
	}
}

// TestRetirementTimerRecordsRefusedAttempt pins that an automatic attempt
// refused on full evidence leaves its blockers in the status snapshot, even
// though those blockers are not live leases, and that the refusal is reported
// once: a later tick refused for the same reason updates the attempt's time
// without reporting it again.
func TestRetirementTimerRecordsRefusedAttempt(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	reports := startReportingRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	// A queued input is evidence the root reports without an admission lease,
	// so the live snapshot alone would show no blocker at all.
	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	firstAt := clk.Now()
	clk.fire(t)
	report := awaitRetirementReport(t, reports)
	if !hasRetirementBlocker(report.Blockers, "input") || report.Error != "" {
		t.Fatalf("reported attempt = %+v, want the queued-input refusal", report)
	}
	if last := awaitLastAttemptAt(t, ctrl, firstAt); !hasRetirementBlocker(last.Blockers, "input") {
		t.Fatalf("snapshot last attempt = %+v, want the queued-input refusal", last)
	}

	clk.Advance(time.Hour)
	secondAt := clk.Now()
	clk.fire(t)
	awaitLastAttemptAt(t, ctrl, secondAt)
	assertNoRetirementReport(t, reports)
}

// TestRetirementTimerRecordsPreparationError pins that the consumer's error
// from a failed automatic retirement reaches the status snapshot and is
// reported, and that a change of outcome is reported again.
func TestRetirementTimerRecordsPreparationError(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	failures := []string{"lane read failed", "lane read failed", "job store closed"}
	consume := func(_ context.Context, claim *RetirementClaim) error {
		if err := ctrl.Abort(claim, "prepare_failed"); err != nil {
			t.Errorf("Abort: %v", err)
		}
		failure := failures[0]
		failures = failures[1:]
		return errors.New(failure)
	}
	reports := startReportingRetirementRun(t, ctrl, consume)
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	if report := awaitRetirementReport(t, reports); report.Error != "lane read failed" || len(report.Blockers) != 0 {
		t.Fatalf("reported attempt = %+v, want the preparation error", report)
	}
	if last := awaitLastAttemptAt(t, ctrl, clk.Now()); last.Error != "lane read failed" {
		t.Fatalf("snapshot last attempt = %+v, want the preparation error", last)
	}

	clk.Advance(time.Hour)
	clk.fire(t)
	awaitLastAttemptAt(t, ctrl, clk.Now())
	assertNoRetirementReport(t, reports)

	clk.Advance(time.Hour)
	clk.fire(t)
	if report := awaitRetirementReport(t, reports); report.Error != "job store closed" {
		t.Fatalf("reported attempt = %+v, want the changed preparation error", report)
	}
}

// TestRetirementTimerEarlyTickRecordsNoAttempt pins that a tick before the
// deadline is not an attempt: it neither reports nor replaces the last
// attempt, so status never shows a refusal with no reason.
func TestRetirementTimerEarlyTickRecordsNoAttempt(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	reports := startReportingRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(30 * time.Minute)
	clk.fire(t)
	// Startup may arm the full interval twice (Run's first evaluation and the
	// AttachRoot notification, in either order), so skip full-interval arms
	// until the early tick's re-arm for the remainder.
	for {
		d := clk.awaitArm(t)
		if d == 30*time.Minute {
			break
		}
		if d != time.Hour {
			t.Fatalf("re-arm after early tick = %v, want the 30m remainder", d)
		}
	}
	assertNoRetirementReport(t, reports)
	if last := ctrl.Snapshot().LastAttempt; last != nil {
		t.Fatalf("snapshot last attempt = %+v, want none before the deadline", last)
	}
}

// TestRetirementTimerCommittedFailureIsNotAnAttempt pins that a consumer error
// after Commit is not a failed attempt: the process retired, and the
// teardown failure is already the lifecycle's Failure. Recording it would
// tell an operator a retired daemon failed to retire.
func TestRetirementTimerCommittedFailureIsNotAnAttempt(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	consumed := make(chan struct{})
	consume := func(ctx context.Context, claim *RetirementClaim) error {
		defer close(consumed)
		if err := commitClaim(ctrl)(ctx, claim); err != nil {
			t.Errorf("commit: %v", err)
		}
		return errors.New("retirement release: teardown failed")
	}
	reports := startReportingRetirementRun(t, ctrl, consume)
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	<-consumed
	clk.awaitDisarm(t)
	assertNoRetirementReport(t, reports)
	if last := ctrl.Snapshot().LastAttempt; last != nil {
		t.Fatalf("snapshot last attempt = %+v after a committed retirement, want none", last)
	}
}

// retirementAckClock is a FakeClock whose timer arming is fully observable and
// whose timer firing is fully test-driven. Virtual time still advances only
// via Advance (eligibleSince/deadline arithmetic depends on Now), but the
// timers it hands out never fire on their own: the test delivers each tick
// explicitly with fire, including stale ticks delivered after a disarm — the
// exact race a daemon-owned timer must survive by re-proving eligibility
// instead of trusting the tick.
type retirementAckClock struct {
	*agenttest.FakeClock
	mu      sync.Mutex
	arms    chan time.Duration
	disarms chan struct{}
	timers  []*retirementAckTimer
	creates int
}

func newRetirementAckClock() *retirementAckClock {
	return &retirementAckClock{
		FakeClock: agenttest.NewFakeClock(),
		arms:      make(chan time.Duration, 32),
		disarms:   make(chan struct{}, 32),
	}
}

// newAckRetirementController builds the timer-test controller over a fresh
// acknowledgment clock, the shared setup of the timer tests in this file.
func newAckRetirementController(t *testing.T) (*RetirementController, *retirementAckClock) {
	t.Helper()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	return ctrl, clk
}

func (c *retirementAckClock) NewTimer(d time.Duration) clock.Timer {
	tm := &retirementAckTimer{clk: c, c: make(chan time.Time, 1)}
	c.mu.Lock()
	c.creates++
	c.timers = append(c.timers, tm)
	c.mu.Unlock()
	c.arms <- d
	return tm
}

func (c *retirementAckClock) timerCreates() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creates
}

// fire delivers one tick to the most recently created timer, whether or not
// the controller still considers it armed: a tick already in flight when a
// disarm lands is indistinguishable from a fresh one on the wire.
func (c *retirementAckClock) fire(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	if len(c.timers) == 0 {
		c.mu.Unlock()
		t.Fatal("fire with no timer created")
	}
	tm := c.timers[len(c.timers)-1]
	c.mu.Unlock()
	select {
	case tm.c <- c.Now():
	case <-time.After(10 * time.Second):
		t.Fatal("timer channel never drained; Run is not selecting on it")
	}
}

func (c *retirementAckClock) awaitArm(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.arms:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("no timer arm observed")
		return 0
	}
}

func (c *retirementAckClock) awaitDisarm(t *testing.T) {
	t.Helper()
	testwait.Receive(t, "the timer disarm", c.disarms)
}

// assertNoArmWithin fails on any arm during the grace window; disarms are
// always legal. The grace is wall time, not virtual — the same "a grace, not
// a race" pattern as serve_shutdown_budget_test.go.
func (c *retirementAckClock) assertNoArmWithin(t *testing.T, grace time.Duration) {
	t.Helper()
	deadline := time.After(grace)
	for {
		select {
		case d := <-c.arms:
			t.Fatalf("unexpected timer arm %v", d)
		case <-c.disarms:
		case <-deadline:
			return
		}
	}
}

type retirementAckTimer struct {
	clk *retirementAckClock
	c   chan time.Time
}

func (t *retirementAckTimer) C() <-chan time.Time { return t.c }

func (t *retirementAckTimer) Reset(d time.Duration) bool {
	t.clk.arms <- d
	return true
}

func (t *retirementAckTimer) Stop() bool {
	t.clk.disarms <- struct{}{}
	return true
}

// retirementRunHarness drives one controller Run with a scripted consumer.
// Consumer invocations are announced on calls so the test can sequence
// virtual-time advances against them.
type retirementRunHarness struct {
	ctrl  *RetirementController
	calls chan *RetirementClaim
	done  chan error
}

func startRetirementRun(t *testing.T, ctrl *RetirementController, consume func(context.Context, *RetirementClaim) error) *retirementRunHarness {
	t.Helper()
	h := &retirementRunHarness{
		ctrl:  ctrl,
		calls: make(chan *RetirementClaim, 8),
		done:  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// Run evaluates once as it starts. A root attached before that evaluation
	// arms the timer in it and again for the attach, so wait until it has
	// cleared the mark below.
	ctrl.mu.Lock()
	ctrl.eligibleSince = ctrl.clock.Now()
	ctrl.mu.Unlock()
	go func() {
		h.done <- ctrl.Run(ctx, func(runCtx context.Context, claim *RetirementClaim) error {
			h.calls <- claim
			return consume(runCtx, claim)
		}, nil)
	}()
	testwait.Until(t, "Run's first evaluation", func() bool { return ctrl.Snapshot().EligibleSince.IsZero() })
	return h
}

func (h *retirementRunHarness) awaitCall(t *testing.T) *RetirementClaim {
	t.Helper()
	select {
	case c := <-h.calls:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("retire consumer not called")
		return nil
	}
}

func (h *retirementRunHarness) assertNoCall(t *testing.T, grace time.Duration) {
	t.Helper()
	select {
	case <-h.calls:
		t.Fatal("unexpected retire consumer call")
	case <-time.After(grace):
	}
}

// awaitPhase tripwire-polls until the controller reaches phase, so a test
// never ends (and its TempDir is never reaped) while the consumer is still
// preparing durably on the Run goroutine.
func (h *retirementRunHarness) awaitPhase(t *testing.T, phase string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for h.ctrl.Snapshot().Phase != phase {
		if time.Now().After(deadline) {
			t.Fatalf("phase = %q, want %q", h.ctrl.Snapshot().Phase, phase)
		}
		time.Sleep(time.Millisecond)
	}
}

// commitClaim is the well-behaved consumer: prepare durably, then close
// admission. The daemon's real consumer adds root settlement and release on
// top; the timer contract only needs claim semantics.
func commitClaim(ctrl *RetirementController) func(context.Context, *RetirementClaim) error {
	return func(ctx context.Context, claim *RetirementClaim) error {
		if _, err := ctrl.Prepare(ctx, claim); err != nil {
			_ = ctrl.Abort(claim, "prepare_failed")
			return err
		}
		return ctrl.Commit(claim)
	}
}

// TestRetirementTimerFirstSettledStateArmsFullInterval pins the primary
// contract: the first moment the process becomes fully settled starts a full
// timeout interval — never a leftover fraction — a tick before the deadline
// retires nothing, and a tick at the deadline hands the consumer a claim on
// the attached root.
func TestRetirementTimerFirstSettledStateArmsFullInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first settled arm = %v, want the full 1h interval", d)
	}
	// Half-way tick: nothing is eligible yet; the timer recomputes the
	// remaining interval instead of retiring.
	clk.Advance(30 * time.Minute)
	clk.fire(t)
	h.assertNoCall(t, 100*time.Millisecond)
	if d := clk.awaitArm(t); d != 30*time.Minute {
		t.Fatalf("re-arm after early tick = %v, want the 30m remainder", d)
	}
	clk.Advance(30 * time.Minute)
	clk.fire(t)
	claim := h.awaitCall(t)
	if claim.root != root {
		t.Fatalf("claim root = %p, want the attached root %p", claim.root, root)
	}
	h.awaitPhase(t, "retiring")
}

func TestRetirementTimerCommitsExternalClaimWithoutSession(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, func(_ context.Context, claim *RetirementClaim) error {
		return ctrl.Commit(claim)
	})
	if err := ctrl.AttachExternalRoot(nil, func() []RetirementBlocker { return nil }); err != nil {
		t.Fatal(err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first arm = %v", d)
	}
	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementTimerBlockedDurationNeverAccruesEligibility proves an
// admission lease freezes the interval: held time does not count, a stale
// tick delivered while leased retires nothing, and release starts a fresh
// full interval from the release instant.
func TestRetirementTimerBlockedDurationNeverAccruesEligibility(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	release, err := h.ctrl.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatalf("BeginMutation: %v", err)
	}
	clk.awaitDisarm(t)
	// Two full timeouts pass under the lease; nothing may arm or fire.
	clk.Advance(2 * time.Hour)
	clk.assertNoArmWithin(t, 100*time.Millisecond)
	clk.fire(t) // stale in-flight tick from the disarmed timer
	h.assertNoCall(t, 100*time.Millisecond)

	release()
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after release = %v, want a fresh full 1h interval", d)
	}
	if got := h.ctrl.Snapshot().EligibleSince; !got.Equal(clk.Now()) {
		t.Fatalf("eligibleSince = %v, want the release instant %v (held time must not accrue)", got, clk.Now())
	}
	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

func TestRetirementTimerIdleReleaseCheckFencesWithoutRenewal(t *testing.T) {
	t.Parallel()
	for _, work := range []bool{false, true} {
		t.Run(fmt.Sprintf("overlappingWork=%v", work), func(t *testing.T) {
			ctrl, clk := newAckRetirementController(t)
			h := startRetirementRun(t, ctrl, commitClaim(ctrl))
			root := newQueuePersistTestSession(t, t.TempDir())
			if err := ctrl.AttachRoot(root); err != nil {
				t.Fatal(err)
			}
			clk.awaitArm(t)
			check, err := ctrl.beginLease(root.ID(), "delegate", retirementIdleReleaseCheck)
			if err != nil {
				t.Fatal(err)
			}
			clk.awaitDisarm(t)
			clk.Advance(time.Hour)
			for _, manual := range []bool{true, false} {
				if claim, snapshot, err := ctrl.TryClaim(manual); err != nil || claim != nil || len(snapshot.Blockers) == 0 || !snapshot.Deadline.Equal(clk.Now()) {
					t.Fatalf("claim during idle check (manual=%v): %+v, %v", manual, snapshot, err)
				}
			}
			if !work {
				check()
				if d := clk.awaitArm(t); d != 0 {
					t.Fatalf("overdue timer armed for %v", d)
				}
				clk.fire(t)
				h.awaitCall(t)
				h.awaitPhase(t, "retiring")
				return
			}
			// An overlapping mutation still starts a new full interval, even
			// when it finishes before the idle check.
			finish, err := ctrl.BeginMutation(root.ID(), "turn")
			if err != nil {
				t.Fatal(err)
			}
			finish()
			check()
			if d := clk.awaitArm(t); d != time.Hour {
				t.Fatalf("arm after work = %v, want full interval", d)
			}
		})
	}
}

// TestRetirementTimerStatusTrafficLeavesDeadlineUnchanged proves reads —
// status snapshots and reader borrows — neither reset nor extend the running
// interval. The Hub polls status constantly; if that traffic refreshed
// eligibility the timer would never fire.
func TestRetirementTimerStatusTrafficLeavesDeadlineUnchanged(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	for range 3 {
		_ = h.ctrl.Snapshot()
	}
	unborrow, err := h.ctrl.Borrow()
	if err != nil {
		t.Fatalf("Borrow: %v", err)
	}
	unborrow()
	clk.assertNoArmWithin(t, 100*time.Millisecond)

	clk.Advance(59 * time.Minute)
	clk.fire(t)
	h.assertNoCall(t, 100*time.Millisecond)
	if d := clk.awaitArm(t); d != time.Minute {
		t.Fatalf("re-arm = %v, want the 1m remainder — status traffic must not move the deadline", d)
	}
	clk.Advance(time.Minute)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementTimerZeroTimeoutCreatesNoExpiryTimer pins the disabled-state
// contract: with a zero timeout the controller still tracks eligibility for
// diagnostics, but no expiry timer is ever created and no automatic claim
// happens, however far time advances.
func TestRetirementTimerZeroTimeoutCreatesNoExpiryTimer(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(0, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	// Tripwire: wait until the controller has observed eligibility before
	// asserting no timer exists, so a slow Run cannot mask a late NewTimer.
	deadline := time.Now().Add(10 * time.Second)
	for h.ctrl.Snapshot().EligibleSince.IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("eligibleSince never set with zero timeout; eligibility diagnostics lost")
		}
		time.Sleep(time.Millisecond)
	}
	if n := clk.timerCreates(); n != 0 {
		t.Fatalf("zero timeout created %d expiry timers, want 0", n)
	}
	clk.assertNoArmWithin(t, 100*time.Millisecond)
	clk.Advance(100 * time.Hour)
	h.assertNoCall(t, 200*time.Millisecond)
	if snap := h.ctrl.Snapshot(); !snap.Deadline.IsZero() {
		t.Fatalf("zero timeout must not compute a deadline, got %v", snap.Deadline)
	}
}

// TestRetirementTimerAttachRootRestartsInterval proves publishing a new root
// (thread/clear) restarts the interval from scratch and the eventual claim is
// bound to the NEW root, not the replaced one.
func TestRetirementTimerAttachRootRestartsInterval(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	var h *retirementRunHarness
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	h = startRetirementRun(t, ctrl, commitClaim(ctrl))
	root1 := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root1); err != nil {
		t.Fatalf("AttachRoot(root1): %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(30 * time.Minute)
	root2 := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root2); err != nil {
		t.Fatalf("AttachRoot(root2): %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("arm after root swap = %v, want a fresh full 1h interval", d)
	}
	// The OLD root's deadline (t0+1h) passes half-way through the new
	// interval: quiet recompute, no claim.
	clk.Advance(30 * time.Minute)
	clk.fire(t)
	h.assertNoCall(t, 100*time.Millisecond)
	if d := clk.awaitArm(t); d != 30*time.Minute {
		t.Fatalf("re-arm = %v, want the 30m remainder of the new interval", d)
	}
	clk.Advance(30 * time.Minute)
	clk.fire(t)
	claim := h.awaitCall(t)
	if claim.root != root2 {
		t.Fatalf("claim root = %p, want the replacement root %p", claim.root, root2)
	}
	h.awaitPhase(t, "retiring")
}

// TestRetirementTimerStaleTickRecomputes isolates the in-flight-tick race: a
// tick delivered after a lease disarmed its timer must be re-proven against
// live controller state, and the re-arm after release reflects a fresh
// interval from the release instant, not the stale deadline.
func TestRetirementTimerStaleTickRecomputes(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(59 * time.Minute)
	release, err := h.ctrl.BeginMutation(root.ID(), "job")
	if err != nil {
		t.Fatalf("BeginMutation: %v", err)
	}
	clk.awaitDisarm(t)
	clk.Advance(2 * time.Minute) // the original t0+1h deadline passes leased
	clk.fire(t)                  // stale tick, delivered after the disarm
	h.assertNoCall(t, 100*time.Millisecond)

	release()
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after stale tick = %v, want a fresh full 1h from release", d)
	}
	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementTimerPreparationFailureRearmsFreshInterval proves a REAL
// preparation failure (a canceled preparation context rejected by
// validateRetirementRestore) is survivable: the consumer aborts the claim,
// Run stays alive, and the re-arm is a fresh full interval that later
// produces a second, successful claim.
func TestRetirementTimerPreparationFailureRearmsFreshInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	calls := 0
	consume := func(runCtx context.Context, claim *RetirementClaim) error {
		calls++
		if calls == 1 {
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := ctrl.Prepare(canceled, claim); err == nil {
				t.Errorf("Prepare with a canceled context must fail")
			}
			if err := ctrl.Abort(claim, "prepare_failed"); err != nil {
				t.Errorf("Abort: %v", err)
			}
			return errors.New("prepare failed")
		}
		if _, err := ctrl.Prepare(runCtx, claim); err != nil {
			return err
		}
		return ctrl.Commit(claim)
	}
	h := startRetirementRun(t, ctrl, consume)
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t) // first consumer: real prepare failure, abort, error return
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after preparation failure = %v, want a fresh full 1h interval", d)
	}
	if got := h.ctrl.Snapshot().Failure; got != "prepare_failed" {
		t.Fatalf("failure = %q, want prepare_failed recorded", got)
	}

	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t) // second consumer commits
	h.awaitPhase(t, "retiring")
	if calls != 2 {
		t.Fatalf("consumer calls = %d, want 2", calls)
	}
}

// TestRetirementTimerRunStopsWithContext proves the timer loop is scoped to
// its context: cancellation returns nil, disarms the timer, and no later
// virtual-time advance can retire anything.
func TestRetirementTimerRunStopsWithContext(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ctrl.Run(ctx, commitClaim(ctrl), nil)
	}()
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	cancel()
	err := testwait.Receive(t, "the run to stop with its context", done)
	if err != nil {
		t.Fatalf("Run returned %v, want nil on context cancellation", err)
	}
	clk.awaitDisarm(t)
	clk.Advance(100 * time.Hour)
	if got := ctrl.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %q after Run stop, want resident (no claim taken)", got)
	}
}

// TestRetirementTimerRefusalRearmsIdleInterval proves a refused TryClaim
// re-arms the idle interval. The refusal drops eligibleSince and returns to the
// resident phase, exactly like Abort/AttachRoot/BeginMutation; the controller
// must therefore wake Run so it re-evaluates the now-settled process and starts
// a fresh full interval. Without that change notification Run stays parked on
// its existing timer, no arm is observed, and awaitArm tripwires — the deadline
// would otherwise stay un-armed until an unrelated event forced evaluation.
func TestRetirementTimerRefusalRearmsIdleInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first settled arm = %v, want the full 1h interval", d)
	}

	// A queued input is an evidence obligation the root reports without being
	// an admission lease, so TryClaim takes the full evidence path and refuses.
	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, state, err := h.ctrl.TryClaim(true)
	if err != nil {
		t.Fatalf("TryClaim: %v", err)
	}
	if claim != nil {
		t.Fatalf("queued input did not refuse the claim: %+v", state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	// Run must have been woken to re-evaluate and arm a fresh full interval
	// from the refusal instant.
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after refused claim = %v, want a fresh full 1h interval", d)
	}
	if since := h.ctrl.Snapshot().EligibleSince; since.IsZero() {
		t.Fatal("Run did not re-establish eligibility after the refusal")
	}
}

// TestRetirementRetargetShortensArmedInterval proves a runtime deadline change
// reaches the armed timer: Retarget(1m) on a controller armed for 1h re-arms to
// the shortened interval from the same settled instant, and a tick at the new
// deadline claims.
func TestRetirementRetargetShortensArmedInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first settled arm = %v, want the full 1h interval", d)
	}

	if _, _, err := h.ctrl.Retarget(time.Minute); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if d := clk.awaitArm(t); d != time.Minute {
		t.Fatalf("arm after shorten = %v, want the 1m interval", d)
	}
	if got := h.ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("snapshot timeout = %v, want 1m", got)
	}
	clk.Advance(time.Minute)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementRetargetBelowElapsedIdleFiresAtOnce proves shortening below
// already-elapsed idle time does not wait out the new interval: the re-arm
// clamps to now and the very next tick claims.
func TestRetirementRetargetBelowElapsedIdleFiresAtOnce(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)
	clk.Advance(30 * time.Minute)

	if _, _, err := h.ctrl.Retarget(time.Minute); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if d := clk.awaitArm(t); d != 0 {
		t.Fatalf("arm after below-elapsed shorten = %v, want 0 (deadline already passed)", d)
	}
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementRetargetLengthenSurvivesStaleTick proves the lengthen path:
// the re-arm reflects the longer remaining interval, and a stale tick from the
// pre-lengthen timer — fired before the re-arm, delivered after — retires
// nothing because the claim re-proves the deadline against the new timeout.
func TestRetirementRetargetLengthenSurvivesStaleTick(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Minute, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)
	clk.Advance(30 * time.Second)

	if _, _, err := h.ctrl.Retarget(time.Hour); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	wantRemaining := 59*time.Minute + 30*time.Second
	if d := clk.awaitArm(t); d != wantRemaining {
		t.Fatalf("arm after lengthen = %v, want %v", d, wantRemaining)
	}
	// Stale tick: the 1m timer's deadline (t0+1m) has not passed yet under the
	// new deadline (t0+1h); the claim must re-prove and decline.
	clk.fire(t)
	h.assertNoCall(t, 100*time.Millisecond)
	if d := clk.awaitArm(t); d != wantRemaining {
		t.Fatalf("re-arm after stale tick = %v, want %v", d, wantRemaining)
	}
	clk.Advance(wantRemaining)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementRetargetZeroDisarms proves retargeting to zero restores the
// disabled state: the timer disarms, no later arm or claim happens, and the
// snapshot reports the zero timeout.
func TestRetirementRetargetZeroDisarms(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	if _, _, err := h.ctrl.Retarget(0); err != nil {
		t.Fatalf("Retarget(0): %v", err)
	}
	clk.awaitDisarm(t)
	clk.assertNoArmWithin(t, 100*time.Millisecond)
	if got := h.ctrl.Snapshot().Timeout; got != 0 {
		t.Fatalf("snapshot timeout = %v, want 0", got)
	}
	clk.Advance(100 * time.Hour)
	clk.fire(t) // stale in-flight tick from the disarmed timer
	h.assertNoCall(t, 200*time.Millisecond)
}

// TestRetirementRetargetRejectsNegative proves a negative deadline is refused
// without disturbing the armed interval: the error returns, the snapshot keeps
// the old timeout, and the original deadline still claims.
func TestRetirementRetargetRejectsNegative(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, commitClaim(ctrl))
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	if _, _, err := h.ctrl.Retarget(-time.Minute); err == nil {
		t.Fatal("Retarget accepted a negative timeout")
	}
	if got := h.ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("snapshot timeout = %v, want the unchanged 1h", got)
	}
	clk.assertNoArmWithin(t, 100*time.Millisecond)
	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}

// TestRetirementRetargetRefusesWhilePreparing proves Retarget is fenced by the
// admission phase like every other controller entry point: a preparing or
// retiring controller refuses, and the refusal clears once the claim settles.
func TestRetirementRetargetRefusesWhilePreparing(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckRetirementController(t)
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	claim, _, err := ctrl.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim(true): claim=%v err=%v", claim, err)
	}
	if got := ctrl.Snapshot().Phase; got != "preparing" {
		t.Fatalf("phase = %q, want preparing", got)
	}
	if _, _, err := ctrl.Retarget(time.Minute); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("Retarget while preparing = %v, want ErrRetirementUnavailable", err)
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("refused Retarget changed timeout to %v", got)
	}
	if err := ctrl.Abort(claim, "test_done"); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if _, _, err := ctrl.Retarget(time.Minute); err != nil {
		t.Fatalf("Retarget after abort: %v", err)
	}
	if got := ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("snapshot timeout = %v, want 1m after abort", got)
	}
}

// TestRetirementStampedRetargetUndo proves the write-token undo contract:
// Retarget reports the deadline it replaced and a token naming its own
// write; UndoRetarget restores the replaced deadline only while that write is
// still the newest — a later write, even one choosing the same deadline,
// supersedes the token, because two writers can legitimately choose the same
// value and identity, not equality, must decide which write the deadline
// currently belongs to.
func TestRetirementStampedRetargetUndo(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckRetirementController(t)

	prev, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if prev != time.Hour {
		t.Fatalf("first stamped write reported prev = %v, want the constructed 1h", prev)
	}
	if token == 0 {
		t.Fatal("first stamped write minted token 0, want a nonzero write token")
	}
	if !ctrl.UndoRetarget(token, prev) {
		t.Fatal("UndoRetarget with the newest token = false, want true")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("timeout after undo = %v, want the restored 1h", got)
	}

	// An aliased second write chooses the deadline the first one set; the
	// third write supersedes the second's token, and the second's undo must
	// not reach past either.
	prev2, token2, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("second stamped write: %v", err)
	}
	if prev2 != time.Hour {
		t.Fatalf("second stamped write prev = %v, want 1h", prev2)
	}
	if token2 == token {
		t.Fatalf("aliased second write minted the first write's token %d", token2)
	}
	_, token3, err := ctrl.Retarget(2 * time.Minute)
	if err != nil {
		t.Fatalf("third stamped write: %v", err)
	}
	if ctrl.UndoRetarget(token2, prev2) {
		t.Fatal("UndoRetarget with a superseded token = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != 2*time.Minute {
		t.Fatalf("timeout after refused undo = %v, want the later write's 2m", got)
	}
	if !ctrl.UndoRetarget(token3, time.Minute) {
		t.Fatal("UndoRetarget with the newest token = false, want true")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("timeout after undo = %v, want the restored 1m", got)
	}
}

// TestRetirementUndoRetargetRefusesWhilePreparing proves the undo is fenced
// by the admission phase like Retarget: a preparing controller never
// restores, and the token survives the aborted claim so the same undo works
// once the controller is resident again.
func TestRetirementUndoRetargetRefusesWhilePreparing(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckRetirementController(t)
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	_, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	claim, _, err := ctrl.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim(true): claim=%v err=%v", claim, err)
	}
	if ctrl.UndoRetarget(token, time.Hour) {
		t.Fatal("UndoRetarget while preparing = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("timeout after refused undo = %v, want the undo-untouched 1m", got)
	}
	if err := ctrl.Abort(claim, "test_done"); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if !ctrl.UndoRetarget(token, time.Hour) {
		t.Fatal("UndoRetarget after abort = false, want true")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("timeout after undo = %v, want the restored 1h", got)
	}
}

// TestRetirementAttachRootResetsDeadlineToConfigured proves a fresh root
// starts from the configured deadline, not whatever the predecessor's
// archive decision left armed: attaching the replacement root restores the
// constructed timeout and mints a write of its own, so a predecessor-era
// token can never undo past the reset.
func TestRetirementAttachRootResetsDeadlineToConfigured(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckRetirementController(t)
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	_, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	replacement := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(replacement); err != nil {
		t.Fatalf("AttachRoot for the replacement: %v", err)
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("replacement root deadline = %v, want the configured 1h", got)
	}
	if ctrl.UndoRetarget(token, time.Minute) {
		t.Fatal("UndoRetarget with a predecessor-era token = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("deadline after refused undo = %v, want the configured 1h", got)
	}
}

// TestRetirementAttachRootResetsDisabledDeadline proves the root-swap reset
// also restores the disabled (zero) configured baseline: an archived
// predecessor's shortened deadline must not outlive the Hub-wide disable the
// replacement was configured with.
func TestRetirementAttachRootResetsDisabledDeadline(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(0, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if _, _, err := ctrl.Retarget(time.Minute); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	replacement := newQueuePersistTestSession(t, t.TempDir())
	if err := ctrl.AttachRoot(replacement); err != nil {
		t.Fatalf("AttachRoot for the replacement: %v", err)
	}
	if got := ctrl.Snapshot().Timeout; got != 0 {
		t.Fatalf("replacement root deadline = %v, want the disabled 0", got)
	}
}

// TestRetirementUndoRetargetRejectsUnguardedWrites proves the undo's own
// write path is fenced like Retarget: token 0 never names a real write, and a
// negative restore target is refused — neither may bypass the stamped-write
// validation.
func TestRetirementUndoRetargetRejectsUnguardedWrites(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckRetirementController(t)
	if ctrl.UndoRetarget(0, 5*time.Minute) {
		t.Fatal("UndoRetarget with token 0 = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("timeout after token-0 undo = %v, want the unchanged 1h", got)
	}
	_, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if ctrl.UndoRetarget(token, -time.Minute) {
		t.Fatal("UndoRetarget with a negative target = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("timeout after refused negative undo = %v, want the unchanged 1m", got)
	}
}
