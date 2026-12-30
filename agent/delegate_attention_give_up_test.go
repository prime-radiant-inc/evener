package agent

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A start or restore that fails for a transient reason (the target was busy,
// retirement closed admission) is retried as it stands; any other failure is
// permanent for the purposes of giving up. The attention give-up is its one
// caller today.
func TestIsTransientStartFailure(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		errDelegateTargetBusy,
		ErrRetirementUnavailable,
		errDelegateLaneHeld,
		fmt.Errorf("restore: %w", errDelegateTargetBusy),
		fmt.Errorf("restore: %w", errDelegateLaneHeld),
	} {
		if !isTransientStartFailure(err) {
			t.Errorf("isTransientStartFailure(%v) = false, want true", err)
		}
	}
	for _, err := range []error{nil, errors.New("load committed delegate session metadata: no such file"), errDelegateNotControllable} {
		if isTransientStartFailure(err) {
			t.Errorf("isTransientStartFailure(%v) = true, want false", err)
		}
	}
}

// An unfenced grandchild owes attention, but its cold restore can never
// succeed: its session metadata is gone. After the give-up limit of counted
// failures the drive stops retrying it and hands the attention to the root,
// the way fenced attention is escalated: the root holds the original message
// under its original identity, and the source is resolved.
func TestUnrestorableDelegateAttentionIsHandedToTheRoot(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 3
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}

	for range 3 {
		root.drivePendingDelegateAttention()
	}

	rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := rootFold.Content[fenced.attentionID].Text(); got != "undelivered grandchild message" {
		t.Fatalf("root attention content = %q, want the grandchild's original message handed over", got)
	}
	// The hand-over resolves the source row in delegatestore alone; the
	// grandchild transcript keeps the rendered message and no marker.
	root.delegateController.mu.Lock()
	_, sourceResolved := root.delegateController.durable[fenced.grandchildDelegateID].ResolvedAttention[fenced.attentionID]
	root.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("grandchild attention %q was not resolved in the journal", fenced.attentionID)
	}
}

// Before the limit, a counted failure keeps retrying: nothing is handed over.
func TestDelegateAttentionIsNotHandedOverBeforeTheGiveUpLimit(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 3
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}

	for range 2 {
		root.drivePendingDelegateAttention()
	}

	rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if _, handed := rootFold.Content[fenced.attentionID]; handed {
		t.Fatal("attention handed to the root before the give-up limit")
	}
}

// When the hand-over fails too (here the grandchild's transcript can't be
// read), the delegate is parked: it says so once, at every level, the loop
// stops retrying it, and new attention for it unparks it.
func TestUndeliverableDelegateAttentionParksUntilNewAttention(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 2
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID)); err != nil {
		t.Fatalf("remove grandchild session meta: %v", err)
	}
	path := transcriptPath(fixture.stateDir, fenced.grandchildSessionID)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove grandchild transcript: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("replace grandchild transcript with a directory: %v", err)
	}
	eventsDone := captureSessionEvents(root)

	for range 4 {
		root.drivePendingDelegateAttention()
	}
	controller := root.delegateController
	if controller.hasPendingDelegateAttention() {
		t.Fatal("a parked delegate still reads as pending attention, so the retry keeps spinning")
	}
	if delegateID, _, pending := controller.nextIdleDelegateAttention(); pending {
		t.Fatalf("the drive still selects parked delegate %s", delegateID)
	}

	if _, err := controller.openDelegateAttention(fenced.grandchildDelegateID, "delegate:fresh-attention"); err != nil {
		t.Fatalf("open fresh attention: %v", err)
	}
	if delegateID, _, pending := controller.nextIdleDelegateAttention(); !pending || delegateID != fenced.grandchildDelegateID {
		t.Fatalf("after fresh attention: selected %q pending=%t, want the unparked grandchild", delegateID, pending)
	}
	root.Close()

	var parked []events.WarningData
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionUndeliverable {
			parked = append(parked, warning)
		}
	}
	if len(parked) != 1 {
		t.Fatalf("undeliverable warnings = %+v, want exactly one", parked)
	}
	// With several subagents stuck, each warning must say which one.
	if parked[0].DelegateID != fenced.grandchildDelegateID {
		t.Fatalf("undeliverable warning names delegate %q, want %q", parked[0].DelegateID, fenced.grandchildDelegateID)
	}
}

