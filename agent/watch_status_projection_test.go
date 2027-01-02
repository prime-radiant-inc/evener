package agent

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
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

// The thread LIST path holds every row ID before it samples any of them, so it
// resolves the page in one call: one walk of the live tree answers the root, a
// descendant that has rows, and a descendant that has none. An ID this session
// cannot answer for is absent, which is the single-ID resolvers' nil; a known
// descendant with no watches is present with a non-nil empty slice, which is how
// its row sheds a cleared watch. No IDs means no answer map at all.
func TestLiveWatchRowsForSessionsAnswersThePageInOneWalk(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	grandchild := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)
	registerDescendantSession(t, child, grandchild)

	rootWatch := installSessionWatch(t, root, "")
	grandchildWatch := installSessionWatch(t, grandchild, "")

	page := root.LiveWatchRowsForSessions([]string{root.ID(), child.ID(), grandchild.ID(), "nobody", ""})
	if len(page) != 3 {
		t.Fatalf("page answers = %+v, want exactly the root and its two live descendants", page)
	}
	if rows := page[root.ID()]; len(rows) != 1 || rows[0].ID != rootWatch {
		t.Fatalf("root answer = %+v, want its own watch", rows)
	}
	childRows, present := page[child.ID()]
	if !present || childRows == nil || len(childRows) != 0 {
		t.Fatalf("known descendant with no watches = %+v (present %v), want a present non-nil empty answer", childRows, present)
	}
	if rows := page[grandchild.ID()]; len(rows) != 1 || rows[0].ID != grandchildWatch {
		t.Fatalf("nested descendant answer = %+v, want its own watch", rows)
	}
	if _, present := page["nobody"]; present {
		t.Fatalf("unknown ID was answered: %+v", page)
	}
	if _, present := page[""]; present {
		t.Fatalf("empty ID was answered: %+v", page)
	}
	if got := root.LiveWatchRowsForSessions(nil); got != nil {
		t.Fatalf("no IDs = %+v, want nil", got)
	}
}

// A subagent session's own live watches appear on no row today: the daemon
// projects only the root session's status, so the child's row carries none.
// LiveWatchesForDescendant resolves a descendant session by ID and returns
// exactly the rows that child's own projection would show, so the appwire thread
// row can carry them. This is the parent/sibling isolation the hubcore watch
// test pins: a root-receiver watch held by the child stays on the root's row,
// and a child's own keyless watch never leaks onto the root's.
func TestLiveWatchesForDescendantReturnsChildsOwnWatch(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	childWatch := installSessionWatch(t, child, "")

	got := root.LiveWatchesForDescendant(child.ID())
	if len(got) != 1 || got[0].ID != childWatch {
		t.Fatalf("descendant watches = %+v, want the child's own watch", got)
	}
	// The child's watch belongs to the child: the root's row must not claim it.
	if rows := root.liveWatchStatuses(); len(rows) != 0 {
		t.Fatalf("root projection = %+v, want no keyless descendant watch", rows)
	}
	// The root is not a descendant of itself; the seam must not answer for it.
	if rows := root.LiveWatchesForDescendant(root.ID()); rows != nil {
		t.Fatalf("root lookup through the descendant accessor = %+v, want nil", rows)
	}
}

// A nested descendant is reached by recursing through its own parent. The lookup
// snapshots the live child set once and reuses it for both the direct-match and
// recursion loops; this pins the recursion still finds a grandchild's watch.
func TestLiveWatchesForDescendantFindsNestedDescendant(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	grandchild := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)
	registerDescendantSession(t, child, grandchild)

	grandchildWatch := installSessionWatch(t, grandchild, "")

	got := root.LiveWatchesForDescendant(grandchild.ID())
	if len(got) != 1 || got[0].ID != grandchildWatch {
		t.Fatalf("nested descendant watches = %+v, want the grandchild's own watch", got)
	}
}

// A receiver watch for a descendant's work lives in that descendant's manager
// with the root recorded as the receiver. It belongs on the root's row, so the
// descendant accessor must not surface it on the child's row.
func TestLiveWatchesForDescendantExcludesRootReceiverWatch(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	receiverWatch := installDescendantReceiverWatch(t, root, child)

	if rows := root.LiveWatchesForDescendant(child.ID()); len(rows) != 0 {
		t.Fatalf("descendant watches = %+v, want none (the receiver is the root)", rows)
	}
	// The root's own row is resolved from the descendant managers too, and there
	// the receiver watch belongs.
	rows := root.LiveWatchRowsForSessions([]string{root.ID()})[root.ID()]
	if len(rows) != 1 || rows[0].ID != receiverWatch {
		t.Fatalf("root projection = %+v, want the root-receiver watch held by the child", rows)
	}
}

