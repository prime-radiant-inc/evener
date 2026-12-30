package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// storeEventKinds returns the kinds of every event journaled in jm's store.
func storeEventKinds(t *testing.T, jm *jobManager) []jobstore.EventKind {
	t.Helper()
	stored, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]jobstore.EventKind, 0, len(stored))
	for _, event := range stored {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

func countEventKind(kinds []jobstore.EventKind, want jobstore.EventKind) int {
	n := 0
	for _, kind := range kinds {
		if kind == want {
			n++
		}
	}
	return n
}

// An output_match watch on a running job whose retained output cannot be read
// still installs and stays live, because the live feed will see later output.
// Only the level check for output that already exists is lost, and the watcher
// is told once instead of seeing a watch that looks armed.
func TestOutputMatchWatchOnJobWithUnreadableOutputInstallsAndWarns(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	if err := os.Remove(rec.OutputPath); err != nil {
		t.Fatal(err)
	}

	res, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "hit"})
	if err != nil {
		t.Fatalf("configureWatch: %v, want the watch installed despite the unreadable output", err)
	}
	if !res.Watching || res.Fired {
		t.Fatalf("result = %+v, want a live watch that did not fire", res)
	}
	if jm.watchCount() != 1 {
		t.Fatalf("live watches = %d, want the one just installed", jm.watchCount())
	}
	if len(notified) != 1 || notified[0].JobID != rec.JobID {
		t.Fatalf("notifications = %+v, want exactly one warning about the watched job", notified)
	}
}

// A catch-up on an already-finished job that cannot be served reports the
// failure to the caller and leaves nothing behind: no watch is registered, no
// watch notice is raised.
func TestTerminalCatchupFaultRegistersNoWatchAndNotifiesNoOne(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args func(jobID string) watchArgs
		is   error
		code string
	}{
		{"retained output is gone", func(jobID string) watchArgs { return watchArgs{Target: jobID, OutputMatch: "hit"} }, fs.ErrNotExist, ""},
		{"invalid output_match pattern", func(jobID string) watchArgs { return watchArgs{Target: jobID, OutputMatch: "["} }, nil, "invalid_request:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			var notified []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
			const jobID = "job_finished_without_output"
			journalFinishedJob(t, jm, jobID, filepath.Join(t.TempDir(), "gone.log"), 3)

			res, err := jm.configureWatch(tc.args(jobID))
			if err == nil {
				t.Fatalf("configureWatch = %+v, want the catch-up failure", res)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error = %v, want %v", err, tc.is)
			}
			if !strings.HasPrefix(err.Error(), tc.code) {
				t.Fatalf("error = %v, want code %q", err, tc.code)
			}
			if res.Watching || res.Fired || jm.watchCount() != 0 {
				t.Fatalf("result = %+v with %d live watches, want nothing installed", res, jm.watchCount())
			}
			if n := countEventKind(storeEventKinds(t, jm), jobstore.EventWatchRegistered); n != 0 {
				t.Fatalf("journaled %d watch registrations for a failed catch-up", n)
			}
			if len(notified) != 0 {
				t.Fatalf("notifications = %+v, want none", notified)
			}
		})
	}
}

// Completing the expiry of a finished job's watches only tears down the watch
// objects it was handed. When the key has meanwhile been taken over by a
// replacement watch, that watch stays installed and nothing is recorded or
// announced for it.
func TestCompleteExpiredJobWatchesLeavesAReplacementInstalled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "job_x"}
	expired := &watchConfig{target: "job_x", watchID: "wch_expired"}
	replacement := &watchConfig{target: "job_x", watchID: "wch_replacement"}

	jm.mu.Lock()
	jm.watches[key] = replacement
	notices, deliveries := jm.completeExpiredJobWatchesLocked("job_x", []expiredJobWatch{{key: key, cfg: expired}}, nil)
	live := jm.watches[key]
	recorded := len(jm.watchHistory)
	jm.mu.Unlock()

	if live != replacement {
		t.Fatalf("watch at the key = %p, want the replacement %p to stay installed", live, replacement)
	}
	if len(notices) != 0 || len(deliveries) != 0 || recorded != 0 {
		t.Fatalf("replacement produced %d notices, %d deliveries, %d history entries, want none", len(notices), len(deliveries), recorded)
	}

	// The same call tears the watch down when it is still the one installed.
	jm.mu.Lock()
	jm.watches[key] = expired
	notices, _ = jm.completeExpiredJobWatchesLocked("job_x", []expiredJobWatch{{key: key, cfg: expired}}, nil)
	live = jm.watches[key]
	recorded = len(jm.watchHistory)
	jm.mu.Unlock()
	if live != nil || recorded != 1 || len(notices) != 1 {
		t.Fatalf("installed expired watch: live=%v history=%d notices=%d, want it removed, recorded and announced", live, recorded, len(notices))
	}
}

// A send-to-watched watch never reports the session's own events back to the
// session it watches, but it does report a concrete job it watches.
func TestEvaluateWatchEventSendToWatchedSkipsSessionTargets(t *testing.T) {
	t.Parallel()
	errorKinds := map[events.EventKind]bool{events.EventError: true}
	cases := []struct {
		name        string
		snap        watchEventSnapshot
		ev          events.SessionEvent
		wantMatched bool
		wantSend    bool
	}{
		{
			name: "session target sent to the watched session",
			snap: watchEventSnapshot{target: runtimeMessageAliasCaller, targetActive: true, eventKinds: errorKinds, hasSend: true, sendTo: runtimeMessageAliasWatched},
			ev:   events.SessionEvent{Kind: events.EventError},
		},
		{
			name:        "session target sent to the caller",
			snap:        watchEventSnapshot{target: runtimeMessageAliasCaller, targetActive: true, eventKinds: errorKinds, hasSend: true, sendTo: runtimeMessageAliasCaller},
			ev:          events.SessionEvent{Kind: events.EventError},
			wantMatched: true, wantSend: true,
		},
		{
			name:        "concrete job sent to the watched identity",
			snap:        watchEventSnapshot{target: "job_x", targetActive: true, eventKinds: map[events.EventKind]bool{events.EventJobFinished: true}, hasSend: true, sendTo: runtimeMessageAliasWatched},
			ev:          events.SessionEvent{Kind: events.EventJobFinished, Data: events.JobFinishedData{JobID: "job_x"}},
			wantMatched: true, wantSend: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := evaluateWatchEvent(tc.snap, tc.ev); got.matched != tc.wantMatched || got.send != tc.wantSend {
				t.Fatalf("decision = %+v, want matched=%v send=%v", got, tc.wantMatched, tc.wantSend)
			}
		})
	}
}

// A send watch whose attach scan finds the pattern already printed counts that
// as the watch's fire: it stays installed, and it no longer reads as a watch
// that has yet to see its condition.
func TestAttachScanSendFireCountsAsAFireAndKeepsTheWatchLive(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("ready\n")); err != nil {
		t.Fatal(err)
	}

	res, err := jm.configureWatch(watchArgs{Target: rec.JobID, OutputMatch: "ready", Send: &watchSendArgs{To: runtimeMessageAliasCaller}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Watching || !res.Fired {
		t.Fatalf("result = %+v, want a live watch that fired", res)
	}
	if jm.watchCount() != 1 || jm.hasLiveUnfiredWatchOnTarget(rec.JobID) {
		t.Fatalf("live watches = %d, unfired = %v, want one live watch that has fired", jm.watchCount(), jm.hasLiveUnfiredWatchOnTarget(rec.JobID))
	}
}
