package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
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

// A stop that waits for a start to fail takes the start's end over when the
// journal refuses it, and completes once the journal takes writes again.
func TestDelegateFailedStart_WaitingStopSettlesARefusedEnd(t *testing.T) {
	root, _, _ := newDelegateResourceBootstrapSession(t)
	clk := agenttest.NewFakeClock()
	root.clock = clk
	c := root.delegateController
	runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "never starts")
	savedWait := observeDelegateStopWait.Load()
	waiting := make(chan struct{})
	var waitingOnce sync.Once
	hook := func() { waitingOnce.Do(func() { close(waiting) }) }
	observeDelegateStopWait.Store(&hook)
	t.Cleanup(func() { observeDelegateStopWait.Store(savedWait) })
	stop, _, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	select {
	case <-waiting:
	case <-time.After(5 * time.Second): // TRIPWIRE: in-process signal; only fires on a hang
		t.Fatal("the stop never waited for the start")
	}

	heal := refuseDelegateFinishes(root)
	runtime.failCommittedStart(started, isolation, prepared, true, syscall.ENOSPC, "construction_failed")
	if driver := stopDriverEnd(t, c); !errors.Is(driver.err, syscall.ENOSPC) || channelClosed(stop.done) {
		t.Fatalf("driver error = %v, stop done = %t; want the refused write and a pending stop", driver.err, channelClosed(stop.done))
	}

	heal()
	runFailedStartRetry(clk)
	// The driver's own error may be the stopped report's, which a parent without
	// a transcript cannot take.
	if driver := stopDriverEnd(t, c); !channelClosed(stop.done) {
		t.Fatalf("the stop did not complete: %v", driver.err)
	}
	aggregate := delegateAggregateSnapshot(t, c, started.lease.delegateID)
	if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("aggregate = %#v, want a stopped generation", aggregate)
	}
	if root.subagents.get(prepared.sub.id) != nil || prepared.sub.sess.State() != SessionClosed {
		t.Fatalf("child state = %q, want it closed and dropped", prepared.sub.sess.State())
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
		requireChildAtRest(t, prepared.sub)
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

// A process lost after a failed start leaves the restore to report it, once,
// whether the journal took the failure before the end or not.
func TestDelegateFailedStart_RestartSettlesOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		point   string
		refused bool
	}{{"construction", true}, {"first input", true}, {"first input", false}} {
		t.Run(fmt.Sprintf("%s, failure refused %t", tc.point, tc.refused), func(t *testing.T) {
			t.Parallel()
			root, client, profile := newDelegateResourceBootstrapSession(t)
			failDelegateStart(t, root, tc.point)
			if tc.refused {
				refuseDelegateFinishes(root)
			}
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
				if tc.point == "first input" {
					assertStartAdmitted(t, restored.delegateController, result.DelegateID, "after the restart")
				}
				restored.discardRestoredCandidate()
			}
		})
	}
}

// A delegate whose first input the disk refused is at rest at once, whether the
// journal takes that failure or not, and runs the next send once the disk is
// well again.
func TestDelegateFailedStart_FirstInputLeavesDelegateAtRest(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure refused %t", refused), func(t *testing.T) {
			t.Parallel()
			root, client, _ := newDelegateResourceBootstrapSession(t)
			client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
				return agenttest.FinalResponse("done")
			}})
			clk := agenttest.NewFakeClock()
			root.clock = clk
			var full atomic.Bool
			full.Store(true)
			root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) { fillTranscriptDisk(t, child, &full) }
			heal := func() {}
			if refused {
				heal = refuseDelegateFinishes(root)
			}

			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			if !errors.Is(result.Err, syscall.ENOSPC) {
				t.Fatalf("create error = %v, want the refused first input", result.Err)
			}
			sub := root.getSub(result.ChildSessionID)
			requireChildAtRest(t, sub)
			full.Store(false)
			heal()
			runFailedStartRetry(clk)
			requireFailedStartReportedOnce(t, root, result.DelegateID)

			if outcome := sendAndSettleDelegate(t, root, result.DelegateID, "try again"); outcome.result.Err != nil || outcome.result.Status != jobstore.StatusCompleted {
				t.Fatalf("send = %#v, want a completed run", outcome.result)
			}
			if root.getSub(result.ChildSessionID) != sub {
				t.Fatal("the send did not take up the child the failed start left")
			}
		})
	}
}

