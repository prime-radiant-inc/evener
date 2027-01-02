package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestDelegateIdleRelease_FiredTimerLeavesNoHandle pins the entry retirement:
// a fired callback drops its own installed handle, so the map never
// accumulates spent timer objects — each pinning its callback closure and the
// *Session it captures — for the life of the process.
func TestDelegateIdleRelease_FiredTimerLeavesNoHandle(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	s := newIdleReleaseTimerSession(c, fake)
	s.scheduleIdleRuntimeRelease(1)
	fake.Advance(delegateIdleReleaseDelayDefault + time.Second)
	fake.Drain()
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("fired grace timer left its handle installed; a spent timer must not pin its closure for the life of the process")
	}
}

// TestDelegateIdleRelease_CloseSweepsGraceTimers pins the shutdown sweep: a
// closing controller stops and drops every installed grace-timer handle, so
// the tree's teardown leaves no armed waiter and no retained closure behind.
func TestDelegateIdleRelease_CloseSweepsGraceTimers(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	s := newIdleReleaseTimerSession(c, fake)
	timersBefore := fake.BlockedCount()
	s.scheduleIdleRuntimeRelease(1)
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("arm parked %d grace timers, want 1", got)
	}
	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("closing left %d grace timers parked on the clock, want the sweep to stop them", got)
	}
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("closing left a grace-timer handle installed")
	}
}

// TestDelegateIdleRelease_OlderSameGenerationArmDoesNotDisplaceRetry pins the
// arm-sequence clause: a same-generation arm paused between creating its
// timer and installing it must not displace a newer retry of the same
// generation — if the paused timer has already fired, the displacement would
// stop the live retry and install a spent handle, leaving the delegate with no
// grace window at all.
func TestDelegateIdleRelease_OlderSameGenerationArmDoesNotDisplaceRetry(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	timersBefore := fake.BlockedCount()
	// The newer same-generation retry installs first.
	newer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", newer, 7, 2, new(atomic.Bool)); displaced != nil {
		t.Fatalf("first install displaced a timer, want none outstanding")
	}
	// The older arm, paused between arming and installing, completes last. It
	// must get its own timer back — the live retry stays installed.
	older := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", older, 7, 1, new(atomic.Bool)); displaced != older {
		t.Fatal("an older same-generation arm displaced the live retry; the swap must hand the stale timer back for stopping")
	}
	older.Stop()
	if got := fake.BlockedCount() - timersBefore; got != 1 {
		t.Fatalf("%d waiters parked after the stale arm stopped, want the newer retry alone", got)
	}
	c.mu.Lock()
	installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed.arm != 2 || installed.timer != newer {
		t.Fatalf("installed handle = %+v, want the newer retry (arm 2)", installed)
	}
}

// TestDelegateIdleRelease_ArmAfterCloseIsRejected pins the closing clause:
// the close's timer sweep empties the map exactly once, so an arm that
// reaches the swap after the sweep must be rejected — installing would arm a
// callback (and pin the *Session it captures) that no later close stops.
func TestDelegateIdleRelease_ArmAfterCloseIsRejected(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	timersBefore := fake.BlockedCount()
	timer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", timer, 7, 1, new(atomic.Bool)); displaced != timer {
		t.Fatal("a post-close arm installed; the swap must hand the timer back for stopping")
	}
	timer.Stop()
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("%d waiters remain after the post-close arm stopped", got)
	}
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("a post-close arm installed a handle the close's sweep will never reach")
	}
}

// TestDelegateIdleRelease_FiredArmIsNeverInstalled pins the spent-arm clause:
// the immediate-dispatch path (or any real preemption longer than the delay)
// can run the whole callback before the install step, and the callback's own
// retire found no entry to drop — installing would pin the spent closure for
// the life of the process, the exact leak the retirement exists to remove.
func TestDelegateIdleRelease_FiredArmIsNeverInstalled(t *testing.T) {
	c, fake := newIdleReleaseTimerFixture(t)
	timersBefore := fake.BlockedCount()
	spent := new(atomic.Bool)
	spent.Store(true)
	timer := fake.AfterFunc(time.Hour, func() {})
	if displaced := c.swapIdleReleaseTimer("dlg_x", timer, 7, 1, spent); displaced != timer {
		t.Fatal("an already-fired arm installed; the swap must hand the spent timer back for stopping")
	}
	timer.Stop()
	c.mu.Lock()
	_, installed := c.idleReleaseTimers["dlg_x"]
	c.mu.Unlock()
	if installed {
		t.Fatal("a spent timer was installed as the delegate's outstanding window")
	}
	if got := fake.BlockedCount() - timersBefore; got != 0 {
		t.Fatalf("%d waiters remain after the fired arm stopped", got)
	}
}

// TestDelegateIdleReleaseGenerationGuard pins the stale-timer contract: a
// grace timer stands down once any later generation has started or finalized,
// so an earlier generation's pending fire can never cut the newer
// generation's grace short.
func TestDelegateIdleReleaseGenerationGuard(t *testing.T) {
	c, _ := newIdleReleaseTimerFixture(t)
	seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
	if !c.idleReleaseGenerationCurrent("dlg_target", 1) {
		t.Fatal("guard rejected the generation whose finalize armed it")
	}
	if c.idleReleaseGenerationCurrent("dlg_target", 2) {
		t.Fatal("guard accepted a superseding generation")
	}
	if c.idleReleaseGenerationCurrent("dlg_missing", 1) {
		t.Fatal("guard accepted a missing delegate")
	}
}

// TestDelegateIdleRelease_ColdRestoreReopensItsScratch: a delegate's scratch is
// named in its root's tree, so the idle release keeps it and each cold restore
// of the delegate reopens that same directory with its files intact rather than
// minting a fresh one. Two release/restore cycles also pin that the first
// restored runtime's release leaves nothing that keeps the second from it.
func TestDelegateIdleRelease_ColdRestoreReopensItsScratch(t *testing.T) {
	// Not parallel: the sandboxed children mint their scratch under TMPDIR.
	t.Setenv("TMPDIR", t.TempDir())
	_, home := sbxLane(t)
	facts := sbxBwrapFacts(home)
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done one") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("done two") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("done three") }))
	// Teardown completes after the resident pointer is cleared. Key its
	// completion by runtime, not session ID, which both restores reuse.
	var teardownMu sync.Mutex
	teardownDone := make(map[*Session]chan struct{})
	teardownDoneFor := func(runtime *Session) chan struct{} {
		teardownMu.Lock()
		defer teardownMu.Unlock()
		if teardownDone[runtime] == nil {
			teardownDone[runtime] = make(chan struct{})
		}
		return teardownDone[runtime]
	}
	shortGrace := 100 * time.Millisecond
	s := newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, "scratch-continuity-*"),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:          true,
			minimalSystemPrompt:      true,
			noSyncJobStore:           true,
			sandboxProber:            sandboxtest.FakeProber{Facts: facts},
			delegateIdleReleaseDelay: &shortGrace,
			idleTeardownMemberSettled: func(runtime *Session) {
				done := teardownDoneFor(runtime)
				teardownMu.Lock()
				defer teardownMu.Unlock()
				select {
				case <-done: // a second settle of the same runtime
				default:
					close(done)
				}
			},
		},
	}))
	defer s.Close()
	tree := s.delegateController

	ctx := tripwireCtx(t)
	res := s.createDelegate(ctx, delegateArgs{Task: "own scratch", Sandbox: "workspace-write", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v (status=%s reason=%s)", res.Err, res.Status, res.Reason)
	}
	child := s.subagents.get(res.ChildSessionID)
	if child == nil {
		t.Fatalf("subagent %s not found", res.ChildSessionID)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("delegate run did not finish: %v", ctx.Err())
	}

	scratchDir := childScratchDir(t, child.sess)
	if want := filepath.Join("scratch", s.ID(), res.ChildSessionID); !filepath.IsAbs(scratchDir) || !strings.HasSuffix(scratchDir, want) {
		t.Fatalf("delegate scratch = %q, want it at %s in the root's tree", scratchDir, want)
	}
	artifact := filepath.Join(scratchDir, "artifact.txt")
	if err := os.WriteFile(artifact, []byte("durable"), 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	restoreAndCheck := func(label string, prev *subagent) *subagent {
		t.Helper()
		// The release follows the test's 100ms grace override.
		testwait.Until(t, "idle release of "+label, func() bool {
			tree.mu.Lock()
			released := tree.live[res.DelegateID] == nil || tree.live[res.DelegateID].runtime == nil
			tree.mu.Unlock()
			return released
		})
		// Pointer removal admits a racing cold restore while the old runtime
		// still holds its lease; that restore would fall back to a fresh
		// scratch. Wait for that exact runtime's teardown first.
		select {
		case <-teardownDoneFor(prev.sess):
		case <-time.After(15 * time.Second):
			t.Fatalf("idle teardown of %s did not finish", label)
		}
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer sendCancel()
		send := (delegateRuntime{owner: s}).send(sendCtx, res.DelegateID, "run "+label, 0).result
		if send.Err != nil {
			t.Fatalf("delegate_send after idle release (%s): %+v", label, send)
		}
		var restored *subagent
		testwait.Until(t, "cold-restored record for "+label, func() bool {
			restored = s.subagents.get(res.ChildSessionID)
			return restored != nil && restored != prev && restored.sess != nil
		})
		restored.mu.Lock()
		rdone := restored.done
		restored.mu.Unlock()
		select {
		case <-rdone:
		case <-sendCtx.Done():
			t.Fatalf("restored run (%s) did not finish: %v", label, sendCtx.Err())
		}
		if got := childScratchDir(t, restored.sess); filepath.Clean(got) != filepath.Clean(scratchDir) {
			t.Fatalf("restored delegate (%s) got scratch %q, want its own %q", label, got, scratchDir)
		}
		if data, err := os.ReadFile(artifact); err != nil || string(data) != "durable" {
			t.Fatalf("restored delegate (%s) lost its scratch file: read err = %v", label, err)
		}
		return restored
	}
	child = restoreAndCheck("first restore", child)
	_ = restoreAndCheck("second restore", child)
}

// childScratchDir is the scratch a delegate's own environment owns.
func childScratchDir(t *testing.T, sess *Session) string {
	t.Helper()
	local, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env is not a LocalExecutionEnvironment")
	}
	dir := local.SessionScratchDir()
	if dir == "" {
		t.Fatal("sandboxed child owns no scratch")
	}
	return dir
}

func TestDelegateControllerRestartThreeLevelTreeIsProviderFree(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_grandchild", "dlg_child")
	restarted := reopenDelegateController(t, c, path)
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		if !restarted.durable[id].CurrentRunOpen {
			t.Fatalf("%s was reconciled before external evidence collection", id)
		}
	}
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	for _, id := range []string{"dlg_parent", "dlg_child", "dlg_grandchild"} {
		aggregate := restarted.durable[id]
		if aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
			t.Fatalf("%s restart aggregate = %#v", id, aggregate)
		}
	}
	if len(restarted.live) != 0 {
		t.Fatalf("restart constructed live runtimes: %#v", restarted.live)
	}
}

func TestDelegateControllerRestartRepairsPreparedTerminalOnce(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	packet := delegateControllerReportedPacket("prepared")
	if _, _, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	if aggregate := restarted.durable["dlg_target"]; !aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseSettling {
		t.Fatalf("prepared run changed before Reconcile: %#v", aggregate)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	firstCount := countDelegateRunFinished(t, restarted, "dlg_target")
	if firstCount != 1 || restarted.durable["dlg_target"].LatestOutcome == nil || restarted.durable["dlg_target"].LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("prepared repair count=%d aggregate=%#v", firstCount, restarted.durable["dlg_target"])
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if got := countDelegateRunFinished(t, restarted, "dlg_target"); got != firstCount {
		t.Fatalf("run-finished count after second reconcile = %d, want %d", got, firstCount)
	}
}

// A run that failed and prepared its terminal packet, then lost its process
// before settling, keeps its cause through the restart's repair (#3327): the
// packet's metadata carries the error, and the repaired outcome has it.
func TestDelegateControllerRestartRepairKeepsAFailedRunsError(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	finish := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")})
	if _, _, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, finish.packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	outcome := restarted.durable["dlg_target"].LatestOutcome
	if outcome == nil || outcome.Status != delegatestore.OutcomeFailed || outcome.Error != "provider returned 500" {
		t.Fatalf("repaired outcome = %#v, want failed with the run's error", outcome)
	}
}

func TestDelegateControllerRestartCompletesStopBeforeAdmission(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if restarted.stop == nil || restarted.stop.requestSeq != requestSeq {
		t.Fatalf("restored stop = %#v, want request %d", restarted.stop, requestSeq)
	}
	if _, err := restarted.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart before reconcile = %v, want busy", err)
	}
	preRepairEvidence := emptyDelegateReconcileEvidence(restarted)
	if _, err := restarted.Reconcile(preRepairEvidence); err != nil {
		t.Fatalf("runtime-loss Reconcile: %v", err)
	}
	if restarted.stop == nil || restarted.durable["dlg_target"].CurrentRunOpen {
		t.Fatalf("runtime repair used pre-repair evidence to complete stop: stop=%#v aggregate=%#v", restarted.stop, restarted.durable["dlg_target"])
	}
	if _, err := restarted.Reconcile(preRepairEvidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("pre-repair evidence reuse error = %v, want busy", err)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("fresh Reconcile: %v", err)
	}
	if restarted.stop != nil || restarted.durable["dlg_target"].PendingStopSeq != 0 {
		t.Fatalf("restart stop remained pending: stop=%#v aggregate=%#v", restarted.stop, restarted.durable["dlg_target"])
	}
	if _, err := restarted.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("ReserveStart after completion: %v", err)
	}
}

func TestDelegateControllerReconcileRequiresExactEvidenceSnapshot(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	complete := emptyDelegateReconcileEvidence(c)
	tests := map[string]func(delegateReconcileEvidence) delegateReconcileEvidence{
		"missing shell": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			delete(e.Shells, "dlg_target")
			return e
		},
		"missing attention": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			delete(e.Attention, "dlg_target")
			return e
		},
		"extra shell": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			e.Shells["dlg_extra"] = shellRuntimeLossEvidence{}
			return e
		},
		"extra attention": func(e delegateReconcileEvidence) delegateReconcileEvidence {
			e.Attention["dlg_extra"] = nil
			return e
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			evidence := delegateReconcileEvidence{
				EvidenceVersion: complete.EvidenceVersion,
				Shells:          map[string]shellRuntimeLossEvidence{"dlg_target": {}},
				Attention:       map[string][]string{"dlg_target": nil},
			}
			if _, err := c.Reconcile(mutate(evidence)); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("Reconcile error = %v, want exact-snapshot rejection", err)
			}
		})
	}
}

