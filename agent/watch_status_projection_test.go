package agent

import (
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

// TestLiveWatchStatuses_StructuredFields pins the structured projection for
// each trigger kind. It installs one real watch per case through the same
// configureWatch path job_watch uses, then compares the rows formatWatchStatuses
// projects from the manager's visible snapshots against the fields read straight
// off the config.
func TestLiveWatchStatuses_StructuredFields(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		install func(t *testing.T, jm *jobManager) (string, WatchStatusInfo)
	}{
		{
			name: "one-shot timer",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Source: "self", Target: watch.Caller,
					AfterSeconds: 600, Note: "wake me",
				})
				if err != nil {
					t.Fatalf("configure one-shot timer: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source: "self",
					Target: watch.Caller,
					Note:   "wake me",
					Cadence: []WatchCadenceInfo{{
						Kind: "after", Seconds: 600,
						DerivedNextFireAt: agenttest.ClockStart().Add(600 * time.Second).UTC().Format(time.RFC3339Nano),
					}},
					Active:     true,
					Deliveries: 0,
				}
			},
		},
		{
			name: "repeating timer",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Source: "self", Target: watch.Caller,
					RepeatSeconds: 300,
				})
				if err != nil {
					t.Fatalf("configure repeating timer: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source: "self",
					Target: watch.Caller,
					Cadence: []WatchCadenceInfo{{
						Kind: "every", Seconds: 300,
						DerivedNextFireAt: agenttest.ClockStart().Add(300 * time.Second).UTC().Format(time.RFC3339Nano),
					}},
					Active: true,
				}
			},
		},
		{
			name: "output match",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				rec, _ := jm.createShell(createShellOpts{Command: "x"})
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Target: rec.JobID, OutputMatch: "ready", Note: "deploy gate",
				})
				if err != nil {
					t.Fatalf("configure output match: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source:      rec.JobID,
					Target:      rec.JobID,
					Note:        "deploy gate",
					Cadence:     []WatchCadenceInfo{{Kind: "output"}},
					OutputMatch: "ready",
					Active:      true,
				}
			},
		},
		{
			name: "event watch",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Source: "self", Target: watch.Caller,
					Events: []string{"communicate", "assistant.tool", "communicate"},
				})
				if err != nil {
					t.Fatalf("configure event watch: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source:  "self",
					Target:  watch.Caller,
					Cadence: []WatchCadenceInfo{{Kind: "events"}},
					Events:  []string{"assistant.tool", "communicate"},
					Active:  true,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			watchID, want := tc.install(t, jm)
			want.ID = watchID
			want.CreatedAt = agenttest.ClockStart().UTC().Format(time.RFC3339Nano)

			got := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
			if len(got) != 1 {
				t.Fatalf("live watch statuses = %+v, want exactly one row", got)
			}
			if !reflect.DeepEqual(got[0], want) {
				t.Fatalf("live watch statuses[0] = %+v, want %+v", got[0], want)
			}
			// A caller owns its result slices, even when the event names in the
			// frozen snapshot come directly from the installed trigger.
			clear(got[0].Events)
			clear(got[0].Cadence)
			if again := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID)); !reflect.DeepEqual(again, []WatchStatusInfo{want}) {
				t.Fatalf("caller mutation reached the next status projection: %+v", again)
			}
		})
	}
}

