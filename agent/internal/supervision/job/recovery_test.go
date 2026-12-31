package job

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestCovRearmTerminalNotificationDecision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		owner, gen         string
		status             jobstore.Status
		state              jobstore.NotifyState
		rearm, appendEvent bool
	}{
		{owner, "gen", jobstore.StatusRunning, jobstore.NotifyNotArmed, false, false},
		{owner, "", jobstore.StatusCompleted, jobstore.NotifyNotArmed, false, false},
		{owner, "gen", jobstore.StatusCompleted, jobstore.NotifyNotArmed, true, true},
		{owner, "gen", jobstore.StatusCompleted, jobstore.NotifyPending, true, false},
		{owner, "gen", jobstore.StatusCompleted, jobstore.NotifyDelivered, false, false},
		{"other", "gen", jobstore.StatusCompleted, jobstore.NotifyNotArmed, false, false},
		{"", "gen", jobstore.StatusCompleted, jobstore.NotifyNotArmed, true, true},
	} {
		rec := &jobstore.JobRecord{OwnerSessionID: tc.owner, TerminalGen: tc.gen, Status: tc.status, NotifyState: tc.state}
		rearm, appendEvent := RearmTerminalNotification(rec, owner)
		if rearm != tc.rearm || appendEvent != tc.appendEvent {
			t.Errorf("rearm(%+v) = (%t, %t)", tc, rearm, appendEvent)
		}
	}
}

func TestCovShouldRecoverForwardedTerminalRecord(t *testing.T) {
	t.Parallel()
	child := ChildJournal{OwnerSessionID: owner, ParentJobID: "parent"}
	if child.ownsTerminal(nil) {
		t.Fatal("selected a missing record")
	}
	for _, tc := range []struct {
		owner, parent, delegate string
		status                  jobstore.Status
		reason, gen             string
		want                    bool
	}{
		{owner, "other", "", jobstore.StatusCompleted, "", "gen", false},
		{owner, "parent", "other", jobstore.StatusCompleted, "", "gen", false},
		{"other", "parent", "", jobstore.StatusCompleted, "", "gen", false},
		{owner, "parent", "", jobstore.StatusRunning, "", "gen", false},
		{owner, "parent", "", jobstore.StatusCompleted, "", "", false},
		{owner, "parent", "", jobstore.StatusCompleted, "", "gen", true},
		{owner, "parent", "", jobstore.StatusFailed, "forward_failed", "gen", false},
		{owner, "parent", "", jobstore.StatusFailed, "other_reason", "gen", true},
	} {
		rec := &jobstore.JobRecord{
			OwnerSessionID: tc.owner, ParentJobID: tc.parent, ParentDelegateID: tc.delegate,
			Status: tc.status, Reason: tc.reason, TerminalGen: tc.gen,
		}
		if got := child.ownsTerminal(rec); got != tc.want {
			t.Errorf("ownsTerminal(%+v) = %v, want %v", tc, got, tc.want)
		}
	}
}

func TestCovRecoveredEventTime(t *testing.T) {
	t.Parallel()
	now := func() time.Time { return time.Unix(100, 0).UTC() }
	endedAt := now().Add(-5 * time.Second)
	rec := &jobstore.JobRecord{EndedAt: &endedAt}
	if got := RecoveredEventTime(rec, now); !got.Equal(endedAt) {
		t.Fatalf("got %v, want %v", got, endedAt)
	}
	rec.EndedAt = nil
	if got := RecoveredEventTime(rec, now); !got.Equal(now()) {
		t.Fatalf("got %v, want %v", got, now())
	}
}