func TestDelegateControllerRestartAfterStoppedFinishDoesNotFinishTwice(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	before := countDelegateRunFinished(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := countDelegateRunFinished(t, restarted, "dlg_target"); got != before {
		t.Fatalf("restart finished stopped generation twice: before=%d after=%d", before, got)
	}
}

func TestDelegateControllerRestartPreservesStopAdmissionClassificationAfterRunClosure(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	restarted := reopenDelegateController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("retry restored StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.previousLifecycle != delegateLifecycleRunning || second.outcome != "cancelled_by_request" {
		t.Fatalf("restored stop classification = %#v, want request %d running/cancelled_by_request", second, first.requestSeq)
	}
}

func TestDelegateControllerRestartPreservesSubtreeStopAdmissionClassification(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")

	first, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if first.previousLifecycle != delegateLifecycleIdle || first.outcome != "cancelled_by_request" {
		t.Fatalf("stop classification = %#v, want idle/cancelled_by_request", first)
	}

	restarted := reopenDelegateController(t, c, path)
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_parent")
	if err != nil {
		t.Fatalf("retry restored StopSubtree: %v", err)
	}
	if second.requestSeq != first.requestSeq || second.previousLifecycle != delegateLifecycleIdle || second.outcome != "cancelled_by_request" {
		t.Fatalf("restored stop classification = %#v, want request %d idle/cancelled_by_request", second, first.requestSeq)
	}
}

func TestDelegateControllerRestartCleansAttentionWithoutRuntime(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-1")
	restarted := reopenDelegateController(t, c, path)
	requirements := restarted.ReconcileRequirements()
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, requirements)
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if got := evidence.Attention["dlg_target"]; len(got) != 1 || got[0] != "attention-1" {
		t.Fatalf("pending attention = %#v", got)
	}
	plans, err := restarted.Reconcile(evidence)
	if err != nil || len(plans.attention) != 1 || plans.attention[0].runtime != nil {
		t.Fatalf("cold attention plans = %#v err=%v", plans.attention, err)
	}
	appendColdAttentionResolutionMarker(t, transcriptPath(restarted.stateDir, "child-dlg_target"), "child-dlg_target", "attention-1", attentionfold.Discarded, 0)
	if _, err := restarted.ReportAttentionResolved(requestSeq, evidence.EvidenceVersion, "dlg_target", "attention-1", attentionfold.Discarded, nil); err != nil {
		t.Fatalf("ReportAttentionResolved: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect evidence: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	if restarted.stop != nil {
		t.Fatalf("stop remained after attention cleanup: %#v", restarted.stop)
	}
}

func TestDelegateControllerRestartRepairsDescendantShellBeforeStopCompletion(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	appendDelegateControllerStopRequest(t, c, "dlg_parent")
	shellPath := filepath.Join(jobsDir(c.stateDir, "child-dlg_child"), "jobs.jsonl")
	seedDelegateShellStoreAt(t, shellPath)
	restarted := reopenDelegateController(t, c, path)
	evidence, err := collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := restarted.Reconcile(evidence)
	if err != nil || len(plans.shellRepairs) != 1 {
		t.Fatalf("shell repair plans = %#v err=%v", plans.shellRepairs, err)
	}
	if restarted.stop == nil {
		t.Fatal("stop completed before shell repair")
	}
	if err := executeDelegateShellRepair(plans.shellRepairs[0], time.Unix(20, 0).UTC()); err != nil {
		t.Fatalf("executeDelegateShellRepair: %v", err)
	}
	evidence, err = collectDelegateReconcileEvidence(restarted.stateDir, restarted.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect: %v", err)
	}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	if restarted.stop != nil {
		t.Fatalf("stop remained after shell repair: %#v", restarted.stop)
	}
}

func TestDelegateControllerReconcileRejectsStaleExternalEvidence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	evidence := emptyDelegateReconcileEvidence(c)
	plan := c.ReplayDeliveries()[0]
	token, admitted, err := c.BeginDelivery(plan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	if _, err := c.Reconcile(evidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("stale Reconcile error = %v, want busy", err)
	}
	if _, err := c.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
}

func TestDelegateControllerRestartPreservesOrderedDeliveries(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	plans := restarted.ReplayDeliveries()
	if len(plans) != 1 || plans[0].deliveryID != "dlg_target/delivery/1" {
		t.Fatalf("restart delivery head = %#v", plans)
	}
	token, admitted, err := restarted.BeginDelivery(plans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	next, err := restarted.CompleteDelivery(token, true)
	if err != nil || len(next.deliveries) != 1 || next.deliveries[0].deliveryID != "dlg_target/delivery/2" {
		t.Fatalf("next ordered delivery = %#v err=%v", next.deliveries, err)
	}
}

func TestDelegateControllerRestartDefersExternalStopDeliveryUntilCompletion(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	if plans := restarted.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("delivery replayed before stop completion: %#v", plans)
	}
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("completion deliveries = %#v err=%v", plans.deliveries, err)
	}
}

func TestDelegateControllerRestartIdleStopFencesQueuedCoveredDelivery(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	seedDelegateControllerDelivery(t, c, "dlg_child")
	appendDelegateControllerStopRequest(t, c, "dlg_parent")
	restarted := reopenDelegateController(t, c, path)
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(plans.deliveries) != 0 || len(restarted.durable["dlg_child"].PendingDeliveries) != 0 {
		t.Fatalf("covered delivery survived restart stop: plans=%#v pending=%#v", plans.deliveries, restarted.durable["dlg_child"].PendingDeliveries)
	}
}

func TestDelegateControllerRestartCannotCollideStopOrDeliveryIdentity(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	firstSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	restarted := reopenDelegateController(t, c, path)
	plans, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted))
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("Reconcile: plans=%#v err=%v", plans.deliveries, err)
	}
	token, admitted, err := restarted.BeginDelivery(plans.deliveries[0])
	if err != nil || !admitted || token.deliveryID == "" || token.processID == 0 {
		t.Fatalf("delivery token = %#v admitted=%t err=%v", token, admitted, err)
	}
	if _, err := restarted.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}
	second, _, _, err := restarted.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("second StopSubtree: %v", err)
	}
	if second.requestSeq <= firstSeq {
		t.Fatalf("new stop seq = %d, want > %d", second.requestSeq, firstSeq)
	}
}

// TestReplayDeliveries covers the ReplayDeliveries method.
func TestReplayDeliveries(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	deliveries := c.ReplayDeliveries()
	// Should return empty slice for a delegate with no deliveries.
	if deliveries == nil {
		t.Fatal("expected non-nil slice")
	}
}

// Settlement recovery needs only the durable log, root identity and clock.
func reopenSettlingDelegateController(t *testing.T, c *delegateTreeController, path string) *delegateTreeController {
	t.Helper()
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{store: reopened, rootSessionID: "root-session", now: c.now})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	return restarted
}

func TestDelegateControllerCrashAfterNormalSettlementFinishesPreparedOnce(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenSettlingDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen || aggregate.PreparedTerminal != nil || len(aggregate.PendingDeliveries) != 1 {
		t.Fatalf("reconciled aggregate = %#v", aggregate)
	}
	raw := readDelegateControllerFile(t, path)
	if got := bytes.Count(raw, []byte(`"delegate_terminal_prepared"`)); got != 1 {
		t.Fatalf("terminal-prepared event count = %d, want 1\n%s", got, raw)
	}
}

func TestDelegateControllerCrashAfterReportedSettlementPreservesPacket(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	want := delegateControllerReportedPacket("accepted")
	if _, _, err := c.prepareSettlementForTest(lease, &want); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	restarted := reopenSettlingDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, want) {
		t.Fatalf("reported crash delivery = %#v, want %#v", aggregate.PendingDeliveries, want)
	}
}

func TestDelegateControllerRestartFinishesEachPreparedPacketShape(t *testing.T) {
	tests := []struct {
		name            string
		packet          *delegatestore.TerminalPacket
		wantPacket      delegatestore.TerminalPacket
		wantOutcome     delegatestore.OutcomeStatus
		wantReason      string
		wantDisposition delegatestore.RunDisposition
	}{
		{
			name: "reported",
			packet: func() *delegatestore.TerminalPacket {
				packet := delegateControllerReportedPacket("accepted")
				return &packet
			}(),
			wantPacket:      delegateControllerReportedPacket("accepted"),
			wantOutcome:     delegatestore.OutcomeCompleted,
			wantDisposition: delegatestore.DispositionReported,
		},
		{
			name:            "missing terminal",
			wantPacket:      delegatetree.MissingTerminalPacket(),
			wantOutcome:     delegatestore.OutcomeFailed,
			wantReason:      "missing_terminal",
			wantDisposition: delegatestore.DispositionTerminalError,
		},
		{
			name: "terminal error",
			packet: func() *delegatestore.TerminalPacket {
				packet := delegatetree.TerminalErrorPacket("provider rejected request")
				return &packet
			}(),
			wantPacket:      delegatetree.TerminalErrorPacket("provider rejected request"),
			wantOutcome:     delegatestore.OutcomeFailed,
			wantReason:      "terminal_error",
			wantDisposition: delegatestore.DispositionTerminalError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, path := newControllerWithRunningDelegate(t, "dlg_target")
			lease := delegateLease{delegateID: "dlg_target", generation: 1}
			if _, _, err := c.prepareSettlementForTest(lease, test.packet); err != nil {
				t.Fatalf("BeginRunFinalization: %v", err)
			}
			restarted := reopenSettlingDelegateController(t, c, path)
			if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			aggregate := restarted.durable["dlg_target"]
			if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != test.wantOutcome || aggregate.LatestOutcome.Reason != test.wantReason {
				t.Fatalf("restart outcome = %#v, want status=%q reason=%q", aggregate.LatestOutcome, test.wantOutcome, test.wantReason)
			}
			if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, test.wantPacket) {
				t.Fatalf("restart delivery = %#v, want packet %#v", aggregate.PendingDeliveries, test.wantPacket)
			}
			if finish := latestDelegateControllerRunFinished(t, restarted, "dlg_target"); finish.Disposition != test.wantDisposition {
				t.Fatalf("restart disposition = %q, want %q", finish.Disposition, test.wantDisposition)
			}
		})
	}
}

func TestDelegateControllerRestartStoppingFinishUsesCanonicalPacket(t *testing.T) {
	live, _ := newControllerWithRunningDelegate(t, "dlg_live")
	liveLease := delegateLease{delegateID: "dlg_live", generation: 1}
	liveDiagnostic := delegateControllerReportedPacket("live diagnostic")
	if _, _, err := live.prepareSettlementForTest(liveLease, &liveDiagnostic); err != nil {
		t.Fatalf("live BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, live, "dlg_live")
	if _, err := live.FinishGeneration(liveLease, delegateFinish{outcome: delegatestore.OutcomeCompleted}); err != nil {
		t.Fatalf("live FinishGeneration: %v", err)
	}
	liveAggregate := live.durable["dlg_live"]
	if len(liveAggregate.PendingDeliveries) != 1 {
		t.Fatalf("live pending deliveries = %#v, want one", liveAggregate.PendingDeliveries)
	}

	restarting, path := newControllerWithRunningDelegate(t, "dlg_restart")
	restartLease := delegateLease{delegateID: "dlg_restart", generation: 1}
	restartDiagnostic := delegateControllerReportedPacket("restart diagnostic")
	if _, _, err := restarting.prepareSettlementForTest(restartLease, &restartDiagnostic); err != nil {
		t.Fatalf("restart BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, restarting, "dlg_restart")
	restarted := reopenSettlingDelegateController(t, restarting, path)
	evidence := emptyDelegateReconcileEvidence(restarted)
	evidence.Attention["dlg_restart"] = []string{"hold-stop-open"}
	if _, err := restarted.Reconcile(evidence); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	restartedAggregate := restarted.durable["dlg_restart"]
	if len(restartedAggregate.PendingDeliveries) != 1 {
		t.Fatalf("restart pending deliveries = %#v, want one", restartedAggregate.PendingDeliveries)
	}
	if got, want := restartedAggregate.PendingDeliveries[0].Packet, liveAggregate.PendingDeliveries[0].Packet; !reflect.DeepEqual(got, want) {
		t.Fatalf("restart stopped packet = %#v, want live canonical packet %#v", got, want)
	}
	if !reflect.DeepEqual(liveAggregate.PreparedTerminal, &liveDiagnostic) || !reflect.DeepEqual(restartedAggregate.PreparedTerminal, &restartDiagnostic) {
		t.Fatalf("prepared diagnostics changed: live=%#v restart=%#v", liveAggregate.PreparedTerminal, restartedAggregate.PreparedTerminal)
	}
	for name, aggregate := range map[string]*delegatestore.Aggregate{"live": liveAggregate, "restart": restartedAggregate} {
		if aggregate.Phase != delegatestore.PhaseStopping || aggregate.CurrentRunOpen || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || aggregate.LatestOutcome.Reason != "stopped_by_parent" {
			t.Fatalf("%s stopped aggregate = %#v", name, aggregate)
		}
	}
}

func TestDelegateControllerCrashBeforeCreateCommitLeavesNoChildArtifacts(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
	restarted := reopenDelegateController(t, c, path)
	if len(restarted.durable) != 0 || len(restarted.live) != 0 {
		t.Fatalf("pre-commit reservation survived restart: durable=%#v live=%#v", restarted.durable, restarted.live)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
}

func TestDelegateControllerCrashAfterCreateCommitReconcilesOwnedPartialArtifacts(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if got := c.durable[started.lease.delegateID].Descriptor; got.TranscriptRef != reservation.descriptor.TranscriptRef || got.WorkingDir != reservation.worktreePath {
		t.Fatalf("committed descriptor = %#v, want reserved deterministic paths", got)
	}
	assertDelegateControllerPathAbsent(t, reservation.transcriptPath)
	assertDelegateControllerPathAbsent(t, reservation.worktreePath)
	restarted := reopenDelegateController(t, c, path)
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	aggregate := restarted.durable[started.lease.delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("reconciled aggregate = %#v, want idle closed run", aggregate)
	}
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
		t.Fatalf("reconciled outcome = %#v, want failed/runtime_lost", aggregate.LatestOutcome)
	}
	if aggregate.Descriptor.TranscriptRef != reservation.descriptor.TranscriptRef || aggregate.Descriptor.WorkingDir != reservation.worktreePath {
		t.Fatalf("reconciled descriptor lost path ownership: %#v", aggregate.Descriptor)
	}
	events, err := restarted.store.Load()
	if err != nil {
		t.Fatalf("Load restarted store: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold restarted store: %v", err)
	}
	if !reflect.DeepEqual(folded, restarted.durable) {
		t.Fatalf("persisted fold differs from controller durable:\n got %#v\nwant %#v", folded, restarted.durable)
	}
}

func assertDelegateControllerPathAbsent(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		t.Fatal("expected a deterministic non-empty path")
	}
	if _, err := os.Lstat(filepath.Clean(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path %s exists or has unexpected error: %v", path, err)
	}
}

func TestDelegateWatch_SendDuringHandoffRetry(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	clk := agenttest.NewFakeClock()
	f.root.clock = clk
	failAppendN(f.sourceJM, jobstore.EventWatchSendPending, 1)
	lease := leaseForRun("dlg_source", 1)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
	}
	reportFinalizeTailDone(t, f.controller, lease, f.source)
	// The root can't drain its own notifications until this send returns.
	updateSessionTestConfig(f.root, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			clk.Advance(delegateFinalizationWaitCeiling)
			clk.Drain()
		}
	})
	reservation, err := f.root.reserveStartAfterFinalization(t.Context(), rootDelegateActor(f.root.ID()), lease.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.controller.AbortStart(reservation); err != nil {
		t.Fatal(err)
	}
	log := loadJobStoreEvents(t, f.sourceJM)
	if len(log) != 3 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice || log[2].Kind != jobstore.EventWatchCleared {
		t.Fatalf("journal at admission = %+v", log)
	}
	if entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath); len(entries) != 0 {
		t.Fatalf("premature attention = %+v", entries)
	}
	plan := plans.deliveries[0]
	if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
		t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
	if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plan.deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(*log[1].WatchSend) {
		t.Fatalf("attention after drain = %+v", entries)
	}
}

func TestDelegateWatch_RunEndMissingReceiverTranscript(t *testing.T) {
	t.Parallel()
	for _, cut := range []string{"outcome", "pending"} {
		t.Run(cut, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			f.root.clock = agenttest.NewFakeClock()
			c := f.controller
			created := delegateControllerCreatedEvent("dlg_receiver", "dlg_source")
			desc := &created.Created.Descriptor
			desc.ResolvedModel, desc.ResolvedProfileID = "test-model", "test-profile"
			if err := schema.SaveSessionMeta(c.stateDir, schema.SessionMeta{ID: desc.ChildSessionID}); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			_, err := c.appendLocked(created)
			c.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			receiver := &Session{id: desc.ChildSessionID, owningDelegateID: created.DelegateID, delegateController: c}
			lease := leaseForRun("dlg_source", 1)
			binding := delegateWatchSourceBinding{runtime: f.source, lease: &lease}
			if _, err := receiver.configureStableWatchOnSource("parent", binding, requireDelegateWatchArgs(t)); err != nil {
				t.Fatal(err)
			}
			if cut == "outcome" {
				failAppendN(f.sourceJM, jobstore.EventWatchSendPending, 1)
			}
			plans, err := c.FinishGeneration(lease, delegateFinish{})
			if err != nil || len(plans.deliveries) != 1 {
				t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
			}
			plan := plans.deliveries[0]
			if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
				t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
			}
			f.bootstrapTwice(t)
			entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
			if len(entries) != 1 || entries[0].Turn.AttentionID != delegateAttentionID(plan.deliveryID) {
				t.Fatalf("root attention = %+v", entries)
			}
			log := loadJobStoreEvents(t, f.sourceJM)
			if len(log) != 4 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice ||
				log[1].WatchSend.ReceiverSessionID != receiver.ID() || !exactWatchSendEvent(log[3], jobstore.EventWatchSendDropped, *log[1].WatchSend) ||
				log[3].WatchSend.DiagnosticReason == "" || len(jobstore.FoldWatchSends(log).Pending) != 0 {
				t.Fatalf("missing receiver settlement = %+v", log)
			}
		})
	}
}

