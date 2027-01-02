package agent

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// --- Goal engine wake-pending-dependents hold ---
//
// A goal continuation turn that only polls (read-only tools + the result tool)
// while the session owns work guaranteed to deliver a future wake — a running
// delegate, a non-detached background job — is WAITING, not stalling. Before
// the hold, three such turns in a row tripped the no-progress breaker and
// blocked the goal mid-wait, stranding multi-phase programs whose next phase
// was meant to start when the last delegate reported (the gate had stopped
// driving turns, and nothing else woke the session after the final
// communicate(end_turn=true)).
//
// The hold mirrors the ask_user hold (spec §5.3): while wake-pending
// dependents exist, a non-progressed continuation gate skips the no-progress
// fold AND does not re-arm; the notification machinery wakes the session, and
// the notification turn's own settle re-arms the goal. Dependents that can
// never deliver a wake — idle delegates awaiting delegate_send, detached
// processes — must NOT hold, or the goal strands the other way.

// seedSessionDelegate seeds one delegate owned by sess. running=true appends
// the run-started event (PhaseRunning: a report or terminal notification is
// guaranteed to wake the session); running=false leaves it created-but-never-
// started (PhaseIdle: no autonomous wake, must not hold the goal).
func seedSessionDelegate(t *testing.T, sess *Session, id string, running bool) {
	t.Helper()
	c := sess.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	evs := []delegatestore.Event{{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: id,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID: "child-" + id,
			TranscriptRef:  "local:child-" + id,
			OwnerSessionID: sess.ID(),
			Task:           "wake-pending hold test delegate",
			AgentType:      "general",
			ToolNameCeiling: []string{
				"communicate",
			},
			Resumable: true,
		}},
	}}
	if running {
		evs = append(evs, delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()))
	}
	if _, err := c.appendLocked(evs...); err != nil {
		t.Fatalf("seed delegate %s (running=%v): %v", id, running, err)
	}
}

// seedSessionRunningDelegate seeds the controller with one delegate owned by
// sess in PhaseRunning (created + run started), the state whose terminal or
// report notification is guaranteed to wake the session.
func seedSessionRunningDelegate(t *testing.T, sess *Session, id string) {
	t.Helper()
	seedSessionDelegate(t, sess, id, true)
}

// seedSessionIdleDelegate seeds a delegate that was created but never started:
// PhaseIdle delivers no autonomous wake, so it must not hold the goal.
func seedSessionIdleDelegate(t *testing.T, sess *Session, id string) {
	t.Helper()
	seedSessionDelegate(t, sess, id, false)
}

func attachDelegateController(t *testing.T, sess *Session) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 10, 10)
	c.rootRuntime = sess
	sess.delegateController = c
}

// newDelegateHoldSession builds a wired goal session owning one delegate in the
// requested run state, leaving session Close to the caller.
func newDelegateHoldSession(t *testing.T, id string, running bool) (*Session, *int) {
	t.Helper()
	sess := newGoalMethodSession(t)
	kicks := wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	if running {
		seedSessionRunningDelegate(t, sess, id)
	} else {
		seedSessionIdleDelegate(t, sess, id)
	}
	return sess, kicks
}

// newDrainDelegateHoldSession builds a session with scripted drain steps that
// owns one running delegate and the serve-loop callbacks.
func newDrainDelegateHoldSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, *int) {
	t.Helper()
	sess := newSession(t, withSteps(steps...))
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")
	kicks := wireKickAndNotify(sess)
	return sess, kicks
}

// newBackgroundHoldSession builds a wired goal session owning one running
// background shell job, leaving session Close to the caller.
func newBackgroundHoldSession(t *testing.T, jobID string) (*Session, *int) {
	t.Helper()
	sess := newGoalMethodSession(t)
	kicks := wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, jobID)
	return sess, kicks
}

// newQuietYieldSession builds a quiet-yield session with the verification job
// running and the serve-loop callbacks wired. A non-empty stateDir persists
// session metadata there; empty leaves the session without durable state.
func newQuietYieldSession(t *testing.T, stateDir string, steps ...func(llm.Request) llm.Response) (*Session, *int) {
	t.Helper()
	sess := newSession(t, withDir(t.TempDir()), withStateDir(stateDir), withSteps(steps...))
	kicks := wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_verify")
	return sess, kicks
}

