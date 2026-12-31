package agent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// refuseWatchEnds makes the runtime's journal refuse watch end records while
// the returned switch is on, and counts the notices the runtime queues. Call it
// while the delegate is at rest.
func refuseWatchEnds(runtime *Session) (refusing *atomic.Bool, notices *atomic.Int32) {
	refusing, notices = new(atomic.Bool), new(atomic.Int32)
	refusing.Store(true)
	jm := runtime.jobManager
	appendEvents, enqueue := jm.appendEvents, jm.enqueue
	jm.appendEvents = func(batch []jobstore.Event) error {
		if refusing.Load() && slices.ContainsFunc(batch, func(e jobstore.Event) bool { return e.Kind == jobstore.EventWatchCleared }) {
			return errors.New("disk refuses the record")
		}
		return appendEvents(batch)
	}
	jm.enqueue = func(n delivery.JobNotification) {
		notices.Add(1)
		enqueue(n)
	}
	return refusing, notices
}

func recordedWatchEnds(t *testing.T, runtime *Session) int {
	t.Helper()
	ends, err := runtime.jobManager.store.LoadEventsWhere(func(e *jobstore.Event) bool { return e.Kind == jobstore.EventWatchCleared })
	if err != nil {
		t.Fatal(err)
	}
	return len(ends)
}

func TestDelegateOwnTimer_StopHoldsWhileTheDiskRefuses(t *testing.T) {
	t.Parallel()
	stops := map[string]func(*testing.T, *ownTimerFixture, delegateResult){
		"job_stop": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			f.stop(t, d)
			f.awaitStopped(t, d)
		},
		"user stop": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
				t.Fatal(err)
			}
		},
	}
	timers := map[string]string{
		"after":  `{"operation":"create","after_seconds":60}`,
		"repeat": `{"operation":"create","repeat_seconds":60}`,
	}
	for stopName, stop := range stops {
		for timerName, timer := range timers {
			t.Run(stopName+"/"+timerName+"/kept runtime", func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				// The runtime stays, so its own retry is what records the end.
				updateSessionTestConfig(f.root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
				d := f.start(t, timer)
				waitForStableSupervisionRun(t, f.root, d.ChildSessionID)
				runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
				refusing, notices := refuseWatchEnds(runtime)
				settled := f.adapter.requestCount()

				stop(t, f, d)

				if runtime.holdsRuntimeForOwnTimer() {
					t.Error("the stopped timer still holds the runtime")
				}
				if blockers := runtime.retirementNonBlockingEvidenceWithNaming(true); len(blockers) != 0 {
					t.Errorf("the owed record keeps the daemon busy: %+v", blockers)
				}
				// The list read establishes the source the summary counts from.
				ref := bucketref.RefFor("", d.ChildSessionID)
				page, err := f.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: ref})
				if err != nil {
					t.Fatal(err)
				}
				if len(page.Watches) != 1 || page.Watches[0].State != appwire.SessionWatchStateEnded {
					t.Errorf("listed watches after the stop = %+v, want the one ended timer", page.Watches)
				}
				summary, err := f.root.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref})
				if err != nil {
					t.Fatal(err)
				}
				if want := (appwire.SessionActivityCounts{Known: true, Total: 1, Completed: 1}); summary.Watches != want {
					t.Errorf("watch counts after the stop = %+v, want %+v", summary.Watches, want)
				}
				for range 5 {
					f.clock.Advance(time.Minute)
					f.clock.Drain()
				}
				if got := recordedWatchEnds(t, runtime); got != 0 {
					t.Fatalf("the refusing disk holds %d end records", got)
				}

				refusing.Store(false)
				f.clock.Advance(backoff.MaxDelay)
				testwait.Until(t, "the end to be recorded", func() bool { return recordedWatchEnds(t, runtime) > 0 })
				for range 3 {
					f.clock.Advance(backoff.MaxDelay)
					f.clock.Drain()
				}
				if got := recordedWatchEnds(t, runtime); got != 1 {
					t.Errorf("the end was recorded %d times, want once", got)
				}
				if got := notices.Load(); got != 0 {
					t.Errorf("the stopped timer queued %d notices", got)
				}
				if got := f.adapter.requestCount(); got != settled {
					t.Errorf("the stopped delegate took %d more turns", got-settled)
				}
			})
			t.Run(stopName+"/"+timerName+"/released runtime", func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				d := f.rest(t, timer)
				_, notices := refuseWatchEnds(f.root.delegateController.residentDelegateRuntime(d.DelegateID))

				stop(t, f, d)
				f.passGrace()
				if f.resident(d) {
					t.Fatal("the owed record kept the runtime past the idle release")
				}

				settled := f.adapter.requestCount()
				if outcome := (delegateRuntime{owner: f.root}).send(context.Background(), d.DelegateID, "go on", 0); outcome.result.Err != nil {
					t.Fatal(outcome.result.Err)
				}
				f.awaitRest(t, d)
				runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
				if watches := runtime.jobManager.watchListToolResult().Watches; len(watches) != 0 || runtime.holdsRuntimeForOwnTimer() {
					t.Fatalf("the restored delegate has %d armed watches", len(watches))
				}
				if got := recordedWatchEnds(t, runtime); got != 1 {
					t.Fatalf("the end was recorded %d times, want once", got)
				}
				if got := f.adapter.requestCount() - settled; got != 1 {
					t.Fatalf("the message started %d turns, want one", got)
				}
				if got := notices.Load(); got != 0 {
					t.Fatalf("the stopped timer queued %d notices", got)
				}
			})
		}
	}
}

// A close writes the record that a Stop still owes.
func TestDelegateOwnTimer_CloseRecordsAnOwedEnd(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
	journal := filepath.Join(jobsDir(f.root.stateDir, d.ChildSessionID), "jobs.jsonl")
	refusing, _ := refuseWatchEnds(runtime)
	if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
		t.Fatal(err)
	}

	refusing.Store(false)
	f.root.Close()

	ends, _, err := jobstore.ReadEventsWhere(journal, func(e *jobstore.Event) bool { return e.Kind == jobstore.EventWatchCleared })
	if err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 {
		t.Fatalf("the closed journal holds %d end records, want one", len(ends))
	}
}

// The retries of an owed record do not restart the daemon's idle interval.
func TestDelegateOwnTimer_OwedEndLeavesTheIdleIntervalRunning(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	updateSessionTestConfig(f.root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
	controller, err := NewRetirementController(24*time.Hour, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(f.root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = controller.Run(ctx, func(context.Context, *RetirementClaim) error { return nil }, nil)
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	idleSince := func() (since time.Time) {
		testwait.Until(t, "the process to be idle", func() bool {
			since = controller.Snapshot().EligibleSince
			return !since.IsZero()
		})
		return since
	}

	d := f.start(t, `{"operation":"create","repeat_seconds":600}`)
	waitForStableSupervisionRun(t, f.root, d.ChildSessionID)
	runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
	jm := runtime.jobManager
	refuseWatchEnds(runtime)
	attempts := new(atomic.Int32)
	refuse := jm.appendEvents
	jm.appendEvents = func(batch []jobstore.Event) error {
		attempts.Add(1)
		return refuse(batch)
	}
	if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
		t.Fatal(err)
	}
	before, tried := idleSince(), attempts.Load()

	for range 5 {
		f.clock.Advance(backoff.MaxDelay)
		f.clock.Drain()
	}

	if attempts.Load() == tried {
		t.Fatal("no retry ran")
	}
	if got := idleSince(); !got.Equal(before) {
		t.Fatalf("the retries moved the idle interval by %s", got.Sub(before))
	}
}
