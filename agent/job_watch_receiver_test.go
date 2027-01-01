package agent

import (
	"os"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

func seedLiveWatchRowsLocked(jm *jobManager, configs ...*watchConfig) {
	for _, cfg := range configs {
		key := watchKey{Target: cfg.target, ReceiverSessionID: cfg.receiverSessionID, ReceiverDelegateID: cfg.receiverDelegateID}
		jm.watches.Put(key, cfg)
	}
}

func checkLiveWatchPairFirst(t *testing.T, got watch.ListResult, wantCount int) {
	t.Helper()
	if got.Count != wantCount || len(got.Watches) != wantCount {
		t.Fatalf("watch count = %d, want %d (%+v)", got.Count, wantCount, got.Watches)
	}
	a, b := got.Watches[0], got.Watches[1]
	if a.WatchID != "wa" || b.WatchID != "wb" || !a.Watching || !b.Watching {
		t.Fatalf("want live watches wa then wb, got %+v", got.Watches)
	}
}

// watchListToolResultForReceiverShapes enumerates only the live, terminal-flush, and
// historical watches that belong to the given receiver, skipping non-matching
// ones, and orders the live set by source then watch id.
func TestS1Cov_watchListToolResultForReceiverShapes(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	const rsID, rdID = "RS", "RD"

	// Empty receiver session id yields an empty result before any scan.
	if got := jm.watchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 || len(got.RecentWatches) != 0 {
		t.Fatalf("empty receiver → %+v, want empty", got)
	}

	jm.mu.Lock()
	seedLiveWatchRowsLocked(jm,
		&watchConfig{watchID: "wa", sourcePublic: "aaa", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID},
		&watchConfig{watchID: "wb", sourcePublic: "bbb", target: "job_b", receiverSessionID: rsID, receiverDelegateID: rdID},
		&watchConfig{watchID: "wo", sourcePublic: "ccc", target: "job_c", receiverSessionID: "OTHER", receiverDelegateID: rdID},
	)

	// terminalFlush: a matching detached config (distinct watchID) is appended;
	// a non-matching one and one whose watchID is already active are skipped.
	flushMatch := &watchConfig{watchID: "wf", sourcePublic: "zzz", target: "job_f", receiverSessionID: rsID, receiverDelegateID: rdID}
	flushDup := &watchConfig{watchID: "wa", sourcePublic: "aaa", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID}
	flushOther := &watchConfig{watchID: "wx", sourcePublic: "yyy", target: "job_x", receiverSessionID: "OTHER", receiverDelegateID: rdID}
	jm.watches.MarkDetached(flushMatch)
	jm.watches.MarkDetached(flushDup)
	jm.watches.MarkDetached(flushOther)

	// watchHistory: one matching, one not.
	jm.watchHistory = []watchHistoryEntry{
		{id: "hm", source: "hist", target: "job_h", receiverSessionID: rsID, receiverDelegateID: rdID, endReason: "cleared", endedAt: time.Unix(2000, 0)},
		{id: "ho", source: "hist", target: "job_o", receiverSessionID: "OTHER", receiverDelegateID: rdID, endReason: "cleared", endedAt: time.Unix(2000, 0)},
	}
	jm.mu.Unlock()

	got := jm.watchListToolResultForReceiverShapes(rsID, rdID)
	checkLiveWatchPairFirst(t, got, 3)
	if got.Watches[0].Source != "aaa" || got.Watches[1].Source != "bbb" || got.Watches[2].Source != "zzz" {
		t.Fatalf("receiver watches not ordered by source: %+v", got.Watches)
	}
	if got.Watches[2].WatchID != "wf" || got.Watches[2].Watching {
		t.Fatalf("want both receiver watches followed by the detached watch: %+v", got.Watches)
	}
	if len(got.RecentWatches) != 1 || got.RecentWatches[0].WatchID != "hm" {
		t.Fatalf("receiver history = %+v, want only hm", got.RecentWatches)
	}
}

// watchListToolResult enumerates the session-visible live watches, then the
// detached (terminal-flush) configs whose watch id is not already active, then
// the visible history — ordered by source then watch id. A config whose
// receiverSessionID differs from the manager's own session is invisible and is
// skipped in every rail.
func TestW2Watch_watchListToolResultVisibleToSession(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	jm.mu.Lock()
	seedLiveWatchRowsLocked(jm,
		&watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a"},
		&watchConfig{watchID: "wb", sourcePublic: "same", target: "job_b"},
		&watchConfig{watchID: "wh", sourcePublic: "aaa", target: "job_h", receiverSessionID: "OTHER"},
	)

	// terminalFlush: a visible detached config with a fresh watch id is included;
	// one whose watch id is already active is skipped; one with an empty watch id
	// is skipped; one owned by another session is skipped by visibility.
	flushFresh := &watchConfig{watchID: "wf", sourcePublic: "zzz", target: "job_f"}
	flushDup := &watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a"}
	flushBlank := &watchConfig{watchID: "", sourcePublic: "blank", target: "job_x"}
	flushHidden := &watchConfig{watchID: "wy", sourcePublic: "yyy", target: "job_y", receiverSessionID: "OTHER"}
	jm.watches.MarkDetached(flushFresh)
	jm.watches.MarkDetached(flushDup)
	jm.watches.MarkDetached(flushBlank)
	jm.watches.MarkDetached(flushHidden)

	jm.watchHistory = []watchHistoryEntry{
		{id: "hv", source: "hist", target: "job_hv", endReason: "cleared", endedAt: time.Unix(2000, 0)},
		{id: "ho", source: "hist", target: "job_ho", receiverSessionID: "OTHER", endReason: "cleared", endedAt: time.Unix(2000, 0)},
	}
	jm.mu.Unlock()

	if got := jm.watchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 || len(got.RecentWatches) != 0 {
		t.Fatalf("empty receiver included session watches: %+v", got)
	}
	got := jm.watchListToolResult()
	checkLiveWatchPairFirst(t, got, 3)
	if got.Watches[2].Source != "zzz" || got.Watches[2].WatchID != "wf" || got.Watches[2].Watching {
		t.Fatalf("detached config not ordered last by source: %+v", got.Watches)
	}
	if len(got.RecentWatches) != 1 || got.RecentWatches[0].WatchID != "hv" {
		t.Fatalf("session history = %+v, want only hv", got.RecentWatches)
	}
}

// Two receiver watches that share a source must tie-break on watch id.
func TestW2Watch_watchListToolResultForReceiverShapesWatchIDTieBreak(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const rsID, rdID = "RS", "RD"

	jm.mu.Lock()
	seedLiveWatchRowsLocked(jm,
		&watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID},
		&watchConfig{watchID: "wb", sourcePublic: "same", target: "job_b", receiverSessionID: rsID, receiverDelegateID: rdID},
	)
	jm.mu.Unlock()

	got := jm.watchListToolResultForReceiverShapes(rsID, rdID)
	checkLiveWatchPairFirst(t, got, 2)
}