// exhaustSilenceReminders advances a seeded running job past its automatic
// silence-reminder cap so only a progress watch with an undelivered wake or a
// lifecycle transition can sustain a goal hold.
func exhaustSilenceReminders(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil {
		t.Fatalf("precondition: job %s is not running", jobID)
	}
	reminders := jm.reminderRunLocked(run)
	at := run.Rec.StartedAt
	for range delivery.LongRunningJobMaxRemindersPerStretch {
		at = at.Add(delivery.LongRunningJobSilenceInterval)
		if !reminders.Fire(at).Fired {
			t.Fatalf("no reminder for %s at %v", jobID, at)
		}
	}
}

// --- Hold predicate across dependent kinds ---

func TestGoalHoldGateMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		setup          func(t *testing.T) *Session
		seedProgressed bool
		progressed     bool
		loops          int
		wantHold       bool
		wantSupervised *bool
		wantIters      int
		wantStreak     int
		after          func(t *testing.T, sess *Session)
	}{
		{
			name: "running delegate skips fold and rearm",
			setup: func(t *testing.T) *Session {
				s, _ := newDelegateHoldSession(t, "dlg_hold", true)
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 2,
			wantHold:       true,
			wantIters:      1,
		},
		{
			name: "progressed turn folds normally",
			setup: func(t *testing.T) *Session {
				s, _ := newDelegateHoldSession(t, "dlg_hold", true)
				return s
			},
			progressed: true,
			loops:      1,
			wantIters:  1,
		},
		{
			name: "idle delegate does not hold",
			setup: func(t *testing.T) *Session {
				s, _ := newDelegateHoldSession(t, "dlg_idle", false)
				return s
			},
			seedProgressed: true,
			loops:          1,
			wantIters:      2,
			wantStreak:     1,
		},
		{
			name: "watched running background job holds",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_hold")
				seedProgressWatch(t, s, "job_hold")
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 1,
			wantHold:       true,
			wantIters:      1,
		},
		{
			name: "quiet delivered progress watch does not hold",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_quiet")
				exhaustSilenceReminders(t, s, "job_quiet")
				seedProgressWatchState(t, s, "job_quiet", true, 0)
				return s
			},
			seedProgressed: true,
			loops:          1,
			wantSupervised: new(bool),
			wantIters:      2,
			wantStreak:     1,
		},
		{
			name: "undelivered output still holds",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_output")
				exhaustSilenceReminders(t, s, "job_output")
				seedJobOutputBytes(t, s, "job_output", 32)
				seedProgressWatchState(t, s, "job_output", true, 8)
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 1,
			wantHold:       true,
			wantSupervised: func() *bool { b := true; return &b }(),
			wantIters:      1,
		},
		{
			name: "stopping target still holds",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_stopping")
				exhaustSilenceReminders(t, s, "job_stopping")
				seedProgressWatchState(t, s, "job_stopping", true, 0)
				s.jobManager.mu.Lock()
				s.jobManager.runs.Get("job_stopping").StopStatus = jobstore.StatusCancelled
				s.jobManager.mu.Unlock()
				return s
			},
			wantSupervised: func() *bool { b := true; return &b }(),
		},
		{
			name: "unwatched background job holds until reminders exhausted",
			setup: func(t *testing.T) *Session {
				s, _ := newBackgroundHoldSession(t, "job_unwatched")
				return s
			},
			seedProgressed: true,
			loops:          goal.ProgressCheckNonMutatingTurns + 1,
			wantHold:       true,
			wantIters:      1,
			after: func(t *testing.T, sess *Session) {
				exhaustSilenceReminders(t, sess, "job_unwatched")
				if _, ok := sess.armGoalContinuation(false, true); !ok {
					t.Fatal("once automatic silence reminders are exhausted, an unwatched silent shell must fold and re-arm")
				}
				if snap := goalSnapshot(t, sess); snap.Iterations != 2 || snap.NoProgressStreak != 1 {
					t.Fatalf("snapshot after exhausted silence reminders = %+v, want Iterations=2 NoProgressStreak=1", snap)
				}
			},
		},
		{
			name: "no notify func does not hold",
			setup: func(t *testing.T) *Session {
				s := newGoalMethodSession(t)
				s.SetKickFunc(func(string) {})
				attachDelegateController(t, s)
				seedSessionRunningDelegate(t, s, "dlg_hold")
				return s
			},
			loops:      1,
			wantIters:  1,
			wantStreak: 1,
		},
		{
			name: "no kick func does not hold",
			setup: func(t *testing.T) *Session {
				s := newGoalMethodSession(t)
				attachDelegateController(t, s)
				seedSessionRunningDelegate(t, s, "dlg_hold")
				return s
			},
			loops:      1,
			wantIters:  1,
			wantStreak: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := tc.setup(t)
			defer sess.Close()
			if tc.wantSupervised != nil {
				if got := sess.jobManager.hasSupervisedRunningJobs(); got != *tc.wantSupervised {
					t.Fatalf("hasSupervisedRunningJobs() = %v, want %v", got, *tc.wantSupervised)
				}
			}
			if tc.loops == 0 {
				return
			}
			sess.getOrCreateGoalStore().Set("gate matrix goal", time.Now())
			if tc.seedProgressed {
				if _, ok := sess.armGoalContinuation(true, true); !ok {
					t.Fatal("progressed continuation should keep the goal active")
				}
			}
			for i := range tc.loops {
				prompt, ok := sess.armGoalContinuation(tc.progressed, true)
				if tc.wantHold && (ok || prompt != "") {
					t.Fatalf("gate %d = (%q, %v), want held", i, prompt, ok)
				}
				if !tc.wantHold && (!ok || prompt == "") {
					t.Fatalf("gate %d = (%q, %v), want continue", i, prompt, ok)
				}
			}
			snap := goalSnapshot(t, sess)
			if snap.Status != goal.StatusActive || snap.Iterations != tc.wantIters || snap.NoProgressStreak != tc.wantStreak {
				t.Fatalf("snapshot = %+v, want active Iterations=%d NoProgressStreak=%d", snap, tc.wantIters, tc.wantStreak)
			}
			if tc.after != nil {
				tc.after(t, sess)
			}
		})
	}
}