// LiveWatchesForSession is the list path's seam. Unlike the narrower
// LiveWatchesForDescendant it answers for the root's own row as well as a
// descendant's, so a watch armed or cleared on the root since the last
// diagnostics refresh shows up on the next list read. An unknown ID yields nil
// (leave the cached projection alone); the known root with no watches yields a
// non-nil empty answer (the root really has none now).
func TestLiveWatchesForSessionAnswersForRootAndDescendant(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	rootWatch := installSessionWatch(t, root, "")
	childWatch := installSessionWatch(t, child, "")

	rootRows := root.LiveWatchesForSession(root.ID())
	if len(rootRows) != 1 || rootRows[0].ID != rootWatch {
		t.Fatalf("root live watches = %+v, want the root's own watch", rootRows)
	}
	childRows := root.LiveWatchesForSession(child.ID())
	if len(childRows) != 1 || childRows[0].ID != childWatch {
		t.Fatalf("descendant live watches = %+v, want the child's own watch", childRows)
	}
	if rows := root.LiveWatchesForSession("nobody"); rows != nil {
		t.Fatalf("unknown session = %+v, want nil", rows)
	}
	if rows := root.LiveWatchesForSession(""); rows != nil {
		t.Fatalf("empty session = %+v, want nil", rows)
	}
}

// The root with no watches answers with a non-nil empty slice, not nil: the list
// path must be able to tell "the root has no watches now" from "this ID is
// unknown", or a watch cleared since the last refresh could never leave the row.
func TestLiveWatchesForSessionEmptyRootIsNotEmptyAnswer(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	rows := root.LiveWatchesForSession(root.ID())
	if rows == nil || len(rows) != 0 {
		t.Fatalf("empty root live watches = %+v, want a non-nil empty answer", rows)
	}
}

// A KNOWN descendant with no watches must answer with a non-nil empty slice, not
// nil. The list path merges only a non-nil sample, so nil can only mean "this ID
// is not a descendant I can see"; a descendant that just lost its last watch
// would otherwise keep showing stale rows forever. The root, an empty ID, and an
// unknown ID stay nil, and a nested known descendant with no watches is
// non-nil empty too, so the recursion still distinguishes "found, empty" from
// "not found".
func TestLiveWatchesForDescendantKnownEmptyIsNotEmptyAnswer(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	grandchild := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)
	registerDescendantSession(t, child, grandchild)

	childRows := root.LiveWatchesForDescendant(child.ID())
	if childRows == nil || len(childRows) != 0 {
		t.Fatalf("known descendant with no watches = %+v, want a non-nil empty answer", childRows)
	}
	nestedRows := root.LiveWatchesForDescendant(grandchild.ID())
	if nestedRows == nil || len(nestedRows) != 0 {
		t.Fatalf("known nested descendant with no watches = %+v, want a non-nil empty answer", nestedRows)
	}
	if rows := root.LiveWatchesForDescendant(root.ID()); rows != nil {
		t.Fatalf("root lookup through the descendant accessor = %+v, want nil", rows)
	}
	if rows := root.LiveWatchesForDescendant("nobody"); rows != nil {
		t.Fatalf("unknown descendant = %+v, want nil", rows)
	}
	if rows := root.LiveWatchesForDescendant(""); rows != nil {
		t.Fatalf("empty descendant ID = %+v, want nil", rows)
	}
}

// liveWatchStatuses answers for a KNOWN session with no watches with the same
// non-nil empty slice its public siblings use. nil there means "this session
// cannot be answered for", never "it has no watches now", so a caller following
// the documented contract cannot mis-handle the empty case.
func TestLiveWatchStatusesKnownEmptyIsNotEmptyAnswer(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	rows := root.liveWatchStatuses()
	if rows == nil || len(rows) != 0 {
		t.Fatalf("known empty session = %+v, want a non-nil empty answer", rows)
	}
}

