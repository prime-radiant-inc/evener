package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// These tests cover issue #4528: the manual retire's wait pre-check must see
// the obligations whose read used to block (a running job, a watch, a journal
// only NotifyPending record, and the attention registry), so a retire that
// lands beside one refuses at once instead of waiting out the namer (#4055's
// red/green shape). A source that cannot be read without waiting contributes
// no evidence and keeps today's wait.

// assertManualRetireRefusedAtOnce requires the retire to refuse without
// parking its timer on the namer, and the refusal snapshot to name category.
func assertManualRetireRefusedAtOnce(t *testing.T, c *RetirementController, clk *agenttest.FakeClock, category, sessionID string) {
	t.Helper()
	done := startManualClaim(c)
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire beside %s = claim %v, %v; want a refusal", category, got.claim, got.err)
		}
		if !hasRetirementBlockerFor(got.snapshot.Blockers, category, sessionID) {
			t.Fatalf("refusal snapshot lost the %s obligation: %+v", category, got.snapshot.Blockers)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer beside %s", category)
	}
	if n := clk.BlockedCount(); n != 0 {
		t.Fatalf("manual retire parked %d timer(s) beside %s", n, category)
	}
}

// assertManualRetireWaitsThenClaims requires the next retire to wait for the
// namer (the obligation that previously skipped the wait is gone) and to claim
// once the namer is released.
func assertManualRetireWaitsThenClaims(t *testing.T, c *RetirementController, clk *agenttest.FakeClock, release func()) {
	t.Helper()
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release()
	got := <-done
	if got.err != nil || got.claim == nil {
		t.Fatalf("manual retire after the obligation settled = %+v, %v; want a claim", got.snapshot, got.err)
	}
	if err := c.Abort(got.claim, ""); err != nil {
		t.Fatal(err)
	}
}

// startRunningRetirementShell registers a real job-manager run without spawning
// a process (createShell only appends job_started and records the run), and
// settles it at cleanup without an owner notification.
func startRunningRetirementShell(t *testing.T, root *Session) *jobstore.JobRecord {
	t.Helper()
	rec, err := root.jobManager.createShell(createShellOpts{Command: "sleep 300", Description: "original running job"})
	if err != nil {
		t.Fatalf("start running shell: %v", err)
	}
	t.Cleanup(func() {
		if err := finalizeRetirementShell(root, rec.JobID); err != nil {
			t.Errorf("finalize fixture shell: %v", err)
		}
	})
	return rec
}

// finalizeRetirementShell settles a fixture run with no notification: there is
// no owner result to deliver in these tests, and a NotifyPending record would
// itself be evidence the transition assertions must not see.
func finalizeRetirementShell(root *Session, jobID string) error {
	jm := root.jobManager
	run, _, _ := jm.recordForRead(jobID)
	if run == nil {
		return nil
	}
	return jm.finalizeKeptSync(run, jobstore.StatusCompleted, "fixture_cleanup", nil)
}

func appendRetirementJournalEvents(t *testing.T, root *Session, events ...jobstore.Event) {
	t.Helper()
	for _, event := range events {
		if err := root.jobManager.store.Append(event); err != nil {
			t.Fatalf("append job journal event %s: %v", event.Kind, err)
		}
	}
}

// seedJournalPendingJob writes a terminal job whose notification survives only
// in the journal, the state rematerializeDurablePendings exists to recover.
func seedJournalPendingJob(t *testing.T, root *Session, jobID, generation string) {
	t.Helper()
	now := time.Now()
	startedAt := now
	appendRetirementJournalEvents(t, root,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: root.ID(), VisibleToSession: root.ID(), StartedAt: &startedAt},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: now, JobID: jobID, Status: jobstore.StatusCompleted, Reason: "exit_zero", TerminalGen: generation},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: jobID, TerminalGen: generation},
	)
}

