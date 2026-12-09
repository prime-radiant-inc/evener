package agent

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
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

// seedRunningBackgroundJob registers one live owned background shell job in the
// job manager. Detached processes deliberately stay out of jm.running, so any
// background entry here carries both automatic silence reminders and a
// guaranteed terminal notification.
func seedRunningBackgroundJob(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.running[jobID] = &runningJob{
		rec: &jobstore.JobRecord{
			JobID:          jobID,
			Type:           jobstore.JobShell,
			Status:         jobstore.StatusRunning,
			Background:     true,
			OwnerSessionID: sess.ID(),
			StartedAt:      jm.now(),
		},
		done: make(chan struct{}),
	}
}

// exhaustSilenceReminders advances a seeded running job past its automatic
// silence-reminder cap so only a progress watch with an undelivered wake or a
// lifecycle transition can sustain a goal hold.
func exhaustSilenceReminders(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.running[jobID]
	if run == nil {
		t.Fatalf("precondition: job %s is not running", jobID)
	}
	run.silentRemindersSent = longRunningJobMaxRemindersPerStretch
}

// seedProgressWatch installs an active progress-interval watch on a job, the
// shape that keeps waking the session with periodic ticks even if the job
// never exits — the supervised-job contract the goal hold counts on.
func seedProgressWatch(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.watches[watchKey{VisibleSessionID: sess.ID(), Target: jobID}] = &watchConfig{
		target:             jobID,
		progressIntervalMS: 120000,
	}
}

// wireKickAndNotify mirrors serve.go's bridgeSession pairing: the idle kick and
// the notification wake are always installed together, and the goal hold
// legitimately depends on both.
func wireKickAndNotify(sess *Session) *int {
	kicks := 0
	sess.SetKickFunc(func(string) { kicks++ })
	sess.SetNotifyFunc(func() {})
	return &kicks
}

func goalSnapshot(t *testing.T, sess *Session) goal.Snapshot {
	t.Helper()
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok {
		t.Fatal("precondition: a goal should be set")
	}
	return snap
}

// TestGoalHoldRunningDelegateSkipsFoldAndRearm pins the core hold: a
// non-progressed continuation gate with a running delegate neither folds into
// the no-progress breaker nor re-arms — no matter how many times it is asked.
func TestGoalHoldRunningDelegateSkipsFoldAndRearm(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")

	sess.getOrCreateGoalStore().Set("wait for the triage fleet", time.Now())
	// One progressed fold so the two-tier breaker is in its strict regime
	// (NoProgressLimit, not NeverProgressedLimit).
	if _, ok := sess.armGoalContinuation(context.Background(), true, true, false); !ok {
		t.Fatal("progressed continuation should keep the goal active")
	}

	for i := range goal.ProgressCheckNonMutatingTurns + 2 {
		prompt, ok := sess.armGoalContinuation(context.Background(), false, true, false)
		if ok || prompt != "" {
			t.Fatalf("held gate %d = (%q, %v), want (\"\", false): waiting on a running delegate must not re-arm", i, prompt, ok)
		}
	}
	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusActive {
		t.Fatalf("goal status = %q, want active: waiting on wake-pending dependents is not stalling", snap.Status)
	}
	if snap.Iterations != 1 || snap.NoProgressStreak != 0 {
		t.Fatalf("snapshot = %+v, want Iterations=1 NoProgressStreak=0 (held turns must not fold)", snap)
	}
}

// TestGoalHoldProgressedTurnFoldsNormally pins the ordering: a continuation
// that made a mutating call folds (and resets the streak) even while
// dependents run — the hold only shields non-progress turns.
func TestGoalHoldProgressedTurnFoldsNormally(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")

	sess.getOrCreateGoalStore().Set("interleave fix waves", time.Now())
	prompt, ok := sess.armGoalContinuation(context.Background(), true, true, false)
	if !ok || prompt == "" {
		t.Fatal("progressed continuation with dependents must fold and re-arm normally")
	}
	snap := goalSnapshot(t, sess)
	if snap.Iterations != 1 || snap.NoProgressStreak != 0 || snap.Status != goal.StatusActive {
		t.Fatalf("snapshot = %+v, want one progressed fold, active goal", snap)
	}
}

