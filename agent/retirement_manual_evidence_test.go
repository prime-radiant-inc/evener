package agent

import (
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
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
	jm.mu.Lock()
	run := jm.running[jobID]
	jm.mu.Unlock()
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
