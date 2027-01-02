package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/worktree"
)

// ---------------------------------------------------------------------------
// isDelegateID
// ---------------------------------------------------------------------------

func TestIsDelegateID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		id   string
		want bool
	}{
		{"dlg_abc123", true},
		{"dlg_", true},
		{"dlg_034BxDnVFQ8wWCICfOqgk5", true},
		{"job_abc", false},
		{"abc123", false},
		{"", false},
		{"DLG_abc", false}, // case sensitive
		{" dlg_abc", false},
	}
	for _, tc := range tests {
		if got := isDelegateID(tc.id); got != tc.want {
			t.Errorf("isDelegateID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// disposeAlreadyDisposedGone
// ---------------------------------------------------------------------------

func TestDisposeAlreadyDisposedGone(t *testing.T) {
	t.Parallel()
	t.Run("not-exist error", func(t *testing.T) {
		result := disposeAlreadyDisposedGone("dlg_1", "/lane/path", os.ErrNotExist)
		if result.DelegateID != "dlg_1" {
			t.Fatalf("delegateID = %q", result.DelegateID)
		}
		if result.LanePath != "/lane/path" {
			t.Fatalf("lanePath = %q", result.LanePath)
		}
		if result.Branch != "dlg_1" {
			t.Fatalf("branch = %q", result.Branch)
		}
		if !result.AlreadyDisposed {
			t.Fatalf("expected alreadyDisposed=true")
		}
		if !strings.Contains(result.Message, "already gone") {
			t.Fatalf("message = %q", result.Message)
		}
	})
	t.Run("other error", func(t *testing.T) {
		result := disposeAlreadyDisposedGone("dlg_2", "/path", errors.New("permission denied"))
		if !result.AlreadyDisposed {
			t.Fatalf("expected alreadyDisposed=true")
		}
		if !strings.Contains(result.Message, "permission denied") {
			t.Fatalf("expected error message in: %q", result.Message)
		}
		if !strings.Contains(result.Message, "could not be read") {
			t.Fatalf("expected 'could not be read' in: %q", result.Message)
		}
	})
}

// ---------------------------------------------------------------------------
// stableWorktreeDisposalReason constant
// ---------------------------------------------------------------------------

func TestStableWorktreeDisposalReason(t *testing.T) {
	t.Parallel()
	if stableWorktreeDisposalReason != "isolation_disposed" {
		t.Fatalf("stableWorktreeDisposalReason = %q", stableWorktreeDisposalReason)
	}
}

// ---------------------------------------------------------------------------
// subtreeWatchesTargeting with nil jobManager and no subagents
// ---------------------------------------------------------------------------

func TestSubtreeWatchesTargetingNoJobManager(t *testing.T) {
	t.Parallel()
	s := &Session{
		subagents: &subagentManager{},
	}
	// jobManager is nil, subagents is initialized but empty
	if s.subtreeWatchesTargeting("dlg_test", "") {
		t.Fatalf("expected false with no jobManager or subagents")
	}
}

// ---------------------------------------------------------------------------
// jobManager.watchesTargeting with no watches
// ---------------------------------------------------------------------------

func TestWatchesTargetingEmpty(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	// Call watchesTargeting — it will lock jm.mu and iterate the empty watch registry
	if jm.watchesTargeting("dlg_test", "") {
		t.Fatalf("expected false with empty watches")
	}
}

// ---------------------------------------------------------------------------
// disposeAlreadyDisposedGone: verifies Branch is set to the delegate id
// ---------------------------------------------------------------------------

func TestDisposeAlreadyDisposedGoneBranch(t *testing.T) {
	t.Parallel()
	result := disposeAlreadyDisposedGone("dlg_branch_test", "/path", os.ErrNotExist)
	if result.Branch != "dlg_branch_test" {
		t.Fatalf("branch = %q, want 'dlg_branch_test'", result.Branch)
	}
}

// TestWorktreeDispose_CleansResidentPointerWhenCleanupKeepsLane covers the
// retry path after cleanup preserves late dirty residue: the first dispose
// tears the child down but keeps the lane, so it must clear the controller's
// exact runtime pointer or the retry sees an untracked resident runtime.
func TestWorktreeDispose_CleansResidentPointerWhenCleanupKeepsLane(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	_, childID := attachResidentUnlockChild(t, r, delegateID)
	r.s.worktree.Seams.DisposeBeforeRemove = func(path string) {
		_ = os.WriteFile(filepath.Join(path, "late-dirty.txt"), []byte("late\n"), 0o644)
	}

	if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("first dispose: %v", err)
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("first dispose should keep the late-dirty lane: %v", err)
	}
	if r.s.subagents.get(childID) != nil {
		t.Fatal("first dispose left the torn-down child in the subagent registry")
	}
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	untracked := live != nil && live.runtime != nil
	c.mu.Unlock()
	if untracked {
		t.Fatal("first dispose left the controller's resident runtime pointer in place")
	}

	if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{ForceDirty: true}); err != nil {
		t.Fatalf("dispose retry after kept lane: %v", err)
	}
}

// ---------------------------------------------------------------------------
// isDelegateID + worktreeDispose validation (empty id)
// ---------------------------------------------------------------------------

func TestWorktreeDisposeEmptyID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// This will fail at beginDispose or earlier, depending on session state.
	// We can't easily call worktreeDispose without a valid Session, but
	// the validation for empty id happens before beginDispose.
	_, err := s.worktreeDispose(context.TODO(), "", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for empty id")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Fatalf("expected 'id is required' error, got %v", err)
	}
}

func TestWorktreeDisposeNonDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, err := s.worktreeDispose(context.TODO(), "not_a_delegate_id", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for non-delegate id")
	}
	if !strings.Contains(err.Error(), "not a delegate id") {
		t.Fatalf("expected 'not a delegate id' error, got %v", err)
	}
}

