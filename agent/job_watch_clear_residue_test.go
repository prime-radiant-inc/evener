package agent

import (
	"encoding/json"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// A watch that is mid-teardown (its final frames still flushing) is still a
// watch the owner can look up and clear by id, but only for the sessions it is
// visible to.
func TestHasWatchIDSeesAWatchWhoseFinalFramesAreStillFlushing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receiver string
		want     bool
	}{
		{"watch with no receiver session", "", true},
		{"watch received by this session", jobtest.OwnerSessionID, true},
		{"watch received by another session", "other-session", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			cfg := &watchConfig{
				watchID:           "watch-flushing",
				sourcePublic:      "self",
				target:            "job_history",
				receiverSessionID: tc.receiver,
				createdAt:         agenttest.ClockStart(),
			}
			jm.mu.Lock()
			jm.watches.MarkDetached(cfg)
			jm.mu.Unlock()

			got, err := jm.hasWatchID(cfg.watchID)
			if err != nil || got != tc.want {
				t.Fatalf("hasWatchID = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

// Clearing a watch that is not live reads the durable record. When the store
// cannot be read the clear fails with the store's error and nothing is cleared.
func TestClearWatchByIDReportsAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err := jm.clearWatchByID("watch-missing-from-runtime")
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("clearWatchByID error = %v, want ErrStoreClosed", err)
	}
}

func TestW2Watch_clearWatchByIDDurableLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)
	_, err := jm.clearWatchByID("w_unknown")
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("clearWatchByID error = %v, want the journal parse failure", err)
	}
}

// Clearing an inactive watch is an idempotent no-op.
func TestS1Cov_clearWatchByID_NoActiveWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.clearWatchByID("wch_missing")
	if err != nil {
		t.Fatalf("clear missing watch: %v", err)
	}
	if res.Watching {
		t.Fatalf("cleared watch must report Watching=false; got %+v", res)
	}
}

// Clearing a live watch appends its WatchCleared teardown durably. When that
// append fails the clear returns the error and the watch config stays reachable
// (the rejecting mark is rolled back), so the model can retry.
func TestW2Watch_clearWatchByIDMatchingTeardownAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	watchID := res.WatchID
	if watchID == "" {
		t.Fatal("install produced no watch id")
	}

	appendErr := errors.New("teardown append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the teardown append failure", err)
	}

	jm.mu.Lock()
	key, cfg, found := jm.watchConfigByIDLocked(watchID)
	live := jm.watches.Get(key)
	stillLive := found && live == cfg
	rejecting := stillLive && cfg.rejectingDelivery
	jm.mu.Unlock()
	if !stillLive {
		t.Fatal("watch config was torn down after a failed teardown append")
	}
	if rejecting {
		t.Fatal("watch config stayed rejecting after a failed teardown append")
	}
}

// Clearing a watch id that has no live config but does have a detached pending
// drains that pending durably; when the drain append fails the clear returns the
// error and leaves the detached config reachable for retry (rejecting rolled back).
func TestW2Watch_clearWatchByIDMatchingDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const watchID = "w_detached"
	detached := w2watch_seedDetachedPending(t, jm, watchID, "job_x", "dlg_obs")

	appendErr := errors.New("detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the detached drain append failure", err)
	}

	jm.mu.Lock()
	reachable := jm.watches.IsDetached(detached)
	rejecting := detached.rejectingDelivery
	jm.mu.Unlock()
	if !reachable {
		t.Fatal("detached config forgotten after a failed drain append")
	}
	if rejecting {
		t.Fatal("detached config stayed rejecting after a failed drain append")
	}
}
