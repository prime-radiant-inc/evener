package agent

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
)

// A committed start that fails settles as failed and its report reaches the
// delegate's owner once, wherever the start fails.
func TestDelegateFailedStart_ReportReachesOwnerOnce(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"construction", "first input"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			root, _, _ := newDelegateResourceBootstrapSession(t)
			failDelegateStart(t, root, point)

			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			if result.Err == nil || result.DelegateID == "" {
				t.Fatalf("create = %#v, want a committed start that failed", result)
			}
			requireFailedStartReportedOnce(t, root, result.DelegateID)
		})
	}
}

// A failure the journal refuses is settled by a retry once the journal takes
// writes again, without a restart, and its report reaches the owner once.
func TestDelegateFailedStart_SettlesOnceJournalTakesWrites(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"construction", "first input"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			root, _, _ := newDelegateResourceBootstrapSession(t)
			clk := agenttest.NewFakeClock()
			root.clock = clk
			failDelegateStart(t, root, point)
			heal := refuseDelegateFinishes(root)

			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			if !errors.Is(result.Err, syscall.ENOSPC) {
				t.Fatalf("create error = %v, want the refused journal write", result.Err)
			}
			for range 3 {
				runFailedStartRetry(clk)
			}
			if aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID); !aggregate.CurrentRunOpen {
				t.Fatalf("aggregate = %#v, want the generation open while the journal refuses its end", aggregate)
			}

			heal()
			runFailedStartRetry(clk)
			requireFailedStartReportedOnce(t, root, result.DelegateID)
			runFailedStartRetry(clk)
			requireFailedStartReportedOnce(t, root, result.DelegateID)
			if in := root.delegateController.turnsInUse; in != 0 {
				t.Fatalf("turn capacity in use = %d, want the failed start's released", in)
			}
		})
	}
}

// A disk that refused the failure and its rollback too, once well again, takes
// the failure from a retry, and the report reaches the owner once.
func TestDelegateFailedStart_SettlesAfterARefusedRollback(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	clk := agenttest.NewFakeClock()
	root.clock = clk
	store := root.delegateController.store
	heal := func() { t.Error("the start failed before its delegate was committed") }
	root.cfg.testOnly.subagentPrepareFault = func(at string) error {
		if at != "new_session" {
			return nil
		}
		heal = store.RefuseSyncsForTesting(syscall.EIO)
		return syscall.ENOSPC
	}

	result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
	if !errors.Is(result.Err, syscall.EIO) {
		t.Fatalf("create error = %v, want the disk's refusal", result.Err)
	}
	if err := store.CheckRetirementReady(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("journal on the failing disk = %v, want its rollback still owed", err)
	}
	for range 3 {
		runFailedStartRetry(clk)
	}
	if aggregate := delegateAggregateSnapshot(t, root.delegateController, result.DelegateID); !aggregate.CurrentRunOpen {
		t.Fatalf("aggregate = %#v, want the generation open while the disk refuses its end", aggregate)
	}

	heal()
	runFailedStartRetry(clk)
	requireFailedStartReportedOnce(t, root, result.DelegateID)
	runFailedStartRetry(clk)
	requireFailedStartReportedOnce(t, root, result.DelegateID)
	if in := root.delegateController.turnsInUse; in != 0 {
		t.Fatalf("turn capacity in use = %d, want the failed start's released", in)
	}
}

// A resumed delegate whose start fails settles the same way, though the send
// that started it was waiting for its report.
func TestDelegateFailedStart_SendSettlesOnceJournalTakesWrites(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	clk := agenttest.NewFakeClock()
	root := restoreSupervisionRoot(t, fixture, clk)
	defer root.Close()
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return syscall.ENOSPC
		}
		return nil
	}
	heal := refuseDelegateFinishes(root)

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resume", 1000)
	if !errors.Is(outcome.result.Err, syscall.ENOSPC) || outcome.commit != nil {
		t.Fatalf("send = %#v, want the refused start and no report", outcome)
	}
	heal()
	runFailedStartRetry(clk)
	requireFailedStartReportedOnce(t, root, fixture.delegateID)
}

