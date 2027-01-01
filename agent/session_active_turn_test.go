package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// serveSession marks the session as one a daemon is actually draining, which
// is what makes its turns addressable by a client. ConsumeEventsLossless is
// deliberately the only writer of authoritativeConsumer,
// so tests register a real drain rather than setting the flag.
func serveSession(t *testing.T, s *Session) {
	t.Helper()
	s.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
}

// serveSessionWithMutationStore marks the session served and ensures its
// client-mutation store, the shared preamble of the client-mutation tests.
func serveSessionWithMutationStore(t *testing.T, s *Session) {
	t.Helper()
	serveSession(t, s)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
}

// seedClientMutationTurn reserves the active turn slot the way an accepted
// client turn/start does, returning the turn id it claimed.
func seedClientMutationTurn(t *testing.T, s *Session) string {
	t.Helper()
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence++
		snapshot.ActiveTurnID = appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
		return nil
	}); err != nil {
		t.Fatalf("seed a client mutation turn: %v", err)
	}
	return s.clientMutations.Snapshot().ActiveTurnID
}

// TestGoalContinuationTurnCarriesItsNameOnTheOpeningEvent is the wiring test:
// minting a name is useless unless the event that opens the turn carries it,
// because that event is the only thing the AppWire projection reads. Without
// this, replacing processOneInput's mint with "" leaves every other test green
// while every mid-turn control silently breaks on goal turns.
func TestGoalContinuationTurnCarriesItsNameOnTheOpeningEvent(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)

	var mu sync.Mutex
	var continuations []events.GoalContinuationData
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind != events.EventGoalContinuation {
			return
		}
		data, ok := ev.Data.(events.GoalContinuationData)
		if !ok {
			return
		}
		mu.Lock()
		continuations = append(continuations, data)
		mu.Unlock()
	}, func() { close(drained) })

	if _, err := s.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}

	// ProcessInputKind finishes the turn before the asynchronous consumer
	// necessarily sees its events. Join the drain before inspecting them.
	s.Close()
	<-drained
	mu.Lock()
	defer mu.Unlock()
	if len(continuations) != 1 {
		t.Fatalf("EventGoalContinuation count = %d, want 1", len(continuations))
	}
	if !strings.HasPrefix(continuations[0].StableTurnID, "turn_m") {
		t.Fatalf("the goal continuation opened its turn with StableTurnID %q, want a turn_m<n> the daemon's preconditions accept",
			continuations[0].StableTurnID)
	}
}

// TestMintRunningTurnIDNamesAnAgentStartedTurn pins the contract every
// mid-turn control depends on: a turn no client mutation reserved an id for
// still gets one from the single mint site, and it is the durable value the
// preconditions compare against.
func TestMintRunningTurnIDNamesAnAgentStartedTurn(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	turnID, refusal := s.mintRunningTurnID()
	if !strings.HasPrefix(turnID, "turn_m") {
		t.Fatalf("minted %q, want the turn_m<n> family", turnID)
	}
	if refusal != turnNameMinted {
		t.Fatalf("refusal = %v for a successful mint, want turnNameMinted", refusal)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != turnID {
		t.Fatalf("durable ActiveTurnID = %q, want the minted %q", got, turnID)
	}

	s.releaseRunningTurnID(turnID)
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("durable ActiveTurnID after release = %q, want empty", got)
	}
}

// TestGoalContinuationTurnReleasesItsTurnID is the leak guard for the goal
// path, the sibling of TestNotificationTurnReleasesItsTurnID. The minted id
// gates every later turn: AcceptClientMutationStart refuses while ActiveTurnID
// is set and mintRunningTurnID refuses to name the next agent turn, so an id
// held past its turn wedges the session for the life of the process.
func TestGoalContinuationTurnReleasesItsTurnID(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	if _, err := s.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}

	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after the goal turn ended, want it released", got)
	}
}

