package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/internal/testwait"
)

// refuseDelegateEvents makes c's journal refuse every batch that holds an event
// of kind until the returned heal runs.
func refuseDelegateEvents(c *delegateTreeController, kind delegatestore.EventKind) (heal func()) {
	set := func(fault func([]delegatestore.Event) error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.appendFault = fault
	}
	set(func(events []delegatestore.Event) error {
		if slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == kind }) {
			return syscall.ENOSPC
		}
		return nil
	})
	return func() { set(nil) }
}

// replaceWithDirectory puts a directory in the place of the file at path until
// the returned restore runs.
func replaceWithDirectory(t *testing.T, path string) (restore func()) {
	t.Helper()
	if err := errors.Join(os.Rename(path, path+".aside"), os.Mkdir(path, 0o700)); err != nil {
		t.Fatalf("replace %s: %v", path, err)
	}
	return func() {
		if err := errors.Join(os.Remove(path), os.Rename(path+".aside", path)); err != nil {
			t.Errorf("restore %s: %v", path, err)
		}
	}
}

// stopDriverEnd waits for the driver of c's pending stop to end and returns it.
func stopDriverEnd(t *testing.T, c *delegateTreeController) *delegateStopDriver {
	t.Helper()
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	select {
	case <-driver.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop's driver never ended")
	}
	return driver
}

// stopUnsettledDelegate stops u's delegate the way job_stop does.
func stopUnsettledDelegate(t *testing.T, u *unsettledDelegate) delegateStopResult {
	t.Helper()
	stop, cancelPlan, plans, err := u.s.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), u.delegateID)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	if err := u.s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute the stop's plans: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	return stop
}

// A stop whose reconciliation fails goes on by itself once what failed works
// again: the stopped run ends once, its owner hears of it once, other delegates
// can be stopped again and the daemon can retire. Whoever waits for the driver
// hears of its failure at once.
func TestDelegateStopDriverGoesOnOnceItsFailurePasses(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(*testing.T, *unsettledDelegate) (heal func()){
		"the stopped run's end": func(_ *testing.T, u *unsettledDelegate) func() {
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateRunFinished)
		},
		"the stop's completion": func(_ *testing.T, u *unsettledDelegate) func() {
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateSubtreeStopCompleted)
		},
		"the discard of owed attention": func(t *testing.T, u *unsettledDelegate) func() {
			if appended, err := u.child.appendDelegateNotificationDurably("attention:owed", "inspect"); err != nil || !appended {
				t.Fatalf("append attention = %t, %v", appended, err)
			}
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateAttentionResolved)
		},
		"the stopped transcript": func(t *testing.T, u *unsettledDelegate) func() {
			return replaceWithDirectory(t, transcriptPath(u.s.stateDir, u.child.ID()))
		},
		"a lost shell command's repair": func(t *testing.T, u *unsettledDelegate) func() {
			started := u.clock.Now()
			if err := u.child.jobManager.store.Append(jobstore.Event{
				Kind: jobstore.EventJobStarted, TS: started, StartedAt: &started, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: u.child.ID(),
			}); err != nil {
				t.Fatalf("append the lost command: %v", err)
			}
			// Once the run has ended, the repair is the next to read the clock:
			// it finds the journal gone that its evidence came from.
			c := u.s.delegateController
			c.mu.Lock()
			defer c.mu.Unlock()
			now := c.now
			restore := func() { t.Error("the stop never came to the repair") }
			replaced := false
			c.now = func() time.Time {
				if !replaced && len(u.finishes(t)) != 0 {
					replaced = true
					restore = replaceWithDirectory(t, filepath.Join(jobsDir(u.s.stateDir, u.child.ID()), "jobs.jsonl"))
				}
				return now()
			}
			return func() { restore() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
			u.full.Store(false)
			c := u.s.delegateController
			seedDelegateControllerIdle(t, c, "dlg_other", "")
			heal := fail(t, u)
			drainWarningEvents(u.s.Events())

			stop := stopUnsettledDelegate(t, u)
			failed := stopDriverEnd(t, c)
			if failed.err == nil || supervision.ChannelClosed(stop.done) {
				t.Fatalf("driver error = %v, stop done = %t; want the failure and a pending stop", failed.err, supervision.ChannelClosed(stop.done))
			}
			t.Logf("the driver failed with %v", failed.err)
			var warnings int
			testwait.Until(t, "the failure's warning", func() bool {
				warnings += len(drainWarningEvents(u.s.Events()))
				return warnings != 0
			})
			for range 3 {
				u.retry()
				next := stopDriverEnd(t, c)
				if next == failed || next.err == nil {
					t.Fatalf("driver after one longest pause = %p (error %v), want one that followed %p and failed", next, next.err, failed)
				}
				failed = next
			}
			if warnings += len(drainWarningEvents(u.s.Events())); warnings != 1 {
				t.Fatalf("warnings = %d, want the first failure's alone", warnings)
			}
			other := func() (delegateStopResult, error) {
				result, _, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), "dlg_other")
				return result, err
			}
			if _, err := other(); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("another delegate's stop meanwhile = %v, want busy", err)
			}
			if blockers := delegateOwnerBlockers(c); len(blockers) == 0 {
				t.Fatal("the pending stop does not hold the daemon")
			}

			heal()
			u.retry()
			if driver := stopDriverEnd(t, c); driver.err != nil || !supervision.ChannelClosed(stop.done) {
				t.Fatalf("driver error = %v, stop done = %t; want the stop complete", driver.err, supervision.ChannelClosed(stop.done))
			}
			if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
				t.Fatalf("finishes = %#v, want the stop's alone", got)
			}
			testwait.Until(t, "the report's acknowledgment", func() bool {
				return len(delegateAggregateSnapshot(t, c, u.delegateID).PendingDeliveries) == 0
			})
			if got := u.reports(t); got != 1 {
				t.Fatalf("reports in the parent's transcript = %d, want 1", got)
			}
			assertStartAdmitted(t, c, u.delegateID, "after its stop completed")
			if blockers := delegateOwnerBlockers(c); len(blockers) != 0 {
				t.Fatalf("delegates that hold the daemon after the stop = %v, want none", blockers)
			}
			result, err := other()
			if err != nil {
				t.Fatalf("another delegate's stop afterwards: %v", err)
			}
			if driver := stopDriverEnd(t, c); driver.err != nil || !supervision.ChannelClosed(result.done) {
				t.Fatalf("another delegate's stop did not complete: %v", driver.err)
			}
		})
	}
}