// A transient failure (the target was busy, retirement closed admission)
// clears on its own and never counts toward giving up.
func TestTransientRestoreFailuresDoNotCountTowardGivingUp(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 2
	for range 5 {
		root.countDelegateAttentionRestoreFailure(fenced.grandchildDelegateID, errDelegateTargetBusy)
		root.countDelegateAttentionRestoreFailure(fenced.grandchildDelegateID, ErrRetirementUnavailable)
	}
	c := root.delegateController
	c.mu.Lock()
	count := attentionRestoreFailuresOf(c, fenced.grandchildDelegateID)
	parked := attentionParkedOf(c, fenced.grandchildDelegateID)
	c.mu.Unlock()
	if count != 0 || parked {
		t.Fatalf("after ten transient failures: count=%d parked=%t, want nothing counted", count, parked)
	}
}

// A successful restore ends the run of counted failures.
func TestASuccessfulRestoreResetsTheFailureCount(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	c := root.delegateController
	c.recordDelegateAttentionRestoreFailure(fenced.grandchildDelegateID)
	c.recordDelegateAttentionRestoreFailure(fenced.grandchildDelegateID)

	root.drivePendingDelegateAttention()

	c.mu.Lock()
	count := attentionRestoreFailuresOf(c, fenced.grandchildDelegateID)
	c.mu.Unlock()
	if count != 0 {
		t.Fatalf("after a successful restore the failure count is still %d, want it cleared", count)
	}
}

// A delegate that stops owing attention, whether its attention is forgotten
// or replaced wholesale from a transcript fold, leaves no parked state or
// failure count behind to shadow attention owed later.
func TestLeavingThePendingSetClearsParkedAndCountedState(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	for _, id := range []string{"dlg_forgotten", "dlg_replaced"} {
		seedDelegateControllerIdle(t, c, id, "")
		if !c.noteDelegateAttention(id, "delegate:"+id) {
			t.Fatalf("note %s attention", id)
		}
		c.recordDelegateAttentionRestoreFailure(id)
		c.parkDelegateAttention(id)
		c.recordDelegateAttentionRestoreFailure(id)
	}
	c.forgetDelegateAttention("dlg_forgotten", "delegate:dlg_forgotten")
	c.forgetDelegateAttention("dlg_replaced", "delegate:dlg_replaced")
	for _, id := range []string{"dlg_forgotten", "dlg_replaced"} {
		if attentionParkedOf(c, id) {
			t.Errorf("%s still parked after leaving the pending set", id)
		}
		if count := attentionRestoreFailuresOf(c, id); count != 0 {
			t.Errorf("%s still counts %d failures after leaving the pending set", id, count)
		}
	}
}

// A delegate whose transcript is gone has nothing to hand over: the
// attention must not be forgotten as though it had been delivered. Giving up
// parks it and says so.
func TestGivingUpOnAMissingTranscriptParksInsteadOfDropping(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 2
	for _, path := range []string{
		schema.SessionMetaPath(fixture.stateDir, fenced.grandchildSessionID),
		transcriptPath(fixture.stateDir, fenced.grandchildSessionID),
	} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	eventsDone := captureSessionEvents(root)

	for range 2 {
		root.drivePendingDelegateAttention()
	}
	stillOwed, parked := fenced.owedAndParked()
	root.Close()
	if !parked || !stillOwed {
		t.Fatalf("after giving up on a missing transcript: parked=%t owed=%t, want the attention kept and the delegate parked", parked, stillOwed)
	}
	undeliverable := 0
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionUndeliverable {
			undeliverable++
		}
	}
	if undeliverable != 1 {
		t.Fatalf("undeliverable warnings = %d, want one", undeliverable)
	}
}