// The sampled envelope facet carries only what THIS session's manager owns; the
// receiver rollup that reaches into a descendant's manager is sampled by the
// thread LIST path instead. The split is the sampling contract's: a method on
// the envelope surface runs on the event bridge, where taking another session's
// manager lock could block event consumption (see session_envelope_sampling.go),
// so the rollup has to leave the bridge -- and it does, because the LIST path
// answers the same question outside it.
func TestDetailedStatusWatchesStayOffTheDescendantManagers(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	rootWatch := installSessionWatch(t, root, "")
	installDescendantReceiverWatch(t, root, child)

	ds := root.DetailedStatus()
	if len(ds.Watches) != 1 || ds.Watches[0].ID != rootWatch {
		t.Fatalf("DetailedStatus.Watches = %+v, want only the root manager's own row", ds.Watches)
	}
	// The LIST path still carries the receiver row, from the same walk it always
	// used -- off the bridge.
	page := root.LiveWatchRowsForSessions([]string{root.ID()})
	rows := page[root.ID()]
	if len(rows) != 2 {
		t.Fatalf("list page rows = %+v, want the root's own row and the receiver row", rows)
	}
}

func newDescendantWatchSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
}

// installSessionWatch configures one real session-event watch on session's
// manager, keyed to receiverSessionID when set, and returns its watch ID.
func installSessionWatch(t *testing.T, session *Session, receiverSessionID string) string {
	t.Helper()
	res, err := session.jobManager.configureWatch(watch.Request{
		Operation:         "create",
		Source:            "self",
		Target:            watch.Caller,
		Events:            []string{"communicate"},
		ReceiverSessionID: receiverSessionID,
	})
	if err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	return res.WatchID
}

// installDescendantReceiverWatch starts a running job in child and registers
// the root's watch on it the way job_watch does, through the descendant owner
// path, which places a concrete-job watch in the child's manager with the root
// as receiver.
func installDescendantReceiverWatch(t *testing.T, root, child *Session) string {
	t.Helper()
	jobID := startWatchTargetShell(t, child, "watched child job")
	res, forwarded, err := root.configureDescendantReceiverWatch(watch.Request{
		Operation:   "create",
		Source:      jobID,
		Target:      jobID,
		OutputMatch: "READY",
	})
	if err != nil || !forwarded {
		t.Fatalf("register descendant receiver watch: forwarded=%v err=%v", forwarded, err)
	}
	return res.WatchID
}

// registerDescendantSession installs child as a live direct child of root in the
// manager the daemon reaches children through, removing it at cleanup.
func registerDescendantSession(t *testing.T, root, child *Session) {
	t.Helper()
	root.subagents.track(&subagent{id: child.ID(), sess: child, running: true})
	t.Cleanup(func() {
		root.subagents.removeSession(child.ID(), child)
	})
}

// The manager owns one live watch, one detached watch and one history row.
// The receiver's watch must stay out of the manager's own projection.
func seedWatchProjectionState(jm *jobManager) {
	live := &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: agenttest.ClockStart(), accounting: fullWatchTimeline(),
	}
	detached := &watchConfig{
		watchID: "watch-two", sourcePublic: "self", target: "job_two",
		createdAt: agenttest.ClockStart(), accounting: watchAccounting(1, agenttest.ClockStart()),
	}
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_one"}, live)
	jm.watches.Put(watchKey{Target: "job_recv", ReceiverSessionID: "RS", ReceiverDelegateID: "RD"}, &watchConfig{
		watchID: "watch-recv", sourcePublic: "self", target: "job_recv",
		receiverSessionID: "RS", receiverDelegateID: "RD", createdAt: agenttest.ClockStart(),
	})
	jm.watches.MarkDetached(detached)
	// A live watch takes precedence over a detached copy with the same ID.
	jm.watches.MarkDetached(&watchConfig{watchID: live.watchID})
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-old", source: "self", target: "self",
		condition: "after_seconds: 600", deliveries: 1,
		endReason: "fired", endedAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()
}

