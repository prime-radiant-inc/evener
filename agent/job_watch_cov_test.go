package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// TestTerminalCatchupWithSendCoversSendPath covers the send branch of
// runTerminalCatchup: a terminal output_match-only
// watch with a Send field carries the match through the durable watch-send rail
// as a one-shot detached delivery rather than just enqueuing a notification.
func TestTerminalCatchupWithSendCoversSendPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")

	res, err := jm.configureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Note:        "observe",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up with send: %v", err)
	}
	if res.Watching {
		t.Fatalf("terminal catch-up must not install a live watch: %+v", res)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	// The send path records a pending watch-send delivery in the durable store.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("send catch-up must record one pending send, got %d: %+v", len(pending), pending)
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state == nil {
		t.Fatal("nil pending state")
	}
	if state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("pending send target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if !strings.Contains(state.Frame, "observe") {
		t.Fatalf("pending frame = %q, want configured note", state.Frame)
	}
	if !strings.Contains(state.TriggerReason, "output_match: server ready") {
		t.Fatalf("trigger reason = %q, want last matching line", state.TriggerReason)
	}
}

// TestClearReceiverWatchByIDTerminalFlushLookup covers the terminalFlush
// lookup branch in clearReceiverWatchByID which
// finds a watch config in the terminalFlush set when it's not in jm.watches.
func TestClearReceiverWatchByIDTerminalFlushLookup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Create a watch config that lives only in terminalFlush (not jm.watches).
	cfg, err := newWatchConfig(watch.Request{
		Target:             "job_term",
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
		Send:               &watch.Send{To: watch.Caller},
	}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}

	jm.mu.Lock()
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.terminalFlush[cfg] = true
	jm.mu.Unlock()

	// Clearing with matching receiver should find it in terminalFlush and
	// return a non-watching result.
	res, err := jm.clearReceiverWatchByID(cfg.watchID, "recv_session", "dlg_recv")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID: %v", err)
	}
	if res.Watching {
		t.Fatalf("result should not be watching: %+v", res)
	}

	// Non-matching receiver should not find it.
	res2, err := jm.clearReceiverWatchByID(cfg.watchID, "other", "other")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID non-match: %v", err)
	}
	if res2.Watching {
		t.Fatalf("non-matching result should not be watching: %+v", res2)
	}
}