// TestWatchConditionSummaryAndListUnchanged proves the structured projection
// left job_list's model-facing output alone: watchConditionSummary still
// renders the exact same prose, and liveWatchSummaries still returns the same
// five fields with the same values.
func TestWatchConditionSummaryAndListUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  *watchConfig
		want string
	}{
		{"output match with note", &watchConfig{outputMatch: "ready", note: "why I care"}, "output_match: ready; note: why I care"},
		{"one-shot timer", &watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000}, "after_seconds: 600"},
		{"repeating timer", &watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "n"}, "repeat_seconds: 300; note: n"},
		{"progress interval", &watchConfig{progressIntervalMS: 300000}, "progress_interval_ms: 300000"},
		{"event watch", &watchConfig{events: []string{"assistant.tool"}}, "events: [assistant.tool]"},
		{"wildcard events", &watchConfig{wildcardEvents: true}, "events: [*]"},
	} {
		if got := watchConditionSummary(tc.cfg); got != tc.want {
			t.Errorf("watchConditionSummary(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	})
	if err != nil {
		t.Fatalf("configure timer: %v", err)
	}
	live := jm.liveWatchSummaries()
	wantEntry := watch.Summary{
		ID:         res.WatchID,
		Source:     "self",
		Condition:  "after_seconds: 600; note: wake me",
		Deliveries: 0,
		CreatedAt:  agenttest.ClockStart().UTC().Format(time.RFC3339Nano),
	}
	if len(live) != 1 || live[0] != wantEntry {
		t.Fatalf("liveWatchSummaries = %+v, want [%+v]", live, wantEntry)
	}
}

// TestSessionDetailedStatusProjectsWatches proves DetailedStatus.Watches is
// populated from the session's live watches for both a timer and an output
// watch, with the structured cadence the wire projection consumes.
func TestSessionDetailedStatusProjectsWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if _, err := s.jobManager.configureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	}); err != nil {
		t.Fatalf("install timer watch: %v", err)
	}
	rec, err := s.jobManager.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := s.jobManager.configureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	ds := s.DetailedStatus()
	if len(ds.Watches) != 2 {
		t.Fatalf("DetailedStatus.Watches = %+v, want 2 rows", ds.Watches)
	}
	bySource := map[string]WatchStatusInfo{}
	for _, w := range ds.Watches {
		bySource[w.Source] = w
	}
	timer, ok := bySource["self"]
	if !ok {
		t.Fatalf("timer watch missing from %+v", ds.Watches)
	}
	// A clock cadence now also carries its derived next-fire instant, so this
	// checks the interval fields and that the instant is present rather than a
	// DeepEqual against the pre-derivation shape.
	timerCadence := timer.Cadence
	if timer.Note != "wake me" || len(timerCadence) != 1 || timerCadence[0].Kind != "after" ||
		timerCadence[0].Seconds != 600 || timerCadence[0].DerivedNextFireAt == "" || !timer.Active {
		t.Fatalf("timer watch = %+v, want note/cadence/active", timer)
	}
	output, ok := bySource[rec.JobID]
	if !ok {
		t.Fatalf("output watch missing from %+v", ds.Watches)
	}
	if output.OutputMatch != "ready" || !reflect.DeepEqual(output.Cadence, []WatchCadenceInfo{{Kind: "output"}}) || !output.Active {
		t.Fatalf("output watch = %+v, want output_match/cadence/active", output)
	}
}

// TestSessionDetailedStatusOrdersWatches pins the order of the projected rows.
// The projection walks the live-watch map, so without an explicit order two
// snapshots of unchanged state can differ run to run: the wire output is
// unstable and a consumer rebuilding its rows sees churn where nothing changed.
// Every other projection of these rows orders them by (source, id), and this one
// must agree. Enough rows are installed that a map walk cannot plausibly land in
// sorted order by chance.
func TestSessionDetailedStatusOrdersWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	const timers = 8
	for i := range timers {
		if _, err := s.jobManager.configureWatch(watch.Request{
			Operation: "create", Source: "self", Target: watch.Caller,
			AfterSeconds: 600, Note: "wake me",
		}); err != nil {
			t.Fatalf("install timer watch %d: %v", i, err)
		}
	}
	// A job-sourced row too, so the assertion exercises both legs of the
	// (source, id) order rather than only the id leg.
	rec, err := s.jobManager.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := s.jobManager.configureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	const want = timers + 1
	ds := s.DetailedStatus()
	if len(ds.Watches) != want {
		t.Fatalf("DetailedStatus.Watches = %+v, want %d rows", ds.Watches, want)
	}
	for i := 1; i < len(ds.Watches); i++ {
		prev, cur := ds.Watches[i-1], ds.Watches[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("DetailedStatus.Watches row %d is out of order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, ds.Watches)
		}
	}
}

