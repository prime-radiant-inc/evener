package retirement

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/internal/testwait"
)

type fakeRoot struct {
	id         string
	owner      atomic.Pointer[Controller]
	mu         sync.Mutex
	evidence   []Blocker
	nbEvidence []Blocker
	onNBRead   func()
}

func newFakeRoot(id string) *fakeRoot {
	return &fakeRoot{id: id}
}

func (r *fakeRoot) AttachRetirementController(c *Controller) bool {
	return r.owner.CompareAndSwap(nil, c) || r.owner.Load() == c
}

func (r *fakeRoot) NonBlockingRetirementEvidence(bool) []Blocker {
	r.mu.Lock()
	hook := r.onNBRead
	out := slices.Clone(r.nbEvidence)
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out
}

func (r *fakeRoot) FenceAndReadRetirementEvidence(*Claim) ([]Blocker, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.evidence), nil
}

func (r *fakeRoot) ClearRetirementFence(*Claim) {}
func (r *fakeRoot) WakeRunnableInputAfterResidency() {
}

func (r *fakeRoot) setEvidence(blockers ...Blocker) {
	r.mu.Lock()
	r.evidence = slices.Clone(blockers)
	r.mu.Unlock()
}

func (r *fakeRoot) setNonBlocking(blockers ...Blocker) {
	r.mu.Lock()
	r.nbEvidence = slices.Clone(blockers)
	r.mu.Unlock()
}

func (r *fakeRoot) setNBHook(fn func()) {
	r.mu.Lock()
	r.onNBRead = fn
	r.mu.Unlock()
}