// A stop that settles a start while its first input is on its way leaves the
// child at rest too, and the delegate runs the next send.
func TestDelegateFailedStart_StopDuringStartLeavesDelegateAtRest(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(t *testing.T, root *Session, stop func(*testing.T, *Session), full *atomic.Bool) (delegateID string, sub *subagent){
		"input written": func(t *testing.T, root *Session, stop func(*testing.T, *Session), _ *atomic.Bool) (string, *subagent) {
			root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) { stop(t, child) }
			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			return result.DelegateID, root.getSub(result.ChildSessionID)
		},
		"input refused": func(t *testing.T, root *Session, stop func(*testing.T, *Session), full *atomic.Bool) (string, *subagent) {
			full.Store(true)
			root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) {
				fillTranscriptDisk(t, child, full)
				stop(t, child)
			}
			result := root.createDelegate(context.Background(), delegateArgs{Task: "never starts", DelegationAllowance: new(0)})
			return result.DelegateID, root.getSub(result.ChildSessionID)
		},
		"input not admitted": func(t *testing.T, root *Session, stop func(*testing.T, *Session), _ *atomic.Bool) (string, *subagent) {
			runtime, started, isolation, prepared := prepareCommittedUnadoptedDelegate(t, root, "never starts")
			if err := runtime.adopt(prepared); err != nil {
				t.Fatalf("adopt: %v", err)
			}
			stop(t, prepared.sub.sess)
			_, err := root.delegateController.BeginStartInput(started.lease)
			if err == nil {
				t.Fatal("setup: the stopped start admitted its first input")
			}
			runtime.failAdoptedStart(started, isolation, prepared, err, "input_admission_failed")
			return started.lease.delegateID, prepared.sub
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, client, _ := newDelegateResourceBootstrapSession(t)
			client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
				return agenttest.FinalResponse("done")
			}})
			var full atomic.Bool
			stopped := false
			stop := func(t *testing.T, child *Session) {
				if stopped {
					return // the next send's first input
				}
				stopped = true
				if _, _, _, err := root.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(root.ID()), child.owningDelegateID); err != nil {
					t.Errorf("StopSubtreeAndDrive: %v", err)
				}
			}
			delegateID, sub := start(t, root, stop, &full)
			requireChildAtRest(t, sub)

			full.Store(false)
			if driver := stopDriverEnd(t, root.delegateController); driver.err != nil {
				t.Fatalf("drive the stop: %v", driver.err)
			}
			if outcome := sendAndSettleDelegate(t, root, delegateID, "try again"); outcome.result.Err != nil || outcome.result.Status != jobstore.StatusCompleted {
				t.Fatalf("send = %v, %#v, want a completed run", outcome.result.Err, outcome.result)
			}
		})
	}
}