// The closing gate refuses the whole op before the controller is consulted.
func TestWorktreeDisposeRefusesOnClosingSession(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.closing = true
	_, err := s.worktreeDispose(context.TODO(), "dlg_valid", worktree.DisposeOptions{})
	if err == nil {
		t.Fatal("expected a refusal on a closing session")
	}
	if !strings.Contains(err.Error(), "session is closing") {
		t.Fatalf("expected closing refusal, got %v", err)
	}
}

// A refused admission must release the close-gate registration it took:
// Close() joins disposeWG before draining, so a registration leaked by a
// refusal would hang the session's teardown forever.
func TestWorktreeDisposeRefusedAdmissionReleasesCloseGate(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := s.worktreeDispose(context.TODO(), "dlg_never_seeded", worktree.DisposeOptions{}); err == nil {
		t.Fatal("expected a refusal for an unseeded delegate id")
	}
	done := make(chan struct{})
	go func() {
		s.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not return after a refused admission; the close-gate registration leaked")
	}
}

func TestWorktreeDisposeWhitespaceID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Whitespace-only id should be trimmed to empty
	_, err := s.worktreeDispose(context.TODO(), "   ", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for whitespace id")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Fatalf("expected 'id is required' after trim, got %v", err)
	}
}

func TestWorktreeDisposeValidDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// A valid delegate id passes the id check but fails at disposeDelegateLane
	// since delegateController is nil
	_, err := s.worktreeDispose(context.TODO(), "dlg_abc123", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error (session not initialized)")
	}
	// Should fail at delegateController nil check, not at id validation
	if strings.Contains(err.Error(), "id is required") || strings.Contains(err.Error(), "not a delegate id") {
		t.Fatalf("should not fail on id validation for valid delegate id: %v", err)
	}
	if !strings.Contains(err.Error(), "delegate controller is unavailable") {
		t.Fatalf("expected controller unavailable error, got %v", err)
	}
}

var _ = fmt.Sprintf

// TestWatchesTargeting_SendMatch covers the cfg.send.To == id branch (lines 422-424).
func TestWatchesTargeting_SendMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send: &watch.Send{To: "dlg_target"},
	})
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for send.To match")
	}
}

// TestWatchesTargeting_PendingMatch covers the cfg.pending match branch (lines 425-428).
func TestWatchesTargeting_PendingMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	})
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for pending match")
	}
}

// TestWatchesTargeting_TerminalFlushMatch covers the terminalFlush match branch (lines 431-435).
func TestWatchesTargeting_TerminalFlushMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	}
	jm := &jobManager{}
	jm.watches.MarkDetached(cfg)
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for terminalFlush match")
	}
}

// TestWatchesTargeting_ReceiverMatch covers the watchConfigMatchesReceiver
// branch (#695): a stable-receiver watch's send.To is the
// stableWatchReceiverTarget sentinel, never the delegate id, so only
// receiver-identity matching catches it.
func TestWatchesTargeting_ReceiverMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	if !jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for receiver-identity match despite sentinel send.To")
	}
}

// TestWatchesTargeting_ReceiverSessionMismatch covers watchConfigMatchesReceiver
// requiring BOTH receiverSessionID and receiverDelegateID: a delegate-id match
// alone, with the wrong session, must not count as targeting.
func TestWatchesTargeting_ReceiverSessionMismatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "other-session",
		receiverDelegateID: "dlg_target",
	})
	if jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: receiverDelegateID matches but receiverSessionID does not")
	}
}

// TestWatchesTargeting_TerminalFlushReceiverMatch covers the receiver-identity
// check in the terminalFlush loop.
func TestWatchesTargeting_TerminalFlushReceiverMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	}
	jm := &jobManager{}
	jm.watches.MarkDetached(cfg)
	if !jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for terminalFlush receiver-identity match")
	}
}

// TestSubtreeWatchesTargeting_ReceiverMatchInSubagent covers receiverSessionID
// propagating unchanged through the subagent recursion (#695): a
// receiver-routed watch armed in a subagent's own job manager must still be
// found from the ancestor's subtree scan.
func TestSubtreeWatchesTargeting_ReceiverMatchInSubagent(t *testing.T) {
	t.Parallel()
	childJM := &jobManager{}
	childJM.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	child := &Session{
		jobManager: childJM,
		subagents:  &subagentManager{},
	}
	s := &Session{
		subagents: &subagentManager{},
	}
	s.subagents.children.Track("child-session", &subagent{sess: child})
	if !s.subtreeWatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for a receiver-routed watch armed in a subagent's job manager")
	}
}

// TestWatchesTargeting_DescendantReceiverClassDoesNotMatch pins a KNOWN,
// verified-benign gap surfaced by the #695 adversarial review (round 2):
// configureDescendantReceiverWatch (session_tools_jobs.go) always stamps an
// empty receiverDelegateID (session.ID() only, never owningDelegateID), so
// watchConfigMatchesReceiver -- which requires both fields -- can never match
// this class here, regardless of receiverSessionID. This is intentionally
// left uncaught: the watch lives in the owner descendant's own job manager,
// which Session.close's subagent cascade tears down synchronously within the
// same dispose call (see TestDescendantReceiverWatchSurvivesJobManagerClose
// for the proof that its delivery closure cannot fire afterward). If this
// test starts failing because receiverDelegateID stops being empty for this
// class, the doc comment on watchesTargeting needs re-reviewing, not just
// this assertion.
func TestWatchesTargeting_DescendantReceiverClassDoesNotMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "", // configureDescendantReceiverWatch's actual shape
	})
	if jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: the descendant-receiver class always carries an empty receiverDelegateID and cannot match here today")
	}
}