// installOutputWatchForDeliveryTimes installs a real output-match watch through
// the same configureWatch path job_watch uses and returns its id, target, and a
// feeder that drives exactly one real delivery per call. The watch carries no
// send, so each match counts a model-facing delivery through the notification
// rail and never settles a frame.
func installOutputWatchForDeliveryTimes(t *testing.T, jm *jobManager) (string, string, func()) {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{
		Operation: "create", Source: rec.JobID, Target: rec.JobID, OutputMatch: "hit",
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	if res.WatchID == "" {
		t.Fatal("configureWatch returned no watch id")
	}
	var offset int64
	feed := func() {
		chunk := []byte("hit\n")
		offset += int64(len(chunk))
		jm.feedJobOutputWithProvenance(rec.JobID, chunk, offset, nil)
	}
	return res.WatchID, rec.JobID, feed
}

func watchAccounting(deliveries int, stamps ...time.Time) watch.Accounting {
	var a watch.Accounting
	for range deliveries {
		a.CountDelivery()
	}
	for _, stamp := range stamps {
		a.StampDelivery(stamp)
	}
	return a
}

const watchDeliveryTimeCap = 32

func fullWatchTimeline() watch.Accounting {
	var a watch.Accounting
	for i := range watchDeliveryTimeCap {
		a.CountDelivery()
		a.StampDelivery(agenttest.ClockStart().Add(time.Duration(i) * time.Second))
	}
	return a
}

func checkFrozenWatchTimeline(t *testing.T, jm *jobManager, snapshot *watch.Snapshot) {
	t.Helper()
	jm.mu.Lock()
	live := jm.watches.Get(watchKey{Target: "job_one"})
	jm.countWatchDeliveryLocked(live)
	jm.mu.Unlock()
	liveSnapshot, _ := jm.observeWatchByID(snapshot.ID)
	if liveSnapshot == nil {
		t.Fatalf("live watch %s is no longer installed after delivery", snapshot.ID)
	}
	count := liveSnapshot.Accounting.Deliveries()
	if count != watchDeliveryTimeCap+1 || snapshot.Accounting.Deliveries() != watchDeliveryTimeCap {
		t.Fatalf("after delivery: live count = %d, snapshot count = %d", count, snapshot.Accounting.Deliveries())
	}
	times := snapshot.Accounting.DeliveryTimes()
	if len(times) != watchDeliveryTimeCap || times[0] != agenttest.ClockStart().Format(time.RFC3339Nano) {
		t.Fatalf("snapshot timeline after live overwrite = %v", times)
	}
}

// TestWatchDeliveryTimesRingCapsOldestFirst installs a real output-match watch
// and drives more deliveries than the ring holds, stepping the job manager
// clock once per delivery. After every delivery the count and the ring must
// have advanced together; once the ring is full it keeps exactly
// watchDeliveryTimeCap instants, drops the oldest, and projects them
// oldest-first while the delivery count still reports every delivery.
func TestWatchDeliveryTimesRingCapsOldestFirst(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var seq atomic.Int64
	jm.now = func() time.Time { return agenttest.ClockStart().Add(time.Duration(seq.Load()) * time.Second) }

	watchID, _, feed := installOutputWatchForDeliveryTimes(t, jm)

	const dropped = 5
	total := watchDeliveryTimeCap + dropped
	for step := 1; step <= total; step++ {
		seq.Store(int64(step))
		feed()

		live, _ := jm.observeWatchByID(watchID)
		if live == nil {
			t.Fatalf("watch %s left the live set after delivery %d", watchID, step)
		}
		deliveries := live.Accounting.Deliveries()
		ring := live.Accounting.DeliveryTimes()
		if deliveries != step {
			t.Fatalf("after delivery %d: deliveries = %d, want the count to track every delivery", step, deliveries)
		}
		if want := min(step, watchDeliveryTimeCap); len(ring) != want {
			t.Fatalf("after delivery %d: deliveryTimes holds %d instants, want %d", step, len(ring), want)
		}
		newest := ring[len(ring)-1]
		if want := agenttest.ClockStart().Add(time.Duration(step) * time.Second).Format(time.RFC3339Nano); newest != want {
			t.Fatalf("after delivery %d: newest instant = %s, want the job manager clock's %s", step, newest, want)
		}
	}

	statuses := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
	if len(statuses) != 1 {
		t.Fatalf("live watch statuses = %+v, want exactly the one live watch", statuses)
	}
	if statuses[0].Deliveries != total {
		t.Fatalf("Deliveries = %d, want %d", statuses[0].Deliveries, total)
	}
	got := statuses[0].DeliveryTimes
	if len(got) != watchDeliveryTimeCap {
		t.Fatalf("DeliveryTimes holds %d instants, want the %d-instant cap", len(got), watchDeliveryTimeCap)
	}
	prev := time.Time{}
	for i, stamp := range got {
		want := agenttest.ClockStart().Add(time.Duration(dropped+i+1) * time.Second).Format(time.RFC3339Nano)
		if stamp != want {
			t.Fatalf("DeliveryTimes[%d] = %q, want %q (oldest-first, oldest %d dropped)", i, stamp, want, dropped)
		}
		parsed, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			t.Fatalf("DeliveryTimes[%d] = %q is not RFC3339Nano: %v", i, stamp, err)
		}
		if i > 0 && parsed.Before(prev) {
			t.Fatalf("DeliveryTimes[%d] = %s moved backwards from %s", i, parsed, prev)
		}
		prev = parsed
	}
}