// An asker that is itself a delegate hears at once that its helper's start
// failed, gets the failure as the helper's report once, and finishes with its
// own answer. A process lost right after the failure changes none of that but
// the asker's own run, which ends with the process.
func TestDelegateFailedStart_NestedAskerFinishes(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure refused %t", refused), func(t *testing.T) {
			t.Parallel()
			root, client, profile := newDelegateResourceBootstrapSession(t)
			meta, workspace := root.Meta(), root.currentEnv().WorkingDirectory()
			if err := schema.SaveSessionMeta(root.stateDir, meta); err != nil {
				t.Fatal(err)
			}
			var full atomic.Bool
			full.Store(true)
			root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) {
				if child.depth == 2 {
					fillTranscriptDisk(t, child, &full)
				}
			}
			var clients, askerCalls, helperCalls atomic.Int32
			heal := func() {}
			crashed := filepath.Join(t.TempDir(), "crashed")
			root.cfg.testOnly.childClientFactory = func() *llm.Client {
				respond := func(llm.Request) llm.Response {
					helperCalls.Add(1)
					return agenttest.FinalResponse("helper")
				}
				if clients.Add(1) == 1 {
					respond = func(llm.Request) llm.Response {
						switch askerCalls.Add(1) {
						case 1:
							if refused {
								heal = refuseDelegateFinishes(root)
							}
							call := llm.ToolCallData{ID: "call_helper", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"never starts","delegation_allowance":0}`)}
							return agenttest.ToolCallResponse(call)
						case 2:
							// The asker has heard of the failure; the disk has not recovered.
							if err := os.CopyFS(crashed, os.DirFS(root.stateDir)); err != nil {
								t.Errorf("copy the state a crash leaves: %v", err)
							}
							full.Store(false)
							heal()
						}
						return agenttest.FinalResponse("the asker's answer")
					}
				}
				client := llm.NewClient()
				client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: respond})
				return client
			}

			asker := root.createDelegate(context.Background(), delegateArgs{Task: "ask a helper", DelegationAllowance: new(1)})
			if asker.Err != nil {
				t.Fatalf("create the asker: %v", asker.Err)
			}
			run := root.getSub(asker.ChildSessionID)
			run.mu.Lock()
			done := run.done
			run.mu.Unlock()
			select {
			case <-done:
			// TRIPWIRE: a hang guard only; the scripted run ends by itself.
			case <-time.After(30 * time.Second):
				t.Fatalf("the asker never finished after %d model calls", askerCalls.Load())
			}
			testwait.Until(t, "the asker's report", func() bool {
				return len(delegateAggregateSnapshot(t, root.delegateController, asker.DelegateID).PendingDeliveries) == 0
			})
			if outcome := delegateAggregateSnapshot(t, root.delegateController, asker.DelegateID).LatestOutcome; outcome == nil || outcome.Status != delegatestore.OutcomeCompleted {
				t.Fatalf("asker outcome = %#v, want completed", outcome)
			}
			if got := countAttentionEntries(t, transcriptPath(root.stateDir, root.ID()), delegateAttentionID(delegateDeliveryID(asker.DelegateID, 1))); got != 1 {
				t.Fatalf("the asker's report is in the conversation %d times, want once", got)
			}
			requireNestedFailedStartReportedOnce(t, root, asker)
			if got := helperCalls.Load(); got != 0 {
				t.Fatalf("the helper that never started called its model %d times", got)
			}

			client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
				return agenttest.FinalResponse("done")
			}})
			restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, crashed)
			if err != nil {
				t.Fatalf("restore after the crash: %v", err)
			}
			t.Cleanup(restored.Close)
			awaitTreeQuiesced(t, restored)
			requireNestedFailedStartReportedOnce(t, restored, asker)
		})
	}
}

// requireNestedFailedStartReportedOnce checks that asker's one helper ended its
// only generation failed, and that its report is acknowledged and in asker's
// transcript once.
func requireNestedFailedStartReportedOnce(t *testing.T, root *Session, asker delegateResult) {
	t.Helper()
	c := root.delegateController
	c.mu.Lock()
	var helpers []string
	for id, aggregate := range c.durable {
		if aggregate.Descriptor.ParentDelegateID == asker.DelegateID {
			helpers = append(helpers, id)
		}
	}
	c.mu.Unlock()
	if len(helpers) != 1 {
		t.Fatalf("helpers of the asker = %v, want one", helpers)
	}
	requireFailedStartReportedOnceTo(t, root, asker.ChildSessionID, helpers[0])
}

// requireChildAtRest checks that sub counts as no running child: nothing waits
// for a run that was never launched.
func requireChildAtRest(t *testing.T, sub *subagent) {
	t.Helper()
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.running || sub.driving || sub.finalizing || sub.status != SubagentFailed || !channelClosed(sub.done) {
		t.Fatalf("child running %t, driving %t, finalizing %t, status %q, done %t; want a failed child at rest",
			sub.running, sub.driving, sub.finalizing, sub.status, channelClosed(sub.done))
	}
}

// fillTranscriptDisk makes the disk under child's transcript refuse writes while
// full holds.
func fillTranscriptDisk(t *testing.T, child *Session, full *atomic.Bool) {
	t.Helper()
	useTranscriptDisk(t, child, guardedFs{Fs: afero.NewOsFs(), write: func() error {
		if full.Load() {
			return syscall.ENOSPC
		}
		return nil
	}})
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
	requireFailedStartReportedOnceTo(t, root, root.ID(), delegateID)
}

// requireFailedStartReportedOnceTo is requireFailedStartReportedOnce for a
// delegate of the session ownerID.
func requireFailedStartReportedOnceTo(t *testing.T, root *Session, ownerID, delegateID string) {
	t.Helper()
	aggregate := delegateAggregateSnapshot(t, root.delegateController, delegateID)
	if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("aggregate = %#v, want a settled failed generation", aggregate)
	}
	reportID := delegateAttentionID(delegateDeliveryID(delegateID, 1))
	if got := countAttentionEntries(t, transcriptPath(root.stateDir, ownerID), reportID); got != 1 {
		t.Fatalf("report %s is in the owner's transcript %d times, want once", reportID, got)
	}
	if len(aggregate.PendingDeliveries) != 0 {
		t.Fatalf("pending deliveries = %#v, want the report acknowledged", aggregate.PendingDeliveries)
	}
}
