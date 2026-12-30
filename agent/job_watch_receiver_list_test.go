package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// watchListToolResultForReceiverShapes enumerates only the live, terminal-flush, and
// historical watches that belong to the given receiver, skipping non-matching
// ones, and orders the live set by source then watch id.
func TestS1Cov_watchListToolResultForReceiverShapes(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	const rsID, rdID = "RS", "RD"

	// Empty receiver session id yields an empty result before any scan.
	if got := jm.watchListToolResultForReceiverShapes("", ""); got.Count != 0 || len(got.Watches) != 0 {
		t.Fatalf("empty receiver → %+v, want empty", got)
	}

	matchA := &watchConfig{watchID: "wa", sourcePublic: "aaa", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID}
	matchB := &watchConfig{watchID: "wb", sourcePublic: "bbb", target: "job_b", receiverSessionID: rsID, receiverDelegateID: rdID}
	other := &watchConfig{watchID: "wo", sourcePublic: "ccc", target: "job_c", receiverSessionID: "OTHER", receiverDelegateID: rdID}

	jm.mu.Lock()
	jm.watches[watchKey{Target: "job_a", ReceiverSessionID: rsID, ReceiverDelegateID: rdID}] = matchA
	jm.watches[watchKey{Target: "job_b", ReceiverSessionID: rsID, ReceiverDelegateID: rdID}] = matchB
	jm.watches[watchKey{Target: "job_c", ReceiverSessionID: "OTHER", ReceiverDelegateID: rdID}] = other

	// terminalFlush: a matching detached config (distinct watchID) is appended;
	// a non-matching one and one whose watchID is already active are skipped.
	flushMatch := &watchConfig{watchID: "wf", sourcePublic: "zzz", target: "job_f", receiverSessionID: rsID, receiverDelegateID: rdID}
	flushDup := &watchConfig{watchID: "wa", sourcePublic: "aaa", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID}
	flushOther := &watchConfig{watchID: "wx", sourcePublic: "yyy", target: "job_x", receiverSessionID: "OTHER", receiverDelegateID: rdID}
	jm.terminalFlush = map[*watchConfig]bool{flushMatch: true, flushDup: true, flushOther: true}

	// watchHistory: one matching, one not.
	jm.watchHistory = []watchHistoryEntry{
		{id: "hm", source: "hist", target: "job_h", receiverSessionID: rsID, receiverDelegateID: rdID, endReason: "cleared", endedAt: time.Unix(2000, 0)},
		{id: "ho", source: "hist", target: "job_o", receiverSessionID: "OTHER", receiverDelegateID: rdID, endReason: "cleared", endedAt: time.Unix(2000, 0)},
	}
	jm.mu.Unlock()

	got := jm.watchListToolResultForReceiverShapes(rsID, rdID)
	// matchA, matchB (live) + flushMatch (detached) = 3 watches, ordered by source.
	if got.Count != 3 {
		t.Fatalf("watch count = %d, want 3 (%+v)", got.Count, got.Watches)
	}
	if got.Watches[0].Source != "aaa" || got.Watches[len(got.Watches)-1].Source != "zzz" {
		t.Fatalf("watches not ordered by source: %+v", got.Watches)
	}
	if len(got.RecentWatches) != 1 {
		t.Fatalf("recent watches = %d, want 1 matching (%+v)", len(got.RecentWatches), got.RecentWatches)
	}
}