func TestDelegateWatch_RunEndJournalCuts(t *testing.T) {
	t.Parallel()
	for _, cut := range []struct {
		name      string
		fail      jobstore.EventKind
		rows      int
		published bool
	}{
		{"outcome", jobstore.EventWatchSendPending, 1, false},
		{"pending", jobstore.EventWatchCleared, 2, false},
		{"clear", "", 3, false},
		{"receiver_sync", jobstore.EventWatchSendDelivered, 3, true},
		{"ack", "", 4, true},
	} {
		t.Run(cut.name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			f.root.clock = agenttest.NewFakeClock() // Hold retries at the cut.
			cfg := f.onlyWatchConfig(t)
			key := jobstore.WatchSendKey{
				VisibleSessionID: f.source.ID(), WatchID: cfg.watchID, WatchGeneration: cfg.generation,
				WatchTarget: "self", ResolvedWatchedIdentity: cfg.sourceDelegateID, ResolvedSendTo: cfg.send.To,
			}
			if cut.fail == jobstore.EventWatchCleared {
				failWatchClearedAppends(f.sourceJM, errors.New("interrupt clear"))
			} else if cut.fail != "" {
				failAppendN(f.sourceJM, cut.fail, 1)
			}
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
			if err != nil || len(plans.deliveries) != 1 {
				t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
			}
			plan := plans.deliveries[0]
			if !cut.published {
				f.root.state = SessionProcessing
			}
			if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred == cut.published {
				t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
			}
			if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := f.root.closeAttachedTranscript(); err != nil {
				t.Fatal(err)
			}
			crashJobManager(t, f.sourceJM)
			crashJobManager(t, f.rootJM)
			seedBootstrapControllerJournal(t, f)

			matchesNotice := func(send *jobstore.WatchSendState) bool {
				return send != nil && send.Key == key && send.EndNotice && send.StableReceiver &&
					send.SourceDelegateID == lease.delegateID && send.SourceDelegateGeneration == lease.generation &&
					send.ReceiverSessionID == f.root.ID() && send.ReceiverDelegateID == ""
			}
			var notice jobstore.WatchSendState
			check := func(rows int, published bool) {
				t.Helper()
				journal := loadJobStoreEvents(t, f.sourceJM)
				if len(journal) != rows || journal[0].Kind != jobstore.EventWatchRegistered {
					t.Fatalf("want %d source rows, got %+v", rows, journal)
				}
				if rows >= 2 {
					pending := journal[1].WatchSend
					if journal[1].Kind != jobstore.EventWatchSendPending || !matchesNotice(pending) || pending.DeliveryID == "" || pending.UpdateSeq != 1 {
						t.Fatalf("pending = %+v, want key %+v", pending, key)
					}
					if notice.DeliveryID != "" && pending.DeliveryID != notice.DeliveryID {
						t.Fatalf("replaced %s with %s", notice.DeliveryID, pending.DeliveryID)
					}
					notice = *pending
				}
				if rows >= 3 {
					cleared := journal[2]
					if cleared.Kind != jobstore.EventWatchCleared || cleared.WatchID != cfg.watchID || cleared.Watch == nil ||
						cleared.Watch.Generation != cfg.generation || cleared.Watch.EndReason != "auto_removed_terminal" {
						t.Fatalf("clear = %+v", cleared)
					}
				}
				if rows == 4 && (!exactWatchSendEvent(journal[3], jobstore.EventWatchSendDelivered, notice) ||
					!matchesNotice(journal[3].WatchSend) || len(jobstore.FoldWatchSends(journal).Pending) != 0) {
					t.Fatalf("settlement = %+v, want %+v", journal[3].WatchSend, notice)
				}
				var got, want []string
				for _, entry := range readAttentionTranscriptEntries(t, f.rootTranscriptPath) {
					got = append(got, entry.Turn.AttentionID)
				}
				if published {
					want = []string{delegateAttentionID(plan.deliveryID), watch.StableAttentionID(notice)}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("receiver attention = %q, want %q", got, want)
				}
			}
			check(cut.rows, cut.published)
			for range 2 {
				root := &Session{id: f.root.ID(), stateDir: f.controller.stateDir, state: SessionIdle}
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatal(err)
				}
				writer, entries, err := transcript.OpenWriterForSession(f.rootTranscriptPath, root.ID())
				if err != nil {
					t.Fatal(err)
				}
				root.attachTranscript(writer, transcript.EntriesOf(entries))
				if err := root.flushPendingDelegateDeliveries(); err != nil {
					t.Fatal(err)
				}
				if err := root.drainPendingWatchSends(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := len(root.delegateController.watchRunEnds); got != 0 {
					t.Errorf("retained %d watch run owners after drain", got)
				}
				if err := root.closeAttachedTranscript(); err != nil {
					t.Fatal(err)
				}
				if err := root.delegateController.store.Close(); err != nil {
					t.Fatal(err)
				}
				check(4, true)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ClaimRuntimeReclamation: guards, selection, and fencing
// ---------------------------------------------------------------------------

func TestClaimRuntimeReclamation_Guards(t *testing.T) {
	t.Run("nil_controller", func(t *testing.T) {
		t.Parallel()
		var c *delegateTreeController
		if _, err := c.ClaimRuntimeReclamation(1); err == nil {
			t.Fatal("expected error for nil controller")
		}
	})
	t.Run("zero_or_negative_required", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		for _, req := range []int{0, -1} {
			claim, err := c.ClaimRuntimeReclamation(req)
			if err != nil || claim != nil {
				t.Fatalf("ClaimRuntimeReclamation(%d) = (%v, %v), want (nil, nil)", req, claim, err)
			}
		}
	})
	t.Run("closing", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()
		if _, err := c.ClaimRuntimeReclamation(1); err == nil {
			t.Fatal("expected error for closing controller")
		}
	})
	t.Run("no_resident", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if claim != nil {
			t.Fatal("expected nil claim when no resident terminal runtimes")
		}
	})
}

func TestDelegateRuntimeReclaim_UsesPublicMaxRetainedTerminalDefault2048(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	if got := c.maxRetainedTerminal; got != defaultMaxRetainedTerminal {
		t.Fatalf("controller max_retained_terminal = %d, want public default %d", got, defaultMaxRetainedTerminal)
	}
}

func TestDelegateRuntimeReclaim_ClaimsOnlyQuiescentTerminalSubtrees(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	eligible := seedDelegateReclaimRuntime(t, c, "dlg_eligible", "", time.Unix(10, 0).UTC(), false, false)
	blocked := seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerRunning(t, c, "dlg_running_child", "dlg_blocked")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_eligible"}) {
		t.Fatalf("claimed runtimes = %#v, want only quiescent dlg_eligible", claim)
	}
	if got := claim.entries[0].runtime; got != eligible {
		t.Fatalf("claimed runtime = %p, want exact eligible runtime %p", got, eligible)
	}
	if got := c.live["dlg_blocked"].runtime; got != blocked {
		t.Fatalf("blocked subtree runtime changed during claim: got %p want %p", got, blocked)
	}
}

func TestDelegateRuntimeReclaim_RefusesSubtreeUnderLaneHandoff(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	seedDelegateReclaimRuntime(t, c, "dlg_fenced", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", time.Unix(9, 0).UTC(), false, false)
	if admission := c.beginSubtreeLaneHandoff("dlg_fenced"); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired", admission)
	}
	defer c.endSubtreeLaneHandoff("dlg_fenced")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil {
		t.Fatal("capacity reclamation claimed nothing with one free candidate")
	}
	defer func() { _ = c.AbortRuntimeReclamation(claim) }()
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, []string{"dlg_free"}) {
		t.Fatalf("claimed runtimes = %v, want only the unfenced dlg_free", got)
	}
}

// TestSubtreeLaneHandoffAllowsReclaimingClose covers the other side: while a
// reclamation claim is held, a session close racing it must still acquire the
// handoff for its own child lanes. Independent handoffs are refused later by
// the quiescence snapshot, which still sees the claim as active.
func TestSubtreeLaneHandoffAllowsReclaimingClose(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	seedDelegateReclaimRuntime(t, c, "dlg_coordinator", "", time.Unix(10, 0).UTC(), false, false)
	c.mu.Lock()
	c.reclaiming["dlg_coordinator"] = 1
	active := c.runtimeReclamationIntersectsProcessWorkLocked(c.subtreeMembersLocked("dlg_coordinator"))
	c.mu.Unlock()
	if !active {
		t.Fatal("reclaiming subtree does not read as active")
	}
	if admission := c.beginSubtreeLaneHandoff("dlg_coordinator"); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired for the reclaiming close", admission)
	}
	c.endSubtreeLaneHandoff("dlg_coordinator")
	c.mu.Lock()
	delete(c.reclaiming, "dlg_coordinator")
	c.mu.Unlock()
}

// TestDelegateRuntimeReclaim_SubtreeWithANeverRunMemberIsRefused pins the
// other half of claimableRuntimeSubtreeLocked's terminal check. A member that
// was created but has never run sits in PhaseIdle, so the phase clause alone
// would accept it; only the "no outcome yet" half of the check refuses it,
// and that refusal must still bail the whole subtree, the same as a running
// child does above.
func TestDelegateRuntimeReclaim_SubtreeWithANeverRunMemberIsRefused(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	eligible := seedDelegateReclaimRuntime(t, c, "dlg_eligible", "", time.Unix(10, 0).UTC(), false, false)
	blocked := seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerIdle(t, c, "dlg_never_run", "dlg_blocked")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_eligible"}) {
		t.Fatalf("claimed runtimes = %#v, want only quiescent dlg_eligible", claim)
	}
	if got := claim.entries[0].runtime; got != eligible {
		t.Fatalf("claimed runtime = %p, want exact eligible runtime %p", got, eligible)
	}
	if got := c.live["dlg_blocked"].runtime; got != blocked {
		t.Fatalf("blocked subtree runtime changed during claim: got %p want %p", got, blocked)
	}
}

func TestDelegateRuntimeReclaim_PrefersClosedThenAcknowledgedThenOldestThenID(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 16, 4)
	c.maxRetainedTerminal = 5
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_c", "", time.Unix(30, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_acknowledged", "", time.Unix(40, 0).UTC(), true, false)
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_b", "", time.Unix(20, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_closed", "", time.Unix(50, 0).UTC(), false, true)
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_a", "", time.Unix(20, 0).UTC(), false, false)

	claim, err := c.ClaimRuntimeReclamation(5)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	want := []string{"dlg_closed", "dlg_acknowledged", "dlg_unacked_a", "dlg_unacked_b", "dlg_unacked_c"}
	if got := reclamationRootIDs(claim); !reflect.DeepEqual(got, want) {
		t.Fatalf("reclamation preference = %v, want %v", got, want)
	}
}

// TestDelegateRuntimeReclaim_CarriedSteerDoesNotPinASettledSubtree pins the
// difference between the two kinds of pending steering admission.
//
// An ordinary admission means a live generation still owes work, and a subtree
// holding one is not quiescent. An admission carried across a covering stop
// means something quite different: its generation is over, and it is a parcel
// held for a successor that in the normal case never runs -- stopping a delegate
// is usually terminal, and once resumability is closed a successor is
// impossible. Treating that parcel as pending work pins the runtime, and
// because claimableRuntimeSubtreeLocked bails for the whole subtree on one
// member, it pins every sibling too. Each stopped-and-forgotten delegate would
// then burn a maxRetainedTerminal slot for the life of the process.
func TestDelegateRuntimeReclaim_CarriedSteerDoesNotPinASettledSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	settled := seedDelegateReclaimRuntime(t, c, "dlg_settled", "", time.Unix(10, 0).UTC(), false, false)

	// Exactly what CompleteSteerPersistence records on the stop-fenced path.
	c.mu.Lock()
	c.live["dlg_settled"].pendingSteers = []delegateSteeringAdmission{{
		entryID:                 "ent_carried",
		carriesAcrossGeneration: true,
	}}
	c.mu.Unlock()

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation with a carried steer held: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_settled"}) {
		t.Fatalf("claimed runtimes = %#v, want dlg_settled reclaimable despite the carried admission", claim)
	}
	if got := claim.entries[0].runtime; got != settled {
		t.Fatalf("claimed runtime = %p, want the settled runtime %p", got, settled)
	}
}

