package agent

import (
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// The manager owns one live watch, one detached watch and one history row.
// The receiver's watch must stay out of the manager's own projection.
func seedWatchProjectionState(jm *jobManager) {
	live := &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: frozenTestTime, accounting: fullWatchTimeline(),
	}
	detached := &watchConfig{
		watchID: "watch-two", sourcePublic: "self", target: "job_two",
		createdAt: frozenTestTime, accounting: watchAccounting(1, frozenTestTime),
	}
	jm.mu.Lock()
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.watches[watchKey{Target: "job_one"}] = live
	jm.watches[watchKey{Target: "job_recv", ReceiverSessionID: "RS", ReceiverDelegateID: "RD"}] = &watchConfig{
		watchID: "watch-recv", sourcePublic: "self", target: "job_recv",
		receiverSessionID: "RS", receiverDelegateID: "RD", createdAt: frozenTestTime,
	}
	jm.terminalFlush[detached] = true
	// A live watch takes precedence over a detached copy with the same ID.
	jm.terminalFlush[&watchConfig{watchID: live.watchID}] = true
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-old", source: "self", target: "job_old",
		condition: "after_seconds: 600", deliveries: 2,
		endReason: "fired", endedAt: frozenTestTime,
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
		receiverSessionID: "somebody_else", endReason: "cleared", endedAt: frozenTestTime,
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
	jm.mu.Lock()
	jm.watches[watchKey{Target: "job_spent"}] = &watchConfig{
		watchID: "watch-spent", oneShot: true, accounting: watchAccounting(0, frozenTestTime),
		createdAt: frozenTestTime,
	}
	jm.watchHistory = append(jm.watchHistory,
		watchHistoryEntry{id: "watch-one", deliveries: 4, endReason: "first"},
		watchHistoryEntry{id: "watch-one", deliveries: 5, endReason: "last"},
	)
	jm.mu.Unlock()
	assertUnlocked := func(method string) {
		t.Helper()
		if !jm.mu.TryLock() {
			t.Fatalf("%s returned with jm.mu held", method)
		}
		jm.mu.Unlock()
	}

	live, history := jm.observeWatchByID("watch-one")
	assertUnlocked("observeWatchByID")
	if live == nil || live.ID != "watch-one" || len(history) != 2 ||
		history[0].Deliveries != 4 || history[0].EndReason != "first" ||
		history[1].Deliveries != 5 || history[1].EndReason != "last" {
		t.Fatalf("observeWatchByID = %+v, %+v, want the detached live watch and ring-ordered history", live, history)
	}
	checkFrozenWatchTimeline(t, jm, live)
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
		{id: "watch-spent", proven: true, completed: true},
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
	jm.running["job_pending"] = &runningJob{rec: nonDurable}
	jm.running["job_live"] = &runningJob{rec: durable, output: out, durableStarted: true}
	jm.mu.Unlock()

	running, ok := jm.observeRunningJob("job_live")
	assertUnlocked("observeRunningJob")
	if !ok || running.record == nil || running.record.Command != "live" || !running.liveOutput || running.outputBytes != 5 {
		t.Fatalf("observeRunningJob(job_live) = %+v, %t, want live record and 5 output bytes", running, ok)
	}
	durable.Command = "mutated"
	if running.record.Command != "live" {
		t.Fatal("observeRunningJob returned the live record instead of a detached copy")
	}
	if _, ok := jm.observeRunningJob("job_pending"); ok {
		t.Fatal("observeRunningJob observed a run before its durable start")
	}
	assertUnlocked("observeRunningJob(job_pending)")
	if _, ok := jm.observeRunningJob("missing"); ok {
		t.Fatal("observeRunningJob observed a missing job")
	}
	assertUnlocked("observeRunningJob(missing)")
}