// TestGoalHoldIdleDelegateDoesNotHold pins the exclusion: an idle delegate
// (reported, awaiting delegate_send) delivers no autonomous wake, so the gate
// must fold normally — otherwise the goal strands with no wake source.
func TestGoalHoldIdleDelegateDoesNotHold(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	seedSessionIdleDelegate(t, sess, "dlg_idle")

	sess.getOrCreateGoalStore().Set("no wake will come", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), true, true, false); !ok {
		t.Fatal("progressed continuation should keep the goal active")
	}
	if _, ok := sess.armGoalContinuation(context.Background(), false, true, false); !ok {
		t.Fatal("non-progressed continuation with only an idle delegate must fold and re-arm (no hold)")
	}
	snap := goalSnapshot(t, sess)
	if snap.Iterations != 2 || snap.NoProgressStreak != 1 {
		t.Fatalf("snapshot = %+v, want the no-progress turn folded (streak 1)", snap)
	}
}

// TestGoalHoldRunningBackgroundJobHolds pins the job half of the predicate: a
// live jm.running entry covered by a progress-interval watch keeps waking the
// session with periodic ticks even if the job never exits, so holding the
// goal on it is liveness-safe.
func TestGoalHoldRunningBackgroundJobHolds(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_hold")
	seedProgressWatch(t, sess, "job_hold")

	sess.getOrCreateGoalStore().Set("wait for the build", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), true, true, false); !ok {
		t.Fatal("progressed continuation should keep the goal active")
	}
	for i := range goal.ProgressCheckNonMutatingTurns + 1 {
		if prompt, ok := sess.armGoalContinuation(context.Background(), false, true, false); ok || prompt != "" {
			t.Fatalf("gate %d with a watched running job = (%q, %v), want held", i, prompt, ok)
		}
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
		t.Fatalf("goal status = %q, want active while a watched background job runs", snap.Status)
	}
}

// seedProgressWatchState installs a progress-interval watch on a job with the
// delivery state given, which is what decides whether its next tick can still
// wake the session: a watch that never delivered, or one that delivered with
// output still to report, can; one that delivered over a target that has
// written nothing since cannot, because its next tick coalesces.
func seedProgressWatchState(t *testing.T, sess *Session, jobID string, tickFired bool, lastTickOutputBytes int64) {
	t.Helper()
	jm := sess.jobManager
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.watches[watchKey{VisibleSessionID: sess.ID(), Target: jobID}] = &watchConfig{
		target:              jobID,
		progressIntervalMS:  120000,
		tickFired:           tickFired,
		lastTickOutputBytes: lastTickOutputBytes,
	}
}

// seedJobOutputBytes gives a seeded running job an output stream holding n
// bytes, the length runOutputBytesLocked reports and a progress tick compares
// against its delivered baseline.
func seedJobOutputBytes(t *testing.T, sess *Session, jobID string, n int) {
	t.Helper()
	jm := sess.jobManager
	output, err := jobstore.OpenOutputNoSync(filepath.Join(t.TempDir(), jobID+".log"), maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output for %s: %v", jobID, err)
	}
	if _, err := output.Append(bytes.Repeat([]byte("x"), n)); err != nil {
		t.Fatalf("append %d bytes to %s: %v", n, jobID, err)
	}
	jm.mu.Lock()
	run := jm.running[jobID]
	if run == nil {
		jm.mu.Unlock()
		t.Fatalf("precondition: job %s is not running", jobID)
	}
	run.output = output
	jm.mu.Unlock()
}

// TestGoalHoldQuietDeliveredProgressWatchDoesNotHold pins the liveness boundary
// after automatic silence reminders have capped out: once no automatic silence
// reminder remains, a progress watch that already delivered over a silent job
// has no tick left that reaches the model — every later tick coalesces — so the
// gate must fold and re-arm rather than park the goal forever.
func TestGoalHoldQuietDeliveredProgressWatchDoesNotHold(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_quiet")
	exhaustSilenceReminders(t, sess, "job_quiet")
	seedProgressWatchState(t, sess, "job_quiet", true, 0)

	if got := sess.jobManager.hasSupervisedRunningJobs(); got {
		t.Fatal("a delivered progress watch over a silent job with exhausted silence reminders reported a guaranteed wake")
	}
	sess.getOrCreateGoalStore().Set("wait for the build", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), true, true, false); !ok {
		t.Fatal("progressed continuation should keep the goal active")
	}
	if _, ok := sess.armGoalContinuation(context.Background(), false, true, false); !ok {
		t.Fatal("non-progressed continuation with only a quiet delivered watch must fold and re-arm (no hold)")
	}
	snap := goalSnapshot(t, sess)
	if snap.Iterations != 2 || snap.NoProgressStreak != 1 {
		t.Fatalf("snapshot = %+v, want the no-progress turn folded (streak 1)", snap)
	}
}