// An ORDINARY pending admission still pins its subtree: that one is a live
// generation's unfinished work, and reclaiming its runtime would drop it.
func TestDelegateRuntimeReclaim_OrdinaryPendingSteerStillPinsTheSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_busy", "", time.Unix(10, 0).UTC(), false, false)

	c.mu.Lock()
	c.live["dlg_busy"].pendingSteers = []delegateSteeringAdmission{{entryID: "ent_live"}}
	c.mu.Unlock()

	if _, err := c.ClaimRuntimeReclamation(1); err == nil {
		t.Fatal("a subtree owing live steering work was reclaimed")
	}
}

// ---------------------------------------------------------------------------
// Claim eligibility predicates
// ---------------------------------------------------------------------------

func TestDelegateIDInSet(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		id   string
		set  map[string]struct{}
		want bool
	}{
		{name: "empty_id", id: "", set: map[string]struct{}{"dlg_1": {}}, want: false},
		{name: "found", id: "dlg_1", set: map[string]struct{}{"dlg_1": {}}, want: true},
		{name: "not_found", id: "dlg_2", set: map[string]struct{}{"dlg_1": {}}, want: false},
		{name: "empty_map", id: "dlg_1", set: map[string]struct{}{}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := delegateIDInSet(tc.id, tc.set); got != tc.want {
				t.Fatalf("delegateIDInSet(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

func TestReclamationCoversLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		c    *delegateTreeController
		id   string
		want bool
	}{
		{name: "empty_id", c: &delegateTreeController{reclaiming: map[string]uint64{}}, id: "", want: false},
		{name: "direct", c: &delegateTreeController{reclaiming: map[string]uint64{"dlg_1": 1}}, id: "dlg_1", want: true},
		{
			name: "ancestor",
			c: &delegateTreeController{
				reclaiming: map[string]uint64{"dlg_parent": 1},
				durable: map[string]*delegatestore.Aggregate{
					"dlg_1":      {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_parent"}},
					"dlg_parent": {},
				},
			},
			id:   "dlg_1",
			want: true,
		},
		{
			name: "not_covered",
			c: &delegateTreeController{
				reclaiming: map[string]uint64{"dlg_other": 1},
				durable:    map[string]*delegatestore.Aggregate{"dlg_1": {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}}},
			},
			id:   "dlg_1",
			want: false,
		},
		{
			name: "nil_aggregate",
			c: &delegateTreeController{
				reclaiming: map[string]uint64{},
				durable:    map[string]*delegatestore.Aggregate{"dlg_1": nil},
			},
			id:   "dlg_1",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.c.reclamationCoversLocked(tc.id); got != tc.want {
				t.Fatalf("reclamationCoversLocked(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

// terminalIdleAggregate returns the baseline durable aggregate the
// resident-terminal eligibility cases share; each case mutates the one clause
// it pins.
func terminalIdleAggregate() *delegatestore.Aggregate {
	return &delegatestore.Aggregate{
		CurrentRunOpen: false,
		LatestOutcome:  &delegatestore.Outcome{},
		Phase:          delegatestore.PhaseIdle,
	}
}

func TestIsResidentTerminalRuntimeLocked(t *testing.T) {
	t.Run("running_delegate_harness", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.isResidentTerminalRuntimeLocked("dlg_target", c.durable["dlg_target"]) {
			t.Fatal("expected false for running delegate without terminal state")
		}
		if c.isResidentTerminalRuntimeLocked("nonexistent", nil) {
			t.Fatal("expected false for nonexistent delegate")
		}
	})
	cases := []struct {
		name string
		live map[string]*delegateLiveState
		agg  func() *delegatestore.Aggregate
		want bool
	}{
		{name: "nil_aggregate", agg: func() *delegatestore.Aggregate { return nil }, want: false},
		{name: "current_run_open", agg: func() *delegatestore.Aggregate { a := terminalIdleAggregate(); a.CurrentRunOpen = true; return a }, want: false},
		{name: "no_outcome", agg: func() *delegatestore.Aggregate { a := terminalIdleAggregate(); a.LatestOutcome = nil; return a }, want: false},
		{name: "wrong_phase", agg: func() *delegatestore.Aggregate {
			a := terminalIdleAggregate()
			a.Phase = delegatestore.PhaseRunning
			return a
		}, want: false},
		{name: "no_live", live: map[string]*delegateLiveState{}, agg: terminalIdleAggregate, want: false},
		{name: "with_binding", live: map[string]*delegateLiveState{"dlg_1": {binding: &delegateRuntimeBinding{}, runtime: &Session{}}}, agg: terminalIdleAggregate, want: false},
		{name: "no_runtime", live: map[string]*delegateLiveState{"dlg_1": {}}, agg: terminalIdleAggregate, want: false},
		{name: "eligible", live: map[string]*delegateLiveState{"dlg_1": {runtime: &Session{}}}, agg: terminalIdleAggregate, want: true},
		{name: "closed_phase", live: map[string]*delegateLiveState{"dlg_1": {runtime: &Session{}}}, agg: func() *delegatestore.Aggregate {
			a := terminalIdleAggregate()
			a.Phase = delegatestore.PhaseClosed
			return a
		}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &delegateTreeController{live: tc.live}
			if got := c.isResidentTerminalRuntimeLocked("dlg_1", tc.agg()); got != tc.want {
				t.Fatalf("isResidentTerminalRuntimeLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestResidentDelegateRuntime covers the residentDelegateRuntime method.
func TestResidentDelegateRuntime(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	// No live runtime attached: returns nil.
	if got := c.residentDelegateRuntime("dlg_target"); got != nil {
		t.Fatalf("expected nil for delegate without runtime, got %v", got)
	}
	// Nonexistent: returns nil.
	if got := c.residentDelegateRuntime("nonexistent"); got != nil {
		t.Fatalf("expected nil for nonexistent delegate, got %v", got)
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		c       *delegateTreeController
		members map[string]struct{}
		want    bool
	}{
		{name: "no_stop", c: &delegateTreeController{reclaiming: map[string]uint64{}, reservations: map[uint64]*delegateStartRecord{}}, want: false},
		{name: "with_stop", c: &delegateTreeController{stop: &delegateStopState{members: map[string]struct{}{"dlg_1": {}}}, reclaiming: map[string]uint64{}}, want: true},
		{name: "with_reclaiming", c: &delegateTreeController{reclaiming: map[string]uint64{"dlg_1": 1}}, want: true},
		{name: "steering_claims", c: &delegateTreeController{steeringClaims: map[uint64]*delegateSteeringClaim{1: {delegateID: "dlg_1"}}}, want: true},
		{name: "steering_claims_nil", c: &delegateTreeController{steeringClaims: map[uint64]*delegateSteeringClaim{1: nil}}, want: false},
		{name: "model_claims", c: &delegateTreeController{modelClaims: map[uint64]*delegateModelRequestClaim{1: {lease: delegateLease{delegateID: "dlg_1"}}}}, want: true},
		{name: "model_claims_nil", c: &delegateTreeController{modelClaims: map[uint64]*delegateModelRequestClaim{1: nil}}, want: false},
		{name: "settlement_claims", c: &delegateTreeController{settlementClaims: map[uint64]*delegateSettlementClaim{1: {lease: delegateLease{delegateID: "dlg_1"}}}}, want: true},
		{name: "settlement_claims_nil", c: &delegateTreeController{settlementClaims: map[uint64]*delegateSettlementClaim{1: nil}}, want: false},
		{name: "work", c: &delegateTreeController{work: map[uint64]*delegateShellWork{1: {owner: delegateLease{delegateID: "dlg_1"}}}}, want: true},
		{name: "work_nil", c: &delegateTreeController{work: map[uint64]*delegateShellWork{1: nil}}, want: false},
		{name: "deliveries_delegate_id", c: &delegateTreeController{deliveries: map[uint64]*delegateDeliveryAdmission{1: {delegateID: "dlg_1"}}}, want: true},
		{name: "deliveries_owner_id", c: &delegateTreeController{deliveries: map[uint64]*delegateDeliveryAdmission{1: {ownerID: "dlg_parent"}}}, members: map[string]struct{}{"dlg_parent": {}}, want: true},
		{name: "deliveries_nil", c: &delegateTreeController{deliveries: map[uint64]*delegateDeliveryAdmission{1: nil}}, want: false},
		{name: "delivery_claims_delegate_id", c: &delegateTreeController{deliveryClaims: map[string]*delegateDeliveryClaim{"claim-1": {delegateID: "dlg_1"}}}, want: true},
		{name: "delivery_claims_owner_id", c: &delegateTreeController{deliveryClaims: map[string]*delegateDeliveryClaim{"claim-1": {ownerID: "dlg_parent"}}}, members: map[string]struct{}{"dlg_parent": {}}, want: true},
		{name: "delivery_claims_nil", c: &delegateTreeController{deliveryClaims: map[string]*delegateDeliveryClaim{"claim-1": nil}}, want: false},
		{name: "quiet_claims", c: &delegateTreeController{quietClaims: map[uint64]*delegateQuietAttentionClaim{1: {lease: delegateLease{delegateID: "dlg_1"}}}}, want: true},
		{name: "quiet_claims_nil", c: &delegateTreeController{quietClaims: map[uint64]*delegateQuietAttentionClaim{1: nil}}, want: false},
		{name: "watch_enqueues_source", c: &delegateTreeController{watchEnqueues: map[uint64]*delegateWatchReceipt{1: {sourceDelegateID: "dlg_1"}}}, want: true},
		{name: "watch_enqueues_receiver", c: &delegateTreeController{watchEnqueues: map[uint64]*delegateWatchReceipt{1: {receiverDelegateID: "dlg_1"}}}, want: true},
		{name: "watch_enqueues_nil", c: &delegateTreeController{watchEnqueues: map[uint64]*delegateWatchReceipt{1: nil}}, want: false},
		{name: "watch_deliveries_source", c: &delegateTreeController{watchDeliveries: map[uint64]*delegateWatchReceipt{1: {sourceDelegateID: "dlg_1"}}}, want: true},
		{name: "watch_deliveries_receiver", c: &delegateTreeController{watchDeliveries: map[uint64]*delegateWatchReceipt{1: {receiverDelegateID: "dlg_1"}}}, want: true},
		{name: "watch_deliveries_nil", c: &delegateTreeController{watchDeliveries: map[uint64]*delegateWatchReceipt{1: nil}}, want: false},
		{name: "reconcile_order", c: &delegateTreeController{reconcileOrder: []delegateLease{{delegateID: "dlg_other"}, {delegateID: "dlg_1"}}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			members := tc.members
			if members == nil {
				members = map[string]struct{}{"dlg_1": {}}
			}
			if got := tc.c.runtimeReclamationIntersectsProcessWorkLocked(members); got != tc.want {
				t.Fatalf("runtimeReclamationIntersectsProcessWorkLocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_Reservations covers the
// reservations branch (lines 264-268).
func TestRuntimeReclamationIntersectsProcessWorkLocked_Reservations(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_1"},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for reservations match")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_ReservationsNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil reservation")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_InputClaims(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	binding := children.Bind(delegateLease{delegateID: "dlg_1", generation: 1}, &Session{}, false)
	if !binding.ClaimInput(&c.inputClaims, 1) {
		t.Fatal("could not claim start input")
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for inputClaims match")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_StopNoMatch covers the
// stop branch with non-matching members.
func TestRuntimeReclamationIntersectsProcessWorkLocked_StopNoMatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{members: map[string]struct{}{"dlg_other": {}}},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for non-matching stop")
	}
}

// ---------------------------------------------------------------------------
// CompleteRuntimeReclamation, AbortRuntimeReclamation, and claim release
// ---------------------------------------------------------------------------

func TestDelegateRuntimeReclaim_ClearsOnlyExactResidentPointers(t *testing.T) {
	t.Run("exact pointer clears", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		c.maxRetainedTerminal = 1
		runtime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": runtime}); err != nil {
			t.Fatalf("CompleteRuntimeReclamation: %v", err)
		}
		c.mu.Lock()
		got := c.live["dlg_target"].runtime
		c.mu.Unlock()
		if got != nil {
			t.Fatalf("completion retained exact closed runtime %p", got)
		}
	})

	t.Run("replacement pointer survives", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		c.maxRetainedTerminal = 1
		oldRuntime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		replacement := &Session{id: "replacement"}
		c.mu.Lock()
		c.live["dlg_target"].runtime = replacement
		c.mu.Unlock()
		if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": oldRuntime}); err != nil {
			t.Fatalf("CompleteRuntimeReclamation: %v", err)
		}
		c.mu.Lock()
		got := c.live["dlg_target"].runtime
		c.mu.Unlock()
		if got != replacement {
			t.Fatalf("completion cleared replacement runtime: got %p want %p", got, replacement)
		}
	})
}

func TestDelegateRuntimeReclaim_NoTimerUnloadEventOrStableDataDeletion(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 1
	runtime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
	before := readDelegateControllerFile(t, path)
	beforeAggregate := cloneDelegateControllerState(t, c.durable)["dlg_target"]

	for range 3 {
		if got := c.Snapshot().rows[0].id; got != "dlg_target" {
			t.Fatalf("idle observation changed stable identity to %q", got)
		}
	}
	c.mu.Lock()
	stillResident := c.live["dlg_target"].runtime
	c.mu.Unlock()
	if stillResident != runtime {
		t.Fatalf("idle observation reclaimed runtime without admission: got %p want %p", stillResident, runtime)
	}
	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": runtime}); err != nil {
		t.Fatalf("CompleteRuntimeReclamation: %v", err)
	}
	after := readDelegateControllerFile(t, path)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("process-only reclamation appended a durable event:\n before %q\n after  %q", before, after)
	}
	afterAggregate := c.durable["dlg_target"]
	if !reflect.DeepEqual(beforeAggregate, afterAggregate) {
		t.Fatalf("reclamation changed stable aggregate:\n before %#v\n after  %#v", beforeAggregate, afterAggregate)
	}
}

// Whether a runtime reclamation completes or aborts, the durable delegate
// history is unchanged by it, a later stop and reconcile keep both delegates,
// and a restart restores exactly that durable state with no process-only
// reclamation bookkeeping.
func TestReclamationCompletedOrAbortedLeavesDurableHistoryAcrossStopAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		complete bool
	}{
		{"complete", true},
		{"abort", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, path := newDelegateControllerTestHarness(t, 4, 2)
			controller.maxRetainedTerminal = 2
			seedDelegateReclaimRuntime(t, controller, "dlg_closed", "", time.Unix(10, 0).UTC(), true, true)
			seedDelegateReclaimRuntime(t, controller, "dlg_idle", "", time.Unix(20, 0).UTC(), true, false)
			seeded, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal seeded state: %v", err)
			}

			claim, err := controller.ClaimRuntimeReclamation(1)
			if err != nil {
				t.Fatalf("ClaimRuntimeReclamation: %v", err)
			}
			if tc.complete {
				closed := make(map[string]*Session, len(claim.entries))
				for _, entry := range claim.entries {
					closed[entry.delegateID] = entry.runtime
				}
				if err := controller.CompleteRuntimeReclamation(claim, closed); err != nil {
					t.Fatalf("CompleteRuntimeReclamation: %v", err)
				}
			} else if err := controller.AbortRuntimeReclamation(claim); err != nil {
				t.Fatalf("AbortRuntimeReclamation: %v", err)
			}
			afterReclaim, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal post-reclamation state: %v", err)
			}
			if !bytes.Equal(seeded, afterReclaim) {
				t.Fatalf("reclamation changed durable state:\n seeded=%s\n after=%s", seeded, afterReclaim)
			}

			if _, _, _, err := controller.StopSubtree(rootDelegateActor("root-session"), "dlg_idle"); err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			before, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal pre-restart state: %v", err)
			}
			restarted := reopenDelegateController(t, controller, path)
			after, err := json.Marshal(restarted.durable)
			if err != nil {
				t.Fatalf("marshal restarted state: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("restart changed durable state:\n before=%s\n after=%s", before, after)
			}
			if len(restarted.live) != 0 || len(restarted.reclamations) != 0 || len(restarted.reclaiming) != 0 {
				t.Fatalf("restart retained process-only reclamation state: live=%#v claims=%#v reclaiming=%#v", restarted.live, restarted.reclamations, restarted.reclaiming)
			}
			if len(restarted.durable) != 2 {
				t.Fatalf("reclamation deleted stable history: %#v", restarted.durable)
			}
		})
	}
}

func TestReleaseRuntimeReclamationLocked(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclamations: map[uint64]*delegateRuntimeReclamationClaim{
			1: {
				token: 1,
				entries: []delegateRuntimeReclamationEntry{
					{delegateID: "dlg_1"},
					{delegateID: "dlg_2"},
				},
			},
		},
		reclaiming: map[string]uint64{
			"dlg_1": 1,
			"dlg_2": 2, // already fenced again by a later claim
		},
	}
	claim := c.reclamations[1]
	c.releaseRuntimeReclamationLocked(claim)
	if _, exists := c.reclamations[1]; exists {
		t.Fatalf("expected claim to be deleted")
	}
	if want := map[string]uint64{"dlg_2": 2}; !maps.Equal(c.reclaiming, want) {
		t.Fatalf("reclaiming = %v, want only the later claim's fence %v", c.reclaiming, want)
	}
}

// ---------------------------------------------------------------------------
// reclaimDelegateRuntimeCapacity: residency-only capacity reclamation
// ---------------------------------------------------------------------------

func TestReclaimDelegateRuntimeCapacityNil(t *testing.T) {
	t.Parallel()
	var s *Session
	err := s.reclaimDelegateRuntimeCapacity(1)
	if err == nil {
		t.Fatalf("expected error for nil session")
	}
}

func TestReclaimDelegateRuntimeCapacityNilController(t *testing.T) {
	t.Parallel()
	s := &Session{}
	err := s.reclaimDelegateRuntimeCapacity(1)
	if err == nil {
		t.Fatalf("expected error for nil controller")
	}
}

func TestDelegateRuntimeReclaim_InsufficientCapacityFailsBeforeIDMintOrConstruction(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerRunning(t, c, "dlg_running_child", "dlg_blocked")
	minted := 0
	c.newDelegateID = func() string {
		minted++
		return "dlg_unexpected"
	}
	root := &Session{delegateController: c}
	c.rootRuntime = root
	constructed := 0
	root.cfg.testOnly.delegateRuntimeReclaimClose = func(*Session) { constructed++ }

	if err := root.reclaimDelegateRuntimeCapacity(1); err == nil || !strings.Contains(err.Error(), "retained delegate limit reached") {
		t.Fatalf("reclamation error = %v, want retained-limit refusal", err)
	}
	if minted != 0 || constructed != 0 {
		t.Fatalf("refused admission minted %d IDs and closed/constructed %d runtimes, want zero side effects", minted, constructed)
	}
}

func TestDelegateRuntimeReclaim_ReleasesPostorderAfterUnlock(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	parent := seedDelegateReclaimRuntime(t, c, "dlg_parent", "", time.Unix(10, 0).UTC(), false, false)
	child := seedDelegateReclaimRuntime(t, c, "dlg_child", "dlg_parent", time.Unix(20, 0).UTC(), false, false)
	root := &Session{delegateController: c}
	c.rootRuntime = root
	byRuntime := map[*Session]string{parent: "dlg_parent", child: "dlg_child"}
	var closed []string
	root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) {
		if !c.mu.TryLock() {
			t.Fatal("runtime close ran while the delegate controller mutex was held")
		}
		c.mu.Unlock()
		closed = append(closed, byRuntime[runtime])
	}

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}
	if !reflect.DeepEqual(closed, []string{"dlg_child", "dlg_parent"}) {
		t.Fatalf("close order = %v, want postorder [dlg_child dlg_parent]", closed)
	}
}

func TestDelegateRuntimeReclaim_CreateAndColdRestoreTriggerReclamation(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.delegateController.maxRetainedTerminal = 1
		resident := seedDelegateReclaimRuntime(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false)
		var closed []*Session
		root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) { closed = append(closed, runtime) }
		wantErr := errors.New("stop after reclamation before child construction")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point == "new_session" {
				return wantErr
			}
			return nil
		}

		result := root.createDelegate(context.Background(), delegateArgs{Task: "admission reclaims first"})
		if !errors.Is(result.Err, wantErr) {
			t.Fatalf("createDelegate error = %v, want post-reclamation construction fault", result.Err)
		}
		if !reflect.DeepEqual(closed, []*Session{resident}) {
			t.Fatalf("create reclamation closed = %v, want exact old runtime %p", closed, resident)
		}
	})

	t.Run("cold_restore", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.delegateController.maxRetainedTerminal = 1
		resident := seedDelegateReclaimRuntime(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false)
		root.delegateController.mu.Lock()
		target := delegateControllerCreatedEvent("dlg_restore", "")
		target.Created.Descriptor.OwnerSessionID = root.ID()
		_, err := root.delegateController.appendLocked(target)
		root.delegateController.mu.Unlock()
		if err != nil {
			t.Fatalf("seed restore target: %v", err)
		}
		reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.ID()), "dlg_restore")
		if err != nil {
			t.Fatalf("ReserveStart: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		var closed []*Session
		root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) { closed = append(closed, runtime) }
		if _, _, err := (delegateRuntime{owner: root}).restoreIdle(started); err == nil {
			t.Fatal("restoreIdle unexpectedly found missing committed session metadata")
		}
		if !reflect.DeepEqual(closed, []*Session{resident}) {
			t.Fatalf("cold restore reclamation closed = %v, want exact old runtime %p", closed, resident)
		}
		_, _ = root.delegateController.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "test_cleanup"})
	})
}