// TestReleaseRunningTurnIDLeavesAnotherOwnersTurnAlone pins the identity guard,
// which is load-bearing on a real interrupt path rather than defensive: an
// interrupted agent turn has its slot cleared by admission.FinalizeInterrupt
// while the turn is still unwinding, and a turn/start accepted in that window
// writes its own id. An unconditional release would then wipe that client
// mutation's compare-and-commit target, and every control aimed at the user's
// turn would die with Conflict("turn is not active") -- the exact bug class this
// work exists to close.
func TestReleaseRunningTurnIDLeavesAnotherOwnersTurnAlone(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	mine, _ := s.mintRunningTurnID()
	if mine == "" {
		t.Fatal("mintRunningTurnID returned empty; the test needs a minted id to release")
	}
	// The interrupt clears the slot mid-unwind, and a client turn/start claims it.
	theirs := seedClientMutationTurn(t, s)

	s.releaseRunningTurnID(mine)

	if got := s.clientMutations.Snapshot().ActiveTurnID; got != theirs {
		t.Fatalf("releasing %q left ActiveTurnID = %q, want the client mutation's %q untouched", mine, got, theirs)
	}
}

// TestMintRunningTurnIDRefusesWhenATurnIsAlreadyNamed pins the race an
// adversarial review of this change's first draft found: a client turn/start
// accepted between the serve loop dequeuing an agent wake and this mint would
// otherwise have its identity adopted by the agent turn — and a later Stop
// aimed at it would cancel the agent turn while marking the user's never-run
// message "interrupted".
func TestMintRunningTurnIDRefusesWhenATurnIsAlreadyNamed(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	owned := seedClientMutationTurn(t, s)

	got, refusal := s.mintRunningTurnID()
	if got != "" {
		t.Fatalf("mintRunningTurnID = %q, want empty (refuse; the slot is owned)", got)
	}
	// The reason matters as much as the refusal: the notification stand-down
	// tells "someone holds the name" from "the store would not write" and waits
	// differently for each (kata ajg5).
	if refusal != turnNameHeld {
		t.Fatalf("refusal = %v for an owned slot, want turnNameHeld", refusal)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != owned {
		t.Fatalf("ActiveTurnID = %q, want the owner's %q left untouched", got, owned)
	}
}

// TestMintRunningTurnIDRefusesUnderAnInterruptFence matches every other
// durable entry point (session_client_mutation.go:198,407;
// session_client_mutation_queue.go:119,322,389,494), which all refuse while
// an interrupt is pending.
func TestMintRunningTurnIDRefusesUnderAnInterruptFence(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: "cm-1", ExpectedTurnID: "turn_m1",
		}
		return nil
	}); err != nil {
		t.Fatalf("seed an interrupt fence: %v", err)
	}
	got, refusal := s.mintRunningTurnID()
	if got != "" {
		t.Fatalf("mintRunningTurnID = %q under a pending interrupt, want empty", got)
	}
	// Its OWN refusal, not turnNameHeld: a fence over a turn the daemon never
	// named carries the empty name, and runningTurnNameHasOwner answers false
	// for that, so the stand-down needs to tell the two apart (kata ajg5).
	if refusal != turnNameFenced {
		t.Fatalf("refusal = %v under a pending interrupt, want turnNameFenced", refusal)
	}
}

// mintTurnForRelease names a turn on h's session, returning the real held id
// its release path has to hand back.
func mintTurnForRelease(t *testing.T, h *standDownHarness) string {
	t.Helper()
	turnID, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || turnID == "" {
		t.Fatalf("mintRunningTurnID = (%q, %v), want a name for this turn to release", turnID, refusal)
	}
	return turnID
}

// exhaustReleaseRetryBudget drains the remaining release retry attempts after
// the first refused write, waiting for each timer and the write it lost.
func exhaustReleaseRetryBudget(h *standDownHarness, writes <-chan struct{}, timersBefore int) {
	for range runningTurnReleaseRetryLimit {
		h.clock.BlockUntil(timersBefore + 1)
		h.clock.Advance(backoff.MaxDelay)
		<-writes
	}
}