// Overlapping passes that both give up on the same delegate park it once and
// say so once.
func TestParkingTwiceWarnsOnce(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	path := transcriptPath(fixture.stateDir, fenced.grandchildSessionID)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove grandchild transcript: %v", err)
	}
	eventsDone := captureSessionEvents(root)
	busy := errors.New("load committed delegate session metadata: gone")
	root.giveUpDelegateAttention(fenced.grandchildDelegateID, busy)
	root.giveUpDelegateAttention(fenced.grandchildDelegateID, busy)
	root.Close()
	undeliverable := 0
	for _, warning := range warningEvents(<-eventsDone) {
		if warning.Code == events.WarningCodeDelegateAttentionUndeliverable {
			undeliverable++
		}
	}
	if undeliverable != 1 {
		t.Fatalf("undeliverable warnings = %d, want one for the one park", undeliverable)
	}
}

// A nil error is no failure: it neither counts nor gives up.
func TestANilRestoreErrorIsNotCounted(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root := fenced.root
	root.cfg.testOnly.delegateAttentionGiveUpAfter = 1
	root.countDelegateAttentionRestoreFailure(fenced.grandchildDelegateID, nil)
	c := root.delegateController
	c.mu.Lock()
	count := attentionRestoreFailuresOf(c, fenced.grandchildDelegateID)
	parked := attentionParkedOf(c, fenced.grandchildDelegateID)
	c.mu.Unlock()
	if count != 0 || parked {
		t.Fatalf("after a nil error: count=%d parked=%t, want nothing recorded", count, parked)
	}
}