// A stop admitted before the retry owns the generation: it ends stopped, and
// the failure is never reported.
func TestDelegateFailedStart_StopWinsOverRetry(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	clk := agenttest.NewFakeClock()
	root.clock = clk
	failDelegateStart(t, root, "construction")
	heal := refuseDelegateFinishes(root)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
	heal()

	c := root.delegateController
	if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), result.DelegateID); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	runFailedStartRetry(clk)
	if aggregate := delegateAggregateSnapshot(t, c, result.DelegateID); aggregate.Phase != delegatestore.PhaseStopping {
		t.Fatalf("aggregate = %#v, want the stop to keep the generation", aggregate)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("reconcile stop: %v", err)
	}
	runFailedStartRetry(clk)
	aggregate := delegateAggregateSnapshot(t, c, result.DelegateID)
	if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("aggregate = %#v, want a stopped generation", aggregate)
	}
}

// What a start kept while the journal refused its failure is taken back once the
// failure is settled: its child and its worktree lane.
func TestDelegateFailedStart_RetrySettlementDiscardsWhatStartKept(t *testing.T) {
	t.Parallel()
	t.Run("child", func(t *testing.T) {
		t.Parallel()
		root, _, _ := newDelegateResourceBootstrapSession(t)
		clk := agenttest.NewFakeClock()
		root.clock = clk
		runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "never starts")
		heal := refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, prepared, true, syscall.ENOSPC, "construction_failed")
		if root.subagents.get(prepared.sub.id) != prepared.sub {
			t.Fatal("the child was dropped before its failure was settled")
		}
		heal()
		runFailedStartRetry(clk)
		requireFailedStartReportedOnce(t, root, started.lease.delegateID)
		if root.subagents.get(prepared.sub.id) != nil || prepared.sub.sess.State() != SessionClosed {
			t.Fatalf("child state = %q, want it closed and dropped", prepared.sub.sess.State())
		}
	})
	t.Run("lane", func(t *testing.T) {
		t.Parallel()
		root := newWorktreeRepo(t).s
		clk := agenttest.NewFakeClock()
		root.clock = clk
		runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "never starts")
		isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
		if err != nil {
			t.Fatalf("prepareIsolation: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		heal := refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, nil, false, syscall.ENOSPC, "construction_failed")
		if !laneWorktreePresent(isolation.worktreePath) {
			t.Fatal("the lane was removed before its failure was settled")
		}
		heal()
		runFailedStartRetry(clk)
		if delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID).CurrentRunOpen {
			t.Fatal("the failed start was not settled")
		}
		if laneWorktreePresent(isolation.worktreePath) {
			t.Fatalf("the lane %s outlived its failed start", isolation.worktreePath)
		}
	})
}

// A stop that settles the start takes back what the start kept as well, before
// the stop completes and the delegate can start again.
func TestDelegateFailedStart_StopDiscardsWhatStartKept(t *testing.T) {
	t.Parallel()
	stop := func(t *testing.T, c *delegateTreeController, delegateID string) {
		t.Helper()
		result, _, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(c.rootSessionID), delegateID)
		if err != nil {
			t.Fatalf("StopSubtreeAndDrive: %v", err)
		}
		// The driver's own error may be the stopped report's, which a parent
		// without a transcript cannot take.
		if driver := stopDriverEnd(t, c); !channelClosed(result.done) {
			t.Fatalf("the stop did not complete: %v", driver.err)
		}
		aggregate := delegateAggregateSnapshot(t, c, delegateID)
		if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
			t.Fatalf("aggregate = %#v, want a stopped generation", aggregate)
		}
	}
	t.Run("child", func(t *testing.T) {
		t.Parallel()
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.clock = agenttest.NewFakeClock()
		runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "never starts")
		heal := refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, prepared, true, syscall.ENOSPC, "construction_failed")
		heal()
		c := root.delegateController
		stop(t, c, started.lease.delegateID)
		if root.subagents.get(prepared.sub.id) != nil || prepared.sub.sess.State() != SessionClosed {
			t.Fatalf("child state = %q, want it closed and dropped", prepared.sub.sess.State())
		}
		c.mu.Lock()
		runtimeKept := c.live[started.lease.delegateID].runtime
		c.mu.Unlock()
		if runtimeKept != nil {
			t.Fatal("the stopped delegate still names the child that never ran")
		}
		assertStartAdmitted(t, c, started.lease.delegateID, "after its stop completed")
	})
	t.Run("lane", func(t *testing.T) {
		t.Parallel()
		root := newWorktreeRepo(t).s
		root.clock = agenttest.NewFakeClock()
		runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "never starts")
		isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
		if err != nil {
			t.Fatalf("prepareIsolation: %v", err)
		}
		c := root.delegateController
		started, err := c.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		refuseDelegateFinishes(root)
		runtime.failCommittedStart(started, isolation, nil, false, syscall.ENOSPC, "construction_failed")
		laneAtCompletion := false
		c.mu.Lock()
		c.appendFault = func(events []delegatestore.Event) error {
			if slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == delegatestore.EventDelegateSubtreeStopCompleted }) {
				laneAtCompletion = laneWorktreePresent(isolation.worktreePath)
			}
			return nil
		}
		c.mu.Unlock()
		stop(t, c, started.lease.delegateID)
		if laneAtCompletion || laneWorktreePresent(isolation.worktreePath) {
			t.Fatalf("lane when the stop completed = %t, now = %t; want it removed before", laneAtCompletion, laneWorktreePresent(isolation.worktreePath))
		}
	})
}