// The boundary in the other direction: even after automatic silence reminders
// cap out, a watch that already delivered still holds while its target has
// output it has not reported yet, because that tick is certain to fire.
func TestGoalHoldUndeliveredOutputStillHolds(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_output")
	exhaustSilenceReminders(t, sess, "job_output")
	seedJobOutputBytes(t, sess, "job_output", 32)
	seedProgressWatchState(t, sess, "job_output", true, 8)

	if !sess.jobManager.hasSupervisedRunningJobs() {
		t.Fatal("a watch with output it has not delivered reported no guaranteed wake")
	}
	sess.getOrCreateGoalStore().Set("wait for the build", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), true, true, false); !ok {
		t.Fatal("progressed continuation should keep the goal active")
	}
	for i := range goal.ProgressCheckNonMutatingTurns + 1 {
		if prompt, ok := sess.armGoalContinuation(context.Background(), false, true, false); ok || prompt != "" {
			t.Fatalf("gate %d with undelivered output = (%q, %v), want held", i, prompt, ok)
		}
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
		t.Fatalf("goal status = %q, want active while a watch still has output to report", snap.Status)
	}
}

// A target in transition owes a terminal completion notification even after
// automatic silence reminders cap out and any progress watch is quiet.
func TestGoalHoldStoppingTargetStillHolds(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_stopping")
	exhaustSilenceReminders(t, sess, "job_stopping")
	seedProgressWatchState(t, sess, "job_stopping", true, 0)
	jm := sess.jobManager
	jm.mu.Lock()
	jm.running["job_stopping"].stopStatus = jobstore.StatusCancelled
	jm.mu.Unlock()

	if !sess.jobManager.hasSupervisedRunningJobs() {
		t.Fatal("a stopping target reported no guaranteed wake, want the transition wake")
	}
}

// TestGoalHoldUnwatchedBackgroundJobHolds pins that an unwatched owned
// background shell holds an active goal while automatic silence reminders
// remain, and stops holding once the silent stretch exhausts its automatic
// reminder cap without a watch guaranteeing another wake.
func TestGoalHoldUnwatchedBackgroundJobHolds(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	seedRunningBackgroundJob(t, sess, "job_unwatched")

	sess.getOrCreateGoalStore().Set("wait for the build", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), true, true, false); !ok {
		t.Fatal("progressed continuation should keep the goal active")
	}
	for i := range goal.ProgressCheckNonMutatingTurns + 1 {
		if prompt, ok := sess.armGoalContinuation(context.Background(), false, true, false); ok || prompt != "" {
			t.Fatalf("gate %d with unwatched background shell = (%q, %v), want held", i, prompt, ok)
		}
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Iterations != 1 || snap.NoProgressStreak != 0 {
		t.Fatalf("snapshot while background shell is supervised = %+v, want active Iterations=1 NoProgressStreak=0", snap)
	}

	exhaustSilenceReminders(t, sess, "job_unwatched")
	if _, ok := sess.armGoalContinuation(context.Background(), false, true, false); !ok {
		t.Fatal("once automatic silence reminders are exhausted, an unwatched silent shell must fold and re-arm")
	}
	if snap := goalSnapshot(t, sess); snap.Iterations != 2 || snap.NoProgressStreak != 1 {
		t.Fatalf("snapshot after exhausted silence reminders = %+v, want Iterations=2 NoProgressStreak=1", snap)
	}
}

