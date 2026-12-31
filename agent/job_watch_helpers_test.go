package agent

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

func newWatchManagerWithCorruptJournal(t *testing.T) *jobManager {
	t.Helper()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	// Release the shell output without appending to the damaged journal.
	run, _, _ := jm.recordForRead(rec.JobID)
	output := run.output
	t.Cleanup(func() { closeJobJournal(t, jm.store) })
	t.Cleanup(func() {
		if err := output.Close(); err != nil {
			t.Error(err)
		}
	})
	s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))
	return jm
}

// w2watch_seedDetachedPending installs a detached (terminal-flush) watch config
// holding one caller-facing pending watch-send for target/sendTo. This is the
// residue a torn-down watch leaves behind, and the shape configureWatch and
// clearWatchByIDMatching must drain when a new config or a clear lands on the
// same key.
func w2watch_seedDetachedPending(t *testing.T, jm *jobManager, watchID, target, sendTo string) *watchConfig {
	t.Helper()
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             target,
		ResolvedWatchedIdentity: target,
		ResolvedSendTo:          sendTo,
		WatchGeneration:         jobstore.NewWatchGeneration(),
	}
	detached := &watchConfig{
		watchID:    watchID,
		target:     target,
		send:       &watch.Send{To: sendTo},
		generation: pendingKey.WatchGeneration,
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			pendingKey: {
				Key:           pendingKey,
				DeliveryID:    "watch_delivery_" + watchID,
				UpdateSeq:     1,
				Frame:         "observe",
				TriggerReason: "output_match: ready",
			},
		},
		pendingOrder: []jobstore.WatchSendKey{pendingKey},
	}
	jm.mu.Lock()
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.terminalFlush[detached] = true
	jm.mu.Unlock()
	return detached
}

func w2watch_failAppendEventsOnKind(jm *jobManager, kind jobstore.EventKind, err error) {
	prev := jm.appendEvents
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, e := range events {
			if e.Kind == kind {
				return err
			}
		}
		return prev(events)
	}
}

func crashJobManager(t *testing.T, jm *jobManager) {
	t.Helper()
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatalf("close crashed job store: %v", err)
	}
}

func restartJobManager(t *testing.T, stateDir, sessionID string, enqueue func(delivery.JobNotification)) *jobManager {
	t.Helper()
	jm, err := newJobManagerNoSync(stateDir, sessionID, enqueue)
	if err != nil {
		t.Fatalf("restart job manager: %v", err)
	}
	jm.notifySystem = func(_ string, message string) bool {
		if enqueue != nil {
			enqueue(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch, Reason: message})
		}
		return true
	}
	freezeClock(jm)
	t.Cleanup(func() { _ = jm.close() })
	if err := jm.reconcileLostJobs(); err != nil {
		t.Fatalf("reconcile lost jobs: %v", err)
	}
	if err := jm.noticeUnrestoredWatchEnds(); err != nil {
		t.Fatalf("notice unrestored watch ends: %v", err)
	}
	return jm
}