func TestCapacityReclaim_IsResidencyOnly(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 1

	runtime := newQueuePersistTestSession(t, t.TempDir())
	seedDelegateReclaimRuntimeSession(t, c, "dlg_old", "", time.Unix(5, 0).UTC(), false, false, runtime)

	root := newQueuePersistTestSession(t, t.TempDir())
	root.delegateController = c
	c.rootRuntime = root

	marker := installSessionEndMarkerHook(t, runtime)

	collected := make(chan []events.SessionEvent, 1)
	go func() {
		var kinds []events.SessionEvent
		for ev := range runtime.Events() {
			kinds = append(kinds, ev)
		}
		collected <- kinds
	}()

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}

	// The resident runtime is unloaded from memory: the exact live pointer is
	// cleared and the claim is settled.
	c.mu.Lock()
	live := c.live["dlg_old"]
	fenced := c.reclaiming["dlg_old"] != 0
	aggregate := c.durable["dlg_old"]
	c.mu.Unlock()
	if live != nil && live.runtime != nil {
		t.Fatalf("capacity reclamation left the resident runtime published: %p", live.runtime)
	}
	if fenced {
		t.Fatal("capacity reclamation left its claim fence installed")
	}

	// Durable delegate state survives as idle and resumable.
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable {
		t.Fatalf("reclaimed delegate durable state = %+v, want idle and resumable", aggregate)
	}

	// No terminal effects: no session_closed boundary, no SessionEnd hook, and
	// the session is not closed.
	kinds := <-collected
	if n := countKind(kinds, events.EventSessionEnd); n != 0 {
		t.Fatalf("residency-only reclamation emitted %d session end event(s): %v", n, kinds)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("residency-only reclamation ran the SessionEnd hook")
	}
	if got := runtime.State(); got == SessionClosed {
		t.Fatal("residency-only reclamation closed the session")
	}
	// The teardown pass is spent, proving the release really ran rather than
	// being skipped.
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("runtime teardown after reclamation = %v, want errRetirementTeardownSpent", err)
	}
}

func TestCapacityReclaim_KeepsDelegateResumable(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	original := tree.residentDelegateRuntime(d.DelegateID)
	if original == nil {
		t.Fatal("fixture: delegate has no resident runtime")
	}

	tree.maxRetainedTerminal = 1
	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}
	if got := tree.residentDelegateRuntime(d.DelegateID); got != nil {
		t.Fatalf("capacity reclamation kept runtime %p resident", got)
	}
	if got := root.subagents.get(d.ChildSessionID); got != nil {
		t.Fatal("capacity reclamation left the released runtime in the root manager")
	}

	root.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("resumed-after-reclaim")
	}))
	outcome := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "followup-after-reclaim", 0)
	if outcome.result.Err != nil {
		t.Fatalf("delegate_send after capacity reclamation: %v", outcome.result.Err)
	}
	restored := tree.residentDelegateRuntime(d.DelegateID)
	if restored == nil || restored == original {
		t.Fatalf("delegate_send runtime = %p, want a fresh cold-restored runtime distinct from %p", restored, original)
	}
}

// TestCapacityReclaimKeepsChildLaneLocked covers the residency-only contract on
// a real isolation lane: capacity reclamation releases the runtime without
// touching the delegate's lane. The lane stays registered and locked with its
// dirty contents intact, because the delegate it belongs to is still resumable
// and its next cold restore runs in that lane.
func TestCapacityReclaimKeepsChildLaneLocked(t *testing.T) {
	r := newWorktreeRepo(t)
	childID, lanePath, _ := r.seedIsolationLane(t)
	const parentID = "dlg_parent_reclaim"
	parentSess := newSession(t)
	childSess := newSession(t)
	c := r.s.delegateController
	parentSess.delegateController = c
	parentSess.owningDelegateID = parentID
	childSess.delegateController = c

	c.mu.Lock()
	childAggregate := c.durable[childID]
	if childAggregate == nil {
		c.mu.Unlock()
		t.Fatalf("child aggregate %s is missing", childID)
	}
	childAggregate.Descriptor.ParentDelegateID = parentID
	childAggregate.Phase = delegatestore.PhaseIdle
	if c.delegateChildren[parentID] == nil {
		c.delegateChildren[parentID] = make(map[string]struct{})
	}
	c.delegateChildren[parentID][childID] = struct{}{}
	childLive := c.live[childID]
	childLive.binding = nil
	childLive.runtime = childSess
	c.mu.Unlock()
	if err := os.WriteFile(filepath.Join(lanePath, "keep-me.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("dirty child lane: %v", err)
	}
	seedDelegateReclaimRuntimeSession(t, c, parentID, "", time.Unix(20, 0).UTC(), false, false, parentSess)
	c.maxRetainedTerminal = 1

	if registered, locked, reason := r.laneLocked(t, lanePath); !registered || !locked {
		t.Fatalf("fixture: child lane registered=%t locked=%t (%q) before reclamation", registered, locked, reason)
	}
	if err := r.s.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaim capacity: %v", err)
	}
	if registered, locked, reason := r.laneLocked(t, lanePath); !registered || !locked {
		t.Fatalf("residency-only reclamation deregistered or unlocked the kept child lane (registered=%t locked=%t, %q)", registered, locked, reason)
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("dirty child lane was removed instead of kept: %v", err)
	}
	if aggregate := delegateAggregateSnapshot(t, c, childID); !aggregate.Resumable {
		t.Fatalf("child delegate lost resumability across reclamation: %+v", aggregate)
	}
}

// TestCapacityReclaim_RefusesSharedTaskStoreOwner: residency-only release keeps
// every member resumable, so a subtree owning a shared task store must be
// refused exactly as the idle release refuses it. The owner stays resident and
// admission fails loudly instead of stranding the resolver's next restore.
func TestCapacityReclaim_RefusesSharedTaskStoreOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_owner", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_child", "dlg_owner", time.Unix(5, 0).UTC(), false, false)
	c.mu.Lock()
	c.durable["dlg_child"].Descriptor.SharedTaskStoreOwnerSessionID = c.durable["dlg_owner"].Descriptor.ChildSessionID
	c.mu.Unlock()

	if _, err := c.ClaimRuntimeReclamation(1); err == nil {
		t.Fatal("capacity reclamation claimed a subtree owning a shared task store")
	}
	c.mu.Lock()
	ownerRuntime := c.live["dlg_owner"].runtime
	c.mu.Unlock()
	if ownerRuntime == nil {
		t.Fatal("refused claim released the shared task store owner's runtime")
	}
}

// TestDelegateAttentionRestoreHold_ExcludedFromReclamationCapacity pins the
// held check inside isResidentTerminalRuntimeLocked on the capacity path: a
// held delegate must be excluded from BOTH the resident count and the claim's
// candidates. If it were counted but not claimable, needed would demand one
// more slot than the claimable candidates cover, and the admission would fail
// with a capacity refusal produced solely by the held entry — spurious,
// because the one free candidate satisfies the truthful requirement exactly.
func TestDelegateAttentionRestoreHold_ExcludedFromReclamationCapacity(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 2
	held := seedDelegateReclaimRuntime(t, c, "dlg_held", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", time.Unix(10, 0).UTC(), false, false)
	c.mu.Lock()
	c.holdAttentionRestoreLocked("dlg_held")
	c.mu.Unlock()
	defer c.releaseAttentionRestoreHold("dlg_held")

	// required == maxRetainedTerminal is the boundary: the truthful resident
	// count — dlg_free alone — requires exactly the one claimable slot, so the
	// claim must succeed; counting the held delegate too would demand two and
	// refuse where one free candidate already covers the need.
	claim, err := c.ClaimRuntimeReclamation(2)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation with a held resident: %v", err)
	}
	if claim == nil {
		t.Fatal("ClaimRuntimeReclamation declined with a held resident; the held delegate must not inflate the capacity requirement")
	}
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, []string{"dlg_free"}) {
		t.Fatalf("claimed runtimes = %v, want exactly dlg_free; a held delegate is neither capacity nor a candidate", got)
	}
	c.mu.Lock()
	heldRuntime := c.live["dlg_held"].runtime
	_, heldFenced := c.reclaiming["dlg_held"]
	c.mu.Unlock()
	if heldRuntime != held {
		t.Fatalf("held delegate's runtime was claimed or cleared: got %p, want %p", heldRuntime, held)
	}
	if heldFenced {
		t.Fatal("claim fenced the held delegate's runtime; a held delegate must not be claimed")
	}
	_ = c.AbortRuntimeReclamation(claim)
}