// TestGoalHoldForegroundKeptSyncShellDoesNotHold ensures a non-background
// shell still in jm.running (such as a foreground shell retrying
// finalizeKeptSync) does not hold the goal, because it arms neither automatic
// silence reminders nor an owner completion notification.
func TestGoalHoldForegroundKeptSyncShellDoesNotHold(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)
	jm := sess.jobManager
	jm.mu.Lock()
	jm.running["job_sync"] = &runningJob{
		rec: &jobstore.JobRecord{
			JobID:          "job_sync",
			Type:           jobstore.JobShell,
			Status:         jobstore.StatusRunning,
			Background:     false,
			OwnerSessionID: sess.ID(),
			StartedAt:      jm.now(),
		},
		done: make(chan struct{}),
	}
	jm.mu.Unlock()

	if sess.jobManager.hasSupervisedRunningJobs() {
		t.Fatal("non-background shell in jm.running must not hold the goal")
	}
}

// TestGoalHoldNoNotifyFuncDoesNotHold pins the pairing precondition: the
// hold's liveness depends on the notification wake (serve.go wires it
// alongside the kick), so with only the kick wired the gate must fold as
// before rather than park the goal on a wake that can never arrive.
func TestGoalHoldNoNotifyFuncDoesNotHold(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	sess.SetKickFunc(func(string) {})
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")

	sess.getOrCreateGoalStore().Set("kick but no notify", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), false, true, false); !ok {
		t.Fatal("with notifyFunc unset the gate must not hold")
	}
	if snap := goalSnapshot(t, sess); snap.Iterations != 1 || snap.NoProgressStreak != 1 {
		t.Fatalf("snapshot = %+v, want the no-progress turn folded", snap)
	}
}

// TestGoalHoldNoKickFuncDoesNotHold pins the one-shot boundary: with no kick
// callback (e.g. `evener run`), the goal advances only through the drain's
// defer chain, so the gate must keep folding and re-arming exactly as before
// — holding there would strand the goal after the first notification.
func TestGoalHoldNoKickFuncDoesNotHold(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")

	sess.getOrCreateGoalStore().Set("one-shot run", time.Now())
	if _, ok := sess.armGoalContinuation(context.Background(), false, true, false); !ok {
		t.Fatal("with kickFunc unset the gate must not hold: the defer chain is the only driver")
	}
	if snap := goalSnapshot(t, sess); snap.Iterations != 1 || snap.NoProgressStreak != 1 {
		t.Fatalf("snapshot = %+v, want the no-progress turn folded", snap)
	}
}

// TestGoalHoldSettleSuppressesKickWhileDependentsPending pins the settle half
// of the hold: when the gate just held (flag set) and dependents still pend,
// the idle-settle must not immediately re-kick the same goal past the wait.
func TestGoalHoldSettleSuppressesKickWhileDependentsPending(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	kicks := wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")
	sess.getOrCreateGoalStore().Set("held goal", time.Now())

	sess.mu.Lock()
	sess.goalDependentsHeld = true
	sess.mu.Unlock()

	if sess.settleGoalOnIdle() {
		t.Fatal("settle after a hold with dependents still pending must not kick")
	}
	if *kicks != 0 {
		t.Fatalf("kicks = %d, want 0 while the hold stands", *kicks)
	}
	sess.mu.Lock()
	held := sess.goalDependentsHeld
	sess.mu.Unlock()
	if held {
		t.Fatal("the settle must consume the hold flag")
	}
}

// TestGoalHoldSettleKicksOnceDependentsDrain pins the liveness re-check: a
// stale hold (the last delegate terminated between the gate read and the
// settle, its notification already queued) must not strand the goal — the
// settle recomputes the predicate and kicks.
func TestGoalHoldSettleKicksOnceDependentsDrain(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	kicks := wireKickAndNotify(sess)
	sess.getOrCreateGoalStore().Set("held goal", time.Now())

	sess.mu.Lock()
	sess.goalDependentsHeld = true
	sess.mu.Unlock()

	if !sess.settleGoalOnIdle() {
		t.Fatal("settle after a hold whose dependents are gone must kick the goal back in")
	}
	if *kicks != 1 {
		t.Fatalf("kicks = %d, want 1 once no wake-pending dependents remain", *kicks)
	}
}

// TestGoalHoldSettleWithoutHoldKicksDespiteDependents pins the notification
// path: a settle that did NOT just hold (flag clear — e.g. after a
// notification turn) kicks the goal normally even though dependents still
// run, so adjudication follow-up work can continue between reports.
func TestGoalHoldSettleWithoutHoldKicksDespiteDependents(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	kicks := wireKickAndNotify(sess)
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")
	sess.getOrCreateGoalStore().Set("adjudicate batch", time.Now())

	if !sess.settleGoalOnIdle() {
		t.Fatal("a settle that did not just hold must kick even with dependents running")
	}
	if *kicks != 1 {
		t.Fatalf("kicks = %d, want 1", *kicks)
	}
}