// TestWatchDeliveryTimesStampFromTheJobManagerClock pins the instant source:
// a delivery is stamped with jm.now() at delivery time, not with the config's
// createdAt, and an empty ring projects as nil so the wire field stays omitted.
func TestWatchDeliveryTimesStampFromTheJobManagerClock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watchID, _, feed := installOutputWatchForDeliveryTimes(t, jm)

	installed, _ := jm.observeWatchByID(watchID)
	if installed == nil {
		t.Fatalf("watch %s is not installed", watchID)
	}
	before := installed.Accounting.DeliveryTimes()
	createdAt := installed.CreatedAt
	if before != nil {
		t.Fatalf("a watch with no deliveries projects %#v, want nil", before)
	}

	deliveredAt := agenttest.ClockStart().Add(90 * time.Second)
	jm.now = func() time.Time { return deliveredAt }
	feed()

	statuses := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
	if len(statuses) != 1 {
		t.Fatalf("live watch statuses = %+v, want one row", statuses)
	}
	want := []string{deliveredAt.UTC().Format(time.RFC3339Nano)}
	if !reflect.DeepEqual(statuses[0].DeliveryTimes, want) {
		t.Fatalf("DeliveryTimes = %#v, want %#v", statuses[0].DeliveryTimes, want)
	}
	if statuses[0].CreatedAt == want[0] || !createdAt.Equal(agenttest.ClockStart()) {
		t.Fatalf("createdAt = %s, want the distinct install time %s (a delivery must not re-stamp it)", statuses[0].CreatedAt, agenttest.ClockStart())
	}
}