// FU2's measure-first deliverable: the delegate-tree controller's claim scans
// walk c.durable repeatedly per claim (subtreeMembersLocked re-scans every
// durable record once per tree level, memberIDsLeafFirstLocked compares by
// walking parent chains, and the shared-task-store check scans the durable
// set again), all under c.mu. Whether that cost justifies maintained
// indexes depends on what a claim actually costs at realistic worst-case
// trees, so these benchmarks measure the two claim entry points at the
// retained-terminal cap:
//
//   - ClaimRuntimeReclamation, the spawn-admission path: one claim per
//     delegate spawn once the retained cap is saturated.
//   - ClaimIdleRuntimeRelease, the per-finalize grace path: one claim per
//     delegate that finishes with retained scratch.
//
// Shapes: "flat" (every terminal a depth-1 child of the live root — the
// fan-out shape), "chain" (each terminal parented to the previous one —
// the fixed-point worst case; measured at 512 and 128 for the depth curve),
// and "mixed" (running mid-roots with terminal children — the realistic
// restored-children fanout). The live root and mids are never claimable;
// only the terminal leaves enter the candidates loop.
//
// Each iteration claims and then aborts: abort restores residency, so every
// iteration performs the full scan over the same tree.

func benchSeedReclaimTree(b *testing.B, shape string, count int) *delegateTreeController {
	b.Helper()
	c, _ := newDelegateControllerTestHarness(b, 8, 4)
	seedDelegateControllerRunning(b, c, "dlg_root", "")
	endedAt := time.Unix(10, 0).UTC()
	switch shape {
	case "flat":
		for i := range count {
			seedDelegateReclaimRuntime(b, c, fmt.Sprintf("dlg_t%05d", i), "dlg_root", endedAt, true, true)
		}
	case "chain":
		parent := "dlg_root"
		for i := range count {
			id := fmt.Sprintf("dlg_t%05d", i)
			seedDelegateReclaimRuntime(b, c, id, parent, endedAt, true, true)
			parent = id
		}
	case "mixed":
		mids := count / 32
		for m := range mids {
			mid := fmt.Sprintf("dlg_mid%04d", m)
			seedDelegateControllerRunning(b, c, mid, "dlg_root")
			for i := range 32 {
				seedDelegateReclaimRuntime(b, c, fmt.Sprintf("dlg_t%05d", m*32+i), mid, endedAt, true, true)
			}
		}
	default:
		b.Fatalf("unknown benchmark tree shape %q", shape)
	}
	// One slot short of the resident count, so an admission claim for one
	// more delegate must free two entries and the candidates loop always runs.
	c.maxRetainedTerminal = count - 1
	return c
}

func benchClaimRuntimeReclamation(b *testing.B, shape string, count int) {
	c := benchSeedReclaimTree(b, shape, count)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			b.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		if claim == nil {
			b.Fatalf("ClaimRuntimeReclamation returned no claim at a saturated cap")
		}
		if err := c.AbortRuntimeReclamation(claim); err != nil {
			b.Fatalf("AbortRuntimeReclamation: %v", err)
		}
	}
}

func benchClaimIdleRuntimeRelease(b *testing.B, shape string, count int, target string) {
	c := benchSeedReclaimTree(b, shape, count)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		claim, _, err := c.ClaimIdleRuntimeRelease(target)
		if err != nil {
			b.Fatalf("ClaimIdleRuntimeRelease(%s): %v", target, err)
		}
		if claim == nil {
			b.Fatalf("ClaimIdleRuntimeRelease(%s) returned no claim", target)
		}
		if err := c.AbortRuntimeReclamation(claim); err != nil {
			b.Fatalf("AbortRuntimeReclamation: %v", err)
		}
	}
}

func BenchmarkClaimRuntimeReclamationFlat2048(b *testing.B) {
	benchClaimRuntimeReclamation(b, "flat", 2048)
}

func BenchmarkClaimRuntimeReclamationMixed2048(b *testing.B) {
	benchClaimRuntimeReclamation(b, "mixed", 2048)
}

func BenchmarkClaimRuntimeReclamationChain128(b *testing.B) {
	benchClaimRuntimeReclamation(b, "chain", 128)
}

func BenchmarkClaimRuntimeReclamationChain512(b *testing.B) {
	benchClaimRuntimeReclamation(b, "chain", 512)
}

func BenchmarkClaimIdleRuntimeReleaseFlat2048(b *testing.B) {
	benchClaimIdleRuntimeRelease(b, "flat", 2048, "dlg_t00000")
}

func BenchmarkClaimIdleRuntimeReleaseChain512Leaf(b *testing.B) {
	benchClaimIdleRuntimeRelease(b, "chain", 512, fmt.Sprintf("dlg_t%05d", 511))
}

func BenchmarkClaimIdleRuntimeReleaseChain512Head(b *testing.B) {
	benchClaimIdleRuntimeRelease(b, "chain", 512, "dlg_t00000")
}

func TestRetirementDelegateCreateClaimFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim = %v state = %+v err = %v", claim, state, err)
	}
	defer c.Abort(claim, "")
	result := root.createDelegate(context.Background(), delegateArgs{Task: "retirement-create-sentinel"})
	if !errors.Is(result.Err, ErrRetirementUnavailable) {
		t.Errorf("create after claim error = %v, want ErrRetirementUnavailable", result.Err)
	}
	tree.mu.Lock()
	durable, reserved := len(tree.durable), len(tree.reservations)
	tree.mu.Unlock()
	if durable != 0 || reserved != 0 {
		t.Errorf("refused create left durable=%d reserved=%d, want no child identity or reservation", durable, reserved)
	}
}

func TestRetirementDelegateReservationClaimFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	defer c.Abort(claim, "")
	reservation, err := tree.ReserveCreate(rootDelegateActor(root.ID()), delegateControllerCreatedEvent("unused", "").Created.Descriptor)
	if reservation != nil {
		defer tree.AbortStart(reservation)
	}
	if !errors.Is(err, ErrRetirementUnavailable) || reservation != nil {
		t.Fatalf("ReserveCreate after claim = %v, %v; want refusal before reservation", reservation, err)
	}
}

func TestRetirementDelegateCloseClaimFirst(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	before, err := tree.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	defer c.Abort(claim, "")
	if err := tree.Close(context.Background()); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("Close after claim = %v, want retirement refusal", err)
	}
	after, err := tree.store.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("original store changed/closed: %v", err)
	}
	tree.mu.Lock()
	closing, stop := tree.closing, tree.stop
	tree.mu.Unlock()
	if closing || stop != nil {
		t.Errorf("refused Close published closing=%v stop=%v", closing, stop)
	}
}

func TestRetirementDelegateCreatedChildInheritsController(t *testing.T) {
	t.Parallel()
	root, _, c := newRetirementDelegateController(t)
	defer root.Close()
	result := root.createDelegate(context.Background(), delegateArgs{Task: "inherit-controller-sentinel"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("children = %d", len(children))
	}
	if got := children[0].retirementController.Load(); got != c.retirementController {
		t.Fatalf("child inherited %p, want exact process controller %p", got, c)
	}
}

func TestRetirementDelegateRealIdleSource(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	result := retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("real idle delegate %s not eligible: %+v %v", result.DelegateID, state, err)
	}
	defer c.Abort(claim, "")
	tree.mu.Lock()
	fence := tree.retirementClaim
	tree.mu.Unlock()
	if fence != claim {
		t.Fatal("tree fence is not exact outer claim")
	}
}

func TestRetirementDelegateStaleClaimCannotClearTreeFence(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	retirementIdleDelegate(t, root)
	first, _, err := c.TryClaim(true)
	if err != nil || first == nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := c.Abort(first, ""); err != nil {
		t.Fatal(err)
	}
	second, _, err := c.TryClaim(true)
	if err != nil || second == nil {
		t.Fatalf("second claim: %v", err)
	}
	defer c.Abort(second, "")
	tree.clearRetirementFence(first)
	if err := c.Abort(first, ""); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("stale abort: %v", err)
	}
	tree.mu.Lock()
	exact := tree.retirementClaim == second
	tree.mu.Unlock()
	if !exact {
		t.Fatal("stale claim cleared current tree fence")
	}
}

func TestRetirementDelegateReleaseExactRuntime(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no fence", "exact", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			original := tree.residentDelegateRuntime(d.DelegateID)
			provided := original
			if mode == "replacement" {
				if err := root.reclaimDelegateRuntimeCapacity(tree.maxRetainedTerminal); err != nil {
					t.Fatal(err)
				}
				_, sub, err := root.restoreColdDelegateAttentionRuntime(d.DelegateID)
				if err != nil {
					t.Fatal(err)
				}
				original = sub.sess
				if original == provided {
					t.Fatal("real reconstruction did not replace pointer")
				}
			}
			before, err := tree.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if mode != "no fence" {
				claim, state, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %+v %v", state, err)
				}
				defer c.Abort(claim, "")
			}
			durableBefore := retirementDelegateDurableState(t, tree)
			tree.releaseRetiredRuntimes(map[string]*Session{d.DelegateID: provided})
			want := original
			if mode == "exact" {
				want = nil
			}
			if tree.residentDelegateRuntime(d.DelegateID) != want {
				t.Fatal("release did not preserve exact pointer contract")
			}
			if !bytes.Equal(durableBefore, retirementDelegateDurableState(t, tree)) {
				t.Fatal("nonterminal pointer release changed original durable state")
			}
			after, err := tree.store.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("nonterminal pointer release changed durable events: %v", err)
			}
		})
	}
}
func TestRetirementAfterSharedLaneRemoval(t *testing.T) {
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	child := tree.residentDelegateRuntime(d.DelegateID)
	if err := root.retireRetainedSharedChild(t.Context(), child.currentEnv().WorkingDirectory(), d.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	f := retirementPreservationFixture{t: t, root: root, controller: c}
	f.retire()
}

func TestRetirementAfterWatchedDelegateRelease(t *testing.T) {
	f := newReleasedWatchFixture(t, "", true)
	c := retirementEvidenceController(t, f.root)
	f.root.client.Register(&retirementDelegateAdapter{name: "openai"})
	if _, err := f.root.ProcessInput(t.Context(), "settle", nil); err != nil {
		t.Fatal(err)
	}
	joinRetirementTreeEmitters(f.root)
	assertRetirementEvidenceEligible(t, c)
	if !f.runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("idle release refused the settled watched delegate")
	}
	owner := retirementPreservationFixture{t: t, root: f.root, controller: c}
	owner.retire()
}

// TestRetirementAfterIdleReleaseCoversReleasedMember: whole-tree retirement
// must claim and commit over a member whose runtime the idle release already
// released — production's shape after the grace period, which the fixtures
// that keep children warm otherwise hide. The released member must not block
// the claim, must keep its durable identity, and must not be torn down a
// second time.
func TestRetirementAfterIdleReleaseCoversReleasedMember(t *testing.T) {
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	result := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	live := tree.live[result.DelegateID]
	tree.mu.Unlock()
	if live == nil || live.runtime == nil {
		t.Fatal("fixture delegate is not resident before the idle release")
	}
	runtime := live.runtime
	if !runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("idle release refused the terminal fixture delegate")
	}

	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("whole-tree retirement refused over a released member: %+v %v", state, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = c.Abort(claim, "")
		}
	}()
	if err := c.Commit(claim); err != nil {
		t.Fatalf("commit whole-tree retirement over a released member: %v", err)
	}
	committed = true

	tree.mu.Lock()
	aggregate := tree.durable[result.DelegateID]
	tree.mu.Unlock()
	if aggregate == nil {
		t.Fatal("released member lost its durable identity at retirement")
	}
	// The idle release already spent this runtime's one teardown pass;
	// retirement over the released member must not have needed another.
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("released runtime teardown pass after retirement: err = %v, want errRetirementTeardownSpent", err)
	}
}

func TestRetirementDelegateIdleEntrypointsClaimFirst(t *testing.T) {
	t.Parallel()
	for name, enter := range map[string]func(*Session, *delegateTreeController, delegateResult) error{
		"attention open": func(_ *Session, tree *delegateTreeController, d delegateResult) error {
			_, err := tree.openDelegateAttention(d.DelegateID, "original-attention-sentinel")
			return err
		},
		"idle attach": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			installation, err := tree.beginIdleRuntimeInstallation(d.DelegateID)
			if err != nil {
				return err
			}
			defer installation.release()
			return installation.attach(root.subagents.get(d.ChildSessionID).sess)
		},
		"shell registration": func(_ *Session, tree *delegateTreeController, d delegateResult) error {
			tree.mu.Lock()
			generation := tree.durable[d.DelegateID].Generation
			before := len(tree.work)
			tree.mu.Unlock()
			_, err := tree.BeginShellWork(delegateLease{delegateID: d.DelegateID, generation: generation})
			tree.mu.Lock()
			after := len(tree.work)
			tree.mu.Unlock()
			if before != after {
				t.Error("refused shell registration allocated work")
			}
			return err
		},
		"reconcile": func(_ *Session, tree *delegateTreeController, _ delegateResult) error {
			plans, err := tree.Reconcile(emptyDelegateReconcileEvidence(tree))
			if plans.retirementRelease != nil {
				defer plans.retirementRelease()
			}
			return err
		},
		"steering": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, err := tree.BeginSteerPersistence(rootDelegateActor(root.ID()), d.DelegateID)
			return err
		},
		"attention reservation": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			r, err := tree.ReserveAttention(root.subagents.get(d.ChildSessionID).sess, "attention-sentinel")
			if r != nil {
				defer tree.AbortStart(r)
			}
			return err
		},
		"send": func(root *Session, _ *delegateTreeController, d delegateResult) error {
			return (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "send-sentinel", 0).result.Err
		},
		"cold reconstruct": func(root *Session, _ *delegateTreeController, d delegateResult) error {
			_, _, err := root.restoreColdDelegateAttentionRuntime(d.DelegateID)
			return err
		},
		"reserve start": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			r, err := tree.ReserveStart(rootDelegateActor(root.ID()), d.DelegateID)
			if r != nil {
				defer tree.AbortStart(r)
			}
			return err
		},
		"stop": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, _, _, err := tree.StopSubtree(rootDelegateActor(root.ID()), d.DelegateID)
			return err
		},
		"stop driver": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, _, _, err := tree.StopSubtreeAndDrive(context.Background(), rootDelegateActor(root.ID()), d.DelegateID)
			return err
		},
		"close resumability": func(root *Session, tree *delegateTreeController, d delegateResult) error {
			_, err := tree.CloseResumability(rootDelegateActor(root.ID()), d.DelegateID, "test-stop")
			return err
		},
		"capacity reclaim": func(_ *Session, tree *delegateTreeController, _ delegateResult) error {
			claim, err := tree.ClaimRuntimeReclamation(1)
			if claim != nil {
				defer tree.AbortRuntimeReclamation(claim)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, tree, c := newRetirementDelegateController(t)
			defer root.Close()
			d := retirementIdleDelegate(t, root)
			before, err := tree.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("claim: %+v %v", state, err)
			}
			defer c.Abort(claim, "")
			if err := enter(root, tree, d); !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("entry after claim = %v, want retirement refusal", err)
			}
			after, err := tree.store.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Errorf("refused entry changed original durable records: %v", err)
			}
		})
	}
}