// TestGoalHoldSetGoalVoidsPendingHold: a fresh objective invalidates a
// pending hold — the retargeted goal must not inherit the old goal's wait.
func TestGoalHoldSetGoalVoidsPendingHold(t *testing.T) {
	t.Parallel()
	sess := newGoalMethodSession(t)
	defer sess.Close()
	wireKickAndNotify(sess)

	sess.mu.Lock()
	sess.goalDependentsHeld = true
	sess.mu.Unlock()

	if _, err := sess.SetGoal(context.Background(), "new objective"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	sess.mu.Lock()
	held := sess.goalDependentsHeld
	sess.mu.Unlock()
	if held {
		t.Fatal("SetGoal must clear a pending dependents hold (the new objective never waited)")
	}
}

// TestGoalHoldContinuationWaitsOnRunningDelegate drives the full drain loop:
// a communicate-only (no-progress) continuation turn with a running delegate
// must end the session idle with the goal active and unfolded — before the
// hold, three such turns blocked the goal mid-wait.
func TestGoalHoldContinuationWaitsOnRunningDelegate(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "delegates still running"))
		},
		func(req llm.Request) llm.Response {
			t.Fatalf("reached a second LLM call: a held goal must not drive another continuation while dependents run")
			return llm.Response{}
		},
	))
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")

	kicks := wireKickAndNotify(sess)
	sess.getOrCreateGoalStore().Set("triage the fleet", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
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
	sess := newSession(t, withSteps(
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "waiting"))
		},
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "batch adjudicated"))
		},
	))
	attachDelegateController(t, sess)
	seedSessionRunningDelegate(t, sess, "dlg_hold")

	kicks := wireKickAndNotify(sess)
	sess.getOrCreateGoalStore().Set("triage the fleet", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("continuation: %v", err)
	}
	if *kicks != 0 {
		t.Fatalf("kicks after the held continuation = %d, want 0", *kicks)
	}

	sess.enqueueJobNotification(watchNotification("job_batch1", "output_match: done"))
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

// TestGoalBreakerSystemTurnAppendedOnce pins the visibility companion: when
// the no-progress breaker fires, one steering turn records the stall in the
// transcript (and the live context). Before this, the block existed only in
// meta.json and the live event stream — the transcript showed a session that
// simply stopped. The note rides the steering channel (user-role), not a
// system-role message, so provider adapters cannot fold it into persistent
// system instructions and the appwire projection carries it on reload.
func TestGoalBreakerSystemTurnAppendedOnce(t *testing.T) {
	t.Parallel()
	const totalTurns = goal.ProgressCheckNonMutatingTurns + 1
	steps := make([]func(req llm.Request) llm.Response, 0, totalTurns+1)
	for i := range totalTurns {
		steps = append(steps, func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall(fmt.Sprintf("c%d", i), "poll"))
		})
	}
	steps = append(steps, func(req llm.Request) llm.Response {
		t.Fatalf("reached a further LLM call: the blocked goal must stop driving continuations")
		return llm.Response{}
	})
	sess := newSession(t, withSteps(steps...))
	wireGoalClassifier(sess,
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "polling with no change", NextStep: "stop polling", ImpedimentKey: "poll_loop"},
		goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "sentinel_poll_impediment", ImpedimentKey: "poll_loop"},
	)
	wireKickAndNotify(sess)
	sess.getOrCreateGoalStore().Set("doomed polling loop", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusBlocked {
		t.Fatalf("goal status = %q, want blocked after persistent stall", snap.Status)
	}
	sess.mu.Lock()
	breakerNotes := 0
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), "sentinel_poll_impediment") {
			breakerNotes++
		}
	}
	sess.mu.Unlock()
	if breakerNotes != 1 {
		t.Fatalf("block steering notes in history = %d, want exactly 1", breakerNotes)
	}
}