// Visibility runs under jm.mu. The caller gets the lock back and a timeline
// that remains intact after an at-cap delivery shifts the live ring.
func TestWatchInspectSnapshotsCollectUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	visible := watch.VisibleTo(jm.sessionID)
	pending, history := jm.watchInspectSnapshots(func(receiver watch.Receiver) bool {
		if jm.mu.TryLock() {
			jm.mu.Unlock()
			t.Fatal("visibility ran outside the manager lock")
		}
		return visible(receiver)
	})
	if len(pending) != 2 {
		t.Fatalf("watchInspectSnapshots returned %d configs, want the 1 live + 1 detached", len(pending))
	}
	if len(history) != 1 || history[0].ID != "watch-old" {
		t.Fatalf("watchInspectSnapshots returned history %+v, want the 1 visible entry", history)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchInspectSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	for i := range pending {
		if pending[i].ID == "watch-one" {
			checkFrozenWatchTimeline(t, jm, &pending[i])
			return
		}
	}
	t.Fatal("list omitted the live watch")
}

// TestWatchInspectSnapshotsPreserveRowsAndOrder pins that the collector plus the
// pure formatter reproduce exactly what watchListToolResult returns: the same
// rows in the same (source, id) order, over the same three sources. The
// receiver list returns only the rows keyed to its receiver.
func TestWatchInspectSnapshotsPreserveRowsAndOrder(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	sessionPending, sessionHistory := jm.watchInspectSnapshots(watch.VisibleTo(jm.sessionID))
	wantSession := watch.List(sessionPending, sessionHistory)
	if got := jm.watchListToolResult(); !reflect.DeepEqual(got, wantSession) {
		t.Fatalf("watchListToolResult = %+v, want the pure formatter's %+v", got, wantSession)
	}
	// The receiver row is invisible to the session listing but visible to the
	// receiver listing; the receiver list also carries no history entry.
	if wantSession.Count != 2 || len(wantSession.RecentWatches) != 1 {
		t.Fatalf("session list = %+v, want 2 watches (1 live + 1 detached) and 1 recent", wantSession)
	}

	got := jm.watchListToolResultForReceiverShapes("RS", "RD")
	if got.Count != 1 || len(got.Watches) != 1 || got.Watches[0].WatchID != "watch-recv" || len(got.RecentWatches) != 0 {
		t.Fatalf("receiver list = %+v, want just the receiver-matching live watch", got)
	}
}

// TestFindWatchInspectSnapshotCollectsUnderTheLock pins the inspect path's
// seam. The finder copies the matched config under jm.mu and returns with the
// lock free; the copy, not the live config, is what the caller formats.
func TestFindWatchInspectSnapshotCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory,
		watchHistoryEntry{id: "watch-two", endReason: "cleared"},
		watchHistoryEntry{id: "watch-old", deliveries: 3},
		watchHistoryEntry{id: "watch-old", receiverSessionID: "somebody_else", deliveries: 4},
	)
	jm.mu.Unlock()

	visible := watch.VisibleTo(jm.sessionID)
	match, ok := jm.findWatchInspectSnapshot("watch-one", visible)
	if !ok || match.History != nil || match.Detached {
		t.Fatalf("findWatchInspectSnapshot = %+v, %t, want the live watch-one config", match, ok)
	}
	if !jm.mu.TryLock() {
		t.Fatal("findWatchInspectSnapshot returned with jm.mu still held")
	}
	jm.mu.Unlock()

	got := match.Inspect()
	if !got.Watching || got.WatchID != "watch-one" || got.Deliveries != watchDeliveryTimeCap {
		t.Fatalf("formatted match = %+v, want the live watch-one row", got)
	}
	if want := jm.inspectWatchByID("watch-one"); !reflect.DeepEqual(got, want) {
		t.Fatalf("finder+format = %+v, want inspectWatchByID's %+v", got, want)
	}
	checkFrozenWatchTimeline(t, jm, &match.Snapshot)

	// The detached and history legs resolve through the same finder, and a
	// missing id reports no match.
	if detached, ok := jm.findWatchInspectSnapshot("watch-two", visible); !ok || !detached.Detached {
		t.Fatalf("detached finder = %+v, %t, want the terminalFlush watch", detached, ok)
	}
	if historical, ok := jm.findWatchInspectSnapshot("watch-old", visible); !ok || historical.History == nil || historical.Inspect().Deliveries != 3 {
		t.Fatalf("history finder = %+v, %t, want the newest visible ring entry", historical, ok)
	}
	if _, ok := jm.findWatchInspectSnapshot("nope", visible); ok {
		t.Fatal("finder reported a match for a missing id")
	}
}

