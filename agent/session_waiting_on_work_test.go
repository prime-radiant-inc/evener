package agent

import (
	"context"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
)

// TestSessionHasWakeableWork pins every wake source hasWakeableWork counts
// for a resting session, plus the bare session it must refuse: a wake exists
// when autonomous work or user steering is runnable, a managed job runs or
// finalizes, a question waits on the user, or any holder manager keeps an armed
// watch that can deliver a wake. Detached processes and held or daemon steering
// do not count.
func TestSessionHasWakeableWork(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
		seed func(t *testing.T, s *Session)
	}{
		{
			name: "bare session has no wakeable work",
			want: false,
			seed: func(_ *testing.T, _ *Session) {},
		},
		{
			name: "pending job notification wakes",
			want: true,
			seed: func(_ *testing.T, s *Session) {
				s.enqueueJobNotificationAndNotify(delivery.JobNotification{})
			},
		},
		{
			name: "working subagent wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				child := newTestSessionForState(t)
				s.subagents.track(&subagent{id: child.ID(), sess: child, running: true})
			},
		},
		{
			name: "running detached process alone cannot wake",
			want: false,
			seed: func(_ *testing.T, s *Session) {
				s.recordDetachedProcess(execenv.DetachedProcess{PID: 4321, Done: make(chan struct{})})
			},
		},
		{
			name: "running managed job wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				now := time.Now().UTC()
				if err := s.jobManager.Store().Append(jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
					Type: jobstore.JobShell, OwnerSessionID: s.ID(), StartedAt: &now,
				}); err != nil {
					t.Fatal(err)
				}
				if ids := sessionRunningJobIDs(s); len(ids) != 1 || ids[0] != "job_x" {
					t.Fatalf("sessionRunningJobIDs = %v, want [job_x]", ids)
				}
			},
		},
		{
			name: "runnable user steering wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				if err := s.SteerFromUser("please continue"); err != nil {
					t.Fatal(err)
				}
				if !s.hasRunnableUserSteering() {
					t.Fatal("user steering was not admitted")
				}
			},
		},
		{
			name: "Stop-held user steering cannot wake",
			want: false,
			seed: func(t *testing.T, s *Session) {
				if err := s.SteerFromUser("please continue"); err != nil {
					t.Fatal(err)
				}
				if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
					snapshot.SteeringHeld = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if !s.hasPendingUserSteering() || s.hasRunnableUserSteering() {
					t.Fatal("user steering must remain pending but held")
				}
			},
		},
		{
			name: "daemon steering alone cannot wake",
			want: false,
			seed: func(t *testing.T, s *Session) {
				if err := s.Steer("context for the next turn"); err != nil {
					t.Fatal(err)
				}
				if !s.hasPendingSteering() || s.hasRunnableUserSteering() {
					t.Fatal("only daemon steering must be pending")
				}
			},
		},
		{
			name: "live managed run wakes without a running journal record",
			want: true,
			seed: func(_ *testing.T, s *Session) {
				jm := s.jobManager
				jm.TestStageRun(&job.Run{Rec: &jobstore.JobRecord{JobID: "job_finalizing"}})
			},
		},
		{
			name: "pending question wakes",
			want: true,
			seed: func(_ *testing.T, s *Session) {
				s.mu.Lock()
				s.questions.Replace(append(s.questions.Questions(), admission.AskQuestion{}))
				s.mu.Unlock()
			},
		},
		{
			name: "armed timer watch in own manager wakes",
			want: true,
			seed: func(t *testing.T, s *Session) {
				t.Cleanup(s.Close)
				if _, err := s.jobManager.ConfigureWatch(watch.Request{
					Target:       watch.Caller,
					Source:       "self",
					AfterSeconds: 3600,
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "idle child manager watch wakes root receiver",
			want: true,
			seed: func(t *testing.T, s *Session) {
				child := newTestSessionForState(t)
				t.Cleanup(child.Close)
				s.subagents.track(&subagent{id: child.ID(), sess: child})
				if _, err := child.jobManager.ConfigureWatch(watch.Request{
					Target: watch.Caller, Source: "self", AfterSeconds: 3600,
					ReceiverSessionID: s.ID(), ReceiverNotify: s.enqueueJobNotificationAndNotify,
				}); err != nil {
					t.Fatal(err)
				}
				if s.hasWorkingSubagent() || child.autonomyInFlight() {
					t.Fatal("child must be idle")
				}
				if s.jobManager.HasArmedWatch() || !child.jobManager.HasArmedWatch() {
					t.Fatal("only the child's manager must hold an armed watch")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSessionForState(t)
			tc.seed(t, s)
			if got := s.hasWakeableWork(); got != tc.want {
				t.Fatalf("hasWakeableWork = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSessionHasWakeableWorkTimerHandoff(t *testing.T) {
	t.Parallel()
	s := newTestSessionForState(t)
	t.Cleanup(s.Close)
	jm := s.jobManager
	res, err := jm.ConfigureWatch(watch.Request{
		Target: watch.Caller, Source: "self", AfterSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	observed := false
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(enqueue func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) {
			observed = true
			if !jm.HasNoticeEmissionInFlight() {
				t.Error("timer emission must remain in flight during enqueue")
			}
			if jm.HasArmedWatch() || s.peekNotifications() != 0 {
				t.Error("timer must be spent before its notification reaches the queue")
			}
			if !s.hasWakeableWork() {
				t.Error("firing timer must remain wakeable until enqueue")
			}
			enqueue(n)
		}
	}})
	if keep, ok := jm.TestFireProgressTick(res.WatchID); !ok || keep {
		t.Fatal("one-shot timer must retire")
	}
	inFlight := jm.TestSnapshot().NoticesInFlight
	if inFlight != 0 || jm.HasArmedWatch() {
		t.Fatal("spent timer must have no remaining producer signal")
	}
	if !observed || s.peekNotifications() != 1 || !s.hasWakeableWork() {
		t.Fatal("timer must hand off to one queued notification")
	}
}

// An event watch's notification must keep the receiving session wakeable
// from the fire until it is queued, on every fire.
func TestSessionHasWakeableWorkEventWatchHandoff(t *testing.T) {
	t.Parallel()
	root := newTestSessionForState(t)
	t.Cleanup(root.Close)
	child := newTestSessionForState(t)
	t.Cleanup(child.Close)
	root.subagents.track(&subagent{id: child.ID(), sess: child})
	jm := child.jobManager
	observed := 0
	_, err := jm.ConfigureWatch(watch.Request{
		Target: "*", Events: []string{"job.notification"}, ReceiverSessionID: root.ID(),
		ReceiverNotify: func(n delivery.JobNotification) {
			observed++
			if !jm.HasNoticeEmissionInFlight() {
				t.Error("event watch emission must be in flight until its notification is queued")
			}
			if !root.hasWakeableWork() {
				t.Error("event watch must keep the receiver wakeable until enqueue")
			}
			root.enqueueJobNotificationAndNotify(n)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fire := func() {
		jm.OnSessionEvent(events.SessionEvent{
			Kind: events.EventJobFinished, SessionID: child.ID(), Data: events.JobFinishedData{},
		})
	}
	settled := func(wantQueued int) {
		t.Helper()
		if inFlight := jm.TestSnapshot().NoticesInFlight; inFlight != 0 {
			t.Fatal("handed-off event watch must leave no notice emission in flight")
		}
		if observed != wantQueued || root.peekNotifications() != wantQueued || !root.hasWakeableWork() {
			t.Fatalf("handoff = observed:%d queued:%d wakeable:%t, want %d queued notifications", observed, root.peekNotifications(), root.hasWakeableWork(), wantQueued)
		}
	}
	if root.hasWorkingSubagent() || child.autonomyInFlight() {
		t.Fatal("child must be idle")
	}
	fire()
	settled(1)
	fire()
	settled(2)
}

func TestSessionHasWakeableWorkJobFinalizationHandoff(t *testing.T) {
	t.Parallel()
	s := newTestSessionForState(t)
	t.Cleanup(s.Close)
	jm := s.jobManager
	rec, err := createTestShell(jm, createShellOpts{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	pendingObserved := false
	jm.SetTestHooks(jobmgr.TestHooks{AfterNotifyPendingAppend: func(jobID string) {
		pendingObserved = true
		if !jm.HasLiveRuns() {
			t.Error("finalizing run must stay live at the notification-pending seam")
		}
		if !jm.HasNoticeEmissionInFlight() {
			t.Error("job emission must already be in flight at the notification-pending seam")
		}
		if jobID != rec.JobID || len(sessionRunningJobIDs(s)) != 0 || s.peekNotifications() != 0 {
			t.Error("terminal job must no longer be journaled running, with notification not yet queued")
		}
		if !s.hasWakeableWork() {
			t.Error("finalizing live run must remain wakeable")
		}
	}})
	enqueueObserved := false
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(enqueue func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) {
			enqueueObserved = true
			if !jm.HasNoticeEmissionInFlight() {
				t.Error("job emission must remain in flight during enqueue")
			}
			if jm.HasLiveRuns() || s.peekNotifications() != 0 {
				t.Error("run must be removed before its notification reaches the queue")
			}
			if !s.hasWakeableWork() {
				t.Error("removed run must remain wakeable until enqueue")
			}
			enqueue(n)
		}
	}})
	if err := jm.TestFinalizeWithRun(rec.JobID, func(*job.Run) (jobstore.Status, string, *int, error) {
		return jobstore.StatusCompleted, "", nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	inFlight := jm.TestSnapshot().NoticesInFlight
	if inFlight != 0 || jm.HasLiveRuns() {
		t.Fatal("finalized job must have no remaining producer signal")
	}
	if !pendingObserved || !enqueueObserved || s.peekNotifications() != 1 || !s.hasWakeableWork() {
		t.Fatal("job finalization must hand off to one queued notification")
	}
}

func TestCommunicateQuietYieldRefusalKeepsTheSessionAlive(t *testing.T) {
	t.Parallel()
	s, adapter := newExecutionSession(t)
	adapter.Script(
		respond(quietYieldResponse("comm-1", `{"content":"waiting on nothing","next":"log_quietly_and_end_turn"}`)),
		respond(agenttest.ToolCallResponse(communicateCallArgs("comm-2", map[string]any{"content": "done", "next": "send_and_end_turn"}))),
	)
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	communicates := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate)
	if len(communicates) != 1 || communicates[0].Communicate.CallID != "comm-2" {
		t.Fatalf("communicates = %+v; want exactly the done call from the correction round", communicates)
	}
}
