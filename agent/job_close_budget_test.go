package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
)

// TestCloseRuntimeStateSettlesOnInheritedCloseBudget pins LIFE-04: the
// running-job wait must honor the shared close-cascade context passed in from
// the session close, rather than minting a fresh closeGrace window that a serial
// child teardown could renew once per child. Virtual time never advances, so
// only the inherited budget (a real context, cancelled here) can settle the
// wait; a regression that ignored ctx would hang on closeGrace instead.
func TestCloseRuntimeStateSettlesOnInheritedCloseBudget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	// A long local grace: only the inherited deadline may settle the wait, so a
	// regression cannot pass by merely waiting out a short closeGrace.
	jm.closeGrace = time.Hour

	held := newDelayedSuccessStreamingExecutor()
	releaseHeld := sync.OnceFunc(func() { close(held.release) })
	t.Cleanup(releaseHeld)
	res := runShell(context.Background(), jm, held, shelltool.Request{Command: "held", Background: true})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want a held background job", res)
	}
	if _, live := shellDoneChannel(jm, res.JobID); !live {
		t.Fatalf("job %s is not in the running map before close", res.JobID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blockedBefore := clk.BlockedCount()
	resultCh := make(chan error, 1)
	go func() { resultCh <- jm.closeRuntimeState(ctx) }()
	// Wait until closeRuntimeState has parked on its closeGrace timer. Virtual
	// time never advances, so without the inherited context the wait can never
	// settle and the select below is the only escape.
	clk.BlockUntil(blockedBefore + 1)
	select {
	case err := <-resultCh:
		t.Fatalf("closeRuntimeState settled before the inherited budget expired: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-resultCh:
		if err == nil || !strings.Contains(err.Error(), "timed out waiting for running jobs") {
			t.Fatalf("closeRuntimeState = %v, want inherited-budget abandon", err)
		}
	case <-time.After(10 * time.Second):
		releaseHeld()
		t.Fatal("closeRuntimeState did not settle on the inherited close budget")
	}

	jm.mu.Lock()
	_, stillRunning := jm.running[res.JobID]
	jm.mu.Unlock()
	if stillRunning {
		t.Fatalf("job %s was not abandoned when the inherited budget expired", res.JobID)
	}
}

// holdFinishingJob finalizes a job and holds it where it has left the running
// map but has not signaled done: inside the enqueue of its owner notice. The
// returned func lets it finish.
func holdFinishingJob(t *testing.T) (*jobManager, func()) {
	t.Helper()
	jm := newTestJM(t)
	held := make(chan struct{})
	jm.enqueue = func(delivery.JobNotification) { <-held }
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	go func() {
		exitCode := 0
		if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &exitCode); err != nil {
			t.Errorf("finalize: %v", err)
		}
	}()
	synctest.Wait()

	jm.mu.Lock()
	_, running := jm.running[rec.JobID]
	jm.mu.Unlock()
	if running {
		t.Fatal("the held job is still in the running map")
	}
	return jm, func() { close(held) }
}

// A finishing job closes its output and tells its owner after it has left the
// running map. Close returns to a caller that may delete the session's
// directory, so it waits for that work too.
func TestCloseRuntimeStateWaitsForAFinishingJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jm, release := holdFinishingJob(t)

		closed := make(chan error, 1)
		go func() { closed <- jm.closeRuntimeState(context.Background()) }()
		synctest.Wait()
		select {
		case err := <-closed:
			release()
			t.Fatalf("closeRuntimeState returned (%v) while a job was still finishing", err)
		default:
		}

		release()
		if err := <-closed; err != nil {
			t.Fatalf("closeRuntimeState = %v after the job finished, want nil", err)
		}
	})
}

// A job that never finishes holds close no longer than a running one does.
func TestCloseRuntimeStateStopsWaitingForAStuckFinishingJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jm, release := holdFinishingJob(t)
		defer release()

		started := time.Now()
		if err := jm.closeRuntimeState(context.Background()); err == nil {
			t.Fatal("closeRuntimeState reported a clean close with a job still finishing")
		}
		if waited := time.Since(started); waited != jm.closeGrace {
			t.Fatalf("closeRuntimeState waited %v, want the close grace of %v", waited, jm.closeGrace)
		}
	})
}

// A job that finished before close began is not one close can time out on, even
// when earlier teardown steps have spent the whole budget.
func TestCloseRuntimeStateIgnoresAJobThatAlreadyFinished(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	finishRunningTestJob(t, jm, rec.JobID)
	spent, cancel := context.WithCancel(context.Background())
	cancel()

	// The finished job and the spent budget are both ready, and select picks
	// between ready cases at random, so one clean close proves nothing.
	for range 64 {
		if err := jm.closeRuntimeState(spent); err != nil {
			t.Fatalf("closeRuntimeState = %v with no unfinished job", err)
		}
	}
}