func TestLiveWatchSummariesForReceiver(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Empty args → nil.
	if got := jm.liveWatchSummariesForReceiver("", ""); got != nil {
		t.Fatalf("empty receiver args should return nil, got %+v", got)
	}
	if got := jm.liveWatchSummariesForReceiver("sess", ""); got != nil {
		t.Fatalf("empty delegate id should return nil, got %+v", got)
	}

	// Install a watch with a receiver session/delegate.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	res, err := jm.configureWatch(watch.Request{
		Target:             rec.JobID,
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}

	// Matching receiver returns one entry.
	entries := jm.liveWatchSummariesForReceiver("recv_session", "dlg_recv")
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1: %+v", len(entries), entries)
	}
	if entries[0].ID == "" || entries[0].ID != res.WatchID {
		t.Fatalf("receiver summary id = %q, want installed watch %q", entries[0].ID, res.WatchID)
	}

	// Non-matching receiver returns zero entries.
	entries = jm.liveWatchSummariesForReceiver("other_session", "dlg_other")
	if len(entries) != 0 {
		t.Fatalf("non-matching entries = %d, want 0: %+v", len(entries), entries)
	}
}

// The durable registry row names who RECEIVES a watch, not just who owns it. A
// receiver watch installs on the OWNER's manager, so owner and visible session
// are both the owner; without the receiver identity nothing in jobs.jsonl can
// tell a cross-session receiver watch from the owner's own watch, and an
// operator reading "no receiver session on this watch" learns nothing — it reads
// the same for a correctly installed parent-source watch and a broken one.
func TestWatchRegistryRowCarriesReceiverIdentity(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Target:             rec.JobID,
		OutputMatch:        "(FAIL|ok  |PASS)",
		ReceiverSessionID:  "S-observer",
		ReceiverDelegateID: "dlg_obs",
		ReceiverNotify:     func(delivery.JobNotification) {},
	}); err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	log, err := os.ReadFile(jm.dir + "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	for _, want := range []string{`"receiver_session_id":"S-observer"`, `"receiver_delegate_id":"dlg_obs"`} {
		if !strings.Contains(string(log), want) {
			t.Errorf("durable watch registry row missing %s; got:\n%s", want, log)
		}
	}
}

// The folded registry — what evener-doctor and the restore paths read — carries
// the receiver through, so nobody has to re-parse the config snapshot to answer
// "who is watching this".
func TestFoldedWatchRecordCarriesReceiverIdentity(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{
		Target:            rec.JobID,
		OutputMatch:       "(FAIL|ok  |PASS)",
		ReceiverSessionID: "S-observer",
		ReceiverNotify:    func(delivery.JobNotification) {},
	})
	if err != nil {
		t.Fatalf("install receiver watch: %v", err)
	}

	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	w := watches[res.WatchID]
	if w == nil {
		t.Fatalf("watch %q missing from the durable registry", res.WatchID)
	}
	if w.ReceiverSessionID != "S-observer" || w.ReceiverDelegateID != "" {
		t.Errorf("folded receiver = %q/%q, want S-observer and no delegate", w.ReceiverSessionID, w.ReceiverDelegateID)
	}
	if w.OwnerSessionID != jm.sessionID || w.VisibleSessionID != jm.sessionID {
		t.Errorf("folded owner/visible = %q/%q, want the owning manager on both — the reason the receiver field is needed", w.OwnerSessionID, w.VisibleSessionID)
	}
}

// An owner's own watch has no receiver, and its row must stay exactly as it was:
// both fields omitempty, so an existing jobs.jsonl folds unchanged.
func TestWatchRegistryRowOmitsReceiverForOwnerWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(FAIL|ok  |PASS)"})
	if err != nil {
		t.Fatalf("install watch: %v", err)
	}

	log, err := os.ReadFile(jm.dir + "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	if strings.Contains(string(log), "receiver_") {
		t.Errorf("owner watch row carries a receiver field; got:\n%s", log)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	w := watches[res.WatchID]
	if w == nil {
		t.Fatalf("watch %q missing from the durable registry", res.WatchID)
	}
	if w.ReceiverSessionID != "" || w.ReceiverDelegateID != "" {
		t.Errorf("owner watch receiver = %q/%q, want both empty", w.ReceiverSessionID, w.ReceiverDelegateID)
	}
}