// TestFormatWatchStatusesIsPureAndOrdersRows exercises the extracted formatter
// directly: it is a free function over configs, so it runs with no manager and no
// lock, and it must render each instant as the same RFC3339Nano string the live
// projection always did. The input arrives in reverse (source, id) order so the
// assertion pins that the ordering comes from the formatter and not from the
// caller that collected the configs.
func TestFormatWatchStatusesIsPureAndOrdersRows(t *testing.T) {
	t.Parallel()
	created := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	firstFire := created.Add(90 * time.Second)
	secondFire := created.Add(2 * time.Minute)

	jobWatch := watch.Snapshot{
		ID: "watch_a", Source: "job_1", Target: "job_1",
		OutputMatch: "ready", CreatedAt: created,
	}
	timerWatch := watch.Snapshot{
		ID: "watch_b", Source: "self", Target: watch.Caller,
		Timer: true, TimerSeconds: 300, ProgressIntervalMS: 300000,
		CreatedAt: created, Accounting: watchAccounting(2, firstFire, secondFire),
	}

	got := formatWatchStatuses([]watch.Snapshot{timerWatch, jobWatch})
	want := []WatchStatusInfo{
		{
			ID: "watch_a", Source: "job_1", Target: "job_1",
			OutputMatch: "ready",
			Cadence:     []WatchCadenceInfo{{Kind: "output"}},
			CreatedAt:   "2024-05-06T07:08:09.123456789Z",
			Active:      true,
		},
		{
			ID: "watch_b", Source: "self", Target: watch.Caller,
			Cadence:       []WatchCadenceInfo{{Kind: "every", Seconds: 300, DerivedNextFireAt: "2024-05-06T07:13:09.123456789Z"}},
			Deliveries:    2,
			DeliveryTimes: []string{"2024-05-06T07:09:39.123456789Z", "2024-05-06T07:10:09.123456789Z"},
			CreatedAt:     "2024-05-06T07:08:09.123456789Z",
			Active:        true,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("formatWatchStatuses = %+v, want %+v", got, want)
	}
}

// TestLiveWatchStatusesProjectionMatchesPureFormatter pins both halves of the
// projection: the manager walk (under jm.mu) selects exactly the configs the
// formatter turns into the projection's rows, and the rows come back in
// (source, id) order regardless of the order the collector produced. Repeated
// calls over unchanged state must agree.
func TestLiveWatchStatusesProjectionMatchesPureFormatter(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for i := range 3 {
		if _, err := jm.configureWatch(watch.Request{
			Operation: "create", Source: "self", Target: watch.Caller,
			RepeatSeconds: 300,
		}); err != nil {
			t.Fatalf("install timer watch %d: %v", i, err)
		}
	}
	// One output watch per job: a watch's key is (visible session, target, send,
	// receiver), so a second watch on the same job replaces the first.
	for i := range 2 {
		rec, err := jm.createShell(createShellOpts{Command: "x"})
		if err != nil {
			t.Fatalf("create shell %d: %v", i, err)
		}
		if _, err := jm.configureWatch(watch.Request{
			Operation: "create", Target: rec.JobID, OutputMatch: "ready",
		}); err != nil {
			t.Fatalf("install output watch %d: %v", i, err)
		}
	}

	cfgs := jm.visibleWatchConfigSnapshots(jm.sessionID)
	if len(cfgs) != 5 {
		t.Fatalf("visibleWatchConfigSnapshots = %d configs, want the 5 installed", len(cfgs))
	}
	// Reverse the walk's order so the formatter, not the collector, owns the
	// order the two must agree on.
	for i, j := 0, len(cfgs)-1; i < j; i, j = i+1, j-1 {
		cfgs[i], cfgs[j] = cfgs[j], cfgs[i]
	}
	want := formatWatchStatuses(cfgs)

	got := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("live watch statuses = %+v, want the pure formatter's %+v", got, want)
	}
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("row %d is out of (source, id) order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, got)
		}
	}
	if again := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID)); !reflect.DeepEqual(again, got) {
		t.Fatalf("live watch statuses are not stable across calls:\n%+v\n%+v", got, again)
	}

	// A manager with no watches keeps the non-nil empty answer the projection's
	// callers rely on to tell "no watches now" from "cannot answer for this
	// session".
	empty := newTestJM(t)
	if rows := formatWatchStatuses(empty.visibleWatchConfigSnapshots(empty.sessionID)); rows == nil || len(rows) != 0 {
		t.Fatalf("live watch statuses for a manager with no watches = %#v, want a non-nil empty slice", rows)
	}
}