// delegateOwnerBlockers returns what in c keeps the daemon from retiring.
func delegateOwnerBlockers(c *delegateTreeController) []RetirementBlocker {
	c.mu.Lock()
	defer c.mu.Unlock()
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, _, _, _, _ := c.retirementOwnerScanLocked(members)
	return blockers
}

// A close takes a stop over that waits for its next driver: the stop completes
// with the close, and no driver follows it.
func TestDelegateStopDriverRetryEndsWithItsSession(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.full.Store(false)
	c := u.s.delegateController
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateRunFinished)
	stop := stopUnsettledDelegate(t, u)
	stopDriverEnd(t, c)
	heal()

	u.s.Close()
	if !supervision.ChannelClosed(stop.done) {
		t.Fatal("the close left the stop pending")
	}
	u.retry()
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver != nil {
		t.Fatalf("driver after the close = %#v, want none", driver)
	}
	if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finishes = %#v, want the stop's alone", got)
	}
}

// A pass that fails after it planned a delivery leaves that delivery to the next
// pass.
func TestDelegateStopPassThatFailsKeepsTheDeliveriesItPlanned(t *testing.T) {
	t.Parallel()
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true})
	c := f.controller
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateSubtreeStopCompleted)
	if err := f.drain(t, 30*time.Second); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("stop drain error = %v, want the refused completion", err)
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("delivery claims the failed pass kept = %d, want none", claims)
	}
	heal()
	if err := f.drain(t, 30*time.Second); err != nil {
		t.Fatalf("stop drain after the journal recovered: %v", err)
	}
	if other := delegateDeliveryID("dlg_other", 1); !f.acknowledged(t)[other] {
		t.Fatalf("delivery %q was never made", other)
	}
}