// TestManualRetireDoesNotWaitForARunningJobBesideTheNamer is #4528's running
// job case: the run is in-memory owner state, so the pre-check can read it
// without touching the journal.
func TestManualRetireDoesNotWaitForARunningJobBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	rec := startRunningRetirementShell(t, root)

	assertManualRetireRefusedAtOnce(t, c, clk, "job", root.ID())

	// Transition back to useful operation: once the run is settled, the
	// evidence is gone and the retire waits for the namer as #3921 requires.
	if err := finalizeRetirementShell(root, rec.JobID); err != nil {
		t.Fatal(err)
	}
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireDoesNotWaitForAnActiveWatchBesideTheNamer is #4528's watch
// case: watches are in-memory counters too.
func TestManualRetireDoesNotWaitForAnActiveWatchBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	registered, err := root.jobManager.configureWatch(watch.Request{Target: "caller", Source: "self", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = root.jobManager.clearWatchByID(registered.WatchID)
	})

	assertManualRetireRefusedAtOnce(t, c, clk, "watch", root.ID())

	if _, err := root.jobManager.clearWatchByID(registered.WatchID); err != nil {
		t.Fatal(err)
	}
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireDoesNotWaitForAJournalOnlyPendingNotificationBesideTheNamer
// is #4528's journal case: the inbox queue does not mirror this record, so the
// read has to see the journal itself.
func TestManualRetireDoesNotWaitForAJournalOnlyPendingNotificationBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	const jobID = "job-4528-journal"
	const generation = "gen-4528-journal"
	seedJournalPendingJob(t, root, jobID, generation)
	if pending := root.peekNotifications(); pending != 0 {
		t.Fatalf("fixture journal pending also reached the in-memory queue: %d", pending)
	}

	assertManualRetireRefusedAtOnce(t, c, clk, "notification", root.ID())

	// The delivery marker settles the durable notification; the retire then
	// waits for the namer again.
	appendRetirementJournalEvents(t, root, jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: time.Now(), JobID: jobID, TerminalGen: generation})
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireDoesNotWaitForPendingAttentionBesideTheNamer is #4528's
// attention case. The registry is set directly, as the attention tests do; the
// read under attentionMu is the production predicate.
func TestManualRetireDoesNotWaitForPendingAttentionBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	const attentionID = "attention-4528"
	root.attentionMu.Lock()
	if root.rootAttentionWakeIDs == nil {
		root.rootAttentionWakeIDs = make(map[string]struct{})
	}
	root.rootAttentionWakeIDs[attentionID] = struct{}{}
	root.attentionMu.Unlock()

	assertManualRetireRefusedAtOnce(t, c, clk, "notification", root.ID())

	root.attentionMu.Lock()
	delete(root.rootAttentionWakeIDs, attentionID)
	root.attentionMu.Unlock()
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireKeepsWaitingWhenAttentionIsBusy pins the fail-closed branch:
// attentionMu is held across durable transcript work, so a busy registry
// reports no evidence and the retire keeps today's wait rather than skipping
// it on an unreadable source.
func TestManualRetireKeepsWaitingWhenAttentionIsBusy(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	root.attentionMu.Lock()
	unlock := sync.OnceFunc(root.attentionMu.Unlock)
	defer unlock()
	assertManualRetireWaitsThenClaims(t, c, clk, func() {
		unlock()
		release()
	})
}

// TestManualRetireKeepsWaitingWhenJobStateIsBusy is the same fail-closed
// branch for jm.mu, which is held across durable store reads. The fixture
// journal is deliberately empty, so the counter read is the only job evidence
// and its contention is what the wait proves.
func TestManualRetireKeepsWaitingWhenJobStateIsBusy(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	root.jobManager.mu.Lock()
	unlock := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlock()
	assertManualRetireWaitsThenClaims(t, c, clk, func() {
		unlock()
		release()
	})
}

// TestManualRetireSnapshotCautionsWhenAttentionCannotBeRead proves the busy
// registry is still reported as an unknown, possibly-held source in the
// diagnostic snapshot. The namer lease already refuses the claim, so the
// placeholder gates nothing.
func TestManualRetireSnapshotCautionsWhenAttentionCannotBeRead(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	root.attentionMu.Lock()
	unlock := sync.OnceFunc(root.attentionMu.Unlock)
	defer unlock()
	claim, snapshot, err := c.TryClaim(true)
	unlock()
	if claim != nil {
		_ = c.Abort(claim, "")
		t.Fatalf("claim passed a held attention registry: %+v", snapshot)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "notification", root.ID()) {
		t.Fatalf("refusal snapshot lost the unreadable attention caution: %+v", snapshot.Blockers)
	}
}

// TestManualRetireSnapshotCautionsWhenJobStateIsBusy is the same caution for a
// busy jm.mu. The namer lease already refuses the claim, so the placeholder
// gates nothing.
func TestManualRetireSnapshotCautionsWhenJobStateIsBusy(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	root.jobManager.mu.Lock()
	unlock := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlock()
	claim, snapshot, err := c.TryClaim(true)
	unlock()
	if claim != nil {
		_ = c.Abort(claim, "")
		t.Fatalf("claim passed a held job manager: %+v", snapshot)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "job", root.ID()) {
		t.Fatalf("refusal snapshot lost the unreadable job-state caution: %+v", snapshot.Blockers)
	}
}