// closedRetirementDelegateWithAttention appends and opens one attention item
// on an idle delegate, resolves it first when resolve is set, and closes the
// delegate's resumability. It returns the tree, the retirement controller and
// the delegate; the root closes with the test.
func closedRetirementDelegateWithAttention(t *testing.T, attentionID string, resolve bool) (*delegateTreeController, *RetirementController, delegateResult) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	t.Cleanup(func() { root.Close() })
	d := retirementIdleDelegateWithTranscriptAttention(t, root, attentionID, attentionID+"-content")
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	if resolve {
		if err := sub.sess.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err != nil {
			t.Fatal(err)
		}
	}
	plans, err := tree.CloseResumability(rootDelegateActor(root.ID()), d.DelegateID, "closure-sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatal(err)
	}
	return tree, c, d
}

// retirementDelegateWithPendingTranscriptAttention appends one attention item
// to a live idle delegate's transcript without opening it, so the transcript
// owes the item while the controller holds no wake for it.
func retirementDelegateWithPendingTranscriptAttention(t *testing.T, attentionID string) (*Session, *delegateTreeController, *RetirementController, delegateResult) {
	t.Helper()
	root, tree, c := newRetirementDelegateController(t)
	d := retirementIdleDelegateWithTranscriptAttention(t, root, attentionID, attentionID+"-content")
	return root, tree, c, d
}

// The other direction of the closed-delegate rule: ignoring a closed
// delegate's wakes never lets unresolved attention in its transcript through,
// whether its runtime is resident or not.
func TestRetirementDelegateUnresolvedAttentionOfClosedDelegateBlocks(t *testing.T) {
	t.Parallel()
	_, c, _ := closedRetirementDelegateWithAttention(t, "attention-unresolved-at-closure", false)
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("unresolved attention of a closed delegate escaped: %+v %v", state, err)
	}
}

// The fold is the full read's witness for pending attention even when no
// in-memory wake exists, which is why the full read drops the wake check.
func TestRetirementDelegatePendingTranscriptAttentionWithoutWakeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c, d := retirementDelegateWithPendingTranscriptAttention(t, "attention-pending-no-wake")
	defer root.Close()
	// The store row is the whole witness now: there is no in-memory wake
	// mirror to be absent, and a pending unheld row always raises the flag.
	rows := pendingAttentionRowsForTest(t, tree, d.DelegateID)
	if len(rows) != 1 || rows[0].HeldThrough != 0 || !needsAttentionForTest(t, tree, d.DelegateID) {
		t.Fatalf("fixture = rows:%#v, want one pending unheld row raising NeedsAttention", rows)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		_ = c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("pending transcript attention without a wake escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending transcript attention lost its owner: %+v", state)
	}
}

// A closed delegate with pending transcript attention but no in-memory wake is
// the case that forbids skipping its fold: after a cold restore the projection
// rebuilds no wake for a closed delegate, and the transcript is the only
// witness.
func TestRetirementDelegatePendingTranscriptAttentionOfClosedDelegateWithoutWakeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c, d := retirementDelegateWithPendingTranscriptAttention(t, "attention-pending-closed-no-wake")
	defer root.Close()
	closeDelegateControllerResumability(t, tree, d.DelegateID, "closure-sentinel")
	tree.mu.Lock()
	wakes := len(attentionWakeIDsOf(tree, d.DelegateID))
	aggregate := tree.durable[d.DelegateID]
	closed := aggregate != nil && aggregate.Phase == delegatestore.PhaseClosed && !aggregate.Resumable
	tree.mu.Unlock()
	rows := pendingAttentionRowsForTest(t, tree, d.DelegateID)
	if !closed || len(rows) != 1 || rows[0].HeldThrough != 0 {
		t.Fatalf("fixture = wakes:%d closed:%t rows:%#v, want a closed delegate with the pending store row", wakes, closed, rows)
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		_ = c.Abort(claim, "")
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention of a closed delegate without a wake escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending attention of a closed delegate lost its owner: %+v", state)
	}
}

// The non-blocking read has no transcript folds, so it keeps the wake check as
// its in-memory proxy: a resumable delegate's wake reports, a closed
// delegate's retained wake stays quiet (Resumable alone proves not closed).
func TestRetirementNonBlockingEvidenceWakeScope(t *testing.T) {
	t.Parallel()
	const delegateID = "dlg_target"
	t.Run("closed delegate wake is quiet", func(t *testing.T) {
		t.Parallel()
		const attentionID = "attention-closed-wake-quiet"
		c, _ := newControllerWithIdleDelegate(t, delegateID)
		closeDelegateControllerResumability(t, c, delegateID, "closure-sentinel")
		if !c.noteDelegateAttention(delegateID, attentionID) {
			t.Fatal("fixture did not retain the closed delegate's wake")
		}
		for _, blocker := range c.retirementNonBlockingEvidenceRead(true) {
			if blocker.Category == "delegate" && blocker.DelegateID == delegateID {
				t.Fatalf("closed delegate's retained wake reported as a blocker: %+v", blocker)
			}
		}
	})
	t.Run("resumable delegate wake reports", func(t *testing.T) {
		t.Parallel()
		const attentionID = "attention-open-wake-reported"
		c, _ := newControllerWithIdleDelegate(t, delegateID)
		if !c.noteDelegateAttention(delegateID, attentionID) {
			t.Fatal("fixture did not note the wake")
		}
		found := false
		for _, blocker := range c.retirementNonBlockingEvidenceRead(true) {
			if blocker.Category == "delegate" && blocker.DelegateID == delegateID {
				found = true
			}
		}
		if !found {
			t.Fatal("a resumable delegate's noted wake disappeared from the non-blocking read")
		}
	})
}

// The eligibility direction of the same owner: while the original attention
// source is pending the tree must deny a claim, and only the real owner's
// settlement of that exact source restores eligibility.
func TestRetirementDelegateAttentionPendingBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	const attentionID = "attention-pending-sentinel"
	d := retirementIdleDelegateWithTranscriptAttention(t, root, attentionID, "attention-pending-content")
	sub := root.subagents.get(d.ChildSessionID)
	if _, err := tree.openDelegateAttention(d.DelegateID, attentionID); err != nil {
		t.Fatal(err)
	}
	tree.mu.Lock()
	_, pending := attentionWakeIDsOf(tree, d.DelegateID)[attentionID]
	tree.mu.Unlock()
	if !pending {
		t.Fatal("original attention source was not populated")
	}
	claim, state, err := c.TryClaim(true)
	if claim != nil {
		if abortErr := c.Abort(claim, ""); abortErr != nil {
			t.Fatal(abortErr)
		}
	}
	if claim != nil || err != nil {
		t.Fatalf("pending attention escaped: %+v %v", state, err)
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == d.DelegateID
	}) {
		t.Fatalf("pending attention lost its original owner: %+v", state)
	}
	if !root.driveDelegateAttention(sub) {
		t.Fatal("real attention owner did not accept original source")
	}
	retirementSettleDelegate(t, root, d)
	if rows := pendingAttentionRowsForTest(t, tree, d.DelegateID); len(rows) != 0 {
		t.Fatalf("original attention was not settled: rows=%#v", rows)
	}
	claim, state, err = c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("settled attention blocks: %+v %v", state, err)
	}
	c.Abort(claim, "")
}

// retirementEvidence must answer whether a delegate owes unheld attention while
// it still holds c.mu: FinishGeneration mutates the same durable aggregate under
// that lock. An unheld row blocks retirement on open and closed delegates; a
// stop-held or journal-resolved row does not.
func TestRetirementEvidenceSnapshotsUnheldAttentionUnderLock(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	open := retirementIdleDelegate(t, root)
	closed := retirementIdleDelegate(t, root)
	tree.mu.Lock()
	tree.durable[closed.DelegateID].Phase = delegatestore.PhaseClosed
	tree.mu.Unlock()
	defer func() {
		tree.mu.Lock()
		tree.durable[closed.DelegateID].Phase = delegatestore.PhaseIdle
		tree.mu.Unlock()
	}()
	blocked := func(blockers []RetirementBlocker) bool {
		return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool {
			return b.Category == "delegate" && (b.DelegateID == open.DelegateID || b.DelegateID == closed.DelegateID)
		})
	}
	attentionIDs := make(map[string]string, 2)
	for _, d := range []delegateResult{open, closed} {
		attentionID := "attention-retirement-" + d.DelegateID
		sub := root.subagents.get(d.ChildSessionID)
		if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, "unheld "+d.DelegateID); err != nil {
			t.Fatalf("append attention for %s: %v", d.DelegateID, err)
		}
		attentionIDs[d.DelegateID] = attentionID
	}
	blockers, _, err := tree.retirementEvidence()
	if err != nil {
		t.Fatalf("retirementEvidence: %v", err)
	}
	if !blocked(blockers) {
		t.Fatalf("unheld attention on open and closed delegates did not block retirement: %+v", blockers)
	}
	// The stop holds one row quiet; the journal resolution spends the other.
	tree.mu.Lock()
	_, err = tree.appendLocked(attentionHeldEvent(open.DelegateID, attentionIDs[open.DelegateID], 1))
	tree.mu.Unlock()
	if err != nil {
		t.Fatalf("hold the open delegate's row: %v", err)
	}
	if err := tree.forgetDelegateAttention(closed.DelegateID, attentionIDs[closed.DelegateID]); err != nil {
		t.Fatalf("resolve the closed delegate's row: %v", err)
	}
	blockers, _, err = tree.retirementEvidence()
	if err != nil {
		t.Fatalf("retirementEvidence after settlement: %v", err)
	}
	if blocked(blockers) {
		t.Fatalf("held or resolved attention still blocked retirement: %+v", blockers)
	}

	// A concurrent FinishGeneration mutates the same durable aggregate. Reading
	// the queue without the controller lock is a data race; this phase fails
	// under -race before the snapshot is taken under the lock.
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	const raceDelegates = 32
	for i := range raceDelegates {
		seedDelegateControllerRunning(t, c, fmt.Sprintf("dlg_race_%d", i), "")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_, _, _ = c.retirementEvidence()
			}
		}
	})
	for i := range raceDelegates {
		lease := delegateLease{delegateID: fmt.Sprintf("dlg_race_%d", i), generation: 1}
		if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, reason: "completed"}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("FinishGeneration %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestRetirementColdDelegatePendingOutcomeBlocks(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	seedDelegateReclaimRuntime(t, tree, "cold-pending", "", time.Unix(1, 0), false, false)
	tree.mu.Lock()
	tree.live["cold-pending"].runtime = nil
	tree.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		defer c.Abort(claim, "")
		t.Fatal("cold pointer concealed pending durable outcome")
	}
	if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "delegate" && b.DelegateID == "cold-pending"
	}) {
		t.Fatalf("missing cold delegate blocker: %+v", state)
	}
}

// ---------------------------------------------------------------------------
// terminalFinishBatch
// ---------------------------------------------------------------------------