// A park stops the drive's cold restores; it does not strand attention a
// closed ancestor has fenced off for good. The fenced scan escalates a parked
// delegate too, and reads its transcript strictly: present, the message goes
// to the root and the park ends with the attention; gone, nothing is
// forgotten as never durable, and the delegate stays parked and owed.
func TestAParkedDelegateIsEscalatedStrictlyWhenItsAncestorCloses(t *testing.T) {
	parkedUnderClosedParent := func(t *testing.T) fencedGrandchildAttention {
		t.Helper()
		fenced := newFencedGrandchildAttention(t)
		fenced.root.delegateController.parkDelegateAttention(fenced.grandchildDelegateID)
		fenced.closeParent(t)
		return fenced
	}
	// stableRetry reads the root's stable attention retry: the delay it will
	// wait next and whether it is armed.
	stableRetry := func(fenced fencedGrandchildAttention) (time.Duration, bool) {
		fenced.root.attentionMu.Lock()
		defer fenced.root.attentionMu.Unlock()
		return fenced.root.stableAttentionRetry.Delay(), fenced.root.stableAttentionRetry.Active()
	}
	// makeGrandchildTranscriptUnreadable sets the grandchild transcript aside
	// and puts a directory in its place, which stats fine and fails the read.
	// The returned func puts the transcript back.
	makeGrandchildTranscriptUnreadable := func(t *testing.T, fenced fencedGrandchildAttention) (restore func()) {
		t.Helper()
		grandchildTranscript := transcriptPath(fenced.fixture.stateDir, fenced.grandchildSessionID)
		setAside := grandchildTranscript + ".aside"
		if err := os.Rename(grandchildTranscript, setAside); err != nil {
			t.Fatalf("set the grandchild transcript aside: %v", err)
		}
		if err := os.Mkdir(grandchildTranscript, 0o755); err != nil {
			t.Fatalf("put a directory in place of the grandchild transcript: %v", err)
		}
		return func() {
			t.Helper()
			if err := os.Remove(grandchildTranscript); err != nil {
				t.Fatalf("remove the directory in the transcript's place: %v", err)
			}
			if err := os.Rename(setAside, grandchildTranscript); err != nil {
				t.Fatalf("restore the grandchild transcript: %v", err)
			}
		}
	}

	t.Run("transcript present: handed to the root", func(t *testing.T) {
		fenced := parkedUnderClosedParent(t)

		fenced.root.drivePendingDelegateAttention()

		rootFold, err := attentionfold.Read(transcriptPath(fenced.fixture.stateDir, fenced.fixture.meta.ID), fenced.fixture.meta.ID)
		if err != nil {
			t.Fatalf("read root attention fold: %v", err)
		}
		if got := rootFold.Content[fenced.attentionID].Text(); got != "undelivered grandchild message" {
			t.Fatalf("root attention content = %q, want the parked delegate's message escalated", got)
		}
		if owed, parked := fenced.owedAndParked(); owed || parked {
			t.Fatalf("after escalation: owed=%t parked=%t, want neither", owed, parked)
		}
	})

	// Not parallel: it swaps the default slog handler to capture the
	// escalation's warning, which names the missing transcript.
	t.Run("transcript gone: stays parked and owed, and the retry stands down", func(t *testing.T) {
		var logged bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })
		fenced := parkedUnderClosedParent(t)
		if err := os.Remove(transcriptPath(fenced.fixture.stateDir, fenced.grandchildSessionID)); err != nil {
			t.Fatalf("remove grandchild transcript: %v", err)
		}

		fenced.root.drivePendingDelegateAttention()

		if owed, parked := fenced.owedAndParked(); !owed || !parked {
			t.Fatalf("after a failed strict escalation: owed=%t parked=%t, want the attention kept and parked", owed, parked)
		}
		// The delegate already said it is undeliverable; its failed
		// escalation must not re-arm the retry, or the drive re-runs it
		// every backoff tick forever.
		if _, retryArmed := stableRetry(fenced); retryArmed {
			t.Fatal("a parked delegate's failed escalation armed the stable attention retry")
		}
		if got := logged.String(); !strings.Contains(got, "delegate attention failed") || !strings.Contains(got, "no such file or directory") {
			t.Fatalf("daemon log = %q, want the escalation's failure naming the missing transcript", got)
		}
	})

	// A failure the retry may outlast keeps the retry, and each failed pass
	// backs it off further, so a persistent failure does not re-run the
	// escalation at the initial delay forever.
	t.Run("transcript unreadable: the retry backs off", func(t *testing.T) {
		t.Parallel()
		fenced := parkedUnderClosedParent(t)
		clk := agenttest.NewFakeClock()
		fenced.root.clock = clk
		makeGrandchildTranscriptUnreadable(t, fenced)

		fenced.root.drivePendingDelegateAttention()
		if _, active := stableRetry(fenced); !active {
			t.Fatal("a parked delegate's escalation failing on an unreadable transcript did not arm the retry")
		}
		clk.Advance(backoff.InitialDelay)
		clk.Drain()
		if delay, _ := stableRetry(fenced); delay != 2*backoff.InitialDelay {
			t.Fatalf("retry delay after one failed pass = %v, want it backed off to %v", delay, 2*backoff.InitialDelay)
		}
	})

	// Once the failing escalation succeeds, its backoff is over: the next,
	// unrelated failure starts again from the initial delay.
	t.Run("transcript readable again: the backoff resets", func(t *testing.T) {
		t.Parallel()
		fenced := parkedUnderClosedParent(t)
		clk := agenttest.NewFakeClock()
		fenced.root.clock = clk
		restoreTranscript := makeGrandchildTranscriptUnreadable(t, fenced)
		fenced.root.drivePendingDelegateAttention()
		clk.Advance(backoff.InitialDelay)
		clk.Drain()
		if backedOff, _ := stableRetry(fenced); backedOff != 2*backoff.InitialDelay {
			t.Fatalf("this test is not in the state it means to be: retry delay after one failed pass = %v, want %v", backedOff, 2*backoff.InitialDelay)
		}
		restoreTranscript()

		fenced.root.drivePendingDelegateAttention()

		if owed, parked := fenced.owedAndParked(); owed || parked {
			t.Fatalf("after escalation: owed=%t parked=%t, want neither", owed, parked)
		}
		if delay, _ := stableRetry(fenced); delay != backoff.InitialDelay {
			t.Fatalf("retry delay after the escalation succeeded = %v, want it reset to %v", delay, backoff.InitialDelay)
		}
	})
}

