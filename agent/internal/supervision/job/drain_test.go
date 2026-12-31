package job

import (
	"maps"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestOutstandingDrainJobCountIncludesRunningManagedJobs(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		background bool
		stop       jobstore.Status
		wantLive   bool
	}{
		{name: "explicit background shell", background: true, wantLive: true},
		{name: "foreground shell before promotion"},
		{name: "stop pending", background: true, stop: jobstore.StatusCancelled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, store := openJobStore(t)
			rec := &jobstore.JobRecord{JobID: "shell", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: owner, Background: tt.background}
			drain, err := LoadDrain(store, owner, "", func(id string) bool { return id == rec.JobID })
			if err != nil {
				t.Fatal(err)
			}
			drain.AddRunning(rec.JobID, rec, tt.stop, nil)
			ids, background, attention := drain.Outstanding()
			if !slices.Equal(ids, []string{rec.JobID}) || len(attention) != 0 {
				t.Fatalf("outstanding = %v, attention = %v", ids, attention)
			}
			if tt.wantLive && !slices.Equal(background, ids) || !tt.wantLive && len(background) != 0 {
				t.Fatalf("live background = %v, want live = %t", background, tt.wantLive)
			}
		})
	}
}

func appendPendingShell(t *testing.T, store *jobstore.Store, id, sessionID string) {
	t.Helper()
	started, ended := time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC()
	code := 0
	if err := store.AppendBatch([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: id, Type: jobstore.JobShell, OwnerSessionID: sessionID, VisibleToSession: owner, ParentDelegateID: "delegate", StartedAt: &started},
		{Kind: jobstore.EventJobFinished, TS: ended, JobID: id, Status: jobstore.StatusCompleted, Reason: "exit_zero", ExitCode: &code, EndedAt: &ended, TerminalGen: "gen-" + id},
		{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: id, TerminalGen: "gen-" + id},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOutstandingJobCountCoversPendingNotifyWindow(t *testing.T) {
	t.Parallel()
	_, store := openJobStore(t)
	appendPendingShell(t, store, "window", owner)
	drain, err := LoadDrain(store, owner, "delegate", func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	ids, background, attention := drain.Outstanding()
	if !slices.Equal(ids, []string{"window"}) || len(background) != 0 || !maps.Equal(attention, map[string]string{"window": "gen-window"}) {
		t.Fatalf("after removal: outstanding = %v, background = %v, attention = %v", ids, background, attention)
	}
	var parent *StableParent
	if rec, err := parent.ArmCompletion(store, "delegate", "window"); err != nil || rec != nil {
		t.Fatalf("unbound completion = (%v, %v)", rec, err)
	}
	if got := parent.Uncovered("delegate", ids, attention); !slices.Equal(got, []string{"window"}) {
		t.Fatalf("outstanding without a parent = %v", got)
	}
	parent = &StableParent{}
	if rec, err := parent.ArmCompletion(store, "other", "window"); err == nil || rec != nil {
		t.Fatalf("foreign parent completion = (%v, %v)", rec, err)
	}

	for _, tt := range []struct {
		name, parent, generation string
		credit                   jobstore.EventKind
		settled                  bool
	}{
		{name: "pending during finalization", parent: "delegate", generation: "new"},
		{name: "other parent", parent: "other", generation: "gen-run"},
		{name: "delivered", parent: "delegate", generation: "gen-run", credit: jobstore.EventJobNotificationDelivered, settled: true},
		{name: "consumed", parent: "delegate", generation: "gen-run", credit: jobstore.EventJobNotificationConsumed, settled: true},
		{name: "earlier delivery", parent: "delegate", generation: "new", credit: jobstore.EventJobNotificationDelivered},
		{name: "earlier consumption", parent: "delegate", generation: "new", credit: jobstore.EventJobNotificationConsumed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, store := openJobStore(t)
			appendPendingShell(t, store, "window", owner)
			appendPendingShell(t, store, "run", owner)
			if tt.credit != "" {
				if err := store.Append(jobstore.Event{Kind: tt.credit, TS: time.Unix(30, 0).UTC(), JobID: "run", TerminalGen: "gen-run"}); err != nil {
					t.Fatal(err)
				}
			}
			drain, err := LoadDrain(store, owner, "delegate", func(id string) bool { return id == "run" })
			if err != nil {
				t.Fatal(err)
			}
			run := &jobstore.JobRecord{JobID: "run", Type: jobstore.JobShell, OwnerSessionID: owner, ParentDelegateID: tt.parent, Background: true}
			drain.AddRunning(run.JobID, run, "", &tt.generation)
			ids, background, attention := drain.Outstanding()
			wantIDs := []string{"window"}
			wantAttention := map[string]string{"window": "gen-window"}
			if !tt.settled {
				wantIDs = []string{"run", "window"}
				if tt.parent == "delegate" {
					wantAttention["run"] = tt.generation
				}
			}
			if !slices.Equal(ids, wantIDs) || len(background) != 0 || !maps.Equal(attention, wantAttention) {
				t.Fatalf("outstanding = %v, background = %v, attention = %v; want %v, no background, %v", ids, background, attention, wantIDs, wantAttention)
			}
		})
	}
}

func TestOutstandingDrainJobCountIgnoresForwardedDescendantPending(t *testing.T) {
	t.Parallel()
	t.Run("shell", func(t *testing.T) {
		_, store := openJobStore(t)
		appendPendingShell(t, store, "job_fwd", "child-session")
		drain, err := LoadDrain(store, owner, "delegate", func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		ids, background, attention := drain.Outstanding()
		if len(ids) != 0 || len(background) != 0 || len(attention) != 0 {
			t.Fatalf("forwarded copy counted: outstanding = %v, background = %v, attention = %v", ids, background, attention)
		}
	})
}