// seedProgressWatchState installs a progress-interval watch on a job with the
// delivery state given.
func seedProgressWatchState(t *testing.T, sess *Session, jobID string, tickFired bool, lastTickOutputBytes int64) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := &watchConfig{target: jobID, progressIntervalMS: 120000}
	if tickFired {
		cfg.clock.RecordTick(watch.TickDecision{Fire: true}, time.Time{}, lastTickOutputBytes)
	}
	jm.watches.Put(watchKey{VisibleSessionID: sess.ID(), Target: jobID}, cfg)
}

func seedJobOutputBytes(t *testing.T, sess *Session, jobID string, n int) {
	t.Helper()
	jm := sess.jobManager
	output, err := jobstore.OpenOutputNoSync(filepath.Join(t.TempDir(), jobID+".log"), job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output for %s: %v", jobID, err)
	}
	if _, err := output.Append(bytes.Repeat([]byte("x"), n)); err != nil {
		t.Fatalf("append %d bytes to %s: %v", n, jobID, err)
	}
	jm.mu.Lock()
	run := jm.runs.Get(jobID)
	if run == nil {
		jm.mu.Unlock()
		t.Fatalf("precondition: job %s is not running", jobID)
	}
	run.Output = output
	jm.mu.Unlock()
}

// --- Idle settle consumes or releases the hold ---

func TestGoalHoldSettleAndVoid(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		delegate  bool
		seedHeld  bool
		wantKick  bool
		wantKicks int
	}{
		{name: "suppresses kick while held and pending", delegate: true, seedHeld: true},
		{name: "kicks once dependents drain", seedHeld: true, wantKick: true, wantKicks: 1},
		{name: "kicks without hold despite dependents", delegate: true, wantKick: true, wantKicks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var sess *Session
			var kicks *int
			if tc.delegate {
				sess, kicks = newDelegateHoldSession(t, "dlg_hold", true)
			} else {
				sess = newGoalMethodSession(t)
				kicks = wireKickAndNotify(sess)
			}
			defer sess.Close()
			sess.getOrCreateGoalStore().Set("held goal", time.Now())
			if tc.seedHeld {
				sess.mu.Lock()
				sess.goal.SetDependentsHeldLocked(true)
				sess.mu.Unlock()
			}
			if got := sess.settleGoalOnIdle(); got != tc.wantKick || *kicks != tc.wantKicks {
				t.Fatalf("settleGoalOnIdle() = %v kicks=%d, want %v/%d", got, *kicks, tc.wantKick, tc.wantKicks)
			}
			sess.mu.Lock()
			held := sess.goal.DependentsHeldLocked()
			sess.mu.Unlock()
			if held {
				t.Fatal("settle must consume the hold flag")
			}
		})
	}

	t.Run("SetGoal voids pending hold", func(t *testing.T) {
		t.Parallel()
		sess := newGoalMethodSession(t)
		defer sess.Close()
		wireKickAndNotify(sess)
		sess.mu.Lock()
		sess.goal.SetDependentsHeldLocked(true)
		sess.mu.Unlock()
		if _, err := sess.SetGoal(context.Background(), "new objective"); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}
		sess.mu.Lock()
		held := sess.goal.DependentsHeldLocked()
		sess.mu.Unlock()
		if held {
			t.Fatal("SetGoal must clear a pending dependents hold")
		}
	})
}