// TestReleaseRunningTurnIDRecoversFromARefusedWrite is kata fbmy's strand. A
// release the client mutation store refuses leaves ActiveTurnID naming a turn
// that is already dead, and what needs the slot waits for it: mintRunningTurnID
// answers turnNameHeld and no steer gets a carrier turn. Nothing outside a
// daemon restart clears it — forgetRunningTurnNoOneOwns runs at load and nowhere else — so a
// single failed write wedges the session for the life of the process.
//
// The recovery has to re-attempt the WRITE. Release runs once, in the unwind of
// the turn that held the name, and nothing re-enters it: waking the serve loop
// (the acquire side's answer, kata ajg5) re-runs mint, never release.
func TestReleaseRunningTurnIDRecoversFromARefusedWrite(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	turnID := mintTurnForRelease(t, h)
	h.failWrites(t)

	timersBefore := h.clock.BlockedCount()
	h.sess.releaseRunningTurnID(turnID)

	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != turnID {
		t.Fatalf("ActiveTurnID = %q after a refused release, want the name %q still held: the strand is this test's premise", got, turnID)
	}
	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("a refused release write armed %d retries, want the baseline %d plus exactly one: nothing else re-attempts the write, and the name it left behind refuses every later turn",
			got, timersBefore)
	}

	// The store recovers, and the retry lands the write it lost.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	h.clock.Advance(backoff.InitialDelay)
	<-h.woken

	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q once the store took writes again, want the retry to have cleared it", got)
	}
	// The acceptance the kata asks for: a later turn on this session, named
	// from live state with no reload in between.
	next, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || next == "" {
		t.Fatalf("the turn after the failed release was named (%q, %v), want a fresh name: the session is still wedged", next, refusal)
	}
}

// TestReleaseRunningTurnIDGivesUpLoudlyWhenTheStoreNeverRecovers bounds the
// other end of the retry. A state dir that will never be writable — a
// read-only mount, a full disk, a deleted directory — cannot hand the name
// back at any pace, and a session whose name can never be released is a
// session that can never start another turn. Retrying that forever hides it
// behind a timer; saying so once and stopping is the honest failure.
func TestReleaseRunningTurnIDGivesUpLoudlyWhenTheStoreNeverRecovers(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	turnID := mintTurnForRelease(t, h)

	// Every durable write announces itself, which is how this test paces the
	// retries: each re-attempt runs on the clock's own callback goroutine, and
	// the next timer is armed only after the write it just lost.
	injected := errors.New("injected client mutation write failure")
	writes := make(chan struct{}, 64)
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		writes <- struct{}{}
		return injected
	}

	timersBefore := h.clock.BlockedCount()
	if got := h.sess.releaseRunningTurnID(turnID); got != turnNameReleaseStoreFailed {
		t.Fatalf("release against a store refusing writes = %v, want turnNameReleaseStoreFailed", got)
	}
	<-writes
	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("a refused release write armed %d retries, want the baseline %d plus exactly one", got, timersBefore)
	}

	exhaustReleaseRetryBudget(h, writes, timersBefore)

	h.awaitWarning(t, "could not be released")

	if got := h.clock.BlockedCount(); got != timersBefore {
		t.Fatalf("armed timers after the budget ran out = %d, want the baseline %d: a name that can never be released must stop retrying, not retry forever",
			got, timersBefore)
	}
	if got := len(writes); got != 0 {
		t.Fatalf("%d release writes beyond the budget of %d attempts", got, runningTurnReleaseRetryLimit)
	}
	if got := h.warningsMatching("could not be released"); got != 1 {
		t.Fatalf("terminal release warnings = %d, want exactly 1: exhausting the budget is one event, and it fires the user's Notification hook", got)
	}
	// The message has to report what actually happened (the real attempt
	// count, not a placeholder) and name the daemon reload -- the only thing
	// that clears a stranded name -- rather than a "session restart", which
	// isn't a real operation on a session.
	if got := h.warningsMatching(fmt.Sprintf("could not be released after %d attempts", runningTurnReleaseRetryLimit)); got != 1 {
		t.Fatalf("terminal warning with the true attempt count %d = %d matches, want exactly 1", runningTurnReleaseRetryLimit, got)
	}
	if got := h.warningsMatching("until it restarts"); got != 0 {
		t.Fatalf("terminal warning still claims a bare session restart clears the name; only the daemon reloading (forgetRunningTurnNoOneOwns, at load) does")
	}
	if got := h.warningsMatching("daemon"); got != 1 {
		t.Fatalf("terminal warning does not mention the daemon reload/load path that actually clears the stranded name")
	}
	// The per-failure diagnostic is latched to the store's unhealthy episode,
	// like mint's. Warning per re-attempt would cost a hook subprocess apiece.
	if got := h.warningsMatching("release running turn failed"); got != 1 {
		t.Fatalf("store-failure warnings across %d re-attempts = %d, want 1: one unhealthy episode is one diagnostic",
			runningTurnReleaseRetryLimit, got)
	}
	// The name is still held, and the session says so rather than pretending
	// otherwise: nothing but a restart clears a write the store never took.
	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != turnID {
		t.Fatalf("ActiveTurnID = %q, want the unreleasable %q: the in-memory slot must not diverge from what the store holds", got, turnID)
	}
}