func newTestController(t *testing.T) (*Controller, *fakeRoot) {
	t.Helper()
	c, err := NewController(0, time.Second, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	root := newFakeRoot("root")
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return c, root
}

func hasBlocker(blockers []Blocker, category string) bool {
	return slices.ContainsFunc(blockers, func(b Blocker) bool { return b.Category == category })
}

func hasBlockerFor(blockers []Blocker, category, sessionID string) bool {
	return slices.ContainsFunc(blockers, func(b Blocker) bool { return b.Category == category && b.SessionID == sessionID })
}

// Removing the active-operation barrier would let a claim overtake admitted input.
func TestRetirementAdmissionWinsWithoutWaiting(t *testing.T) {
	c, root := newTestController(t)
	release, err := c.BeginMutation(root.id, "input")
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
	if _, err := c.BeginMutation(root.id, "input"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("claim-first admission: %v", err)
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	release, err = c.BeginMutation(root.id, "input")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// A borrowed handler must finish before teardown, but must not delay Commit or
// allow new admission after Commit. Releasing twice must not drain other readers.
func TestRetirementBorrowedReadersDrainAfterCommit(t *testing.T) {
	t.Parallel()
	c, root := newTestController(t)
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
	if _, err := c.BeginMutation(root.id, "input"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("mutation after commit: %v", err)
	}
	if _, err := c.Borrow(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("borrow after commit: %v", err)
	}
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
	c, root := newTestController(t)
	outer, err := c.BeginMutation(root.id, "input")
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
	inner, err := c.BeginMutation(root.id, "input")
	if err != nil {
		t.Fatal(err)
	}
	third, err := c.BeginMutation(root.id, "admission")
	if err != nil {
		t.Fatal(err)
	}
	want := []Blocker{{Category: "admission", SessionID: root.id}, {Category: "input", SessionID: root.id}}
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

// A lease released between the admission predicate and snapshot assembly must
// still appear in the refusal snapshot, and a lease still held must appear once.
func TestRetirementEarlyReturnKeepsTheLeaseThatRefusedIt(t *testing.T) {
	t.Parallel()
	c, root := newTestController(t)
	release, err := c.BeginMutation(root.id, "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	root.setNBHook(release)

	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("early return admitted a claim: %+v", snapshot)
	}
	if !hasBlockerFor(snapshot.Blockers, "turn", root.id) {
		t.Fatalf("early-return snapshot lost the lease that refused it: %+v", snapshot.Blockers)
	}

	root.setNBHook(nil)
	holds, err := c.BeginMutation(root.id, "turn")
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
		if blocker.Category == "turn" && blocker.SessionID == root.id {
			turns++
		}
	}
	if turns != 1 {
		t.Fatalf("early-return snapshot reported the refusing lease %d times, want 1: %+v", turns, snapshot.Blockers)
	}
}

// A root swap occurring while claimSnapshotCurrent reads the old root outside
// c.mu must discard the old root's evidence instead of mixing it with new leases.
func TestRetirementClaimSnapshotDoesNotMixSwappedRootEvidence(t *testing.T) {
	t.Parallel()
	c, first := newTestController(t)
	second := newFakeRoot("second")
	first.setNonBlocking(Blocker{Category: "input", SessionID: first.id})

	releaseOld, err := c.BeginMutation(first.id, "admission")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOld()

	entered := make(chan struct{})
	resume := make(chan struct{})
	first.setNBHook(func() {
		close(entered)
		<-resume
	})

	type claimResult struct {
		snapshot Snapshot
		err      error
	}
	result := make(chan claimResult, 1)
	go func() {
		_, snapshot, err := c.TryClaim(true)
		result <- claimResult{snapshot, err}
	}()

	<-entered
	if err := c.AttachRoot(second); err != nil {
		t.Fatalf("attach during evidence read: %v", err)
	}
	releaseNew, err := c.BeginMutation(second.id, "turn")
	if err != nil {
		t.Fatalf("admit on new root: %v", err)
	}
	defer releaseNew()
	close(resume)

	got := <-result
	if got.err != nil {
		t.Fatalf("early-return claim: %v", got.err)
	}
	staleInput := hasBlockerFor(got.snapshot.Blockers, "input", first.id)
	newLease := hasBlockerFor(got.snapshot.Blockers, "turn", second.id)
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

func TestRetirementRejectsInvalidClaimIdentity(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"commit", "abort"} {
		for _, invalid := range []string{"nil", "copy", "controller", "root", "generation", "committed", "finished"} {
			t.Run(operation+"/"+invalid, func(t *testing.T) {
				c, root := newTestController(t)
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
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("accepted %s claim: %v", invalid, err)
				}
				if got := c.Snapshot().Phase; got != "preparing" {
					t.Fatalf("invalid claim changed phase: %q", got)
				}
				if _, err := c.BeginMutation(root.id, "input"); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("invalid claim reopened admission: %v", err)
				}
			})
		}
	}
}

func TestRetirementRootSwapRejectsStaleClaims(t *testing.T) {
	t.Parallel()
	c, first := newTestController(t)
	old, _, err := c.TryClaim(true)
	if err != nil || old == nil {
		t.Fatalf("old claim: %v %v", old, err)
	}
	if err := c.Abort(old, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	release, err := c.BeginMutation(first.id, "admission")
	if err != nil {
		t.Fatal(err)
	}
	second := newFakeRoot("second")
	if err := c.AttachRoot(second); err != nil {
		t.Fatal(err)
	}
	if second.owner.Load() != c {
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
	if err := c.Commit(old); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale commit: %v", err)
	}
	if err := c.Abort(old, "prepare_failed"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale abort: %v", err)
	}
	if claim, _, err := c.TryClaim(true); claim != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("concurrent claim: %v %v", claim, err)
	}
	if err := c.AttachRoot(first); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("swap during preparation: %v", err)
	}
	if err := c.Commit(current); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(current); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("double commit: %v", err)
	}
	if err := c.DrainReaders(context.Background()); err != nil {
		t.Fatalf("zero-reader drain: %v", err)
	}
}

func TestRetirementFailureAfterCommitCannotAbort(t *testing.T) {
	t.Parallel()
	c, root := newTestController(t)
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
		if err := c.Abort(claim, failure); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("abort %s: %v", failure, err)
		}
	}
	state := c.Snapshot()
	if state.Phase != "retiring" || state.Failure != "reader_drain_failed" {
		t.Fatalf("failed drain state: %+v", state)
	}
	if _, err := c.BeginMutation(root.id, "input"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("mutation: %v", err)
	}
	if err := c.AttachRoot(root); !errors.Is(err, ErrUnavailable) {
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

func TestRetirementAbortBoundsFailure(t *testing.T) {
	t.Parallel()
	c, _ := newTestController(t)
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
		if err := c.Abort(claim, tc.input); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("double abort: %v", err)
		}
	}
}