// A manual retire that arrives while evidence-only work holds the process
// beside the namer is refused at once: the namer cannot clear that work, so
// waiting it out would only delay a refusal the retire already owes (#4055).
// Here the evidence is an armed job notification, which holds no lease.
func TestManualRetireDoesNotWaitForEvidenceBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	root.pendingJobNotifsMu.Lock()
	root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-4055-evidence",
		Status: "completed",
	})
	root.pendingJobNotifsMu.Unlock()

	done := startManualClaim(c)
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire with an armed notification beside the namer = claim %v, %v; want a refusal", got.claim, got.err)
		}
		if !hasRetirementBlockerFor(got.snapshot.Blockers, "notification", root.ID()) {
			t.Fatalf("refusal snapshot lost the armed notification: %+v", got.snapshot.Blockers)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer despite an armed notification beside it")
	}
	if n := clk.BlockedCount(); n != 0 {
		t.Fatalf("manual retire parked %d timer(s) on the namer despite evidence beside it", n)
	}
}

// naming.pending and an active goal both report the "autonomous" category, so
// the retire's wait decision must drop only the namer's own contribution. An
// active goal beside the namer therefore refuses at once, not after the wait.
func TestManualRetireDoesNotWaitForAnActiveGoalBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	root.getOrCreateGoalStore().Set("finish the job", time.Now())

	done := startManualClaim(c)
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire with an active goal beside the namer = claim %v, %v; want a refusal", got.claim, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer despite an active goal beside it")
	}
	if n := clk.BlockedCount(); n != 0 {
		t.Fatalf("manual retire parked %d timer(s) on the namer despite an active goal beside it", n)
	}
}

// The wait pre-check must not turn a stale read into a skip: namingExcludedEvidence
// runs the evidence read without the controller lock and then discards it if the
// root or generation moved, so evidence read from a root the controller no longer
// owns is never a reason to skip the wait (#4055).
func TestRetirementWaitPreCheckDiscardsSupersededRoot(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	root.pendingJobNotifsMu.Lock()
	root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-4055-stale",
		Status: "completed",
	})
	root.pendingJobNotifsMu.Unlock()

	c.mu.Lock()
	capturedRoot, capturedGeneration := c.root, c.generation
	c.mu.Unlock()

	// A swap after the capture supersedes that pair; the evidence read above
	// returns a real obligation on capturedRoot, which must not count.
	replacement := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
	if err := c.AttachRoot(replacement); err != nil {
		t.Fatal(err)
	}
	if c.namingExcludedEvidence(capturedRoot, capturedGeneration) {
		t.Fatal("wait pre-check kept a superseded root's evidence as a reason to skip the wait")
	}
}

// The shared tree's owner mutex is held across a durable append, so the wait
// pre-check cannot read the tree then. An unread tree is not evidence: the retire
// must keep today's wait rather than skip on the fail-closed "delegate"
// placeholder the decision snapshot uses (#4055).
func TestManualRetireKeepsWaitingWhenTheTreeCannotBeRead(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	tree := root.delegateController
	if tree == nil {
		t.Fatal("fixture has no shared delegate tree; the wait pre-check tree path is not exercised")
	}
	tree.mu.Lock()
	unlockTree := sync.OnceFunc(tree.mu.Unlock)
	defer unlockTree()
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	unlockTree()
	release()
	select {
	case got := <-done:
		if got.claim != nil {
			_ = c.Abort(got.claim, "")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("manual retire did not return after the tree became readable")
	}
}

// The pre-check runs its evidence read without the controller lock, and the
// evidenceGate seam lets a test move the controller identity inside that read.
// A root swapped there must be discarded, so the retire keeps waiting instead of
// skipping on the superseded root's evidence (#4055).
func TestManualRetireDiscardsASupersededReadWhenItWaits(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	root.pendingJobNotifsMu.Lock()
	root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-4055-raced",
		Status: "completed",
	})
	root.pendingJobNotifsMu.Unlock()

	replacement := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
	c.evidenceGate = func() {
		if err := c.AttachRoot(replacement); err != nil {
			t.Errorf("attach during the pre-check read: %v", err)
		}
	}
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release()
	select {
	case got := <-done:
		if got.claim != nil {
			_ = c.Abort(got.claim, "")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("manual retire did not return after the namer settled")
	}
}

