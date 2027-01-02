package agent

import (
	"context"
	"errors"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// appendForwardedChildCallerWatchSend journals a caller-targeted watch send
// pending that a child session left visible to the parent.
func appendForwardedChildCallerWatchSend(t *testing.T, jm *jobmgr.Manager, childSessionID, watchedJobID string) {
	t.Helper()
	for _, event := range restoredWatchSendPendingEvents(childSessionID, watchedJobID, watch.Caller, jm.Now()) {
		if err := jm.Store().Append(event); err != nil {
			t.Fatalf("append forwarded watch send for %q: %v", watchedJobID, err)
		}
	}
}

func pendingWatchSendTargets(t *testing.T, jm *jobmgr.Manager) []string {
	t.Helper()
	rec, err := jm.Store().LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	var targets []string
	for _, state := range rec.Pending {
		targets = append(targets, state.Key.ResolvedWatchedIdentity)
	}
	return targets
}

func queuedJobIDs(t *testing.T, s *Session) []string {
	t.Helper()
	var ids []string
	for _, n := range queuedJobNotifications(t, s) {
		ids = append(ids, n.JobID)
	}
	return ids
}

// A job notice or watch send that a child left in the parent's store is
// rendered by the parent only when nobody can drive that child: a live child is
// driven, a resumable child keeps its pending for its own turn, and the
// parent's own watch sends are not forwarded copies. Job notices are queued
// before watch notices.
func TestRenderUnreachableChildPendingsEscalatesOnlyWhatNobodyCanDrive(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	jm := s.jobManager
	now := jm.Now()
	seedStableToolDelegate(t, s, "dlg_resumable_tail", "", now.Add(-2*time.Second), now.Add(-time.Second))
	const resumableChild = "child-dlg_resumable_tail"

	seedForwardedChildPending(t, jm, "job_live_tail", "child-live")
	seedForwardedChildPending(t, jm, "job_gone_tail", "child-gone")
	seedForwardedChildPending(t, jm, "job_resumable_tail", resumableChild)
	appendForwardedChildCallerWatchSend(t, jm, "child-live", "job_live_watch_tail")
	appendForwardedChildCallerWatchSend(t, jm, "child-gone", "job_gone_watch_tail")
	appendForwardedChildCallerWatchSend(t, jm, resumableChild, "job_resumable_watch_tail")
	appendForwardedChildCallerWatchSend(t, jm, s.id, "job_same_session_watch_tail")

	s.renderUnreachableChildPendings(map[string]bool{"child-live": true})

	if got := queuedJobIDs(t, s); len(got) != 2 || got[0] != "job_gone_tail" || got[1] != "job_gone_watch_tail" {
		t.Fatalf("queued notices = %v, want the unreachable child's job notice and then its watch notice", got)
	}
	remaining := pendingWatchSendTargets(t, jm)
	for _, kept := range []string{"job_live_watch_tail", "job_resumable_watch_tail", "job_same_session_watch_tail"} {
		if !slices.Contains(remaining, kept) {
			t.Errorf("pending watch sends = %v, want %q left for its own drive", remaining, kept)
		}
	}
	if slices.Contains(remaining, "job_gone_watch_tail") {
		t.Errorf("pending watch sends = %v, want the unreachable child's send dropped", remaining)
	}
}

// When the durable drop of an unreachable child's watch send fails, the send
// stays pending with nothing queued and the session says so; the next pass
// drops it and raises its notice.
func TestRenderUnreachableChildPendingsRetriesAWatchSendDropThatFailed(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	jm := s.jobManager
	appendForwardedChildCallerWatchSend(t, jm, "child-drop-error", "job_drop_error_watch_tail")
	failAppendN(jm, jobstore.EventWatchSendDropped, 1)

	s.renderUnreachableChildPendings(nil)
	if got := queuedJobIDs(t, s); len(got) != 0 {
		t.Fatalf("queued notices = %v after a failed drop, want none", got)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 1 {
		t.Fatalf("pending watch sends = %v after a failed drop, want the send kept", got)
	}

	s.renderUnreachableChildPendings(nil)
	if got := queuedJobIDs(t, s); len(got) != 1 || got[0] != "job_drop_error_watch_tail" {
		t.Fatalf("queued notices = %v after the retry, want the watch notice", got)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 0 {
		t.Fatalf("pending watch sends = %v after the retry, want none", got)
	}
	if warnings := drainWarnings(t, s); len(warnings) != 1 {
		t.Fatalf("warnings = %d, want one for the failed drop", len(warnings))
	}
}

// A store that cannot be read ends the render quietly: if the job pendings
// cannot be loaded nothing is queued, and if only the watch sends cannot be
// loaded the job notices already queued stay and no watch notice follows.
func TestRenderUnreachableChildPendingsSurvivesUnreadableStore(t *testing.T) {
	t.Parallel()
	loadFault := errors.New("load fault")
	loadNoJobs := func() (map[string]*jobstore.JobRecord, error) { return nil, loadFault }
	loadOneJob := func() (map[string]*jobstore.JobRecord, error) {
		return map[string]*jobstore.JobRecord{"job_gone_tail": {JobID: "job_gone_tail", OwnerSessionID: "child-gone", Status: jobstore.StatusCompleted}}, nil
	}
	loadNoSends := func() (jobstore.WatchSendRecord, error) { return jobstore.WatchSendRecord{}, loadFault }
	loadNeverReached := func() (jobstore.WatchSendRecord, error) {
		t.Error("watch sends were loaded after the job pendings failed to load")
		return jobstore.WatchSendRecord{}, nil
	}

	s := newSession(t)
	s.renderUnreachableChildPendingsWithLoaders(nil, loadNoJobs, loadNeverReached)
	if got := queuedJobIDs(t, s); len(got) != 0 {
		t.Fatalf("queued notices = %v, want none when the job pendings cannot be read", got)
	}
	s.renderUnreachableChildPendingsWithLoaders(nil, loadOneJob, loadNoSends)
	if got := queuedJobIDs(t, s); len(got) != 1 || got[0] != "job_gone_tail" {
		t.Fatalf("queued notices = %v, want only the job notice when the watch sends cannot be read", got)
	}
}

// A failed mark of a driven child's forwarded job pending leaves it pending for
// the next handoff and warns the session; the next handoff marks it delivered.
func TestSettleDrivenChildForwardedPendingsKeepsAPendingWhoseMarkFailed(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	jm := s.jobManager
	seedForwardedChildPending(t, jm, "job_settle", "child-settle")
	failAppendN(jm, jobstore.EventJobNotificationDelivered, 1)

	s.settleDrivenChildForwardedPendings("child-settle")
	if got := forwardedPendingNotifyState(t, jm, "job_settle"); got != jobstore.NotifyPending {
		t.Fatalf("notify state = %v after a failed mark, want it still pending", got)
	}
	s.settleDrivenChildForwardedPendings("child-settle")
	if got := forwardedPendingNotifyState(t, jm, "job_settle"); got == jobstore.NotifyPending {
		t.Fatalf("notify state = %v after the retry, want it settled", got)
	}
	if warnings := drainWarnings(t, s); len(warnings) != 1 {
		t.Fatalf("warnings = %d, want one for the failed mark", len(warnings))
	}
}

// Caller-targeted pending watch sends are put on the session's own rail as
// tokens, and watch sends addressed to anyone else are not.
func TestEnqueueOwnCallerWatchSendTokensQueuesOnlyCallerSends(t *testing.T) {
	t.Parallel()
	jm := newSession(t).jobManager
	var tokens []delivery.JobNotification
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { tokens = append(tokens, n) }
	}})
	appendForwardedChildCallerWatchSend(t, jm, jm.SessionID(), "job_caller_watch")
	for _, event := range restoredWatchSendPendingEvents(jm.SessionID(), "job_delegate_watch", "dlg_observer", jm.Now()) {
		event.WatchSend.DeliveryID = "delivery_to_delegate"
		event.WatchSend.Key.WatchGeneration = "watch_delegate_generation"
		if err := jm.Store().Append(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := jm.TestRestoreWatchSendPending(); err != nil {
		t.Fatal(err)
	}

	jm.EnqueueOwnCallerWatchSendTokens()
	if len(tokens) != 1 || tokens[0].JobID != "job_caller_watch" || tokens[0].WatchSend == nil {
		t.Fatalf("tokens = %+v, want the one caller-targeted watch send", tokens)
	}
}

// Retrying the watch sends a restart restored drops loose receivers' frames
// durably. A drop that fails is reported to the caller and leaves the send
// pending, so the next retry still has it.
func TestRetryRestoredPendingWatchSendsKeepsASendWhoseDropFailed(t *testing.T) {
	t.Parallel()
	jm := newSession(t).jobManager
	for _, event := range restoredWatchSendPendingEvents(jm.SessionID(), "job_loose", "job_loose_receiver", jm.Now()) {
		if err := jm.Store().Append(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := jm.TestRestoreWatchSendPending(); err != nil {
		t.Fatal(err)
	}
	dropFault := errors.New("drop fault")
	failing := true
	jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(realAppend func(jobstore.Event) error) func(jobstore.Event) error {
		return func(e jobstore.Event) error {
			if failing && e.Kind == jobstore.EventWatchSendDropped {
				return dropFault
			}
			return realAppend(e)
		}
	}})

	if err := jm.RetryRestoredPendingWatchSends(); !errors.Is(err, dropFault) {
		t.Fatalf("retry error = %v, want the drop fault", err)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 1 {
		t.Fatalf("pending watch sends = %v after a failed drop, want the send kept", got)
	}
	failing = false
	if err := jm.RetryRestoredPendingWatchSends(); err != nil {
		t.Fatalf("retry after the fault cleared: %v", err)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 0 {
		t.Fatalf("pending watch sends = %v after the retry, want the loose receiver's send dropped", got)
	}
}

// A child that has no job manager of its own has no watch sends to drain, and
// the parent's drain reports no error for it.
func TestDrainPendingWatchSendsSkipsAChildWithoutAJobManager(t *testing.T) {
	t.Parallel()
	parent := &Session{subagents: newSubagentManager(nil)}
	parent.subagents.track(&subagent{id: "child-no-jm", sess: &Session{id: "child-no-jm"}, closed: true})

	if _, err := parent.drainPendingWatchSendsReport(context.Background()); err != nil {
		t.Fatalf("drain with a child that has no job manager: %v", err)
	}
}