// TestLiveWatchSummariesProjectionMatchesPureFormatter pins job_list's
// model-facing projection the same way: liveWatchSummaries must equal
// watch.Summaries over the configs the locked walk selected, in (source, id)
// order, so moving the formatting out of the lock changed nothing observable.
func TestLiveWatchSummariesProjectionMatchesPureFormatter(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	}); err != nil {
		t.Fatalf("install timer watch: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	want := watch.Summaries(jm.visibleWatchConfigSnapshots(jm.sessionID))
	got := jm.liveWatchSummaries()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("liveWatchSummaries = %+v, want the pure formatter's %+v", got, want)
	}
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("row %d is out of (source, id) order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, got)
		}
	}
}

// TestAppendWatchStatusesByRowKeepsRowKeysAndFormatterOutput pins the hub thread
// list's per-manager fan-out after its formatting moved outside jm.mu: every live
// config is still projected onto its receiver's row when it has one and onto the
// manager's own session's row when it does not, and each row carries what the
// projection always carried.
func TestAppendWatchStatusesByRowKeepsRowKeysAndFormatterOutput(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	receiver := newDescendantWatchSession(t)
	registerDescendantSession(t, root, receiver)
	jm := root.jobManager
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_own"}, &watchConfig{
		watchID: "watch-own", sourcePublic: "self", target: "job_own",
		createdAt: agenttest.ClockStart(),
	})
	jm.watches.Put(watchKey{Target: "job_receiver", ReceiverSessionID: receiver.ID()}, &watchConfig{
		watchID: "watch-receiver", sourcePublic: "self", target: "job_receiver",
		receiverSessionID: receiver.ID(), createdAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()

	rows := root.LiveWatchRowsForSessions([]string{root.ID(), receiver.ID()})

	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want exactly the manager's own row and the receiver's", rows)
	}
	for row, wantID := range map[string]string{root.ID(): "watch-own", receiver.ID(): "watch-receiver"} {
		got := rows[row]
		if len(got) != 1 || got[0].ID != wantID {
			t.Fatalf("rows[%q] = %+v, want the single %s watch", row, got, wantID)
		}
		if got[0].Source != "self" || got[0].CreatedAt != agenttest.ClockStart().Format(time.RFC3339Nano) || !got[0].Active {
			t.Fatalf("rows[%q][0] = %+v, want the watch's projected row", row, got[0])
		}
	}
}