func TestRetirementRootAttachmentFailsClosed(t *testing.T) {
	t.Parallel()
	c, err := NewController(0, time.Second, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if claim, state, err := c.TryClaim(true); err != nil || claim != nil || state.Phase != "resident" ||
		!reflect.DeepEqual(state.Blockers, []Blocker{{Category: "unsupported"}}) {
		t.Fatalf("rootless claim: %v %+v %v", claim, state, err)
	}
	if err := c.AttachRoot(nil); err == nil {
		t.Fatal("accepted nil root")
	}
	owner, root := newTestController(t)
	if err := c.AttachRoot(root); err == nil {
		t.Fatal("stole another controller's root")
	}
	if root.owner.Load() != owner {
		t.Fatal("replaced root's admission authority")
	}
	if claim, _, err := c.TryClaim(true); claim != nil || err != nil {
		t.Fatalf("failed attachment published root: %v %v", claim, err)
	}
	if err := c.DrainReaders(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("drain before commit: %v", err)
	}
}

func TestRetirementAttachRootRacesClaim(t *testing.T) {
	t.Parallel()
	for range 16 {
		c, first := newTestController(t)
		second := newFakeRoot("second")
		start := make(chan struct{})
		attached := make(chan error, 1)
		go func() { <-start; attached <- c.AttachRoot(second) }()
		type result struct {
			claim *Claim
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
			if claimResult.claim.root != second || second.owner.Load() != c {
				t.Fatal("claim missed published root")
			}
		} else {
			if !errors.Is(attachErr, ErrUnavailable) {
				t.Fatal(attachErr)
			}
			if claimResult.claim.root != first || second.owner.Load() != nil {
				t.Fatal("rejected attachment changed root identity")
			}
		}
		if err := c.Commit(claimResult.claim); err != nil {
			t.Fatal(err)
		}
	}
}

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
			c, err := NewController(tc.timeout, time.Second, clk)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(newFakeRoot("root")); err != nil {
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

func TestRetirementRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		timeout time.Duration
		clk     clock.Clock
	}{
		{-time.Second, clock.Real()}, {time.Hour, nil},
	} {
		if c, err := NewController(tc.timeout, time.Second, tc.clk); err == nil || c != nil {
			t.Fatalf("accepted config: %v %v", c, err)
		}
	}
}

