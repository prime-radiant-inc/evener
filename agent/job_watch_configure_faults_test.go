package agent

import (
	"encoding/json"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// A watch request on a store that has been closed fails with the store's own
// error, whether the request names a job that was never recorded or a job
// whose recorded state would have allowed a catch-up, and installs nothing.
func TestConfigureWatchOnAClosedStoreFailsWithTheStoreFault(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.store.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := jm.configureWatch(watch.Request{Target: "job_missing", OutputMatch: "ready"})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch = (%+v, %v), want ErrStoreClosed", res, err)
	}
	if res.Watching || res.Fired || jm.watchCount() != 0 {
		t.Fatalf("result = %+v with %d live watches, want nothing installed", res, jm.watchCount())
	}
}

// A job that is recorded as running but has no live run cannot be watched. If
// the store is lost between the first check and the one made under the lock,
// the request fails with the store's error and installs nothing.
func TestConfigureWatchReportsAStoreLostBeforeTheTargetIsRevalidated(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	journalJob(t, jm, "job_revalidate", jm.sessionID, "", jm.now())

	_, err := jm.configureWatchWithHooks(
		watch.Request{Target: "job_revalidate", Events: []string{"job.notification"}},
		watchConfigureHooks{beforeTargetRevalidate: func(string) {
			if closeErr := jm.store.Close(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		}},
	)
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch error = %v, want ErrStoreClosed", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("live watches = %d, want none", jm.watchCount())
	}
}

// Replacing a watch is one durable step. When it cannot be written the old
// watch stays installed and unchanged, and the same request succeeds once the
// store accepts writes again.
func TestConfigureWatchReplacementThatCannotBeWrittenKeepsTheOldWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	first, err := jm.configureWatch(watch.Request{Target: watch.Caller, Events: []string{"job.notification"}})
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("replacement append fault")
	realAppendEvents := jm.appendEvents
	jm.appendEvents = func([]jobstore.Event) error { return fault }

	replacement := watch.Request{Target: watch.Caller, Events: []string{"communicate"}}
	if _, err := jm.configureWatch(replacement); !errors.Is(err, fault) {
		t.Fatalf("configureWatch error = %v, want the append fault", err)
	}
	live := inspectLiveWatches(t, jm)
	if len(live) != 1 || live[0] != first.WatchID {
		t.Fatalf("live watches = %v, want only the original %q", live, first.WatchID)
	}

	jm.appendEvents = realAppendEvents
	res, err := jm.configureWatch(replacement)
	if err != nil || !res.ReplacedExisting || res.WatchID == first.WatchID {
		t.Fatalf("configureWatch after the fault = (%+v, %v), want the replacement installed", res, err)
	}
}

func newRunningWatchTarget(t *testing.T) (*jobManager, watch.Request, watchKey) {
	t.Helper()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	args := watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: watch.Caller}
	return jm, args, key
}

// While a watch install tears down the residue of an earlier watch on its key,
// another installer can take the key. The first call then returns the watch that
// won instead of overwriting it.
func TestConfigureWatchReturnsTheWatchInstalledWhileItToreDownResidue(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)
	winner, err := newWatchConfig(watch.Request{Target: key.Target, OutputMatch: "other", Send: &watch.Send{To: key.SendTo}}, jm.now(), "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := jm.configureWatchWithHooks(args, watchConfigureHooks{afterDetachedTeardown: func(key watchKey) {
		jm.mu.Lock()
		jm.watches[key] = winner
		jm.mu.Unlock()
	}})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	if res.WatchID != winner.watchID {
		t.Fatalf("returned watch %q, want the one installed meanwhile %q", res.WatchID, winner.watchID)
	}
	jm.mu.Lock()
	live := jm.watches[key]
	jm.mu.Unlock()
	if live != winner {
		t.Fatalf("watch at the key = %v, want the winner left in place", live)
	}
}

// inspectLiveWatches returns the ids of the manager's live watches.
func inspectLiveWatches(t *testing.T, jm *jobManager) []string {
	t.Helper()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var ids []string
	for _, cfg := range jm.watches {
		ids = append(ids, cfg.watchID)
	}
	return ids
}