// --- Full drain-loop continuation and notification completion ---

// TestGoalHoldContinuationWaitsOnRunningDelegate drives the full drain loop:
// a communicate-only (no-progress) continuation turn with a running delegate
// must end the session idle with the goal active and unfolded — before the
// hold, three such turns blocked the goal mid-wait.
func TestGoalHoldContinuationWaitsOnRunningDelegate(t *testing.T) {
	t.Parallel()
	sess, kicks := newDrainDelegateHoldSession(t,
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "delegates still running"))
		},
		func(req llm.Request) llm.Response {
			t.Fatalf("reached a second LLM call: a held goal must not drive another continuation while dependents run")
			return llm.Response{}
		},
	)
	sess.getOrCreateGoalStore().Set("triage the fleet", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusActive || snap.Iterations != 0 || snap.NoProgressStreak != 0 {
		t.Fatalf("snapshot = %+v, want active and unfolded after a held wait-turn", snap)
	}
	if *kicks != 0 {
		t.Fatalf("kicks = %d, want 0 (the settle must not re-kick past the wait)", *kicks)
	}
}

// TestGoalHoldNotificationTurnRearmsGoal pins the resume half end to end:
// after the hold parks the session, the next notification turn's settle
// re-arms the goal (kick) so the program continues when reports land.
func TestGoalHoldNotificationTurnRearmsGoal(t *testing.T) {
	t.Parallel()
	sess, kicks := newDrainDelegateHoldSession(t,
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "waiting"))
		},
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "batch adjudicated"))
		},
	)
	sess.getOrCreateGoalStore().Set("triage the fleet", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("continuation: %v", err)
	}
	if *kicks != 0 {
		t.Fatalf("kicks after the held continuation = %d, want 0", *kicks)
	}

	sess.enqueueJobNotification(delivery.WatchNotification("job_batch1", "output_match: done"))
	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if *kicks != 1 {
		t.Fatalf("kicks after the notification turn = %d, want 1 (the goal must re-arm when reports land)", *kicks)
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
		t.Fatalf("goal status = %q, want active", snap.Status)
	}
}

// --- Quiet yield while dependents run ---

// TestGoalHoldQuietYieldParksActiveGoal pins that an explicit quiet yield
// (communicate next="log_quietly_and_end_turn") parks an active goal
// immediately whenever wake-pending dependents exist — across progressed
// continuations (while still folding and persisting the turn's progress),
// standalone notification turns, and user-input turns.
func TestGoalHoldQuietYieldParksActiveGoal(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on verification job","next":"log_quietly_and_end_turn"}`

	tests := []struct {
		name           string
		kind           EntryKind
		input          string
		enqueueNotif   bool
		makeSteps      func(t *testing.T) []func(llm.Request) llm.Response
		wantIterations int
	}{
		{
			name:  "progressed continuation folds persists and parks",
			kind:  EntryContinuation,
			input: "continue toward the goal",
			makeSteps: func(t *testing.T) []func(llm.Request) llm.Response {
				return []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "updated"))
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("q1", quietArgs)
					},
					func(llm.Request) llm.Response {
						t.Fatalf("reached a second turn after progressed quiet yield: goal must park while background work runs")
						return llm.Response{}
					},
				}
			},
			wantIterations: 1,
		},
		{
			name:         "standalone notification quiet yield parks",
			kind:         EntryNotification,
			enqueueNotif: true,
			makeSteps: func(t *testing.T) []func(llm.Request) llm.Response {
				return []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return quietYieldResponse("q1", quietArgs)
					},
					func(llm.Request) llm.Response {
						t.Fatalf("reached a second turn after notification quiet yield: goal must park while background work runs")
						return llm.Response{}
					},
				}
			},
			wantIterations: 0,
		},
		{
			name:  "user input quiet yield parks",
			kind:  EntryUserInput,
			input: "wait for the running job",
			makeSteps: func(t *testing.T) []func(llm.Request) llm.Response {
				return []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response {
						return quietYieldResponse("q1", quietArgs)
					},
					func(llm.Request) llm.Response {
						t.Fatalf("reached a second turn after user-input quiet yield: goal must park while background work runs")
						return llm.Response{}
					},
				}
			},
			wantIterations: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			sess, kicks := newQuietYieldSession(t, stateDir, tc.makeSteps(t)...)
			sess.getOrCreateGoalStore().Set("verify the patch", time.Now())
			if tc.enqueueNotif {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInputKind(ctx, tc.input, nil, tc.kind); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}

			snap := goalSnapshot(t, sess)
			if snap.Status != goal.StatusActive || snap.Iterations != tc.wantIterations || snap.NoProgressStreak != 0 {
				t.Fatalf("snapshot = %+v, want active Iterations=%d NoProgressStreak=0", snap, tc.wantIterations)
			}
			if *kicks != 0 {
				t.Fatalf("kicks = %d, want 0 while background job is wake-pending", *kicks)
			}
			if tc.wantIterations > 0 {
				meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
				if err != nil {
					t.Fatalf("LoadSessionMeta: %v", err)
				}
				if meta.Goal == nil || meta.Goal.Iterations != tc.wantIterations {
					t.Fatalf("persisted goal = %+v, want Iterations=%d", meta.Goal, tc.wantIterations)
				}
			}
		})
	}
}