// Both passes see the same journal, including copies owned by other sessions.
func openChildJournal(t *testing.T) (string, ChildJournal) {
	t.Helper()
	dir, store := openJobStore(t)
	child := ChildJournal{Store: store, OwnerSessionID: filepath.Base(dir), ParentJobID: "parent-job"}
	started, ended := time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC()
	for _, rec := range []struct {
		id, owner, parent string
		status            jobstore.Status
		reason, gen       string
	}{
		{"job-good", child.OwnerSessionID, child.ParentJobID, jobstore.StatusCompleted, "exit_zero", "gen-good"},
		{"job-running", child.OwnerSessionID, child.ParentJobID, jobstore.StatusRunning, "", ""},
		{"job-forward-failed", child.OwnerSessionID, child.ParentJobID, jobstore.StatusFailed, "forward_failed", "gen-ff"},
		{"job-foreign-owner", "other-session", child.ParentJobID, jobstore.StatusCompleted, "exit_zero", "gen-fo"},
		{"job-other-parent", child.OwnerSessionID, "other-parent", jobstore.StatusCompleted, "exit_zero", "gen-op"},
		{"job-no-generation", child.OwnerSessionID, child.ParentJobID, jobstore.StatusCompleted, "exit_zero", ""},
	} {
		events := []jobstore.Event{{
			Kind: jobstore.EventJobStarted, TS: started, JobID: rec.id, Type: jobstore.JobShell,
			OwnerSessionID: rec.owner, VisibleToSession: child.OwnerSessionID, ParentJobID: rec.parent, StartedAt: &started,
			ParentSessionID: "parent-session", Task: "task", OriginTurnID: "turn", OriginToolCallID: "call", OriginItemID: "item",
			ProcessGroupID: 123, ProcessStartTime: &started,
		}}
		if rec.status.IsTerminal() {
			events = append(events, jobstore.Event{
				Kind: jobstore.EventJobFinished, TS: ended, JobID: rec.id, Status: rec.status, Reason: rec.reason,
				EndedAt: &ended, TerminalGen: rec.gen, OutputBytes: 42,
			})
		}
		if err := store.AppendBatch(events); err != nil {
			t.Fatal(err)
		}
	}
	return dir, child
}

func TestRecoverForwardedJobEventsForwardsOnlyTheSessionsOwnFinishedJobs(t *testing.T) {
	t.Parallel()
	dir, child := openChildJournal(t)
	now := func() time.Time { return time.Unix(100, 0).UTC() }
	replay, err := child.TerminalEvents(now)
	if err != nil {
		t.Fatal(err)
	}
	events := slices.Collect(replay)
	if len(events) != 2 || events[0].Kind != jobstore.EventJobStarted || events[1].Kind != jobstore.EventJobFinished ||
		events[0].JobID != "job-good" || events[1].JobID != "job-good" {
		t.Fatalf("replayed %+v, want only the start and finish of job-good", events)
	}
	want, err := child.Store.LoadJob("job-good")
	if err != nil {
		t.Fatal(err)
	}
	// Reaping a process remains the owner's responsibility.
	want.ProcessGroupID, want.ProcessStartTime = 0, nil
	if got := jobstore.Fold(events)[want.JobID]; !reflect.DeepEqual(got, want) ||
		!events[0].TS.Equal(want.StartedAt) || !events[1].TS.Equal(*want.EndedAt) {
		t.Fatalf("replayed %+v, want %+v with original timestamps", events, want)
	}
	copies := map[string]*jobstore.JobRecord{
		"job-good":          {OwnerSessionID: child.OwnerSessionID},
		"job-running":       {OwnerSessionID: child.OwnerSessionID},
		"job-no-generation": {OwnerSessionID: child.OwnerSessionID},
	}
	ends, err := EndsRecordedByOwners(filepath.Join(filepath.Dir(dir), "parent"), copies, now())
	if err != nil || len(ends) != 1 || !reflect.DeepEqual(ends[want.JobID], events[1]) {
		t.Fatalf("owner ends = %+v, %v, want only %+v", ends, err, events[1])
	}
}

func TestRecoverForwardedPendingJobNotificationsForwardsOnlyPendingNotices(t *testing.T) {
	t.Parallel()
	_, child := openChildJournal(t)
	at := time.Unix(30, 0).UTC()
	// job-good remains unarmed. A foreign pending notice belongs to its owner.
	if err := child.Store.AppendBatch([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: at, JobID: "job-pending", Type: jobstore.JobShell, OwnerSessionID: child.OwnerSessionID, ParentJobID: child.ParentJobID, StartedAt: &at},
		{Kind: jobstore.EventJobFinished, TS: at, JobID: "job-pending", Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: "gen-pending"},
		{Kind: jobstore.EventJobNotificationPending, TS: at, JobID: "job-pending", TerminalGen: "gen-pending"},
		{Kind: jobstore.EventJobNotificationPending, TS: at, JobID: "job-foreign-owner", TerminalGen: "gen-fo"},
	}); err != nil {
		t.Fatal(err)
	}
	recs, err := child.PendingNotifications()
	if err != nil {
		t.Fatal(err)
	}
	if rec := recs["job-pending"]; len(recs) != 1 || rec == nil || rec.JobID != "job-pending" || rec.TerminalGen != "gen-pending" {
		t.Fatalf("selected %+v, want only the pending notice for job-pending", recs)
	}
}
