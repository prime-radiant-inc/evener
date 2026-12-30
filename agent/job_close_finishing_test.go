package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// holdFinishingJob finalizes a job and holds it where it has left the running
// map but has not signaled done: inside the enqueue of its owner notice. The
// returned func lets it finish.
func holdFinishingJob(t *testing.T, jm *jobManager) (release func()) {
	t.Helper()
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
	return func() { close(held) }
}

// A finishing job closes its output and tells its owner after it has left the
// running map. Close returns to a caller that may delete the session's
// directory, so it waits for that work too.
func TestCloseRuntimeStateWaitsForAFinishingJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jm := newTestJM(t)
		release := holdFinishingJob(t, jm)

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
		jm := newTestJM(t)
		release := holdFinishingJob(t, jm)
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