// TestGoalHoldInterleavedNotificationQuietYieldDropsDeferredContinuation pins
// that when a continuation defers its next turn behind an interleaved
// notification and that notification turn explicitly yields quietly while a
// live background job runs, the stale deferred continuation is dropped instead
// of firing immediately, a subsequent redundant empty EntryNotification wake
// (queued by notifyFunc before the inline drain consumed the notice) preserves
// the hold while the job still runs, and either a real loud notification turn
// or the job draining resumes the goal.
func TestGoalHoldInterleavedNotificationQuietYieldDropsDeferredContinuation(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on new background run","next":"log_quietly_and_end_turn"}`

	t.Run("empty wake preserves hold until real loud notification resumes goal", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
			},
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
				return agenttest.ToolCallResponse(communicateCall("c1", "step 1 done"))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "real notification handled"))
			},
		)
		sess.getOrCreateGoalStore().Set("ship and verify", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusActive || snap.Iterations != 1 || snap.NoProgressStreak != 0 {
			t.Fatalf("snapshot = %+v, want active Iterations=1 NoProgressStreak=0", snap)
		}
		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 after interleaved notification quiet yield", *kicks)
		}

		// Simulate the daemon processing the EntryNotification wake that
		// enqueueJobNotification queued before the inline drain consumed it.
		if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("redundant empty notification wake: %v", err)
		}
		if *kicks != 0 {
			t.Fatalf("kicks after redundant empty notification wake = %d, want 0 while job_verify still runs", *kicks)
		}

		// A real notification turn replying loudly clears the parked hold and re-arms.
		sess.enqueueJobNotification(delivery.WatchNotification("job_verify", "output_match: ready"))
		if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("real notification turn: %v", err)
		}
		if *kicks != 1 {
			t.Fatalf("kicks after real loud notification turn = %d, want 1", *kicks)
		}
	})

	t.Run("empty wake kicks once dependents have drained", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
			},
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
				return agenttest.ToolCallResponse(communicateCall("c1", "step 1 done"))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			},
		)
		sess.getOrCreateGoalStore().Set("ship and verify", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 while job_verify runs", *kicks)
		}

		sess.jobManager.mu.Lock()
		sess.jobManager.runs.Remove("job_verify")
		sess.jobManager.mu.Unlock()

		if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("empty notification wake after drain: %v", err)
		}
		if *kicks != 1 {
			t.Fatalf("kicks after dependents drained = %d, want 1", *kicks)
		}
	})
}

// TestGoalHoldQuietYieldOneShotContinuesInline pins the one-shot boundary:
// without kickFunc/notifyFunc wired, quiet yield must not park and strand an
// active goal that relies on the drain's inline continuation chain.
func TestGoalHoldQuietYieldOneShotContinuesInline(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on verification","next":"log_quietly_and_end_turn"}`

	sess := newSession(t, withDir(t.TempDir()), withSteps(
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("q1", quietArgs)
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "goal done"))
		},
	))
	seedRunningBackgroundJob(t, sess, "job_verify")
	sess.getOrCreateGoalStore().Set("one-shot verify", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
		t.Fatalf("goal status = %q, want complete (one-shot run must continue inline)", snap.Status)
	}
}

