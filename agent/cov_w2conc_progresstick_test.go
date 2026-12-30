package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// TestW2Conc_FireProgressTickClosingBails pins the closing guard: a progress
// tick that fires while the manager is closing does nothing and reports false.
func TestW2Conc_FireProgressTickClosingBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	jm.mu.Lock()
	jm.watches[key] = cfg
	jm.closing = true
	jm.mu.Unlock()

	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true while closing, want false")
	}
}

// A watch cleared while its ticks are firing stays cleared, and a tick that
// arrives afterwards does nothing.
func TestW2Conc_FireProgressTickClearRace(t *testing.T) {
	t.Parallel()
	for range 50 {
		jm := newTestJM(t)
		res, err := jm.configureWatch(watch.Request{
			Operation:     "create",
			Source:        "self",
			Target:        "self",
			RepeatSeconds: 60,
		})
		if err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		cfg := jm.watches[watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: res.WatchID}]
		key := watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: res.WatchID}

		ticking, done, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			jm.fireProgressTick(key, cfg)
			close(ticking)
			for {
				select {
				case <-done:
					return
				default:
					jm.fireProgressTick(key, cfg)
				}
			}
		}()
		<-ticking
		if _, err := jm.clearWatchByID(res.WatchID); err != nil {
			t.Fatalf("clearWatchByID: %v", err)
		}
		close(done)
		<-stopped
		if jm.fireProgressTick(key, cfg) {
			t.Fatal("a tick fired for a cleared watch")
		}
		jm.mu.Lock()
		_, installed := jm.watches[key]
		jm.mu.Unlock()
		if installed {
			t.Fatal("a racing tick reinstalled the cleared watch")
		}
	}
}

// TestW2Conc_FireProgressTickStaleConfigBails pins the config-mismatch guard: a
// tick whose config no longer occupies its key (cleared/replaced) bails false.
func TestW2Conc_FireProgressTickStaleConfigBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	// Never installed into jm.watches, so jm.watches[key] != cfg.
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true for a config absent from its key, want false")
	}
}

// TestW2Conc_FireProgressTickJobTargetGoneBails pins the dead-target guard: a
// job-targeted tick whose job is no longer running bails false.
func TestW2Conc_FireProgressTickJobTargetGoneBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, err := newWatchConfig(watch.Request{Target: "job_gone", ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "job_gone"}
	jm.mu.Lock()
	jm.watches[key] = cfg
	jm.mu.Unlock()

	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true for a non-running job target, want false")
	}
}

// TestW2Conc_FireProgressTickCountsDeliveryAndStaysInstalled pins the
// periodic-tick accounting arm: a notification tick counts its delivery and
// leaves the watch installed. A periodic tick (job progress or a timer) is a
// clock, not a condition, so it never ends the watch.
func TestW2Conc_FireProgressTickCountsDeliveryAndStaysInstalled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	jm.mu.Lock()
	jm.watches[key] = cfg
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live watch, want true")
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1", cfg.accounting.Deliveries())
	}
	if len(notified) != 1 {
		t.Fatalf("notifications = %+v, want the one progress tick", notified)
	}
	jm.mu.Lock()
	_, stillInstalled := jm.watches[key]
	jm.mu.Unlock()
	if !stillInstalled {
		t.Fatal("a periodic tick cleared the watch")
	}
}

// TestW2Conc_FireProgressTickSendPathSnapshots pins the send (watch_send) arm:
// a tick on a send-configured watch (not suppressed) snapshots a delivery and
// records it as pending rather than enqueuing a notification.
func TestW2Conc_FireProgressTickSendPathSnapshots(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{
		Target:             rec.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send:               &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: "dlg_obs"}

	// A non-same-watch provenance so the tick is not suppressed and takes the
	// send path.
	jm.mu.Lock()
	jm.running[rec.JobID].rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live send watch, want true")
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("send-path tick pending = %+v, want one recorded delivery", pending)
	}
}