// TestWatchProjectionCollectsUnderTheLockAndFormatsWithoutIt pins the seam the
// fix turns on without timing anything. After the collector returns, jm.mu is
// free -- a non-blocking TryLock proves it, and formatting that ran under the
// lock could not leave it free -- and the configs it hands back are private
// copies, not the live configs whose delivery ring the delivery path rewrites in
// place under jm.mu. Formatting therefore runs outside the lock on state the
// delivery path cannot be mutating concurrently.
func TestWatchProjectionCollectsUnderTheLockAndFormatsWithoutIt(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_one"}, &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: agenttest.ClockStart(), accounting: fullWatchTimeline(),
	})
	jm.mu.Unlock()

	cfgs := jm.visibleWatchConfigSnapshots(jm.sessionID)
	if len(cfgs) != 1 {
		t.Fatalf("collector returned %d configs, want the one installed", len(cfgs))
	}
	if !jm.mu.TryLock() {
		t.Fatal("visibleWatchConfigSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	pending := jm.watchStatusSnapshots()
	if len(pending) != 1 || pending[0].row != jm.sessionID {
		t.Fatalf("watchStatusSnapshots = %+v, want the one live watch on the manager's row", pending)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchStatusSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	checkFrozenWatchTimeline(t, jm, &cfgs[0])
	times := pending[0].cfg.Accounting.DeliveryTimes()
	if pending[0].cfg.Accounting.Deliveries() != watchDeliveryTimeCap || len(times) != watchDeliveryTimeCap || times[0] != agenttest.ClockStart().Format(time.RFC3339Nano) {
		t.Fatalf("watchStatusSnapshots copy = deliveries %d, timeline %v, want the detached %d-entry cap",
			pending[0].cfg.Accounting.Deliveries(), times, watchDeliveryTimeCap)
	}

	rows := formatWatchStatuses(cfgs)
	if len(rows) != 1 || rows[0].ID != "watch-one" || rows[0].Deliveries != watchDeliveryTimeCap || len(rows[0].DeliveryTimes) != watchDeliveryTimeCap {
		t.Fatalf("formatWatchStatuses(collector's copies) = %+v, want the watch's row", rows)
	}
	row := watchStatusInfo(&pending[0].cfg)
	if row.ID != "watch-one" || row.Deliveries != watchDeliveryTimeCap || len(row.DeliveryTimes) != watchDeliveryTimeCap {
		t.Fatalf("watchStatusInfo(watchStatusSnapshots copy) = %+v, want the watch's row", row)
	}
}

// TestCovFormatQuietDuration covers formatQuietDuration.
func TestCovFormatQuietDuration(t *testing.T) {
	t.Parallel()
	if got := formatQuietDuration(10 * time.Minute); got != "10m" {
		t.Fatalf("10m = %q", got)
	}
	if got := formatQuietDuration(10*time.Minute + 29*time.Second); got != "10m" {
		t.Fatalf("floored = %q", got)
	}
	if got := formatQuietDuration(63 * time.Minute); got != "1h3m" {
		t.Fatalf("1h3m = %q", got)
	}
	if got := formatQuietDuration(time.Hour); got != "1h" {
		t.Fatalf("1h = %q", got)
	}
	if got := formatQuietDuration(3*time.Hour + 5*time.Minute); got != "3h5m" {
		t.Fatalf("3h5m = %q", got)
	}
	if got := formatQuietDuration(2 * time.Hour); got != "2h" {
		t.Fatalf("2h = %q", got)
	}
	if got := formatQuietDuration(50 * time.Millisecond); got != "50ms" {
		t.Fatalf("50ms = %q", got)
	}
}

// TestCovWatchSendKeyMatchesWatchKey covers watchSendKeyMatchesWatchKey.
func TestCovWatchSendKeyMatchesWatchKey(t *testing.T) {
	t.Parallel()
	pending := jobstore.WatchSendKey{
		VisibleSessionID:        "sess1",
		WatchTarget:             "job_1",
		ResolvedSendTo:          "caller",
		ResolvedWatchedIdentity: "watched",
	}
	key := watchKey{
		VisibleSessionID: "sess1",
		Target:           "job_1",
		SendTo:           "caller",
	}

	// Exact match.
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("exact match should be true")
	}

	// Mismatched session.
	key.VisibleSessionID = "sess2"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("session mismatch should be false")
	}
	key.VisibleSessionID = "sess1"

	// Mismatched target.
	key.Target = "job_2"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("target mismatch should be false")
	}
	key.Target = "job_1"

	// Empty SendTo → matches.
	key.SendTo = ""
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("empty SendTo should match")
	}

	// runtimeMessageAliasWatched → matches via ResolvedWatchedIdentity.
	pending.ResolvedSendTo = pending.ResolvedWatchedIdentity
	key.SendTo = watch.Watched
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("watched alias should match")
	}

	// Mismatched SendTo.
	key.SendTo = "other"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("send mismatch should be false")
	}
}