// TestWatchConfigSnapshotsWhereCollectsUnderTheLock pins the receiver-summary
// collector: it selects by the supplied predicate, returns private copies, and
// leaves jm.mu free. liveWatchSummariesForReceiver now formats those copies with
// the same pure formatter liveWatchSummaries uses.
func TestWatchConfigSnapshotsWhereCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	cfgs := jm.watchConfigSnapshotsWhere(watch.NewReceiver("RS", "RD").Matches)
	if len(cfgs) != 1 || cfgs[0].ID != "watch-recv" {
		t.Fatalf("watchConfigSnapshotsWhere = %+v, want just the receiver-matching config", cfgs)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchConfigSnapshotsWhere returned with jm.mu still held")
	}
	jm.mu.Unlock()

	got := watch.Summaries(cfgs)
	want := jm.liveWatchSummariesForReceiver("RS", "RD")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("watch.Summaries(snapshots) = %+v, want liveWatchSummariesForReceiver's %+v", got, want)
	}
}

// TestVisibleWatchHistorySnapshotsCollectsUnderTheLock pins the history ring's
// collector: latest first, only the entries visible to the session, private
// values, and jm.mu free on return.
func TestVisibleWatchHistorySnapshotsCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-hidden", source: "self", target: "job_hidden",
		receiverSessionID: "somebody_else", endReason: "cleared", endedAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()

	got := jm.visibleWatchHistorySnapshots(jm.sessionID)
	if len(got) != 1 || got[0].ID != "watch-old" {
		t.Fatalf("visibleWatchHistorySnapshots = %+v, want only the session-visible entry", got)
	}
	if !jm.mu.TryLock() {
		t.Fatal("visibleWatchHistorySnapshots returned with jm.mu still held")
	}
	jm.mu.Unlock()

	want := watch.RecentSummaries(got)
	if live := jm.recentWatchSummaries(); !reflect.DeepEqual(live, want) {
		t.Fatalf("recentWatchSummaries = %+v, want the pure formatter's %+v", live, want)
	}
}

