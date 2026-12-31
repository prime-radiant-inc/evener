package agenttest

import (
	"sync"
	"testing"
	"time"
)

func TestFakeClockNowAdvance(t *testing.T) {
	c := NewFakeClock()
	t0 := c.Now()
	if want := time.Unix(1000, 0).UTC(); t0 != want || ClockStart() != want {
		t.Fatalf("initial clock = %v, fixed start = %v, want %v", t0, ClockStart(), want)
	}
	c.Advance(5 * time.Second)
	if got := c.Now().Sub(t0); got != 5*time.Second {
		t.Fatalf("Now advanced by %v, want 5s", got)
	}
}

func TestFakeClockAfterFiresOnAdvance(t *testing.T) {
	c := NewFakeClock()
	ch := c.After(10 * time.Second)
	select {
	case <-ch:
		t.Fatal("After fired before any Advance")
	default:
	}
	c.Advance(10 * time.Second)
	select {
	case got := <-ch:
		if got != c.Now() {
			t.Fatalf("After delivered %v, want now=%v", got, c.Now())
		}
	default:
		t.Fatal("After did not fire after Advance")
	}
}

func TestFakeClockSleepBlocksUntilAdvance(t *testing.T) {
	c := NewFakeClock()
	done := make(chan struct{})
	go func() {
		c.Sleep(time.Minute)
		close(done)
	}()
	// Wait for the sleeper to park on the clock, then confirm it has not woken.
	c.BlockUntil(1)
	select {
	case <-done:
		t.Fatal("Sleep returned before Advance")
	default:
	}
	c.Advance(time.Minute)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Sleep did not return after Advance")
	}
}

func TestFakeClockTimerStop(t *testing.T) {
	c := NewFakeClock()
	tm := c.NewTimer(time.Minute)
	if !tm.Stop() {
		t.Fatal("Stop on a pending timer reported not-pending")
	}
	c.Advance(2 * time.Minute)
	select {
	case <-tm.C():
		t.Fatal("stopped timer fired")
	default:
	}
	if tm.Stop() {
		t.Fatal("second Stop reported pending")
	}
}

func TestFakeClockTimerReset(t *testing.T) {
	c := NewFakeClock()
	tm := c.NewTimer(time.Hour)
	c.Advance(time.Minute) // not yet due
	if !tm.Reset(time.Minute) {
		t.Fatal("Reset of a pending timer reported not-pending")
	}
	c.Advance(time.Minute)
	select {
	case <-tm.C():
	default:
		t.Fatal("timer did not fire after Reset + Advance")
	}
}

func TestFakeClockTickerFiresAndReschedules(t *testing.T) {
	c := NewFakeClock()
	tk := c.NewTicker(time.Second)
	defer tk.Stop()
	// Advancing 3s should produce ticks; the channel is buffered 1, so a
	// non-draining consumer sees coalesced ticks (matching time.Ticker).
	c.Advance(3 * time.Second)
	select {
	case <-tk.C():
	default:
		t.Fatal("ticker did not fire across a multi-period Advance")
	}
}

func TestFakeClockAfterFuncRuns(t *testing.T) {
	c := NewFakeClock()
	var ran sync.WaitGroup
	ran.Add(1)
	c.AfterFunc(time.Second, ran.Done)
	c.Advance(time.Second)
	doneCh := make(chan struct{})
	go func() { ran.Wait(); close(doneCh) }()
	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatal("AfterFunc callback did not run after Advance")
	}
}