// TestCovWatchConfigReceiverMatchesWatchKey covers watchConfigReceiverMatchesWatchKey.
func TestCovWatchConfigReceiverMatchesWatchKey(t *testing.T) {
	t.Parallel()
	// Nil → false.
	if watchConfigReceiverMatchesWatchKey(nil, watchKey{}) {
		t.Fatal("nil should be false")
	}

	// Empty key receiver → matches.
	cfg := &watchConfig{}
	if !watchConfigReceiverMatchesWatchKey(cfg, watchKey{}) {
		t.Fatal("empty key receiver should match")
	}

	// Matching receiver.
	cfg = &watchConfig{receiverSessionID: "sess1", receiverDelegateID: "dlg_1"}
	key := watchKey{ReceiverSessionID: "sess1", ReceiverDelegateID: "dlg_1"}
	if !watchConfigReceiverMatchesWatchKey(cfg, key) {
		t.Fatal("matching receiver should be true")
	}

	// Mismatched receiver.
	key.ReceiverSessionID = "sess2"
	if watchConfigReceiverMatchesWatchKey(cfg, key) {
		t.Fatal("mismatched receiver should be false")
	}
}

// TestCovAvailableEventKindNames covers availableEventKindNames.
func TestCovAvailableEventKindNames(t *testing.T) {
	t.Parallel()
	names := availableEventKindNames()
	want := []string{"assistant.tool", "communicate", "job.notification"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("event names = %v, want literal vocabulary %v", names, want)
	}
	// Verify it returns a copy.
	names[0] = "modified"
	names2 := availableEventKindNames()
	if names2[0] == "modified" {
		t.Fatal("availableEventKindNames should return a copy")
	}
}

// TestCovLimitWatchText covers delivery.LimitWatchText.
func TestCovLimitWatchText(t *testing.T) {
	t.Parallel()
	// No limit → unchanged.
	if got := delivery.LimitWatchText("hello", 0); got != "hello" {
		t.Fatalf("no limit = %q", got)
	}

	// Within limit → unchanged.
	if got := delivery.LimitWatchText("hello", 10); got != "hello" {
		t.Fatalf("within limit = %q", got)
	}

	// Exceeds limit → truncated with indicator.
	long := strings.Repeat("x", 100)
	got := delivery.LimitWatchText(long, 20)
	if got != "xxxxxxxx\n[truncated]" || len([]rune(got)) != 20 {
		t.Fatalf("20-rune truncation = %q (%d runes), want exact retained prefix and indicator", got, len([]rune(got)))
	}

	// Limit smaller than indicator → hard truncation.
	got = delivery.LimitWatchText(long, 3)
	if got != "xxx" || len([]rune(got)) != 3 {
		t.Fatalf("hard truncation = %q (%d runes), want xxx", got, len([]rune(got)))
	}

	// Multibyte input retains whole runes before the same indicator.
	got = delivery.LimitWatchText("αβγδεζηθικλμνξοπρστυφχψω", 15)
	if got != "αβγ\n[truncated]" || len([]rune(got)) != 15 {
		t.Fatalf("multibyte truncation = %q (%d runes)", got, len([]rune(got)))
	}
}

// TestCovCurrentCausalProvenance covers currentCausalProvenance.
func TestCovCurrentCausalProvenance(t *testing.T) {
	t.Parallel()
	// Nil manager.
	var jm *jobManager
	if got := jm.currentCausalProvenance(); got != nil {
		t.Fatal("nil manager should return nil")
	}

	// Manager with nil provenance source.
	jm = &jobManager{}
	if got := jm.currentCausalProvenance(); got != nil {
		t.Fatal("nil provenance source should return nil")
	}

	source := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "gen_1"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
		ChainTruncated: true,
	}
	jm.currentProvenance = func() *provenance.Causal { return source }
	got := jm.currentCausalProvenance()
	if !reflect.DeepEqual(got, source) || got == source {
		t.Fatalf("provenance snapshot = %#v, want independent %#v", got, source)
	}
	got.WatchKeys[0].WatchID = "changed"
	got.Chain[0].DeliveryID = "changed"
	if source.WatchKeys[0].WatchID != "watch_1" || source.Chain[0].DeliveryID != "delivery_1" {
		t.Fatalf("mutating snapshot changed source: %#v", source)
	}
}