// watchListToolResult enumerates the session-visible live watches, then the
// detached (terminal-flush) configs whose watch id is not already active, then
// the visible history — ordered by source then watch id. A config whose
// receiverSessionID differs from the manager's own session is invisible and is
// skipped in every rail.
func TestW2Watch_watchListToolResultVisibleToSession(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t) // sessionID "S1"

	// Two live watches share a source so the sort tie-breaks on watch id.
	liveA := &watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a"}
	liveB := &watchConfig{watchID: "wb", sourcePublic: "same", target: "job_b"}
	// A watch owned by another receiver session is invisible.
	hidden := &watchConfig{watchID: "wh", sourcePublic: "aaa", target: "job_h", receiverSessionID: "OTHER"}

	jm.mu.Lock()
	jm.watches[watchKey{Target: "job_a"}] = liveA
	jm.watches[watchKey{Target: "job_b"}] = liveB
	jm.watches[watchKey{Target: "job_h", ReceiverSessionID: "OTHER"}] = hidden

	// terminalFlush: a visible detached config with a fresh watch id is included;
	// one whose watch id is already active is skipped; one with an empty watch id
	// is skipped; one owned by another session is skipped by visibility.
	flushFresh := &watchConfig{watchID: "wf", sourcePublic: "zzz", target: "job_f"}
	flushDup := &watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a"}
	flushBlank := &watchConfig{watchID: "", sourcePublic: "blank", target: "job_x"}
	flushHidden := &watchConfig{watchID: "wy", sourcePublic: "yyy", target: "job_y", receiverSessionID: "OTHER"}
	jm.terminalFlush = map[*watchConfig]bool{flushFresh: true, flushDup: true, flushBlank: true, flushHidden: true}

	jm.watchHistory = []watchHistoryEntry{
		{id: "hv", source: "hist", target: "job_hv", endReason: "cleared", endedAt: time.Unix(2000, 0)},
		{id: "ho", source: "hist", target: "job_ho", receiverSessionID: "OTHER", endReason: "cleared", endedAt: time.Unix(2000, 0)},
	}
	jm.mu.Unlock()

	got := jm.watchListToolResult()

	// Two visible live watches plus one detached fresh flush make three.
	if got.Count != 3 {
		t.Fatalf("watch count = %d, want 3 (%+v)", got.Count, got.Watches)
	}
	// Ordered by source; the two "same"-source watches tie-break on watch id.
	if got.Watches[0].WatchID != "wa" || got.Watches[1].WatchID != "wb" {
		t.Fatalf("same-source watches not ordered by watch id: %+v", got.Watches)
	}
	if got.Watches[len(got.Watches)-1].Source != "zzz" {
		t.Fatalf("detached config not ordered last by source: %+v", got.Watches)
	}
	if len(got.RecentWatches) != 1 {
		t.Fatalf("recent watches = %d, want 1 visible (%+v)", len(got.RecentWatches), got.RecentWatches)
	}
}

// watchListToolResultForReceiverShapes orders its live set by source then watch id;
// two matching watches that share a source must tie-break on watch id (the
// remaining uncovered comparator arm).
func TestW2Watch_watchListToolResultForReceiverShapesWatchIDTieBreak(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const rsID, rdID = "RS", "RD"

	a := &watchConfig{watchID: "wa", sourcePublic: "same", target: "job_a", receiverSessionID: rsID, receiverDelegateID: rdID}
	b := &watchConfig{watchID: "wb", sourcePublic: "same", target: "job_b", receiverSessionID: rsID, receiverDelegateID: rdID}
	jm.mu.Lock()
	jm.watches[watchKey{Target: "job_a", ReceiverSessionID: rsID, ReceiverDelegateID: rdID}] = a
	jm.watches[watchKey{Target: "job_b", ReceiverSessionID: rsID, ReceiverDelegateID: rdID}] = b
	jm.mu.Unlock()

	got := jm.watchListToolResultForReceiverShapes(rsID, rdID)
	if got.Count != 2 {
		t.Fatalf("watch count = %d, want 2 (%+v)", got.Count, got.Watches)
	}
	if got.Watches[0].WatchID != "wa" || got.Watches[1].WatchID != "wb" {
		t.Fatalf("same-source watches not ordered by watch id: %+v", got.Watches)
	}
}

// TestLiveWatchSummariesForReceiver covers liveWatchSummariesForReceiver
// including the empty-arg guard and the
// receiver-matching loop.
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
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, err := jm.configureWatch(watch.Request{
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
	if entries[0].ID == "" {
		t.Fatal("entry ID is empty")
	}

	// Non-matching receiver returns zero entries.
	entries = jm.liveWatchSummariesForReceiver("other_session", "dlg_other")
	if len(entries) != 0 {
		t.Fatalf("non-matching entries = %d, want 0: %+v", len(entries), entries)
	}
}