func TestRetirementChangesAndEligibilityReset(t *testing.T) {
	t.Parallel()
	c, root := newTestController(t)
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
	release, err := c.BeginMutation(root.id, "private input text")
	if err != nil {
		t.Fatal(err)
	}
	state := c.Snapshot()
	if !state.EligibleSince.IsZero() || !state.Deadline.IsZero() || !reflect.DeepEqual(state.Blockers, []Blocker{{Category: "unsupported", SessionID: root.id}}) {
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

func TestRetirementBeginMutationPreservesCallerCategories(t *testing.T) {
	t.Parallel()
	c, root := newTestController(t)
	for _, category := range []string{
		"turn", "input", "autonomous", "question", "job", "watch", "delegate",
		"environment", "persistence", "admission", "notification",
		"delegate_drive", "delegate_delivery", "delegate_restore",
	} {
		release, err := c.BeginMutation(root.id, category)
		if err != nil {
			t.Fatalf("BeginMutation(%q): %v", category, err)
		}
		found := hasBlockerFor(c.Snapshot().Blockers, category, root.id)
		release()
		if !found {
			t.Fatalf("category %q was reported as unsupported instead of the real obligation", category)
		}
	}
}

func TestRetirementWaitPreCheckDiscardsSupersededRoot(t *testing.T) {
	t.Parallel()
	c, first := newTestController(t)
	first.setNonBlocking(Blocker{Category: "notification", SessionID: first.id})
	release, err := c.BeginNamingMutation(first.id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	c.mu.Lock()
	capturedRoot, capturedGeneration := c.root, c.generation
	c.mu.Unlock()

	if err := c.AttachRoot(newFakeRoot("replacement")); err != nil {
		t.Fatal(err)
	}
	if c.namingExcludedEvidence(capturedRoot, capturedGeneration) {
		t.Fatal("wait pre-check kept a superseded root's evidence as a reason to skip the wait")
	}
}

func TestManualRetireDiscardsASupersededReadWhenItWaits(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	c, err := NewController(0, 15*time.Second, clk)
	if err != nil {
		t.Fatal(err)
	}
	first := newFakeRoot("first")
	replacement := newFakeRoot("replacement")
	if err := c.AttachRoot(first); err != nil {
		t.Fatal(err)
	}
	first.setNonBlocking(Blocker{Category: "notification", SessionID: first.id})
	release, err := c.BeginNamingMutation(first.id)
	if err != nil {
		t.Fatal(err)
	}
	first.setNBHook(func() {
		if err := c.AttachRoot(replacement); err != nil {
			t.Errorf("attach during the pre-check read: %v", err)
		}
	})

	type result struct {
		claim *Claim
		err   error
	}
	done := make(chan result, 1)
	go func() {
		claim, _, err := c.TryManualClaim(context.Background())
		done <- result{claim, err}
	}()
	testwait.Until(t, "manual claim waiting on namer", func() bool {
		return clk.BlockedCount() != 0
	})
	release()
	got := <-done
	if got.err != nil {
		t.Fatalf("TryManualClaim: %v", got.err)
	}
	if got.claim != nil {
		_ = c.Abort(got.claim, "")
	}
}

type ackClock struct {
	*agenttest.FakeClock
	mu      sync.Mutex
	arms    chan time.Duration
	disarms chan struct{}
	timers  []*ackTimer
	creates int
}

func newAckClock() *ackClock {
	return &ackClock{
		FakeClock: agenttest.NewFakeClock(),
		arms:      make(chan time.Duration, 32),
		disarms:   make(chan struct{}, 32),
	}
}

func newAckController(t *testing.T) (*Controller, *ackClock) {
	t.Helper()
	clk := newAckClock()
	ctrl, err := NewController(time.Hour, time.Second, clk)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	return ctrl, clk
}

func (c *ackClock) NewTimer(d time.Duration) clock.Timer {
	tm := &ackTimer{clk: c, c: make(chan time.Time, 1)}
	c.mu.Lock()
	c.creates++
	c.timers = append(c.timers, tm)
	c.mu.Unlock()
	c.arms <- d
	return tm
}

func (c *ackClock) timerCreates() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creates
}

func (c *ackClock) fire(t *testing.T) {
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

func (c *ackClock) awaitArm(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.arms:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("no timer arm observed")
		return 0
	}
}

func (c *ackClock) awaitDisarm(t *testing.T) {
	t.Helper()
	testwait.Receive(t, "the timer disarm", c.disarms)
}

func (c *ackClock) assertNoArmWithin(t *testing.T, grace time.Duration) {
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

type ackTimer struct {
	clk *ackClock
	c   chan time.Time
}

func (t *ackTimer) C() <-chan time.Time        { return t.c }
func (t *ackTimer) Reset(d time.Duration) bool { t.clk.arms <- d; return true }
func (t *ackTimer) Stop() bool                 { t.clk.disarms <- struct{}{}; return true }

type runHarness struct {
	ctrl  *Controller
	calls chan *Claim
	done  chan error
}

func startRun(t *testing.T, ctrl *Controller, consume func(context.Context, *Claim) error) *runHarness {
	t.Helper()
	h := &runHarness{
		ctrl:  ctrl,
		calls: make(chan *Claim, 8),
		done:  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctrl.mu.Lock()
	ctrl.eligibleSince = ctrl.clock.Now()
	ctrl.mu.Unlock()
	go func() {
		h.done <- ctrl.Run(ctx, func(runCtx context.Context, claim *Claim) error {
			h.calls <- claim
			return consume(runCtx, claim)
		}, nil)
	}()
	testwait.Until(t, "Run's first evaluation", func() bool { return ctrl.Snapshot().EligibleSince.IsZero() })
	return h
}

func (h *runHarness) awaitCall(t *testing.T) *Claim {
	t.Helper()
	select {
	case c := <-h.calls:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("retire consumer not called")
		return nil
	}
}

func (h *runHarness) assertNoCall(t *testing.T, grace time.Duration) {
	t.Helper()
	select {
	case <-h.calls:
		t.Fatal("unexpected retire consumer call")
	case <-time.After(grace):
	}
}

func (h *runHarness) awaitPhase(t *testing.T, phase string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for h.ctrl.Snapshot().Phase != phase {
		if time.Now().After(deadline) {
			t.Fatalf("phase = %q, want %q", h.ctrl.Snapshot().Phase, phase)
		}
		time.Sleep(time.Millisecond)
	}
}

func commitOnly(ctrl *Controller) func(context.Context, *Claim) error {
	return func(_ context.Context, claim *Claim) error {
		return ctrl.Commit(claim)
	}
}

func startReportingRun(t *testing.T, ctrl *Controller, consume func(context.Context, *Claim) error) chan Attempt {
	t.Helper()
	reports := make(chan Attempt, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		_ = ctrl.Run(ctx, consume, func(attempt Attempt) { reports <- attempt })
	}()
	return reports
}

func awaitReport(t *testing.T, reports chan Attempt) Attempt {
	t.Helper()
	select {
	case attempt := <-reports:
		return attempt
	case <-time.After(10 * time.Second):
		t.Fatal("no retirement attempt reported")
		return Attempt{}
	}
}

func awaitLastAttemptAt(t *testing.T, ctrl *Controller, at time.Time) *Attempt {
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

func assertNoReport(t *testing.T, reports chan Attempt) {
	t.Helper()
	select {
	case attempt := <-reports:
		t.Fatalf("unexpected report of an unchanged outcome: %+v", attempt)
	default:
	}
}

func TestRetirementTimerRecordsRefusedAttempt(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	reports := startReportingRun(t, ctrl, commitOnly(ctrl))
	root := newFakeRoot("root")
	root.setEvidence(Blocker{Category: "input", SessionID: root.id})
	if err := ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	firstAt := clk.Now()
	clk.fire(t)
	report := awaitReport(t, reports)
	if !hasBlocker(report.Blockers, "input") || report.Error != "" {
		t.Fatalf("reported attempt = %+v, want the queued-input refusal", report)
	}
	if last := awaitLastAttemptAt(t, ctrl, firstAt); !hasBlocker(last.Blockers, "input") {
		t.Fatalf("snapshot last attempt = %+v, want the queued-input refusal", last)
	}

	clk.Advance(time.Hour)
	secondAt := clk.Now()
	clk.fire(t)
	awaitLastAttemptAt(t, ctrl, secondAt)
	assertNoReport(t, reports)
}

func TestRetirementTimerRecordsPreparationError(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	failures := []string{"lane read failed", "lane read failed", "job store closed"}
	consume := func(_ context.Context, claim *Claim) error {
		if err := ctrl.Abort(claim, "prepare_failed"); err != nil {
			t.Errorf("Abort: %v", err)
		}
		failure := failures[0]
		failures = failures[1:]
		return errors.New(failure)
	}
	reports := startReportingRun(t, ctrl, consume)
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	if report := awaitReport(t, reports); report.Error != "lane read failed" || len(report.Blockers) != 0 {
		t.Fatalf("reported attempt = %+v, want the preparation error", report)
	}
	if last := awaitLastAttemptAt(t, ctrl, clk.Now()); last.Error != "lane read failed" {
		t.Fatalf("snapshot last attempt = %+v, want the preparation error", last)
	}

	clk.Advance(time.Hour)
	clk.fire(t)
	awaitLastAttemptAt(t, ctrl, clk.Now())
	assertNoReport(t, reports)

	clk.Advance(time.Hour)
	clk.fire(t)
	if report := awaitReport(t, reports); report.Error != "job store closed" {
		t.Fatalf("reported attempt = %+v, want the changed preparation error", report)
	}
}

func TestRetirementTimerEarlyTickRecordsNoAttempt(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	reports := startReportingRun(t, ctrl, commitOnly(ctrl))
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(30 * time.Minute)
	clk.fire(t)
	for {
		d := clk.awaitArm(t)
		if d == 30*time.Minute {
			break
		}
		if d != time.Hour {
			t.Fatalf("re-arm after early tick = %v, want the 30m remainder", d)
		}
	}
	assertNoReport(t, reports)
	if last := ctrl.Snapshot().LastAttempt; last != nil {
		t.Fatalf("snapshot last attempt = %+v, want none before the deadline", last)
	}
}

func TestRetirementTimerCommittedFailureIsNotAnAttempt(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	consumed := make(chan struct{})
	consume := func(ctx context.Context, claim *Claim) error {
		defer close(consumed)
		if err := commitOnly(ctrl)(ctx, claim); err != nil {
			t.Errorf("commit: %v", err)
		}
		return errors.New("retirement release: teardown failed")
	}
	reports := startReportingRun(t, ctrl, consume)
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	<-consumed
	clk.awaitDisarm(t)
	assertNoReport(t, reports)
	if last := ctrl.Snapshot().LastAttempt; last != nil {
		t.Fatalf("snapshot last attempt = %+v after a committed retirement, want none", last)
	}
}

func TestRetirementTimerFirstSettledStateArmsFullInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	root := newFakeRoot("root")
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first settled arm = %v, want the full 1h interval", d)
	}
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
		t.Fatalf("claim root = %v, want the attached root %v", claim.root, root)
	}
	h.awaitPhase(t, "retiring")
}

func TestRetirementTimerBlockedDurationNeverAccruesEligibility(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	root := newFakeRoot("root")
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	release, err := h.ctrl.BeginMutation(root.id, "turn")
	if err != nil {
		t.Fatalf("BeginMutation: %v", err)
	}
	clk.awaitDisarm(t)
	clk.Advance(2 * time.Hour)
	clk.assertNoArmWithin(t, 100*time.Millisecond)
	clk.fire(t)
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
			ctrl, clk := newAckController(t)
			h := startRun(t, ctrl, commitOnly(ctrl))
			root := newFakeRoot("root")
			if err := ctrl.AttachRoot(root); err != nil {
				t.Fatal(err)
			}
			clk.awaitArm(t)
			check, err := ctrl.BeginIdleReleaseCheck(root.id)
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
			finish, err := ctrl.BeginMutation(root.id, "turn")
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

func TestRetirementTimerStatusTrafficLeavesDeadlineUnchanged(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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

func TestRetirementTimerZeroTimeoutCreatesNoExpiryTimer(t *testing.T) {
	t.Parallel()
	clk := newAckClock()
	ctrl, err := NewController(0, time.Second, clk)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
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

func TestRetirementTimerAttachRootRestartsInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root1")); err != nil {
		t.Fatalf("AttachRoot(root1): %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(30 * time.Minute)
	root2 := newFakeRoot("root2")
	if err := h.ctrl.AttachRoot(root2); err != nil {
		t.Fatalf("AttachRoot(root2): %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("arm after root swap = %v, want a fresh full 1h interval", d)
	}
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
		t.Fatalf("claim root = %v, want the replacement root %v", claim.root, root2)
	}
	h.awaitPhase(t, "retiring")
}

func TestRetirementTimerStaleTickRecomputes(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	root := newFakeRoot("root")
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(59 * time.Minute)
	release, err := h.ctrl.BeginMutation(root.id, "job")
	if err != nil {
		t.Fatalf("BeginMutation: %v", err)
	}
	clk.awaitDisarm(t)
	clk.Advance(2 * time.Minute)
	clk.fire(t)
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

func TestRetirementTimerRunStopsWithContext(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ctrl.Run(ctx, commitOnly(ctrl), nil)
	}()
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	cancel()
	if err := testwait.Receive(t, "the run to stop with its context", done); err != nil {
		t.Fatalf("Run returned %v, want nil on context cancellation", err)
	}
	clk.awaitDisarm(t)
	clk.Advance(100 * time.Hour)
	if got := ctrl.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %q after Run stop, want resident (no claim taken)", got)
	}
}

func TestRetirementTimerRefusalRearmsIdleInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	root := newFakeRoot("root")
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first settled arm = %v, want the full 1h interval", d)
	}
	root.setEvidence(Blocker{Category: "input", SessionID: root.id})
	claim, state, err := h.ctrl.TryClaim(true)
	if err != nil {
		t.Fatalf("TryClaim: %v", err)
	}
	if claim != nil {
		t.Fatalf("queued input did not refuse the claim: %+v", state)
	}
	if !hasBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after refused claim = %v, want a fresh full 1h interval", d)
	}
	if since := h.ctrl.Snapshot().EligibleSince; since.IsZero() {
		t.Fatal("Run did not re-establish eligibility after the refusal")
	}
}

func TestRetirementRetargetShortensArmedInterval(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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

func TestRetirementRetargetBelowElapsedIdleFiresAtOnce(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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

func TestRetirementRetargetLengthenSurvivesStaleTick(t *testing.T) {
	t.Parallel()
	clk := newAckClock()
	ctrl, err := NewController(time.Minute, time.Second, clk)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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

func TestRetirementRetargetZeroDisarms(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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
	clk.fire(t)
	h.assertNoCall(t, 200*time.Millisecond)
}

func TestRetirementRetargetRejectsNegative(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckController(t)
	h := startRun(t, ctrl, commitOnly(ctrl))
	if err := h.ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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

func TestRetirementRetargetRefusesWhilePreparing(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckController(t)
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	claim, _, err := ctrl.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim(true): claim=%v err=%v", claim, err)
	}
	if got := ctrl.Snapshot().Phase; got != "preparing" {
		t.Fatalf("phase = %q, want preparing", got)
	}
	if _, _, err := ctrl.Retarget(time.Minute); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Retarget while preparing = %v, want ErrUnavailable", err)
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

func TestRetirementStampedRetargetUndo(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckController(t)
	prev, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if prev != time.Hour {
		t.Fatalf("first stamped write reported prev = %v, want 1h", prev)
	}
	if token == 0 {
		t.Fatal("first stamped write minted token 0, want a nonzero write token")
	}
	if !ctrl.UndoRetarget(token, prev) {
		t.Fatal("UndoRetarget with the newest token = false, want true")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("timeout after undo = %v, want 1h", got)
	}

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
		t.Fatalf("timeout after refused undo = %v, want 2m", got)
	}
	if !ctrl.UndoRetarget(token3, time.Minute) {
		t.Fatal("UndoRetarget with the newest token = false, want true")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("timeout after undo = %v, want 1m", got)
	}
}

func TestRetirementUndoRetargetRefusesWhilePreparing(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckController(t)
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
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
		t.Fatalf("timeout after refused undo = %v, want 1m", got)
	}
	if err := ctrl.Abort(claim, "test_done"); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if !ctrl.UndoRetarget(token, time.Hour) {
		t.Fatal("UndoRetarget after abort = false, want true")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("timeout after undo = %v, want 1h", got)
	}
}

func TestRetirementAttachRootResetsDeadlineToConfigured(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckController(t)
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	_, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if err := ctrl.AttachRoot(newFakeRoot("replacement")); err != nil {
		t.Fatalf("AttachRoot for the replacement: %v", err)
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("replacement root deadline = %v, want 1h", got)
	}
	if ctrl.UndoRetarget(token, time.Minute) {
		t.Fatal("UndoRetarget with a predecessor-era token = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("deadline after refused undo = %v, want 1h", got)
	}
}

func TestRetirementAttachRootResetsDisabledDeadline(t *testing.T) {
	t.Parallel()
	ctrl, err := NewController(0, time.Second, newAckClock())
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	if err := ctrl.AttachRoot(newFakeRoot("root")); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	if _, _, err := ctrl.Retarget(time.Minute); err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if err := ctrl.AttachRoot(newFakeRoot("replacement")); err != nil {
		t.Fatalf("AttachRoot for the replacement: %v", err)
	}
	if got := ctrl.Snapshot().Timeout; got != 0 {
		t.Fatalf("replacement root deadline = %v, want 0", got)
	}
}

func TestRetirementUndoRetargetRejectsUnguardedWrites(t *testing.T) {
	t.Parallel()
	ctrl, _ := newAckController(t)
	if ctrl.UndoRetarget(0, 5*time.Minute) {
		t.Fatal("UndoRetarget with token 0 = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Hour {
		t.Fatalf("timeout after token-0 undo = %v, want 1h", got)
	}
	_, token, err := ctrl.Retarget(time.Minute)
	if err != nil {
		t.Fatalf("Retarget: %v", err)
	}
	if ctrl.UndoRetarget(token, -time.Minute) {
		t.Fatal("UndoRetarget with a negative target = true, want false")
	}
	if got := ctrl.Snapshot().Timeout; got != time.Minute {
		t.Fatalf("timeout after refused negative undo = %v, want 1m", got)
	}
}