// A park stops the drive's cold restores of a delegate whose runtime could
// not be restored or handed over. Once the delegate has a live runtime again
// (the user steered it, say), nothing about that failure stands in the way:
// its own runtime can take the owed attention, so the park must not refuse
// the reservation.
func TestAParkedDelegateWithALiveRuntimeCanReserveItsAttention(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parked", "")
	const attentionID = "delegate:owed-before-the-park"
	if !c.noteDelegateAttention("dlg_parked", attentionID) {
		t.Fatal("note attention")
	}
	c.parkDelegateAttention("dlg_parked")
	runtime := &Session{}
	c.mu.Lock()
	c.live["dlg_parked"] = &delegateLiveState{runtime: runtime}
	c.mu.Unlock()

	if _, err := c.ReserveAttention(runtime, attentionID); err != nil {
		t.Fatalf("ReserveAttention for a parked delegate that is resident again = %v, want the reservation", err)
	}
}

// A parked delegate that nothing fences is not the cold-restore drive's
// work, so it neither reads as runnable nor wakes the drive.
func TestAParkedUnfencedDelegateIsNotRunnable(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_parked", "")
	if !c.noteDelegateAttention("dlg_parked", "delegate:dlg_parked") {
		t.Fatal("note attention")
	}
	if !c.hasRunnableDelegateAttention() {
		t.Fatal("this test is not in the state it means to be: the unparked delegate is not runnable")
	}
	c.parkDelegateAttention("dlg_parked")
	if c.hasRunnableDelegateAttention() {
		t.Fatal("a parked, unfenced delegate reads as runnable")
	}
}

// Only a missing transcript lets a parked delegate's failed escalation stand
// down: nothing can bring that transcript back. Any other failure (appending
// the hand-over to the root, resolving the source) may clear, so it keeps
// the retry.
func TestOnlyAMissingTranscriptStandsAParkedEscalationDown(t *testing.T) {
	t.Parallel()
	missing := fmt.Errorf("%w: %w", errDelegateAttentionSourceMissing, os.ErrNotExist)
	if !parkedEscalationStandsDown(missing) {
		t.Errorf("a missing transcript (%v) kept the retry", missing)
	}
	for _, err := range []error{
		errors.New("append delegate attention to root: disk full"),
		// Only the source transcript's absence stands down: a missing file
		// anywhere else in the hand-over is not the delegate's transcript.
		fmt.Errorf("append delegate attention to root: %w", os.ErrNotExist),
		fmt.Errorf("resolve delegate attention: %w", errDelegateTargetBusy),
	} {
		if parkedEscalationStandsDown(err) {
			t.Errorf("a transient hand-over failure (%v) stood the retry down", err)
		}
	}
}