// TestGoalHoldInterleavedNotificationNormalReplyRearmsAfterQuietYield ensures
// that a hold recorded by a quiet-yielding continuation clears once a real
// interleaved notification turn is admitted (so a loud reply re-arms the goal),
// while a filtered no-op notification (such as a cleared timer tick) preserves
// the hold while dependents still owe a wake.
func TestGoalHoldInterleavedNotificationNormalReplyRearmsAfterQuietYield(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on verification","next":"log_quietly_and_end_turn"}`

	t.Run("admitted loud notification reply clears hold and rearms", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "handled notification, ready to continue"))
			},
		)
		sess.getOrCreateGoalStore().Set("verify and continue", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if *kicks != 1 {
			t.Fatalf("kicks = %d, want 1 (prior quiet-yield hold must not leak past a normal notification reply)", *kicks)
		}
	})

	t.Run("filtered cleared-timer notification preserves hold", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess, kicks := newQuietYieldSession(t, "",
			func(llm.Request) llm.Response {
				staleTick := delivery.WatchNotification("self", "timer")
				staleTick.WatchID = "watch_cleared_timer"
				sess.enqueueJobNotification(staleTick)
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				t.Fatalf("filtered cleared-timer notification must not admit a model turn")
				return llm.Response{}
			},
		)
		sess.getOrCreateGoalStore().Set("verify and wait", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 (filtered cleared-timer tick must preserve quiet-yield hold while job_verify runs)", *kicks)
		}
	})
}

// --- External progress resets the streak ---

// TestGoalExternalProgressResetsNoProgressStreak pins that real mutating work
// performed inside a non-continuation turn (EntryNotification or
// EntryUserInput) resets an active goal's accumulated NoProgressStreak and
// persists the reset without advancing Iterations, while non-mutating
// notifications leave the streak untouched.
func TestGoalExternalProgressResetsNoProgressStreak(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on next verification run","next":"log_quietly_and_end_turn"}`

	tests := []struct {
		name       string
		kind       EntryKind
		input      string
		mutate     bool
		wantStreak int
	}{
		{
			name:       "mutating notification resets streak without bumping iterations",
			kind:       EntryNotification,
			mutate:     true,
			wantStreak: 0,
		},
		{
			name:       "non-mutating notification preserves streak",
			kind:       EntryNotification,
			mutate:     false,
			wantStreak: goal.ProgressCheckNonMutatingTurns - 1,
		},
		{
			name:       "mutating user input resets streak without bumping iterations",
			kind:       EntryUserInput,
			input:      "apply the fix and wait",
			mutate:     true,
			wantStreak: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			var steps []func(llm.Request) llm.Response
			if tc.mutate {
				steps = append(steps, func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(writeFileCall("w1", "fix.txt", "patched"))
				})
			}
			steps = append(steps, func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			})
			sess, _ := newQuietYieldSession(t, stateDir, steps...)

			store := sess.getOrCreateGoalStore()
			now := time.Now()
			store.Set("fix failing UI checks", now)
			store.RecordContinuation(true, now)
			for range goal.ProgressCheckNonMutatingTurns - 1 {
				store.RecordContinuation(false, now)
			}
			wantIters := 1 + (goal.ProgressCheckNonMutatingTurns - 1)
			if before := goalSnapshot(t, sess); before.Iterations != wantIters || before.NoProgressStreak != goal.ProgressCheckNonMutatingTurns-1 {
				t.Fatalf("precondition snapshot = %+v, want Iterations=%d NoProgressStreak=%d", before, wantIters, goal.ProgressCheckNonMutatingTurns-1)
			}

			if tc.kind == EntryNotification {
				sess.enqueueJobNotification(delivery.WatchNotification("job_prev", "output_match: done"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInputKind(ctx, tc.input, nil, tc.kind); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}

			snap := goalSnapshot(t, sess)
			if snap.Status != goal.StatusActive || snap.Iterations != wantIters || snap.NoProgressStreak != tc.wantStreak {
				t.Fatalf("snapshot = %+v, want active Iterations=%d NoProgressStreak=%d", snap, wantIters, tc.wantStreak)
			}
			meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
			if err != nil {
				t.Fatalf("LoadSessionMeta: %v", err)
			}
			if meta.Goal == nil || meta.Goal.NoProgressStreak != tc.wantStreak || meta.Goal.Iterations != wantIters {
				t.Fatalf("persisted goal = %+v, want Iterations=%d NoProgressStreak=%d", meta.Goal, wantIters, tc.wantStreak)
			}
		})
	}
}
