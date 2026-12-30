package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
)

// TestDelegateIdleRelease_CrossSessionArmReplacesPriorWindow pins the
// controller-side keying: a cold restore installs a new *Session for the same
// delegate, and the restored runtime's finalize must retire the window the
// previous runtime armed. Arming from two distinct sessions for one delegate
// leaves exactly one armed timer — the first session's handle stopped, not
// merely superseded at fire time — where a session-keyed map would leave both
// armed.
func TestDelegateIdleRelease_CrossSessionArmReplacesPriorWindow(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	session := func() *Session {
		return &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
	}
	timersBefore := fake.BlockedCount()
	session().scheduleIdleRuntimeRelease(1)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("first arm parked %d grace timers, want 1", got)
	}
	session().scheduleIdleRuntimeRelease(2)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("cross-session arm parked %d grace timers, want the single replaced one", got)
	}
}

// TestDelegateIdleRelease_TestOverrideSetsArmedDelay pins the test-only grace
// override at the arm site. The integration waits that rely on the override
// share testwait's 30s ceiling with the production default, so an arm that
// ignored the override would still pass them once the real default fired; the
// fake clock makes the armed delay itself observable. The callback must stay
// armed just short of the override and fire at it, which only holds when the
// arm reads the override rather than delegateIdleReleaseDelayDefault.
func TestDelegateIdleRelease_TestOverrideSetsArmedDelay(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	override := 250 * time.Millisecond
	s := &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.delegateIdleReleaseDelay = &override
	})

	callbacksBefore := fake.PendingCallbacks()
	s.scheduleIdleRuntimeRelease(1)
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("arm parked %d grace callbacks, want 1", got)
	}
	fake.Advance(override - time.Millisecond)
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 1 {
		t.Fatalf("grace callback fired %s before the override; want it still armed", time.Millisecond)
	}
	fake.Advance(time.Millisecond)
	fake.Drain()
	if got := fake.PendingCallbacks() - callbacksBefore; got != 0 {
		t.Fatalf("grace callback still armed at the override; the arm did not use the override delay")
	}
}

// TestDelegateIdleRelease_StaleArmDoesNotDisplaceNewerGeneration pins the
// generation check in the timer swap: arming a timer and installing it are two
// steps, so an older retry paused between them can resume after a newer
// generation's finalize installed its own. The stale install must be
// rejected — the stale callback would decline on the generation guard and
// leave the newer generation with no grace timer at all — and the stale timer
// is the one stopped.
func TestDelegateIdleRelease_StaleArmDoesNotDisplaceNewerGeneration(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	s := &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
	timersBefore := fake.BlockedCount()
	s.scheduleIdleRuntimeRelease(2)

	// The paused older retry (generation 1) completes its arm after the newer
	// generation installed its own. Its callback is the spy: it must never
	// fire, because the swap hands the stale timer back and the caller stops
	// it instead of displacing the newer generation's window.
	staleFired := false
	stale := fake.AfterFunc(time.Hour, func() { staleFired = true })
	displaced := c.swapIdleReleaseTimer("dlg_x", stale, 1, 99, new(atomic.Bool))
	if displaced == nil {
		t.Fatal("stale arm displaced nothing; the swap must hand a timer back for stopping")
	}
	if displaced != stale {
		t.Fatal("the swap handed the newer generation's timer back for stopping; a stale arm must not displace it")
	}
	displaced.Stop()
	fake.Advance(time.Hour + time.Second)
	fake.Drain()
	if staleFired {
		t.Fatal("a stale generation's arm displaced the newer generation's grace timer; the stale callback fired an hour later")
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("stale-arm probe left %d grace timers parked, want none after the advance", got)
	}
}

// TestDelegateIdleRelease_FiredTimerLeavesNoHandle pins the entry retirement:
// a fired callback drops its own installed handle, so the map never
// accumulates spent timer objects — each pinning its callback closure and the
// *Session it captures — for the life of the process.
func TestDelegateIdleRelease_FiredTimerLeavesNoHandle(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	s := &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
	s.scheduleIdleRuntimeRelease(1)
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	fake.Drain()
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("fired grace timer left its handle installed; a spent timer must not pin its closure for the life of the process")
	}
}