// A successful escalation ends its backoff even while a retry for other work
// is armed. The reset leaves that retry armed, and the retry's fire backs off
// from the reset delay, not from the delay it was armed with.
func TestABackoffResetHoldsAcrossAnArmedRetry(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root, controller := quietHubTestSession(t, clk)
	seedDelegateControllerIdle(t, controller, "dlg_pending", "")
	if !controller.noteDelegateAttention("dlg_pending", "delegate:dlg_pending") {
		t.Fatal("note attention")
	}
	if !controller.hasPendingDelegateAttention() {
		t.Fatal("this test is not in the state it means to be: no attention is pending")
	}
	const staleDelay = 2 * time.Second
	root.scheduleDelegateAttentionRetry()
	root.attentionMu.Lock()
	delay := root.stableAttentionRetry.Delay()
	root.attentionMu.Unlock()
	// Firings that keep finding the attention pending back the rail off to
	// staleDelay and leave the retry armed at it.
	for delay < staleDelay {
		clk.Advance(delay)
		clk.Drain()
		root.attentionMu.Lock()
		delay = root.stableAttentionRetry.Delay()
		root.attentionMu.Unlock()
	}

	root.resetDelegateAttentionRetryDelay()

	root.attentionMu.Lock()
	active := root.stableAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !active {
		t.Fatal("after the reset: the retry armed before it must stay armed")
	}
	clk.Advance(staleDelay)
	clk.Drain()
	root.attentionMu.Lock()
	delay = root.stableAttentionRetry.Delay()
	root.attentionMu.Unlock()
	if delay != 2*backoff.InitialDelay {
		t.Fatalf("retry delay after the armed retry fired = %v, want %v backed off from the reset delay", delay, 2*backoff.InitialDelay)
	}
}

// Attention a helper owes waits for the person who stopped the session: its
// retry does not wake the session as long as the hold stands, and does again
// once it is gone.
func TestAStoppedSessionIsNotWokenForAHelpersAttention(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	root, controller := quietHubTestSession(t, clk)
	seedDelegateControllerIdle(t, controller, "dlg_pending", "")
	if !controller.noteDelegateAttention("dlg_pending", "delegate:dlg_pending") {
		t.Fatal("note attention")
	}
	store, err := newClientMutationStore(root.stateDir, root.id)
	if err != nil {
		t.Fatal(err)
	}
	root.clientMutations = store
	var wakes atomic.Int64
	root.SetNotifyFunc(func() { wakes.Add(1) })
	hold := func(held bool) {
		t.Helper()
		if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.QueueHeld = held
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	wakesWithinAMinute := func() int64 {
		before := wakes.Load()
		for range 60 {
			clk.Advance(time.Second)
			clk.Drain()
		}
		return wakes.Load() - before
	}

	root.scheduleDelegateAttentionRetry()
	if wakesWithinAMinute() == 0 {
		t.Fatal("this test is not in the state it means to be: the retry wakes nobody")
	}
	hold(true)
	if got := wakesWithinAMinute(); got != 0 {
		t.Errorf("the stopped session was woken %d times in a minute", got)
	}
	hold(false)
	if wakesWithinAMinute() == 0 {
		t.Error("the released session is not woken for the attention it still owes")
	}
}

// A generation started for attention whose launch fails while the journal
// refuses its end is settled once the journal takes writes again. The attention
// it was started for is still queued and gets the next generation.
func TestDelegateAttentionLaunchFailureSettlesOnceTheJournalTakesIt(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	clk := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clk)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	c := root.delegateController

	// The delegate's lane is gone once its generation is committed, so the
	// launch does not revalidate it.
	setLane := func(isolation, dir string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		descriptor := &c.durable[fixture.delegateID].Descriptor
		descriptor.Isolation, descriptor.WorkingDir = isolation, dir
	}
	missing := filepath.Join(t.TempDir(), "gone")
	var laneGone atomic.Bool
	laneGone.Store(true)
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) {
			if laneGone.Load() {
				setLane("worktree", missing)
			}
		}
	})
	finishes := func() []delegatestore.RunFinished {
		t.Helper()
		events, err := delegatestore.ReadEvents(delegateResourceStorePath(root.stateDir, root.id))
		if err != nil {
			t.Fatalf("read delegate journal: %v", err)
		}
		var finishes []delegatestore.RunFinished
		for _, event := range events {
			if event.RunFinished != nil {
				finishes = append(finishes, *event.RunFinished)
			}
		}
		return finishes
	}
	before := len(finishes())
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateRunFinished)

	armStableSupervisionAttention(t, sub, "attention:launch", "inspect once launched")
	testwait.Until(t, "the refused end of the failed launch", func() bool {
		return c.finalizationRecoveryHolds(fixture.delegateID)
	})
	open := delegateAggregateSnapshot(t, c, fixture.delegateID)
	for range 3 {
		clk.Advance(backoff.MaxDelay)
		clk.Drain()
	}
	if got := finishes(); len(got) != before {
		t.Fatalf("finishes while the journal refuses = %#v, want none for the failed launch", got[before:])
	}

	laneGone.Store(false)
	setLane("", fixture.workspace)
	heal()
	testwait.Until(t, "the finishes of the failed launch and of the attention", func() bool {
		if !delegateAggregateSnapshot(t, c, fixture.delegateID).CurrentRunOpen || c.finalizationRecoveryHolds(fixture.delegateID) {
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
		}
		return len(finishes()) >= before+2
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	got := finishes()[before:]
	if len(got) != 2 || got[0].Generation != open.Generation || got[0].Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("finishes = %#v, want generation %d failed once, then the attention's own", got, open.Generation)
	}
	if got[1].Generation != open.Generation+1 || got[1].Disposition != delegatestore.DispositionCompletedNoAction {
		t.Fatalf("attention finish = %#v, want the next generation's private no-action", got[1])
	}
	if pending, err := sub.sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending attention = %v, %v; want it presented", pending, err)
	}
}