func TestFakeClockAfterFuncStop(t *testing.T) {
	c := NewFakeClock()
	var mu sync.Mutex
	ran := false
	tm := c.AfterFunc(time.Second, func() { mu.Lock(); ran = true; mu.Unlock() })
	if !tm.Stop() {
		t.Fatal("Stop on a pending AfterFunc reported not-pending")
	}
	c.Advance(2 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if ran {
		t.Fatal("stopped AfterFunc ran")
	}
}

// TestFakeClockDrainWaitsForDispatchedAfterFunc pins Drain's contract: Advance
// dispatches an AfterFunc via `go fn()`, so it returns before the callback runs;
// Drain blocks until that goroutine has completed. Without Drain a negative
// assertion ("the callback did not run") can only rely on a wall-clock sleep.
func TestFakeClockDrainWaitsForDispatchedAfterFunc(t *testing.T) {
	c := NewFakeClock()
	done := make(chan struct{})
	c.AfterFunc(time.Second, func() { close(done) })
	c.Advance(time.Second)
	// Advance has returned; the callback goroutine may not have started. Drain
	// must block until it has completed, so the channel close is observable
	// without any wall-clock wait.
	c.Drain()
	select {
	case <-done:
	default:
		t.Fatal("Drain returned before the AfterFunc goroutine completed")
	}
}

// TestFakeClockDrainNoPendingAfterFunc pins the no-op case: Drain returns
// immediately when no AfterFunc goroutine is outstanding.
func TestFakeClockDrainNoPendingAfterFunc(t *testing.T) {
	c := NewFakeClock()
	c.Drain() // must not block
	c.Advance(5 * time.Second)
	c.Drain() // must not block
}

func TestFakeClockBlockUntilCounts(t *testing.T) {
	c := NewFakeClock()
	if n := c.BlockedCount(); n != 0 {
		t.Fatalf("fresh clock has %d waiters, want 0", n)
	}
	go c.Sleep(time.Minute)
	go c.Sleep(time.Minute)
	c.BlockUntil(2)
	if n := c.BlockedCount(); n < 2 {
		t.Fatalf("BlockUntil(2) returned with %d waiters", n)
	}
}

func TestFakeClockDeadlineGating(t *testing.T) {
	// Each waiter fires only once virtual time reaches its deadline. (Callbacks
	// run in goroutines, so their cross-goroutine execution order is not
	// observable; the internal fire order is deadline-then-insertion, but the
	// externally meaningful guarantee — and the one the harness relies on — is
	// that nothing fires early.)
	c := NewFakeClock()
	a := c.NewTimer(1 * time.Second)
	b := c.NewTimer(2 * time.Second)
	cc := c.NewTimer(3 * time.Second)

	fired := func(tm interface{ C() <-chan time.Time }) bool {
		select {
		case <-tm.C():
			return true
		default:
			return false
		}
	}

	c.Advance(1 * time.Second)
	if !fired(a) || fired(b) || fired(cc) {
		t.Fatalf("after 1s: a should fire, b/c should not")
	}
	c.Advance(1 * time.Second)
	if fired(a) || !fired(b) || fired(cc) {
		t.Fatalf("after 2s: only b should fire")
	}
	c.Advance(1 * time.Second)
	if fired(a) || fired(b) || !fired(cc) {
		t.Fatalf("after 3s: only c should fire")
	}
}

// TestFakeClockPendingCallbacksCountsOnlyArmedAfterFuncs pins what
// PendingCallbacks counts: armed one-shot AfterFunc callbacks, not tickers or
// channel timers, and not a callback that was stopped or has fired.
func TestFakeClockPendingCallbacksCountsOnlyArmedAfterFuncs(t *testing.T) {
	c := NewFakeClock()
	ticker := c.NewTicker(time.Second)
	defer ticker.Stop()
	c.NewTimer(time.Minute)
	stopped := c.AfterFunc(time.Minute, func() {})
	c.AfterFunc(time.Minute, func() {})
	fires := c.AfterFunc(time.Second, func() {})
	_ = fires
	if got := c.PendingCallbacks(); got != 3 {
		t.Fatalf("PendingCallbacks = %d, want the 3 armed AfterFuncs", got)
	}
	stopped.Stop()
	c.Advance(time.Second)
	c.Drain()
	if got := c.PendingCallbacks(); got != 1 {
		t.Fatalf("PendingCallbacks = %d after a stop and a fire, want 1", got)
	}
}

// TestW2Conc_FakeTickerResetWhilePending pins fakeTicker.Reset on a still-armed
// ticker: the waiter is re-timed in place (not duplicated) and fires at the new
// period.
func TestW2Conc_FakeTickerResetWhilePending(t *testing.T) {
	c := NewFakeClock()
	tk := c.NewTicker(time.Second)
	defer tk.Stop()

	if got := c.BlockedCount(); got != 1 {
		t.Fatalf("armed ticker waiters = %d, want 1", got)
	}
	tk.Reset(2 * time.Second)
	if got := c.BlockedCount(); got != 1 {
		t.Fatalf("waiters after Reset of a pending ticker = %d, want 1 (re-timed in place)", got)
	}

	// Old period elapsed but not the new one: must not fire yet.
	c.Advance(time.Second)
	select {
	case <-tk.C():
		t.Fatal("ticker fired at the old period after Reset to a longer one")
	default:
	}
	// New period reached: fires.
	c.Advance(time.Second)
	select {
	case <-tk.C():
	default:
		t.Fatal("ticker did not fire at the new period after Reset")
	}
}

// TestW2Conc_FakeTickerResetAfterStop pins fakeTicker.Reset on a stopped ticker:
// Reset re-arms the removed waiter so it fires again.
func TestW2Conc_FakeTickerResetAfterStop(t *testing.T) {
	c := NewFakeClock()
	tk := c.NewTicker(time.Second)
	tk.Stop()
	if got := c.BlockedCount(); got != 0 {
		t.Fatalf("waiters after Stop = %d, want 0", got)
	}

	tk.Reset(time.Second)
	if got := c.BlockedCount(); got != 1 {
		t.Fatalf("waiters after Reset of a stopped ticker = %d, want 1 (re-armed)", got)
	}
	defer tk.Stop()

	c.Advance(time.Second)
	select {
	case <-tk.C():
	default:
		t.Fatal("re-armed ticker did not fire after Reset following Stop")
	}
}

// A wait of zero or less is already due: it completes without an Advance and
// leaves nothing parked on the clock.
func TestFakeClockNonPositiveWaitsAreImmediate(t *testing.T) {
	c := NewFakeClock()
	start := c.Now()
	delivered := func(name string, ch <-chan time.Time) {
		t.Helper()
		select {
		case got := <-ch:
			if !got.Equal(start) {
				t.Fatalf("%s delivered %v, want now=%v", name, got, start)
			}
		default:
			t.Fatalf("%s did not complete without an Advance", name)
		}
	}
	delivered("After(-1s)", c.After(-time.Second))
	delivered("After(0)", c.After(0))
	delivered("NewTimer(0)", c.NewTimer(0).C())

	ran := make(chan struct{})
	c.AfterFunc(0, func() { close(ran) })
	c.Drain()
	select {
	case <-ran:
	default:
		t.Fatal("AfterFunc(0) did not run without an Advance")
	}
	if n := c.BlockedCount(); n != 0 {
		t.Fatalf("immediate waits left %d waiters parked", n)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("NewTicker(0) did not panic")
		}
	}()
	c.NewTicker(0)
}

func TestFakeClockFiredTimerReportsNotPendingAndCanBeReArmed(t *testing.T) {
	c := NewFakeClock()
	tm := c.NewTimer(time.Second)
	c.Advance(time.Second)
	<-tm.C()
	if tm.Stop() {
		t.Fatal("Stop on a fired timer reported pending")
	}
	if tm.Reset(time.Second) {
		t.Fatal("Reset on a fired timer reported pending")
	}
	c.Advance(time.Second)
	select {
	case <-tm.C():
	default:
		t.Fatal("a re-armed timer did not fire")
	}
}
