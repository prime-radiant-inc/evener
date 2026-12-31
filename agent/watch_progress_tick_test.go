package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// A progress-interval tick that carries no new output must not wake the model.
// These tests pin the ruling on issue #501's tick-coalescing half: the watch
// keeps its cadence and stays armed, but a tick with nothing new to say skips
// the model-bearing delivery until there is something to act on.
//
// Every tick here is driven synchronously through fireProgressTick, the same
// call the ticker goroutine makes, on an injected fake clock that never
// advances — so the watch's own background ticker parks and the test owns the
// cadence. Deliveries are counted through jm.enqueue, the seam the existing
// progress-tick tests use, and through cfg.accounting.Deliveries(), which is the count
// job_list reports.

// coalesceHarness arms a concrete-job progress watch on a parked fake clock.
type coalesceHarness struct {
	jm       *jobManager
	key      watchKey
	cfg      *watchConfig
	jobID    string
	output   *jobstore.OutputStore
	notified []delivery.JobNotification
	start    time.Time
}

func newCoalesceHarness(t *testing.T) *coalesceHarness {
	t.Helper()
	jm := newTestJM(t)
	cleanupJobManager(t, jm)
	h := &coalesceHarness{jm: jm, start: time.Unix(1_700_000_000, 0).UTC()}
	// The fake clock leaves the watch's background progress timer parked; every
	// tick below does exactly the work that goroutine would do.
	jm.clock = agenttest.NewFakeClockAt(h.start)
	freezeClockAt(jm, h.start)
	jm.enqueue = func(n delivery.JobNotification) { h.notified = append(h.notified, n) }

	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	h.jobID = rec.JobID
	jm.mu.Lock()
	h.output = jm.running[rec.JobID].output
	jm.mu.Unlock()

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	jm.mu.Unlock()
	if !ok {
		t.Fatalf("watch %s is not installed", res.WatchID)
	}
	h.key, h.cfg = key, cfg
	return h
}

// cleanupJobManager tears a test job manager down in the order the package
// relies on: abandon the running jobs (closing their output files and their done
// channels, which retires any progress ticker still parked on a frozen clock)
// before closing the manager and its store. Tests that leave a job running
// without this leak file descriptors and parked goroutines into the rest of the
// test binary.
func cleanupJobManager(t *testing.T, jm *jobManager) {
	t.Helper()
	t.Cleanup(func() {
		jm.abandonRunningJobs()
		_ = jm.close()
	})
}

// tick fires one progress tick at start+seconds and reports whether the ticker
// is still armed.
func (h *coalesceHarness) tick(t *testing.T, seconds int) bool {
	t.Helper()
	freezeClockAt(h.jm, h.start.Add(time.Duration(seconds)*time.Second))
	return h.jm.fireProgressTick(h.key, h.cfg)
}

// produce appends output to the watched job, the growth a tick looks for.
func (h *coalesceHarness) produce(t *testing.T, text string) {
	t.Helper()
	if _, err := h.jm.appendJobOutput(h.jobID, h.output, []byte(text)); err != nil {
		t.Fatalf("append output: %v", err)
	}
}

func (h *coalesceHarness) deliveries() int {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	return h.cfg.accounting.Deliveries()
}

func (h *coalesceHarness) installed() bool {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	return h.jm.watches[h.key] == h.cfg
}

func (h *coalesceHarness) nextFire() (time.Time, bool) {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	interval := time.Duration(h.cfg.progressIntervalMS) * time.Millisecond
	return h.cfg.clock.NextFire(h.cfg.createdAt, interval, h.cfg.oneShot, h.cfg.accounting.HasDeliveryTime())
}

// The central claim: with no new output, the second and third ticks deliver
// nothing while the first still delivers. The watch stays armed throughout and
// its cadence keeps advancing, so it is coalescing, not going inert.
func TestProgressTickCoalescesTicksWithNoNewOutput(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	// First value: the very first tick delivers even though the job has
	// produced nothing. The model must see the output's content at least once.
	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch, want it armed")
	}
	if len(h.notified) != 1 || h.deliveries() != 1 {
		t.Fatalf("first tick: notifications=%d deliveries=%d, want one of each",
			len(h.notified), h.deliveries())
	}

	// Two empty ticks. Each still fires and still keeps the ticker armed.
	for _, second := range []int{2, 3} {
		if !h.tick(t, second) {
			t.Fatalf("tick at +%ds retired the watch, want it armed and coalesced", second)
		}
		if got := h.deliveries(); got != 1 {
			t.Fatalf("after the tick at +%ds: deliveries=%d, want 1 (an empty tick must not deliver)", second, got)
		}
		if got := len(h.notified); got != 1 {
			t.Fatalf("after the tick at +%ds: notifications=%d, want 1 (an empty tick must not wake the model)", second, got)
		}
	}

	// Liveness: the watch is still registered ...
	if !h.installed() {
		t.Fatal("a coalesced tick cleared its watch, want it still armed")
	}
	// ... and the coalesced tick is recorded as a fire on the cadence it kept.
	want := h.start.Add(3*time.Second + time.Duration(watch.MinProgressIntervalMS)*time.Millisecond)
	if got, ok := h.nextFire(); !ok || !got.Equal(want) {
		t.Fatalf("next clock fire = %v, %t; want %v after the coalesced tick", got, ok, want)
	}
}

