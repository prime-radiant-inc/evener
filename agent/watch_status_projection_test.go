package agent

import (
	"fmt"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/supervision/watch"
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
		install func(t *testing.T, jm *jobmgr.Manager) (string, WatchStatusInfo)
	}{
		{
			name: "one-shot timer",
			install: func(t *testing.T, jm *jobmgr.Manager) (string, WatchStatusInfo) {
				res, err := jm.ConfigureWatch(watch.Request{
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
			install: func(t *testing.T, jm *jobmgr.Manager) (string, WatchStatusInfo) {
				res, err := jm.ConfigureWatch(watch.Request{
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
			install: func(t *testing.T, jm *jobmgr.Manager) (string, WatchStatusInfo) {
				rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
				res, err := jm.ConfigureWatch(watch.Request{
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
			install: func(t *testing.T, jm *jobmgr.Manager) (string, WatchStatusInfo) {
				res, err := jm.ConfigureWatch(watch.Request{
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

			got := formatWatchStatuses(jm.VisibleWatchConfigSnapshots(jm.SessionID()))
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
			if again := formatWatchStatuses(jm.VisibleWatchConfigSnapshots(jm.SessionID())); !reflect.DeepEqual(again, []WatchStatusInfo{want}) {
				t.Fatalf("caller mutation reached the next status projection: %+v", again)
			}
		})
	}
}

// TestSessionDetailedStatusProjectsWatches proves DetailedStatus.Watches is
// populated from the session's live watches for both a timer and an output
// watch, with the structured cadence the wire projection consumes.
func TestSessionDetailedStatusProjectsWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if _, err := s.jobManager.ConfigureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	}); err != nil {
		t.Fatalf("install timer watch: %v", err)
	}
	rec, err := createTestShell(s.jobManager, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := s.jobManager.ConfigureWatch(watch.Request{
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
		if _, err := s.jobManager.ConfigureWatch(watch.Request{
			Operation: "create", Source: "self", Target: watch.Caller,
			AfterSeconds: 600, Note: "wake me",
		}); err != nil {
			t.Fatalf("install timer watch %d: %v", i, err)
		}
	}
	// A job-sourced row too, so the assertion exercises both legs of the
	// (source, id) order rather than only the id leg.
	rec, err := createTestShell(s.jobManager, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := s.jobManager.ConfigureWatch(watch.Request{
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
	jm.SetTestHooks(jobmgr.TestHooks{Now: func() time.Time { return agenttest.ClockStart().Add(time.Duration(seq.Load()) * time.Second) }})

	watchID, _, feed := installOutputWatchForDeliveryTimes(t, jm)

	const watchDeliveryTimeCap = 32
	const dropped = 5
	total := watchDeliveryTimeCap + dropped
	for step := 1; step <= total; step++ {
		seq.Store(int64(step))
		feed()

		live, _ := jm.ObserveWatchByID(watchID)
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

	statuses := formatWatchStatuses(jm.VisibleWatchConfigSnapshots(jm.SessionID()))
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
// a delivery is stamped with jm.Now() at delivery time, not with the config's
// createdAt, and an empty ring projects as nil so the wire field stays omitted.
func TestWatchDeliveryTimesStampFromTheJobManagerClock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watchID, _, feed := installOutputWatchForDeliveryTimes(t, jm)

	installed, _ := jm.ObserveWatchByID(watchID)
	if installed == nil {
		t.Fatalf("watch %s is not installed", watchID)
	}
	before := installed.Accounting.DeliveryTimes()
	createdAt := installed.CreatedAt
	if before != nil {
		t.Fatalf("a watch with no deliveries projects %#v, want nil", before)
	}

	deliveredAt := agenttest.ClockStart().Add(90 * time.Second)
	jm.SetTestHooks(jobmgr.TestHooks{Now: func() time.Time { return deliveredAt }})
	feed()

	statuses := formatWatchStatuses(jm.VisibleWatchConfigSnapshots(jm.SessionID()))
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
	var a watch.Accounting
	for range 2 {
		a.CountDelivery()
	}
	a.StampDelivery(firstFire)
	a.StampDelivery(secondFire)
	timerWatch := watch.Snapshot{
		ID: "watch_b", Source: "self", Target: watch.Caller,
		Timer: true, TimerSeconds: 300, ProgressIntervalMS: 300000,
		CreatedAt: created, Accounting: a,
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
		if _, err := jm.ConfigureWatch(watch.Request{
			Operation: "create", Source: "self", Target: watch.Caller,
			RepeatSeconds: 300,
		}); err != nil {
			t.Fatalf("install timer watch %d: %v", i, err)
		}
	}
	// One output watch per job: a watch's key is (visible session, target, send,
	// receiver), so a second watch on the same job replaces the first.
	for i := range 2 {
		rec, err := createTestShell(jm, createShellOpts{Command: "x"})
		if err != nil {
			t.Fatalf("create shell %d: %v", i, err)
		}
		if _, err := jm.ConfigureWatch(watch.Request{
			Operation: "create", Target: rec.JobID, OutputMatch: "ready",
		}); err != nil {
			t.Fatalf("install output watch %d: %v", i, err)
		}
	}

	cfgs := jm.VisibleWatchConfigSnapshots(jm.SessionID())
	if len(cfgs) != 5 {
		t.Fatalf("visibleWatchConfigSnapshots = %d configs, want the 5 installed", len(cfgs))
	}
	// Reverse the walk's order so the formatter, not the collector, owns the
	// order the two must agree on.
	for i, j := 0, len(cfgs)-1; i < j; i, j = i+1, j-1 {
		cfgs[i], cfgs[j] = cfgs[j], cfgs[i]
	}
	want := formatWatchStatuses(cfgs)

	got := formatWatchStatuses(jm.VisibleWatchConfigSnapshots(jm.SessionID()))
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
	if again := formatWatchStatuses(jm.VisibleWatchConfigSnapshots(jm.SessionID())); !reflect.DeepEqual(again, got) {
		t.Fatalf("live watch statuses are not stable across calls:\n%+v\n%+v", got, again)
	}

	// A manager with no watches keeps the non-nil empty answer the projection's
	// callers rely on to tell "no watches now" from "cannot answer for this
	// session".
	empty := newTestJM(t)
	if rows := formatWatchStatuses(empty.VisibleWatchConfigSnapshots(empty.SessionID())); rows == nil || len(rows) != 0 {
		t.Fatalf("live watch statuses for a manager with no watches = %#v, want a non-nil empty slice", rows)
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
	jm.TestSeedWatch("watch-own", "", "self", "job_own", "", agenttest.ClockStart())
	jm.TestSeedWatch("watch-receiver", "", "self", "job_receiver", receiver.ID(), agenttest.ClockStart())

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
	res, err := session.jobManager.ConfigureWatch(watch.Request{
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
		for slot := range benchWatchesPerManager {
			target := fmt.Sprintf("job_page_%02d_%02d", index, slot)
			child.jobManager.TestSeedWatch(target, child.ID(), "self", target, "", agenttest.ClockStart())
		}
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

// installOutputWatchForDeliveryTimes installs a real output-match watch through
// the same configureWatch path job_watch uses and returns its id, target, and a
// feeder that drives exactly one real delivery per call. The watch carries no
// send, so each match counts a model-facing delivery through the notification
// rail and never settles a frame.
func installOutputWatchForDeliveryTimes(t *testing.T, jm *jobmgr.Manager) (string, string, func()) {
	t.Helper()
	rec, err := createTestShell(jm, createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	res, err := jm.ConfigureWatch(watch.Request{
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
		jm.FeedJobOutputWithProvenance(rec.JobID, chunk, offset, nil)
	}
	return res.WatchID, rec.JobID, feed
}