func TestTerminalFinishBatch(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 3}
	now := time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"test"`)}

	terminal, finish := terminalFinishBatch(lease, delegatestore.OutcomeFailed, "test_reason", now, packet)

	if terminal.Kind != delegatestore.EventDelegateTerminalPrepared {
		t.Fatalf("terminal kind = %v", terminal.Kind)
	}
	if terminal.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", terminal.DelegateID)
	}
	if terminal.TerminalPrepared == nil {
		t.Fatalf("expected TerminalPrepared")
	}
	if terminal.TerminalPrepared.Generation != 3 {
		t.Fatalf("generation = %d", terminal.TerminalPrepared.Generation)
	}
	if terminal.TerminalPrepared.Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("packet kind = %v", terminal.TerminalPrepared.Packet.Kind)
	}

	if finish.Kind != delegatestore.EventDelegateRunFinished {
		t.Fatalf("finish kind = %v", finish.Kind)
	}
	if finish.RunFinished == nil {
		t.Fatalf("expected RunFinished")
	}
	if finish.RunFinished.Outcome.Status != delegatestore.OutcomeFailed {
		t.Fatalf("outcome = %v", finish.RunFinished.Outcome.Status)
	}
	if finish.RunFinished.Outcome.Reason != "test_reason" {
		t.Fatalf("reason = %q", finish.RunFinished.Outcome.Reason)
	}
	if !finish.RunFinished.Outcome.EndedAt.Equal(now) {
		t.Fatalf("endedAt = %v", finish.RunFinished.Outcome.EndedAt)
	}
	if finish.RunFinished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("disposition = %v", finish.RunFinished.Disposition)
	}
	if finish.RunFinished.DeliveryID != delegatetree.DeliveryID("dlg_1", 3) {
		t.Fatalf("deliveryID = %q", finish.RunFinished.DeliveryID)
	}
}

func TestDelegateWatch_FinishModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		disposition delegatestore.RunDisposition
		emit        bool
		every       int
		wantNotice  bool
	}{
		{"reported/frame", delegatestore.DispositionReported, true, 1, false},
		{"reported/silent", delegatestore.DispositionReported, false, 1, true},
		{"reported/suppressed", delegatestore.DispositionReported, true, 2, true},
		{"failed/frame", delegatestore.DispositionTerminalError, true, 1, false},
		{"failed/silent", delegatestore.DispositionTerminalError, false, 1, true},
		{"quiet/frame", delegatestore.DispositionCompletedNoAction, true, 1, false},
		{"quiet/silent", delegatestore.DispositionCompletedNoAction, false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *stableWatchRuntimeFixture
			if tc.disposition == delegatestore.DispositionCompletedNoAction {
				c, path := newControllerWithIdleDelegate(t, "dlg_source")
				startDelegateAttentionEvidenceGeneration(t, c, "dlg_source")
				f = bindStableWatchRuntime(t, nil, c, path)
			} else {
				f = newStableWatchRuntimeBase(t, nil)
			}
			_, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
				"operation": "create", "source": "dlg_source", "events": []any{"assistant.tool"}, "every": tc.every,
			}, 4096)
			if err != nil {
				t.Fatal(err)
			}
			cfg := f.onlyWatchConfig(t)
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			if tc.emit {
				onSessionEventKD(f.sourceJM, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file"})
				if _, err := f.sourceJM.drainWatchSends(""); err != nil {
					t.Fatal(err)
				}
			}

			var plans delegateMutationPlans
			switch tc.disposition {
			case delegatestore.DispositionReported:
				packet := delegateControllerReportedPacket("result")
				if continued, _, err := f.controller.prepareSettlementForTest(lease, &packet); err != nil || continued {
					t.Fatalf("prepare reported result: continued=%t err=%v", continued, err)
				}
				plans, err = f.controller.FinishGeneration(lease, delegateFinish{})
			case delegatestore.DispositionTerminalError:
				plans, err = f.controller.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "provider_failed"})
			case delegatestore.DispositionCompletedNoAction:
				plans, err = finishQuietWatchRun(t, f.controller, lease)
			}
			if err != nil {
				t.Fatal(err)
			}
			finish := latestDelegateControllerRunFinished(t, f.controller, lease.delegateID)
			if finish.Disposition != tc.disposition {
				t.Fatalf("disposition = %s, want %s", finish.Disposition, tc.disposition)
			}
			var want []string
			if tc.disposition != delegatestore.DispositionCompletedNoAction {
				want = append(want, delegateAttentionID(finish.DeliveryID))
			}
			got := drainWatchRunAttention(t, f, plans, len(want))
			clears := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchCleared)
			if len(clears) != 1 || clears[0].WatchID != cfg.watchID || clears[0].Watch.Generation != cfg.generation {
				t.Fatalf("watch clears = %+v", clears)
			}
			sends := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchSendDelivered)
			if len(sends) != 1 {
				t.Fatalf("watch deliveries = %d, want 1", len(sends))
			}
			send := sends[0].WatchSend
			if send.EndNotice != tc.wantNotice || send.Key.WatchID != cfg.watchID || send.Key.WatchGeneration != cfg.generation {
				t.Fatalf("unexpected delivery: %+v", send)
			}
			id := watch.StableAttentionID(*send)
			if tc.wantNotice {
				want = append(want, id)
			} else {
				want = append([]string{id}, want...)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("receiver attention = %v, want %v", got, want)
			}
		})
	}
}

func finishQuietWatchRun(t *testing.T, c *delegateTreeController, lease delegateLease) (delegateMutationPlans, error) {
	t.Helper()
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || !recorded {
		t.Fatalf("record no action: recorded=%t err=%v", recorded, err)
	}
	claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continued {
		t.Fatalf("begin finalization: continued=%t err=%v", continued, err)
	}
	testwait.Receive(t, "quiet finalization", claim.ready)
	if prepared, err := c.prepareNoAction(claim, delegateFinishFromRun(delegateTerminalRunInputs{})); err != nil || !prepared {
		t.Fatalf("prepare no action: prepared=%t err=%v", prepared, err)
	}
	return c.FinishNoAction(claim, "")
}

func TestDelegateWatch_FinishFailedStartOnlyReportsFailure(t *testing.T) {
	t.Parallel()
	c, path := newControllerWithIdleDelegate(t, "dlg_source")
	started := commitDelegateControllerStart(t, c, "dlg_source")
	f := bindStableWatchRuntime(t, nil, c, path)
	// A committed start cannot promise an end notice before it becomes ready.
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": "dlg_source", "events": []any{"assistant.tool"},
	}, 4096); err == nil {
		t.Fatal("watch accepted before input admission")
	}
	plans, _, err := c.FailCommittedStart(started.lease, delegateFinish{}, "construction_failed", nil)
	if err != nil {
		t.Fatal(err)
	}
	finish := latestDelegateControllerRunFinished(t, c, started.lease.delegateID)
	got := drainWatchRunAttention(t, f, plans, 1)
	if finish.Outcome.Status != delegatestore.OutcomeFailed || !slices.Equal(got, []string{delegateAttentionID(finish.DeliveryID)}) {
		t.Fatalf("outcome = %s, receiver attention = %v", finish.Outcome.Status, got)
	}
}

func drainWatchRunAttention(t *testing.T, f *stableWatchRuntimeFixture, plans delegateMutationPlans, wantPackets int) []string {
	t.Helper()
	if len(plans.deliveries) != wantPackets {
		t.Fatalf("ordinary packets = %d, want %d", len(plans.deliveries), wantPackets)
	}
	for _, plan := range plans.deliveries {
		if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
			t.Fatalf("deliver packet: deferred=%t err=%v", deferred, err)
		}
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range readAttentionTranscriptEntries(t, f.rootTranscriptPath) {
		ids = append(ids, e.Turn.AttentionID)
	}
	return ids
}

// ---------------------------------------------------------------------------
// delegateControllerRunStartedEvent
// ---------------------------------------------------------------------------

func TestDelegateControllerRunStartedEvent(t *testing.T) {
	t.Parallel()
	now := time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	event := delegateControllerRunStartedEvent("dlg_1", 5, delegatestore.TriggerAttention, now)
	if event.Kind != delegatestore.EventDelegateRunStarted {
		t.Fatalf("kind = %v", event.Kind)
	}
	if event.DelegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", event.DelegateID)
	}
	if event.RunStarted == nil {
		t.Fatalf("expected RunStarted")
	}
	if event.RunStarted.Generation != 5 {
		t.Fatalf("generation = %d", event.RunStarted.Generation)
	}
	if event.RunStarted.Trigger != delegatestore.TriggerAttention {
		t.Fatalf("trigger = %v", event.RunStarted.Trigger)
	}
	if !event.RunStarted.StartedAt.Equal(now) {
		t.Fatalf("startedAt = %v", event.RunStarted.StartedAt)
	}
}

// ---------------------------------------------------------------------------
// cloneDelegateStartDescriptor
// ---------------------------------------------------------------------------

func TestCloneDelegateStartDescriptor(t *testing.T) {
	t.Parallel()
	t.Run("basic", func(t *testing.T) {
		desc := delegatestore.Descriptor{
			Task:       "do something",
			AgentType:  "default",
			Resumable:  true,
			WorkingDir: "/path",
		}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Task != "do something" || clone.AgentType != "default" {
			t.Fatalf("clone fields wrong: %+v", clone)
		}
	})
	t.Run("slices deep-copied", func(t *testing.T) {
		desc := delegatestore.Descriptor{
			TaskTemplates:      []taskpkg.TaskTemplate{{Title: "t1"}},
			ToolNameCeiling:    []string{"tool1"},
			FrozenSkillNames:   []string{"skill1"},
			FrozenSkillBodies:  []string{"body1"},
			ResultSchema:       json.RawMessage(`{"type":"object"}`),
			ExplicitToolGrants: []string{"grant1"},
		}
		clone := cloneDelegateStartDescriptor(desc)
		// Modify original
		desc.TaskTemplates[0] = taskpkg.TaskTemplate{Title: "modified"}
		desc.ToolNameCeiling[0] = "modified"
		desc.FrozenSkillNames[0] = "modified"
		desc.FrozenSkillBodies[0] = "modified"
		desc.ExplicitToolGrants[0] = "modified"
		// Verify clone is unaffected
		if clone.TaskTemplates[0].Title != "t1" {
			t.Fatalf("TaskTemplates not deep-copied")
		}
		if clone.ToolNameCeiling[0] != "tool1" {
			t.Fatalf("ToolNameCeiling not deep-copied")
		}
		if clone.FrozenSkillNames[0] != "skill1" {
			t.Fatalf("FrozenSkillNames not deep-copied")
		}
		if clone.FrozenSkillBodies[0] != "body1" {
			t.Fatalf("FrozenSkillBodies not deep-copied")
		}
		if clone.ExplicitToolGrants[0] != "grant1" {
			t.Fatalf("ExplicitToolGrants not deep-copied")
		}
	})
	t.Run("sandbox deep-copied", func(t *testing.T) {
		network := true
		desc := delegatestore.Descriptor{
			Sandbox: &delegatestore.SandboxSnapshot{
				Network:            &network,
				DenylistAdd:        []string{"x"},
				DenylistRemove:     []string{"y"},
				ExtraWritableRoots: []string{"/w"},
				ExtraReadRoots:     []string{"/r"},
			},
		}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Sandbox == nil {
			t.Fatalf("expected sandbox to be cloned")
		}
		if clone.Sandbox.Network == nil {
			t.Fatalf("expected network to be cloned")
		}
		// Modify original
		desc.Sandbox.DenylistAdd[0] = "modified"
		*desc.Sandbox.Network = false
		// Verify clone is unaffected
		if clone.Sandbox.DenylistAdd[0] != "x" {
			t.Fatalf("DenylistAdd not deep-copied")
		}
		if *clone.Sandbox.Network != true {
			t.Fatalf("Network not deep-copied")
		}
	})
	t.Run("nil sandbox", func(t *testing.T) {
		desc := delegatestore.Descriptor{}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Sandbox != nil {
			t.Fatalf("expected nil sandbox preserved")
		}
	})
	t.Run("provenance cloned", func(t *testing.T) {
		desc := delegatestore.Descriptor{
			Provenance: &provenance.Causal{ChainTruncated: true},
		}
		clone := cloneDelegateStartDescriptor(desc)
		if clone.Provenance == nil {
			t.Fatalf("expected provenance to be cloned")
		}
		if !clone.Provenance.ChainTruncated {
			t.Fatalf("expected ChainTruncated to be preserved")
		}
	})
}

func TestDelegateControllerCreatedAppendFailurePublishesNothing(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	beforeBytes := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	commit, err := c.CommitStart(reservation)
	if err == nil {
		t.Fatal("CommitStart succeeded after store close")
	}
	if len(commit.plan.rows) != 0 {
		t.Fatalf("failed commit published plan %#v", commit.plan)
	}
	if len(c.durable) != 0 || len(c.live) != 0 {
		t.Fatalf("failed create published durable=%#v live=%#v", c.durable, c.live)
	}
	if turns, drives := c.capacityInUse(); turns != 0 || drives != 0 {
		t.Fatalf("capacity after failed create = (%d, %d), want zero", turns, drives)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("bytes changed after failed create:\n got %q\nwant %q", got, beforeBytes)
	}
}

func TestDelegateControllerRunStartedAppendFailureDoesNotInstallBinding(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	beforeBytes := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	commit, err := c.CommitStart(reservation)
	if err == nil {
		t.Fatal("CommitStart succeeded after store close")
	}
	if len(commit.plan.rows) != 0 {
		t.Fatalf("failed run start published plan %#v", commit.plan)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Generation != 0 || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("aggregate after failed run start = %#v", aggregate)
	}
	if live := c.live["dlg_target"]; live != nil && live.binding != nil {
		t.Fatalf("binding installed after failed run start: %#v", live.binding)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after failed run start = %d, want zero", turns)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("bytes changed after failed run start:\n got %q\nwant %q", got, beforeBytes)
	}
}

func TestDelegateControllerCreateCommitIsOneAtomicBatch(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	reservation, err := c.ReserveCreate(rootDelegateActor("root-session"), delegateControllerCreateDescriptor())
	if err != nil {
		t.Fatalf("ReserveCreate: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 2 || !bytes.Contains(lines[1], []byte(`"delegate_created"`)) || !bytes.Contains(lines[1], []byte(`"delegate_run_started"`)) {
		t.Fatalf("create commit is not one created+run-started batch:\n%s", raw)
	}
	if row := started.plan.rows[0]; row.id != reservation.delegateID || row.lifecycle != delegateLifecycleRunning || row.revision != 2 || row.transcriptRef != reservation.descriptor.TranscriptRef {
		t.Fatalf("create commit plan = %#v", row)
	}
	live := c.live[reservation.delegateID]
	if live == nil || live.binding == nil || live.binding.Lease() != started.lease || live.binding.Runtime() != nil || live.binding.Ready() {
		t.Fatalf("create commit live state = %#v, want exact non-launched binding", live)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("create commit capacity = (%d,%d), want (1,0)", turns, drives)
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	if !reflect.DeepEqual(folded, c.durable) {
		t.Fatalf("create commit fold differs from c.durable:\n got %#v\nwant %#v", folded, c.durable)
	}
}

func commitUnattachedDelegateStart(t *testing.T, c *delegateTreeController, id string) delegateStartCommit {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), id)
	if err != nil {
		t.Fatalf("reserve %s start: %v", id, err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("commit %s start: %v", id, err)
	}
	return started
}

func TestDelegateControllerCommittedUnreadyStartAdmitsOnlyStopOrFinish(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitUnattachedDelegateStart(t, c, "dlg_target")
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest unready error = %v, want busy", err)
	}
	if err := c.BeginTool(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginTool unready error = %v, want busy", err)
	}
	runtime := &Session{}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("AttachRuntime: %v", err)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest before input error = %v, want busy", err)
	}
	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeStopped, reason: "stopped_before_launch"})
	if err != nil {
		t.Fatalf("FinishGeneration exact unready lease: %v", err)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleIdle || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finish plan = %#v, want idle stopped", row)
	}
}

func TestDelegateControllerExactFinishSettlesStoppingGeneration(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitUnattachedDelegateStart(t, c, "dlg_target")
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID: "dlg_target",
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
			TargetDelegateID: "dlg_target",
		},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append stop request: %v", err)
	}
	if _, err := c.BeginModelRequest(started.lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest while stopping error = %v, want busy", err)
	}
	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "cancelled"})
	if err != nil {
		t.Fatalf("FinishGeneration stopping exact lease: %v", err)
	}
	row := plan.updates[0].rows[0]
	if row.phase != delegatestore.PhaseStopping || row.lastOutcome == nil || row.lastOutcome.Status != delegatestore.OutcomeStopped || row.lastOutcome.Reason != "stopped_by_parent" {
		t.Fatalf("stopping finish plan = %#v", row)
	}
	if turns, _ := c.capacityInUse(); turns != 0 {
		t.Fatalf("capacity after stopping finish = %d, want zero", turns)
	}
}

func TestDelegateControllerAdmitStartInputSuccessMarksReady(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	calls := 0
	plan, err := c.AdmitStartInput(started.lease, func() error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("AdmitStartInput: %v", err)
	}
	if calls != 1 {
		t.Fatalf("input admission calls = %d, want 1", calls)
	}
	if row := plan.updates[0].rows[0]; row.lifecycle != delegateLifecycleRunning {
		t.Fatalf("successful input plan = %#v, want running", row)
	}
	if _, err := completeDelegateModelRequest(c, started.lease); err != nil {
		t.Fatalf("BeginModelRequest ready start: %v", err)
	}
	if err := c.BeginTool(started.lease); err != nil {
		t.Fatalf("BeginTool ready start: %v", err)
	}
}