// The boundary in the other direction: the tick immediately after new output
// delivers, and the next empty tick after that coalesces again because the
// delivered tick moved the baseline.
func TestProgressTickDeliversAfterNewOutput(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	if got := h.deliveries(); got != 1 {
		t.Fatalf("deliveries before any output = %d, want 1", got)
	}

	h.produce(t, "still booting\n")
	if !h.tick(t, 3) {
		t.Fatal("the tick after new output retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after new output = %d, want 2: the tick carried new bytes", got)
	}

	// The delivering tick is the new baseline, so a quiet tick coalesces again.
	if !h.tick(t, 4) {
		t.Fatal("the quiet tick after a delivering tick retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after the following empty tick = %d, want 2", got)
	}
}

// A target that is stopping is a state transition, never a quiet interval. The
// tick that observes it delivers even though the job wrote nothing.
func TestProgressTickNeverCoalescesAStoppingTarget(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	if got := h.deliveries(); got != 1 {
		t.Fatalf("deliveries before the stop = %d, want 1", got)
	}

	if _, err := h.jm.stop(h.jobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !h.tick(t, 3) {
		t.Fatal("the tick on a stopping target retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after the stop = %d, want 2: a stopping target is a state change, not an empty tick", got)
	}
}

// A send-routed progress watch coalesces on the same rule: a quiet tick records
// no send delivery, so the rail has nothing new to hand the observer.
func TestProgressTickSendRailCoalescesWithNoNewOutput(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cleanupJobManager(t, jm)
	start := time.Unix(1_700_000_000, 0).UTC()
	jm.clock = agenttest.NewFakeClockAt(start)
	freezeClockAt(jm, start)

	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	installWatchBelowValidation(t, jm, watch.Request{
		Target:             rec.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send:               &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: "dlg_obs"}

	// A non-same-watch provenance so the tick is not suppressed on the send path.
	jm.mu.Lock()
	jm.running[rec.JobID].rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	tick := func(seconds int) bool {
		freezeClockAt(jm, start.Add(time.Duration(seconds)*time.Second))
		return jm.fireProgressTick(key, cfg)
	}
	if !tick(1) {
		t.Fatal("the first send tick retired the watch")
	}
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("pending sends after the first tick = %d, want 1", len(pending))
	}
	// The frame's update sequence, not the pending count, is what proves a quiet
	// tick recorded nothing: a redundant tick would REPLACE the frame under the
	// same key, so a count of one survives a tick that rebuilds it. The sequence
	// only advances when a new frame is minted (watchSendSnapshot), so holding it
	// fixed across the empty ticks pins that no frame was minted at all.
	var firstSeq uint64
	for _, frame := range pending {
		firstSeq = frame.UpdateSeq
	}
	if firstSeq == 0 {
		t.Fatal("the first tick minted no update sequence, want a first frame")
	}
	for _, second := range []int{2, 3} {
		if !tick(second) {
			t.Fatalf("the send tick at +%ds retired the watch", second)
		}
		pending := loadWatchSendRecord(t, jm).Pending
		if len(pending) != 1 {
			t.Fatalf("pending sends after the empty tick at +%ds = %d, want 1", second, len(pending))
		}
		for _, frame := range pending {
			if frame.UpdateSeq != firstSeq {
				t.Fatalf("the empty tick at +%ds rewrote the pending frame: update sequence %d, want the first frame's %d",
					second, frame.UpdateSeq, firstSeq)
			}
		}
	}
}

// A coalesced tick must not swallow the job's terminal transition: the watch is
// swept when the job finishes, and the model still hears that the job ended.
func TestCoalescedProgressTickStillEndsWithTheJob(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	before := len(h.notified)

	code := 0
	if err := h.jm.finalize(h.jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if h.installed() {
		t.Fatal("the watch survived its target going terminal")
	}
	if len(h.notified) != before+1 {
		t.Fatalf("notifications after finalize = %d, want %d: the terminal transition must reach the model",
			len(h.notified), before+1)
	}
	if last := h.notified[len(h.notified)-1]; last.Kind == delivery.JobNotificationKindWatch {
		t.Fatalf("last notification = %+v, want the job terminal notification, not a watch tick", last)
	}
}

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