// TestDelegateIdleRelease_CloseSweepsGraceTimers pins the shutdown sweep: a
// closing controller stops and drops every installed grace-timer handle, so
// the tree's teardown leaves no armed waiter and no retained closure behind.
func TestDelegateIdleRelease_CloseSweepsGraceTimers(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	s := &Session{delegateController: c, owningDelegateID: "dlg_x", clock: fake}
	timersBefore := fake.BlockedCount()
	s.scheduleIdleRuntimeRelease(1)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("arm parked %d grace timers, want 1", got)
	}
	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("closing left %d grace timers parked on the clock, want the sweep to stop them", got)
	}
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("closing left a grace-timer handle installed")
	}
}

// TestDelegateIdleRelease_OlderSameGenerationArmDoesNotDisplaceRetry pins the
// arm-sequence clause: a same-generation arm paused between creating its
// timer and installing it must not displace a newer retry of the same
// generation — if the paused timer has already fired, the displacement would
// stop the live retry and install a spent handle, leaving the delegate with no
// grace window at all.
func TestDelegateIdleRelease_OlderSameGenerationArmDoesNotDisplaceRetry(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	timersBefore := fake.BlockedCount()
	// The newer same-generation retry installs first.
	newer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", newer, 7, 2, new(atomic.Bool)); displaced != nil {
		t.Fatalf("first install displaced a timer, want none outstanding")
	}
	// The older arm, paused between arming and installing, completes last. It
	// must get its own timer back — the live retry stays installed.
	older := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", older, 7, 1, new(atomic.Bool)); displaced != older {
		t.Fatal("an older same-generation arm displaced the live retry; the swap must hand the stale timer back for stopping")
	}
	older.Stop()
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("%d waiters parked after the stale arm stopped, want the newer retry alone", got)
	}
	c.mu.Lock()
	installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed.arm != 2 || installed.timer != newer {
		t.Fatalf("installed handle = %+v, want the newer retry (arm 2)", installed)
	}
}

// TestDelegateIdleRelease_ArmAfterCloseIsRejected pins the closing clause:
// the close's timer sweep empties the map exactly once, so an arm that
// reaches the swap after the sweep must be rejected — installing would arm a
// callback (and pin the *Session it captures) that no later close stops.
func TestDelegateIdleRelease_ArmAfterCloseIsRejected(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	timersBefore := fake.BlockedCount()
	timer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", timer, 7, 1, new(atomic.Bool)); displaced != timer {
		t.Fatal("a post-close arm installed; the swap must hand the timer back for stopping")
	}
	timer.Stop()
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("%d waiters remain after the post-close arm stopped", got)
	}
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("a post-close arm installed a handle the close's sweep will never reach")
	}
}

// TestDelegateIdleRelease_FiredArmIsNeverInstalled pins the spent-arm clause:
// the immediate-dispatch path (or any real preemption longer than the delay)
// can run the whole callback before the install step, and the callback's own
// retire found no entry to drop — installing would pin the spent closure for
// the life of the process, the exact leak the retirement exists to remove.
func TestDelegateIdleRelease_FiredArmIsNeverInstalled(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	fake := agenttest.NewFakeClock()
	timersBefore := fake.BlockedCount()
	spent := new(atomic.Bool)
	spent.Store(true)
	timer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", timer, 7, 1, spent); displaced != timer {
		t.Fatal("an already-fired arm installed; the swap must hand the spent timer back for stopping")
	}
	timer.Stop()
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("a spent timer was installed as the delegate's outstanding window")
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("%d waiters remain after the fired arm stopped", got)
	}
}

// TestDelegateIdleReleaseGenerationGuard pins the stale-timer contract: a
// grace timer stands down once any later generation has started or finalized,
// so an earlier generation's pending fire can never cut the newer
// generation's grace short.
func TestDelegateIdleReleaseGenerationGuard(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
	if !c.idleReleaseGenerationCurrent("dlg_target", 1) {
		t.Fatal("guard rejected the generation whose finalize armed it")
	}
	if c.idleReleaseGenerationCurrent("dlg_target", 2) {
		t.Fatal("guard accepted a superseding generation")
	}
	if c.idleReleaseGenerationCurrent("dlg_missing", 1) {
		t.Fatal("guard accepted a missing delegate")
	}
}