// A process lost while the journal still refuses the failure leaves the restore
// to settle the start, and the owner hears of it once.
func TestDelegateFailedStart_RestartSettlesOnce(t *testing.T) {
	t.Parallel()
	root, client, profile := newDelegateResourceBootstrapSession(t)
	failDelegateStart(t, root, "construction")
	refuseDelegateFinishes(root)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
	meta, stateDir, workspace := root.Meta(), root.stateDir, root.currentEnv().WorkingDirectory()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	root.discardRestoredCandidate()

	for range 2 {
		restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		requireFailedStartReportedOnce(t, restored, result.DelegateID)
		restored.discardRestoredCandidate()
	}
}

// failDelegateStart makes root's next committed starts fail at point.
func failDelegateStart(t *testing.T, root *Session, point string) {
	t.Helper()
	switch point {
	case "construction":
		root.cfg.testOnly.subagentPrepareFault = func(at string) error {
			if at == "new_session" {
				return syscall.ENOSPC
			}
			return nil
		}
	case "first input":
		root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) {
			child.mu.Lock()
			writer := child.transcript
			child.mu.Unlock()
			if err := writer.Close(); err != nil {
				t.Errorf("close child transcript: %v", err)
			}
		}
	default:
		t.Fatalf("unknown start failure %q", point)
	}
}

// runFailedStartRetry lets a retry that is due run to its end.
func runFailedStartRetry(clk *agenttest.FakeClock) {
	clk.Advance(jobNotificationRetryMaxDelay)
	clk.Drain()
}

// refuseDelegateFinishes makes root's delegate journal refuse the end of every
// generation until the returned heal runs.
func refuseDelegateFinishes(root *Session) (heal func()) {
	set := func(fault func([]delegatestore.Event) error) {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		root.delegateController.appendFault = fault
	}
	set(func(events []delegatestore.Event) error {
		if slices.ContainsFunc(events, func(event delegatestore.Event) bool { return event.RunFinished != nil }) {
			return syscall.ENOSPC
		}
		return nil
	})
	return func() { set(nil) }
}

// requireFailedStartReportedOnce checks that delegateID's first generation
// ended failed, and that its report is acknowledged and in root's transcript
// once.
func requireFailedStartReportedOnce(t *testing.T, root *Session, delegateID string) {
	t.Helper()
	aggregate := delegateAggregateSnapshot(t, root.delegateController, delegateID)
	if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("aggregate = %#v, want a settled failed generation", aggregate)
	}
	reportID := delegateAttentionID(delegateDeliveryID(delegateID, 1))
	if got := countAttentionEntries(t, transcriptPath(root.stateDir, root.ID()), reportID); got != 1 {
		t.Fatalf("report %s is in the owner's transcript %d times, want once", reportID, got)
	}
	if len(aggregate.PendingDeliveries) != 0 {
		t.Fatalf("pending deliveries = %#v, want the report acknowledged", aggregate.PendingDeliveries)
	}
}