// Installing a watch on a running job writes the registration durably. When the
// store is gone the install fails with the store's error and no watch is left
// live, including for the receiver-internal sends a parent installs for a
// delegate.
func TestConfigureWatchOnARunningJobWithAClosedStoreInstallsNothing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		jm.mu.Lock()
		delete(jm.running, rec.JobID)
		jm.mu.Unlock()
	})
	if err := jm.store.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = jm.configureWatch(watch.Request{
		Target:               rec.JobID,
		Events:               []string{"job.notification"},
		Send:                 &watch.Send{To: "dlg_observer"},
		ReceiverSendInternal: true,
		ReceiverSessionID:    "S-observer",
	})
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("configureWatch error = %v, want ErrStoreClosed", err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("live watches = %d, want none", jm.watchCount())
	}
}

func TestS1Cov_configureWatch_RegisterAppendFailure(t *testing.T) {
	t.Parallel()
	checkWatchRegistrationFailure(t, watch.Caller)
}

func TestW2Watch_configureWatchRegisteredAppendError(t *testing.T) {
	t.Parallel()
	checkWatchRegistrationFailure(t, "*")
}

func checkWatchRegistrationFailure(t *testing.T, target string) {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() { closeJobJournal(t, jm.store) })
	fault := errors.New("injected watch-registered append failure")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchRegistered, fault)
	res, err := jm.configureWatch(watch.Request{Target: target, Events: []string{"job.notification"}})
	if !errors.Is(err, fault) {
		t.Fatalf("configureWatch error = %v, want registration failure", err)
	}
	if installed := jm.watchCount(); res.Watching || res.Fired || installed != 0 {
		t.Fatalf("failed registration returned %+v with %d live watches", res, installed)
	}
	if records, err := jm.store.LoadWatches(); err != nil || len(records) != 0 {
		t.Fatalf("durable watches after failed registration = (%+v, %v), want none", records, err)
	}
}

// An output_match-only watch on a non-running target must load the store to
// decide terminal catch-up eligibility. When that load fails (corrupt log), the
// store error propagates out of configureWatch rather than being swallowed.
func TestW2Watch_configureWatchOutputMatchStoreLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)

	_, err := jm.configureWatch(watch.Request{Target: "job_absent", OutputMatch: "ready"})
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("configureWatch error = %v, want the journal parse failure", err)
	}
}

// An output_match-only watch on an already-terminal target is served as a
// one-shot catch-up, but a bad send target must still be rejected: the terminal
// branch re-validates the send target and returns its error.
func TestW2Watch_configureWatchTerminalCatchupRejectsBadSendTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "ready\n")

	_, err := jm.configureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "job_not_a_delegate"},
	})
	if err == nil {
		t.Fatal("terminal catch-up with a job_ send target succeeded, want send-target rejection")
	}
}

// A new watch must drain pending frames on its key before registration.
func TestW2Watch_configureWatchNewWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)

	// The new-watch detached drain writes its dropped tombstones one at a time via
	// appendEvent, so fault that seam rather than the batch seam.
	attempts := failAppendN(jm, jobstore.EventWatchSendDropped, 1)
	if _, err := jm.configureWatch(args); err == nil || attempts.Load() != 1 {
		t.Fatalf("install error = %v after %d drop attempts, want the first drop to fail", err, attempts.Load())
	}

	jm.mu.Lock()
	_, installed := jm.watches[key]
	jm.mu.Unlock()
	if installed {
		t.Fatal("watch registered despite the detached snapshot append failure")
	}
}

// An idempotent reconfigure must leave the original watch live if the drain fails.
func TestW2Watch_configureWatchEqualWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm, args, key := newRunningWatchTarget(t)
	res, err := jm.configureWatch(args)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	firstID := res.WatchID

	w2watch_seedDetachedPending(t, jm, "w_old", key.Target, key.SendTo)

	appendErr := errors.New("equal-path detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.configureWatch(args); !errors.Is(err, appendErr) {
		t.Fatalf("idempotent reconfigure error = %v, want the drain append failure", err)
	}

	jm.mu.Lock()
	cfg := jm.watches[key]
	jm.mu.Unlock()
	if cfg == nil || cfg.watchID != firstID {
		t.Fatalf("existing watch changed after failed drain: %+v (want %s intact)", cfg, firstID)
	}
}