// The root runtime is read without the tree's owner mutex, so tree contention
// must not hide the root's own obligations: with an armed notification on the
// root beside the namer, the retire refuses at once even while the tree lock is
// held, and the refusal names the notification (#4055).
func TestManualRetireSkipsTheWaitWhenTreeContentionHidesOnlyTreeEvidence(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	root.pendingJobNotifsMu.Lock()
	root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-4055-contended",
		Status: "completed",
	})
	root.pendingJobNotifsMu.Unlock()

	tree := root.delegateController
	if tree == nil {
		t.Fatal("fixture has no shared delegate tree; the wait pre-check tree path is not exercised")
	}
	tree.mu.Lock()
	unlockTree := sync.OnceFunc(tree.mu.Unlock)
	defer unlockTree()
	done := startManualClaim(c)
	select {
	case got := <-done:
		unlockTree()
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire under tree contention beside a root notification = claim %v, %v; want a refusal", got.claim, got.err)
		}
		if !hasRetirementBlockerFor(got.snapshot.Blockers, "notification", root.ID()) {
			t.Fatalf("refusal snapshot lost the root notification under tree contention: %+v", got.snapshot.Blockers)
		}
		if n := clk.BlockedCount(); n != 0 {
			t.Fatalf("manual retire parked %d timer(s) under tree contention despite a root notification", n)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited out the namer under tree contention beside a root notification")
	}
}

type manualClaimResult struct {
	claim    *RetirementClaim
	snapshot RetirementSnapshot
	err      error
}

// fakeClockRetirementRoot is a session attached to a retirement controller
// that runs on a fake clock.
func fakeClockRetirementRoot(t *testing.T) (*Session, *RetirementController, *agenttest.FakeClock) {
	t.Helper()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
	clk := agenttest.NewFakeClockAt(time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC))
	c, err := NewRetirementController(0, clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return root, c, clk
}

// blockedNamerSession is fakeClockRetirementRoot with the session's
// initial-prompt namer blocked in its provider call until release is called.
func blockedNamerSession(t *testing.T) (*Session, *RetirementController, *agenttest.FakeClock, func()) {
	t.Helper()
	root, c, clk := fakeClockRetirementRoot(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	enter := sync.OnceFunc(func() { close(entered) })
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(func() {
		release()
		root.sendersWG.Wait()
	})
	namer := llm.NewClient()
	namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
		enter()
		<-unblock
		return llm.Response{Message: llm.Assistant(`{"name":"Named Session"}`)}
	}})
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
	root.launchInitialPromptNamer(context.Background(), "the opening prompt")
	<-entered
	return root, c, clk, release
}

// awaitManualClaimWaiting returns once the retire in done is waiting on the
// namer, its timer parked on clk, and fails if it answered without waiting.
func awaitManualClaimWaiting(t *testing.T, clk *agenttest.FakeClock, done <-chan manualClaimResult) {
	t.Helper()
	testwait.Until(t, "the manual retire to wait on the namer", func() bool {
		select {
		case got := <-done:
			t.Fatalf("manual retire answered without waiting for the namer: claim %v, %+v, %v", got.claim, got.snapshot, got.err)
		default:
		}
		return clk.BlockedCount() == 1
	})
}

// assertRefusedAtOnce fails unless the retire in done is refused without
// waiting; during names the work held when it was asked.
func assertRefusedAtOnce(t *testing.T, done <-chan manualClaimResult, during string) {
	t.Helper()
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire during %s = claim %v, %v; want a refusal", during, got.claim, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer during %s", during)
	}
}

func startManualClaim(c *RetirementController) <-chan manualClaimResult {
	done := make(chan manualClaimResult, 1)
	go func() {
		claim, snapshot, err := c.TryManualClaim(context.Background())
		done <- manualClaimResult{claim, snapshot, err}
	}()
	return done
}

// A user's retire that arrives while the session namer is still naming the
// session waits for it to settle and then retires, rather than being refused
// over decoration (#3921).
func TestManualRetireWaitsForTheSessionNamer(t *testing.T) {
	t.Parallel()
	_, c, clk, release := blockedNamerSession(t)
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release()
	got := <-done
	if got.err != nil || got.claim == nil {
		t.Fatalf("manual retire after the namer settled = %+v, %v; want a claim", got.snapshot, got.err)
	}
	if err := c.Abort(got.claim, ""); err != nil {
		t.Fatal(err)
	}
}

