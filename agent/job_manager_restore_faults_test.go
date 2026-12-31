package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// A restore step that fails leaves no manager behind and closes the journal it
// opened, and a later step never runs after an earlier one failed.
func TestNewJobManagerClosesStoreWhenARestoreStepFails(t *testing.T) {
	t.Parallel()
	want := errors.New("restore step fault")
	ok := func(*jobManager) error { return nil }
	fail := func(*jobManager) error { return want }
	for _, tc := range []struct {
		name                     string
		restorePending, clearing func(*jobManager) error
		clearingRuns             bool
	}{
		{name: "pending_restore", restorePending: fail, clearing: ok},
		{name: "watch_clearing", restorePending: ok, clearing: fail, clearingRuns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var opened *jobstore.Store
			openStore := func(path string) (*jobstore.Store, error) {
				store, err := jobstore.OpenNoSync(path)
				opened = store
				return store, err
			}
			clearingRan := false
			clearing := func(jm *jobManager) error {
				clearingRan = true
				return tc.clearing(jm)
			}
			jm, err := newJobManagerWithRestore(t.TempDir(), "restore-fault", nil, openStore, jobstore.CreateOutputNoSync, tc.restorePending, clearing)
			if jm != nil || !errors.Is(err, want) {
				t.Fatalf("newJobManagerWithRestore = (%v, %v), want no manager and the fault", jm, err)
			}
			if clearingRan != tc.clearingRuns {
				t.Fatalf("watch clearing ran = %v, want %v", clearingRan, tc.clearingRuns)
			}
			if err := opened.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "after"}); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("append to the abandoned store = %v, want ErrStoreClosed", err)
			}
		})
	}
}

// The restore steps that read the journal report its failure instead of
// proceeding as if there were nothing to restore.
func TestJobRestoreStepsReturnClosedStoreFault(t *testing.T) {
	t.Parallel()
	steps := map[string]func(*jobManager) error{
		"clear_unrestored_watches": (*jobManager).clearUnrestoredActiveWatches,
		"arm_pending_terminal":     (*jobManager).armPendingTerminalNotifications,
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if err := jm.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if err := step(jm); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("%s on a closed store = %v, want ErrStoreClosed", name, err)
			}
		})
	}
}