// TestGoalHoldQuietYieldParksActiveGoal pins that an explicit quiet yield
// (communicate next="log_quietly_and_end_turn") parks an active goal
// immediately whenever wake-pending dependents exist — across progressed
// continuations (while still folding and persisting the turn's progress),
// standalone notification turns, and user-input turns.
func TestGoalHoldQuietYieldParksActiveGoal(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"message":"waiting on verification job","next":"log_quietly_and_end_turn"}`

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
			sess := newSession(t, withDir(t.TempDir()), withStateDir(stateDir), withSteps(tc.makeSteps(t)...))
			kicks := wireKickAndNotify(sess)
			seedRunningBackgroundJob(t, sess, "job_verify")
			sess.getOrCreateGoalStore().Set("verify the patch", time.Now())
			if tc.enqueueNotif {
				sess.enqueueJobNotification(watchNotification("job_prev", "output_match: done"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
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
	const quietArgs = `{"message":"waiting on new background run","next":"log_quietly_and_end_turn"}`

	t.Run("empty wake preserves hold until real loud notification resumes goal", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newSession(t, withDir(t.TempDir()), withSteps(
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
			},
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(watchNotification("job_prev", "output_match: done"))
				return agenttest.ToolCallResponse(communicateCall("c1", "step 1 done"))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "real notification handled"))
			},
		))
		kicks := wireKickAndNotify(sess)
		seedRunningBackgroundJob(t, sess, "job_verify")
		sess.getOrCreateGoalStore().Set("ship and verify", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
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
		sess.enqueueJobNotification(watchNotification("job_verify", "output_match: ready"))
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
		sess = newSession(t, withDir(t.TempDir()), withSteps(
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "work.txt", "step 1"))
			},
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(watchNotification("job_prev", "output_match: done"))
				return agenttest.ToolCallResponse(communicateCall("c1", "step 1 done"))
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("q1", quietArgs)
			},
		))
		kicks := wireKickAndNotify(sess)
		seedRunningBackgroundJob(t, sess, "job_verify")
		sess.getOrCreateGoalStore().Set("ship and verify", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 while job_verify runs", *kicks)
		}

		sess.jobManager.mu.Lock()
		delete(sess.jobManager.running, "job_verify")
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
	const quietArgs = `{"message":"waiting on verification","next":"log_quietly_and_end_turn"}`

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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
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
	const quietArgs = `{"message":"waiting on verification","next":"log_quietly_and_end_turn"}`

	t.Run("admitted loud notification reply clears hold and rearms", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newSession(t, withSteps(
			func(llm.Request) llm.Response {
				sess.enqueueJobNotification(watchNotification("job_prev", "output_match: done"))
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "handled notification, ready to continue"))
			},
		))
		kicks := wireKickAndNotify(sess)
		seedRunningBackgroundJob(t, sess, "job_verify")
		sess.getOrCreateGoalStore().Set("verify and continue", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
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
		sess = newSession(t, withSteps(
			func(llm.Request) llm.Response {
				staleTick := watchNotification("self", "timer")
				staleTick.WatchID = "watch_cleared_timer"
				sess.enqueueJobNotification(staleTick)
				return quietYieldResponse("q1", quietArgs)
			},
			func(llm.Request) llm.Response {
				t.Fatalf("filtered cleared-timer notification must not admit a model turn")
				return llm.Response{}
			},
		))
		kicks := wireKickAndNotify(sess)
		seedRunningBackgroundJob(t, sess, "job_verify")
		sess.getOrCreateGoalStore().Set("verify and wait", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if *kicks != 0 {
			t.Fatalf("kicks = %d, want 0 (filtered cleared-timer tick must preserve quiet-yield hold while job_verify runs)", *kicks)
		}
	})
}

// TestGoalExternalProgressResetsNoProgressStreak pins that real mutating work
// performed inside a non-continuation turn (EntryNotification or
// EntryUserInput) resets an active goal's accumulated NoProgressStreak and
// persists the reset without advancing Iterations, while non-mutating
// notifications leave the streak untouched.
func TestGoalExternalProgressResetsNoProgressStreak(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"message":"waiting on next verification run","next":"log_quietly_and_end_turn"}`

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
			sess := newSession(t, withDir(t.TempDir()), withStateDir(stateDir), withSteps(steps...))
			wireKickAndNotify(sess)
			seedRunningBackgroundJob(t, sess, "job_verify")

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
				sess.enqueueJobNotification(watchNotification("job_prev", "output_match: done"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O.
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