// A delivery committed to a non-root receiver wakes the receiver in its own
// right AND arms the root's paced attention retry (#6330): the receiver's own
// wake cannot start its consumption generation — that drive is gated to the
// root — so the delivery must leave a durable root-side retry obligation, not
// just the one-shot poke. The receiver here cannot arm (its controller
// identity is incomplete, as after a partial restore), which is exactly the
// case whose one-shot wake used to strand a parked lane whenever the root's
// single pass was refused.
func TestDelegateAttentionDeliveryArmsTheRootRetryForANonRootReceiver(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	client := llm.NewClient()
	root, err := NewSession(client, testOpenAICompatProfile("delivery-retry-root", "root-model", 0), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	root.delegateController = c
	c.mu.Lock()
	c.rootRuntime = root
	c.mu.Unlock()
	t.Cleanup(func() {
		root.resetDelegateAttentionRetry()
		root.Close()
	})
	// A receiver with no controller identity: the arm refuses, and the
	// committed delivery's own wake must still reach it exactly once.
	var notifies atomic.Int32
	receiver := &Session{id: "lane-receiver", delegateController: c, notifyFunc: func() { notifies.Add(1) }}
	t.Cleanup(func() {
		// The refused arm left its paced re-arm behind on a receiver with no
		// runtime; retire the episode so the retry stops with the test.
		receiver.attentionMu.Lock()
		receiver.delegateAttentionArmIDs = nil
		receiver.resetDelegateAttentionArmRetryLocked()
		receiver.attentionMu.Unlock()
	})
	attentionID := delegateAttentionID(delegateDeliveryID("dlg_lane", 1))
	if err := c.wakeDeliveryReceiverAt(receiver, []string{attentionID}); err != nil {
		t.Fatalf("wake the non-root receiver: %v", err)
	}
	if got := notifies.Load(); got != 1 {
		t.Fatalf("receiver wake count = %d, want 1: the committed delivery wakes the receiver in its own right", got)
	}
	root.attentionMu.Lock()
	armed := root.stableAttentionRetry.Active()
	root.attentionMu.Unlock()
	if !armed {
		t.Fatal("the delivery left the root's attention retry unarmed: a refused or lost wake now strands the lane with no durable retry")
	}
}