// TestReleaseRunningTurnIDResetsRetryBudgetOnExhaustion is issue #150's first
// residual. The exhaustion branch used to leave runningTurnReleaseRetry at its
// limit, so a later episode -- the slot cleared by the interrupt path (or any
// path that lands a write), then a new turn's release hits a failing store --
// inherited the prior episode's exhaustion: zero retries and an immediate
// terminal warning whose text was then inaccurate. The exhaustion branch now
// resets the budget, so the next episode gets its full retry count.
//
// Deleting the reset makes this test red: the second episode arms no retry and
// fires the terminal warning immediately.
func TestReleaseRunningTurnIDResetsRetryBudgetOnExhaustion(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	turnID := mintTurnForRelease(t, h)

	// Episode 1: exhaust the budget against a store that never recovers.
	injected := errors.New("injected client mutation write failure")
	writes := make(chan struct{}, 64)
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		writes <- struct{}{}
		return injected
	}
	timersBefore := h.clock.BlockedCount()
	if got := h.sess.releaseRunningTurnID(turnID); got != turnNameReleaseStoreFailed {
		t.Fatalf("release against a store refusing writes = %v, want turnNameReleaseStoreFailed", got)
	}
	<-writes
	exhaustReleaseRetryBudget(h, writes, timersBefore)
	h.awaitWarning(t, "could not be released")
	if got := h.warningsMatching("could not be released"); got != 1 {
		t.Fatalf("episode 1 terminal warnings = %d, want 1", got)
	}
	if got := h.clock.BlockedCount(); got != timersBefore {
		t.Fatalf("armed timers after episode 1 exhaustion = %d, want the baseline %d", got, timersBefore)
	}

	// The store recovers, and the slot is cleared -- the interrupt path lands a
	// write that drops ActiveTurnID, the same thing forgetRunningTurnNoOneOwns
	// does at load. Modelled directly: the point is the slot is free again.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if err := h.sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.ActiveTurnID = ""
		return nil
	}); err != nil {
		t.Fatalf("clear the stranded slot after the store recovered: %v", err)
	}

	// A new turn is named from the now-free slot.
	next, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || next == "" {
		t.Fatalf("mintRunningTurnID after the slot cleared = (%q, %v), want a fresh name", next, refusal)
	}

	// Episode 2: the store fails again, and the new turn's release hits it.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return injected }

	timersBefore2 := h.clock.BlockedCount()
	if got := h.sess.releaseRunningTurnID(next); got != turnNameReleaseStoreFailed {
		t.Fatalf("episode 2 release against a failing store = %v, want turnNameReleaseStoreFailed", got)
	}

	// The reset is what this test is for: episode 2 gets its full retry budget,
	// not the zero retries of an inherited exhaustion. A single retry is armed
	// (the baseline plus one), and no terminal warning fires yet -- the budget
	// is nowhere near spent.
	if got := h.clock.BlockedCount(); got != timersBefore2+1 {
		t.Fatalf("episode 2 armed %d retries, want the baseline %d plus exactly one: the budget was not reset after episode 1's exhaustion, so a later release inherited a spent budget and got zero retries",
			got, timersBefore2)
	}
	if got := h.warningsMatching("could not be released"); got != 1 {
		t.Fatalf("terminal warnings after episode 2's first failure = %d, want 1 (only episode 1's): an unreset budget emits the exhaustion warning immediately on the first failure of the next episode",
			got)
	}
}