// The wait is bounded by the namer's own timeout: a namer still running then
// refuses the retire as before.
func TestManualRetireStopsWaitingForTheNamerAtItsTimeout(t *testing.T) {
	t.Parallel()
	_, c, clk, _ := blockedNamerSession(t)
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	clk.Advance(naming.Timeout)
	got := <-done
	if got.err != nil || got.claim != nil {
		t.Fatalf("manual retire past the namer's timeout = claim %v, %v; want a refusal", got.claim, got.err)
	}
}

// Only the namer is waited for: other autonomous work, such as a goal's
// lease, refuses a manual retire at once, as before.
func TestManualRetireDoesNotWaitForOtherAutonomousWork(t *testing.T) {
	t.Parallel()
	root, c, _ := fakeClockRetirementRoot(t)
	release, err := root.beginRetirementMutation("autonomous") // as SetGoal holds it
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertRefusedAtOnce(t, startManualClaim(c), "a goal's lease")
}

// A namer runs inside the turn that launched it, and goal turns can run
// beside one: when anything but a namer holds the process, the retire is
// refused at once rather than after waiting out the namer for a refusal.
func TestManualRetireDoesNotWaitForTheNamerBesideOtherWork(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	release, err := root.beginRetirementMutation("turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertRefusedAtOnce(t, startManualClaim(c), "a turn beside the namer")
}

// Other work that starts while the retire waits on the namer ends the wait:
// the retire is refused then, not after the namer settles.
func TestManualRetireStopsWaitingWhenOtherWorkStarts(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release, err := root.beginRetirementMutation("turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertRefusedAtOnce(t, done, "a turn begun while it waited")
}

// A retire whose caller gave up while it waited on the namer answers with
// the context's error and never goes on to claim.
func TestManualRetireCancelledWhileWaitingDoesNotClaim(t *testing.T) {
	t.Parallel()
	_, c, clk, _ := blockedNamerSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan manualClaimResult, 1)
	go func() {
		claim, snapshot, err := c.TryManualClaim(ctx)
		done <- manualClaimResult{claim, snapshot, err}
	}()
	awaitManualClaimWaiting(t, clk, done)
	cancel()
	got := <-done
	if got.claim != nil {
		_ = c.Abort(got.claim, "")
	}
	if got.claim != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled manual retire = claim %v, %v; want no claim and context.Canceled", got.claim, got.err)
	}
}

// Two namers can overlap (the initial-prompt one and a compaction one): the
// retire waits for both, still waiting after the first settles.
func TestManualRetireWaitsForEveryNamer(t *testing.T) {
	t.Parallel()
	root, c, clk := fakeClockRetirementRoot(t)
	var calls atomic.Int32
	firstIn, secondIn := make(chan struct{}), make(chan struct{})
	firstGate, secondGate := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(firstGate) })
	releaseSecond := sync.OnceFunc(func() { close(secondGate) })
	t.Cleanup(func() {
		releaseFirst()
		releaseSecond()
		root.sendersWG.Wait()
	})
	namer := llm.NewClient()
	namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(firstIn)
			<-firstGate
			return llm.Response{Message: llm.Assistant(`{"name":"First Name"}`)}
		}
		close(secondIn)
		<-secondGate
		return llm.Response{Message: llm.Assistant(`{"name":"Second Name"}`)}
	}})
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
	root.launchInitialPromptNamer(context.Background(), "the opening prompt")
	<-firstIn
	root.launchCompactionNamer(context.Background(), schema.Turn{Kind: schema.TurnSummary, Message: llm.Assistant("a compaction summary")})
	<-secondIn
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	releaseFirst()
	testwait.Until(t, "the first namer to settle", func() bool {
		root.mu.Lock()
		defer root.mu.Unlock()
		return root.naming.Status().Pending == 1
	})
	select {
	case got := <-done:
		t.Fatalf("manual retire answered after only the first namer settled: claim %v, %v", got.claim, got.err)
	default:
	}
	releaseSecond()
	got := <-done
	if got.err != nil || got.claim == nil {
		t.Fatalf("manual retire after both namers settled = %+v, %v; want a claim", got.snapshot, got.err)
	}
	if err := c.Abort(got.claim, ""); err != nil {
		t.Fatal(err)
	}
}