// TestActivityObservationsCollectUnderTheLock pins the manager-owned reads
// activity queries use for a row, a summary count, a released receiver set and
// one running job: each copies under jm.mu and returns with the lock free.
func TestActivityObservationsCollectUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	assertUnlocked := func(method string) {
		t.Helper()
		if !jm.mu.TryLock() {
			t.Fatalf("%s returned with jm.mu held", method)
		}
		jm.mu.Unlock()
	}

	live, history := jm.observeWatchByID("watch-one")
	assertUnlocked("observeWatchByID")
	if live == nil || live.ID != "watch-one" || history != nil {
		t.Fatalf("observeWatchByID(watch-one) = %+v, %+v, want only the live snapshot", live, history)
	}
	checkFrozenWatchTimeline(t, jm, live)
	live, history = jm.observeWatchByID("watch-old")
	assertUnlocked("observeWatchByID(watch-old)")
	if live != nil || history == nil || history.ID != "watch-old" || history.Deliveries != 1 ||
		history.EndReason != "fired" || !history.EndedAt.Equal(agenttest.ClockStart()) {
		t.Fatalf("observeWatchByID(watch-old) = %+v, %+v, want only the ended timer", live, history)
	}
	if missing, absent := jm.observeWatchByID("missing"); missing != nil || absent != nil {
		t.Fatalf("observeWatchByID(missing) = %+v, %+v, want no observation", missing, absent)
	}
	assertUnlocked("observeWatchByID(missing)")

	for _, tc := range []struct {
		id        string
		proven    bool
		completed bool
	}{
		{id: "watch-one", proven: true},
		{id: "watch-old", proven: true, completed: true},
		{id: "missing"},
	} {
		proven, completed := jm.observeWatchCount(tc.id)
		if proven != tc.proven || completed != tc.completed {
			t.Fatalf("observeWatchCount(%q) = %t, %t, want %t, %t", tc.id, proven, completed, tc.proven, tc.completed)
		}
		assertUnlocked("observeWatchCount")
	}

	receivers := jm.claimReleasedWatchReceivers()
	assertUnlocked("claimReleasedWatchReceivers")
	if len(receivers) != 2 {
		t.Fatalf("claimReleasedWatchReceivers = %v, want the manager and receiver sessions", receivers)
	}
	for _, receiver := range []string{jm.sessionID, "RS"} {
		if _, ok := receivers[receiver]; !ok {
			t.Fatalf("claimReleasedWatchReceivers = %v, missing %q", receivers, receiver)
		}
	}
	if again := jm.claimReleasedWatchReceivers(); !reflect.DeepEqual(again, receivers) {
		t.Fatalf("second claimReleasedWatchReceivers = %v, want %v", again, receivers)
	}
	assertUnlocked("claimReleasedWatchReceivers(second)")

	nonDurable := &jobstore.JobRecord{JobID: "job_pending", Status: jobstore.StatusRunning, Command: "pending"}
	durable := &jobstore.JobRecord{JobID: "job_live", Status: jobstore.StatusRunning, Command: "live"}
	out, err := jobstore.OpenOutputNoSync(filepath.Join(t.TempDir(), "job_live.log"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := out.Append([]byte("held\n")); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: nonDurable})
	jm.runs.Put(&job.Run{Rec: durable, Output: out, DurableStarted: true})
	jm.mu.Unlock()

	row, ok := jm.observeRunningJob("job_live", "local:holder")
	assertUnlocked("observeRunningJob")
	if !ok || row.Command != "live" || row.OwnerRef != "local:holder" || !row.HasOutput || row.OutputBytes != 5 {
		t.Fatalf("observeRunningJob(job_live) = %+v, %t, want holder's live row and 5 output bytes", row, ok)
	}
	durable.Command = "mutated"
	if row.Command != "live" {
		t.Fatal("the activity row changed with the live record")
	}
	if _, ok := jm.observeRunningJob("job_pending", "local:holder"); ok {
		t.Fatal("observeRunningJob observed a run before its durable start")
	}
	assertUnlocked("observeRunningJob(job_pending)")
	if _, ok := jm.observeRunningJob("missing", "local:holder"); ok {
		t.Fatal("observeRunningJob observed a missing job")
	}
	assertUnlocked("observeRunningJob(missing)")
}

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
	run, _, _ := jm.recordForRead(rec.JobID)
	h.output = run.Output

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
	live := h.jm.watches.Get(h.key)
	return live == h.cfg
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
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = provenance.Clone(nil)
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
	jm.watches.Put(key, cfg)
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
		cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: res.WatchID})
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
		if managerWatchActive(jm, res.WatchID) {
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
	jm.watches.Put(key, cfg)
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
	jm.watches.Put(key, cfg)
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
	if !managerWatchActive(jm, cfg.watchID) {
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
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live send watch, want true")
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("send-path tick pending = %+v, want one recorded delivery", pending)
	}
}

// A thread LIST page resolves every row's watches in one call, so that call has
// to stay linear in the page: one pass over the page's managers, not one pass
// per row. This measures it over a page of subagent rows, which is the shape a
// delegate- or subagent-heavy session actually presents.
func BenchmarkLiveWatchRowsForSessions(b *testing.B) {
	root := benchWatchTreeSession(b)
	ids := make([]string, 0, benchPageSessions+1)
	ids = append(ids, root.ID())
	for index := range benchPageSessions {
		child := benchWatchTreeSession(b)
		root.subagents.mu.Lock()
		root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
		root.subagents.mu.Unlock()
		child.jobManager.mu.Lock()
		for slot := range benchWatchesPerManager {
			target := fmt.Sprintf("job_page_%02d_%02d", index, slot)
			child.jobManager.watches.Put(watchKey{VisibleSessionID: child.ID(), Target: target}, &watchConfig{
				watchID: target, sourcePublic: "self", target: target, createdAt: agenttest.ClockStart(),
			})
		}
		child.jobManager.mu.Unlock()
		ids = append(ids, child.ID())
	}

	b.ReportAllocs()
	for b.Loop() {
		if rows := root.LiveWatchRowsForSessions(ids); len(rows) != len(ids) {
			b.Fatalf("page rows = %d, want %d", len(rows), len(ids))
		}
	}
}

const (
	benchPageSessions      = 48
	benchWatchesPerManager = 4
)

func benchWatchTreeSession(b *testing.B) *Session {
	b.Helper()
	dir := b.TempDir()
	sess, err := NewSession(benchClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         dir,
		testOnly:         testConfig{forceRealIO: true},
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(sess.Close)
	return sess
}
