package job

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// A foreground shell retrying synchronous finalization owes no owner wake.
func TestGoalHoldForegroundKeptSyncShellDoesNotHold(t *testing.T) {
	t.Parallel()
	run := ReminderRun{
		Record: &jobstore.JobRecord{
			JobID:          "job_sync",
			Type:           jobstore.JobShell,
			Status:         jobstore.StatusRunning,
			OwnerSessionID: owner,
		},
		SessionID: owner,
		State:     &Reminders{},
	}
	if run.GuaranteesWake() {
		t.Fatal("non-background shell must not hold the goal")
	}
	run.Transitioning = true
	if run.GuaranteesWake() {
		t.Fatal("synchronous finalization must not hold the goal")
	}
	run.Record.Background = true
	run.Terminal = true
	if !run.GuaranteesWake() || !run.Earliest(time.Time{}).IsZero() {
		t.Fatal("a terminal background shell owes completion but no reminder")
	}
	run.Record.OwnerSessionID = "descendant"
	if run.GuaranteesWake() {
		t.Fatal("forwarded completion must not hold the goal")
	}
}

func TestGoalHoldOrdersUpdatesAndAnchorsCheckIns(t *testing.T) {
	t.Parallel()
	park := time.Unix(1000, 0)
	now := park
	clock := func() time.Time { return now }
	var hold GoalHold
	if _, changed := hold.Sync(true, 0, clock); changed {
		t.Fatal("zero epoch parked the goal")
	}
	if at, changed := hold.Sync(true, 1, clock); !changed || !at.Equal(park) {
		t.Fatalf("initial park = (%v, %v)", at, changed)
	}
	now = park.Add(10 * time.Minute)
	if _, changed := hold.Sync(true, 3, clock); changed {
		t.Fatal("duplicate park restarted the hold")
	}
	if _, changed := hold.Sync(false, 2, clock); changed {
		t.Fatal("stale unpark cleared the hold")
	}
	rec := &jobstore.JobRecord{Type: jobstore.JobShell, Background: true, StartedAt: park.Add(-time.Minute), LastActivity: &now}
	run := ReminderRun{Record: rec, State: &Reminders{}, Hold: hold}
	if got := run.Earliest(time.Time{}); !got.Equal(park.Add(delivery.LongRunningJobSilenceInterval)) {
		t.Fatalf("check-in anchored at wrong park: %v", got)
	}
	rec.StartedAt = park.Add(time.Minute)
	due := rec.StartedAt.Add(delivery.LongRunningJobSilenceInterval)
	if got := run.Earliest(time.Time{}); !got.Equal(due) {
		t.Fatalf("later start: deadline = %v, want %v", got, due)
	}
	if got := run.Fire(due.Add(-time.Nanosecond)); got.Fired {
		t.Fatalf("early check-in: %+v", got)
	}
	if got := run.Fire(due); !got.Fired || !got.GoalHold || got.Final {
		t.Fatalf("check-in: %+v", got)
	}
	snap := delivery.SilentReminderSnapshot{Rec: rec.Clone(), GoalHold: true}
	output := due.Add(time.Minute)
	rec.LastActivity = &output
	if run.State.ResetOnOutput() {
		t.Fatal("output reset a goal-only check-in")
	}
	if keep, final := run.Revalidate(snap); !keep || final {
		t.Fatalf("goal check-in after output: keep=%v final=%v", keep, final)
	}
	now = output
	run.Hold.Sync(false, 4, clock)
	if keep, _ := run.Revalidate(snap); keep {
		t.Fatal("unparked goal retained a queued check-in")
	}
}

func TestReminderLateFireAndOutputReset(t *testing.T) {
	t.Parallel()
	start := time.Unix(1000, 0)
	rec := &jobstore.JobRecord{Type: jobstore.JobShell, Background: true, StartedAt: start}
	run := ReminderRun{Record: rec, State: &Reminders{}}
	run.Hold.Sync(true, 1, func() time.Time { return start })
	first := start.Add(time.Hour)
	if got := run.Fire(first); !got.Fired || got.GoalHold || got.Final {
		t.Fatalf("coincident deadlines: %+v", got)
	}
	next := first.Add(delivery.LongRunningJobSilenceInterval)
	if got := run.Earliest(time.Time{}); !got.Equal(next) {
		t.Fatalf("after delayed first wake: deadline = %v, want %v", got, next)
	}
	old := delivery.SilentReminderSnapshot{Rec: rec.Clone()}
	output := first.Add(time.Minute)
	rec.LastActivity = &output
	if !run.State.ResetOnOutput() {
		t.Fatal("new output must reset the silent stretch")
	}
	if got := run.Fire(next); !got.Fired || !got.GoalHold || run.GuaranteesWake() {
		t.Fatalf("expected last goal check-in despite new output: %+v", got)
	}
	silence := output.Add(delivery.LongRunningJobSilenceInterval)
	if got := run.Fire(silence); !got.Fired || got.GoalHold || got.Final {
		t.Fatalf("first silence after new output: %+v", got)
	}
	if keep, _ := run.Revalidate(old); keep {
		t.Fatal("retained reminder from the previous silent stretch")
	}
	if got := run.Fire(silence.Add(delivery.LongRunningJobSilenceInterval)); !got.Fired || !got.Final {
		t.Fatalf("final silence: %+v", got)
	}
	if !run.State.ResetOnOutput() || !run.GuaranteesWake() {
		t.Fatal("output after capped silence must restore both wake budgets")
	}
}
