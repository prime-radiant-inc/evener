package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestProbeSkipsWorkItCouldNotUse pins the short-circuits that keep the request
// path from paying for an answer nothing reads. With no classified CLI names the
// exclusion could not remove anything, and with an unverifiable plugin source
// the CLI half is never applied. In both cases a probe on every model round
// would be pure cost, and on a stalled mount it would be the full budget of it.
//
// The environment's git never answers, so a probe that runs is seen to start.
func TestProbeSkipsWorkItCouldNotUse(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	named := map[string]bool{"svc__echo": true}
	for _, tc := range []struct {
		name  string
		sess  *Session
		names map[string]bool
		probe bool
	}{
		{name: "classified names and nothing unverifiable", sess: &Session{}, names: named, probe: true},
		{name: "no classified names", sess: &Session{}},
		{
			// The child reloads the directory from disk, so the CLI half cannot be
			// applied and the probe's answer would be discarded.
			name: "configured plugin directory", names: named,
			sess: &Session{cfg: SessionConfig{PluginDirs: []string{t.TempDir()}}},
		},
		{
			name: "plugin MCP config", names: named,
			sess: &Session{plugins: pluginState{mcpConfigs: []mcpconfig.ServerConfig{{Name: "plugin_svc"}}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := newFreshnessWorkspace(t, "")
			env := newStalledGitEnv(local)
			tc.sess.mcp.SetCLIMCPToolNames(tc.names)
			tc.sess.mcp.RecordCLIMCPServers([]string{"svc"}, evidenceFor(t, local))
			ctx, cancel := context.WithCancel(context.Background())
			answered := make(chan bool, 1)
			go func() { answered <- tc.sess.probeCLIEvidenceFresh(ctx, env) }()
			started := false
			select {
			case <-env.started:
				started = true
				cancel()
				<-answered
			case current := <-answered:
				cancel()
				if current {
					t.Error("skipped probe reported current evidence")
				}
			}
			if started != tc.probe {
				t.Errorf("probe started = %t, want %t", started, tc.probe)
			}
		})
	}
}

// TestProbeAgainstAChangedWorkspaceAnswersFalse is the workspace-scoping half,
// stated directly on the helper the two callers share.
//
// A session that switches branches in place, or has a repository initialized
// around it, keeps its environment, so nothing else would notice that a layer now
// declares a server the startup snapshot never saw. The probe must answer for the
// WORKSPACE it is given, not for the evidence's own workspace.
func TestProbeAgainstAChangedWorkspaceAnswersFalse(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	env := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`)
	layer := filepath.Join(env.RootDir, ".evener", "mcp.json")
	evidence := evidenceFor(t, env)

	s := &Session{env: env}
	s.mcp.SetCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.mcp.RecordCLIMCPServers([]string{"svc"}, evidence)
	if !s.probeCLIEvidenceFresh(context.Background(), env) {
		t.Fatal("fixture is wrong: the probe did not verify unchanged evidence, so the negative below proves nothing")
	}

	// The layer gains a server the child could discover.
	writeInfraFile(t, layer, `{"mcpServers":{"svc":{"command":"/bin/a"},"other":{"command":"/bin/c"}}}`, 0o644)
	if s.probeCLIEvidenceFresh(context.Background(), env) {
		t.Error("the probe reported current evidence after the project layer changed, so the roster would keep excluding a name that layer makes reachable")
	}

	// A different workspace entirely: the evidence describes the first one.
	other := execenv.NewLocalExecutionEnvironment(realTempDirForTest(t))
	if s.probeCLIEvidenceFresh(context.Background(), other) {
		t.Error("the probe reported current evidence for a workspace the evidence does not describe")
	}
}

// evidenceForOtherWorkspace returns real evidence captured from a workspace this
// test's session does not hold, so any probe against the session's own
// environment answers "not current".
func evidenceForOtherWorkspace(t *testing.T) mcpconfig.ConfigEvidence {
	t.Helper()
	return evidenceFor(t, execenv.NewLocalExecutionEnvironment(realTempDirForTest(t)))
}

// evidenceFor returns the real MCP config evidence env's workspace yields now.
func evidenceFor(t *testing.T, env execenv.ExecutionEnvironment) mcpconfig.ConfigEvidence {
	t.Helper()
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return evidence
}

// newFreshnessWorkspace creates a git-initialized temporary workspace with an
// optional project .evener/mcp.json layer and returns its local environment.
// Callers run hermeticInfraEnv first.
func newFreshnessWorkspace(t *testing.T, layer string) *execenv.LocalExecutionEnvironment {
	t.Helper()
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	if layer != "" {
		writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"), layer, 0o644)
	}
	return execenv.NewLocalExecutionEnvironment(root)
}

// newStalledGitEnv wraps env with a git call that never answers until its
// context ends, with started ready to observe the call arriving.
func newStalledGitEnv(env execenv.ExecutionEnvironment) stalledGitEnv {
	return stalledGitEnv{ExecutionEnvironment: env, started: make(chan struct{})}
}

// singleFlightTripwire bounds how long a request may take when the answer is
// meant to be immediate. A passing run answers in microseconds; this fires only
// on a request that spawned or joined another check.
const singleFlightTripwire = 10 * time.Second

// mountStallEnv is an environment whose git invocation ignores cancellation,
// which is what a stalled mount does: the process or the filesystem simply
// never answers, and nothing in the call observes the caller giving up. It
// embeds a real local environment, so every other call behaves.
//
// This is deliberately NOT stalledGitEnv: that fixture returns when its context
// ends, which is a check that CAN stop. The defect under test needs one that
// cannot, because a check that stops on its own leaves nothing outstanding.
type mountStallEnv struct {
	execenv.ExecutionEnvironment
	// started is closed once git has been asked, so the test can assert the
	// check reached the I/O rather than returning at an earlier comparison.
	started chan struct{}
	// firstReturned is closed when the first blocked call finally answers, which
	// is how the test knows the mount came back.
	firstReturned chan struct{}
	// release is closed by the test to make the mount answer; ExecCommand never
	// consults its context.
	release chan struct{}
	// calls counts how many checks actually reached the I/O, which is the
	// "outstanding probes" number the single flight bounds.
	calls atomic.Int32
}

func (e *mountStallEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	e.calls.Add(1)
	select {
	case <-e.started:
	default:
		close(e.started)
	}
	<-e.release
	select {
	case <-e.firstReturned:
	default:
		close(e.firstReturned)
	}
	return execenv.ExecResult{}, errors.New("stalled mount finally answered")
}

// TestProbeKeepsOneOutstandingCheckPerWorkspace pins that a workspace whose
// mount stops answering gets ONE stuck check, not one per model request.
//
// The request path probes the CLI-MCP layers before every request. The check
// reads config layers and forks git, none of which observes cancellation, so a
// stalled mount leaves the abandoned goroutine parked in the read. Without a
// per-workspace guard every later request starts another goroutine into the
// same stall and waits its own full budget for an answer that is not coming —
// so one dead mount accumulates a parked check and a 12s wait per round.
//
// The guard is a key per workspace: at most one outstanding check for a given
// workspace, a later request for it answering "unknown reachability" (false)
// immediately, and a different workspace checking on its own.
func TestProbeKeepsOneOutstandingCheckPerWorkspace(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"), `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	local := execenv.NewLocalExecutionEnvironment(root)
	// REAL evidence, captured from this environment: a hand-built value leaves
	// the global layer's recorded path empty while hermeticInfraEnv resolves a
	// nonempty one, so the check would answer at the global comparison and never
	// reach the git call the stall lives in.
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(local, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}

	stalled := &mountStallEnv{ExecutionEnvironment: local, started: make(chan struct{}), firstReturned: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stalled.release) }) }
	// A failing run must still unblock the parked goroutine: it holds no session
	// state, but leaving it blocked past the test makes the failure harder to
	// read than the assertion that produced it.
	t.Cleanup(release)

	s := &Session{env: stalled}
	s.mcp.SetCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.mcp.RecordCLIMCPServers([]string{"svc"}, evidence)

	// One request gives up while the check is still stuck. The check itself
	// stays parked, exactly as a read on a stalled mount does.
	bounded, cancel := context.WithTimeout(context.Background(), freshnessRequestBound)
	if s.probeCLIEvidenceFresh(bounded, stalled) {
		t.Fatal("a check that could not finish reported current evidence")
	}
	cancel()
	select {
	case <-stalled.started:
	case <-time.After(singleFlightTripwire):
		t.Fatal("the check never reached the git call, so this fixture did not exercise a stall")
	}
	if got := stalled.calls.Load(); got != 1 {
		t.Fatalf("checks reaching the I/O = %d, want 1 before any repeated request", got)
	}

	// Repeated requests for the SAME workspace answer immediately, from the
	// unknown-reachability branch, without starting a second check. The contexts
	// carry no bound at all: a request that starts or joins another check blocks
	// here instead, which is the defect.
	for i := range 3 {
		answered := make(chan bool, 1)
		go func() { answered <- s.probeCLIEvidenceFresh(context.Background(), stalled) }()
		select {
		case got := <-answered:
			if got {
				t.Errorf("request %d reported current evidence for a workspace whose check never answered", i+1)
			}
		case <-time.After(singleFlightTripwire):
			t.Fatalf("request %d waited on a check already outstanding for this workspace", i+1)
		}
	}
	if got := stalled.calls.Load(); got != 1 {
		t.Errorf("outstanding checks for one workspace = %d, want at most 1", got)
	}

	// A DIFFERENT workspace is a different question, so the stall there cannot
	// suppress the check here.
	otherRoot := realTempDirForTest(t)
	runInfraGit(t, otherRoot, "init", "-q")
	writeInfraFile(t, filepath.Join(otherRoot, ".evener", "mcp.json"), `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	healthy := execenv.NewLocalExecutionEnvironment(otherRoot)
	_, _, healthyEvidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(healthy, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatalf("discover healthy: %v", err)
	}
	if !s.mcp.BoundedEvidenceCurrent(context.Background(), healthyEvidence, healthy, s.cfg.testOnly.evidenceProbeChecked) {
		t.Error("a stalled check in one workspace suppressed a healthy workspace's check")
	}

	// Once the stuck check answers it stops being outstanding, so the workspace
	// can be probed again rather than staying permanently unknown.
	release()
	select {
	case <-stalled.firstReturned:
	case <-time.After(singleFlightTripwire):
		t.Fatal("the released mount never answered, so the removal below could not be observed")
	}
	testwait.Until(t, "the finished check to leave the in-flight set", func() bool {
		s.probeCLIEvidenceFresh(context.Background(), stalled)
		return stalled.calls.Load() >= 2
	})
}

// newDrainHoldController returns an empty delegate tree controller for a case
// that seeds durable rows directly.
func newDrainHoldController(delegateChildren map[string]map[string]struct{}) *delegateTreeController {
	return &delegateTreeController{
		durable:          delegatestore.State{},
		delegateChildren: delegateChildren,
		live:             map[string]*delegateLiveState{},
	}
}

// seedRunningHoldDelegate adds a delegate running generation one under parentID.
func seedRunningHoldDelegate(c *delegateTreeController, id, parentID, childSessionID string) {
	aggregate := tallyAggregate(id, "", true)
	aggregate.Generation = 1
	aggregate.Descriptor.ParentDelegateID = parentID
	aggregate.Descriptor.ChildSessionID = childSessionID
	c.durable[id] = aggregate
}

// A delegate with no drain hold outstanding must not
// publish a hold-only update when it enters or leaves its drain with nothing to
// hold on: the row cannot move, so the emit only makes an open activity view
// reread it. Once the controller has observed a hold, leaving the drain must
// still publish the clear so a loaded row retracts the wait.
func TestDelegateHoldPublicationSkipsClearSampleWithNoOutstandingHold(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	tree.s.sendersWG.Wait()
	c := tree.c
	parentID := tree.parent.DelegateID
	runtimeID := tree.parentRuntime.ID()

	// Nothing holds this delegate, and nothing ever did: the publication the
	// drain entry and exit make must be a no-op.
	c.mu.Lock()
	delete(c.holdSamples, parentID)
	delete(c.publishedHoldSamples, parentID)
	c.mu.Unlock()
	drainPendingEvents(tree.s)
	c.publishDelegateHold(runtimeID, parentID)
	if got := drainRootDelegateUpdates(tree.s, parentID); len(got) != 0 {
		t.Fatalf("a clear hold with no outstanding hold published %d update(s): %+v", len(got), got)
	}

	// A hold a read handed out is outstanding. The read must not be the reason
	// a later drain exit stays silent: a row loaded during the read carries the
	// wait, and only the clear publication retracts it.
	c.mu.Lock()
	if _, err := c.appendLocked(delegateControllerRunStartedEvent(tree.grandchildID, 2, delegatestore.TriggerOwnerInput, time.Now().UTC())); err != nil {
		c.mu.Unlock()
		t.Fatalf("reopen grandchild: %v", err)
	}
	tree.parentRuntime.drainHeld.Store(true)
	sample, _ := c.drainHoldForDelegateLocked(parentID)
	c.mu.Unlock()
	if !sample.heldSubagents || sample.subagentCount != 1 {
		t.Fatalf("sampled hold = %+v, want the reopened grandchild", sample)
	}
	drainPendingEvents(tree.s)
	tree.parentRuntime.drainHeld.Store(false)
	c.publishDelegateHold(runtimeID, parentID)
	cleared := drainRootDelegateUpdates(tree.s, parentID)
	if len(cleared) != 1 {
		t.Fatalf("leaving a drain whose hold the controller sampled published %d update(s), want the clear: %+v",
			len(cleared), cleared)
	}
	if cleared[0].DrainHeldBySubagents || cleared[0].RunningSubagentCount != 0 {
		t.Fatalf("clear update still reports the hold: %+v", cleared[0])
	}
}

// The drain's hold sample must agree with the drain's own liveness walk about
// an abandoned branch: treeHasOutstandingWorkBesidesOwnJobs skips a child the
// drain gave up on, so the "waiting on N subagents" count must not keep
// including it. The mark is generation-scoped, and a later revive clears it.
func TestDrainHoldSampleSkipsDrainAbandonedDescendant(t *testing.T) {
	t.Parallel()
	c := newDrainHoldController(map[string]map[string]struct{}{
		"hold-parent": {"hold-one": {}, "hold-two": {}},
	})
	for _, id := range []string{"hold-one", "hold-two"} {
		seedRunningHoldDelegate(c, id, "hold-parent", "child-"+id[len("hold-"):])
	}
	c.durable["hold-parent"] = tallyAggregate("hold-parent", "", true)
	s := &Session{delegateController: c}
	s.drainHeld.Store(true)
	c.live["hold-parent"] = &delegateLiveState{runtime: s}

	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 2 {
		t.Fatalf("hold sample before any abandonment = %+v, want both descendants", got)
	}

	// One descendant is abandoned at its running generation: the wait is now
	// the sibling alone.
	s.recordDrainAbandonedChild("child-one", "hold-one", 1, "test")
	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 1 {
		t.Fatalf("hold sample after abandoning one descendant = %+v, want only the sibling", got)
	}
	// The stamp is generation-scoped: once the delegate starts a newer run, the
	// old stamp no longer speaks for it and its branch counts again.
	s.recordDrainAbandonedChild("child-two", "hold-two", 1, "test")
	if got := c.sampleDrainHoldLocked("hold-parent"); got.subagentCount != 0 || got.heldSubagents {
		t.Fatalf("hold sample after abandoning both descendants = %+v, want no subagent wait", got)
	}
	c.durable["hold-one"].Generation = 2
	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 1 {
		t.Fatalf("hold sample after a newer run under the abandoned delegate = %+v, want that branch back", got)
	}

	// A revive clears the stamp and both branches count again.
	s.clearDrainAbandonedDelegate("hold-one")
	s.clearDrainAbandonedDelegate("hold-two")
	if got := c.sampleDrainHoldLocked("hold-parent"); !got.heldSubagents || got.subagentCount != 2 {
		t.Fatalf("hold sample after the revive cleared the stamps = %+v, want both descendants", got)
	}
}

// The abandonment's publication must seed the ancestor join from the abandoned
// row itself: its immediate parent may be mid-turn with no hold of its own, and
// the parked grandparent's count would otherwise keep the stale branch until
// some unrelated frame corrected it.
func TestDrainAbandonmentPublishesTheAbandonedRowForTheAncestorJoin(t *testing.T) {
	t.Parallel()
	c := newDrainHoldController(map[string]map[string]struct{}{
		"hold-grandparent": {"hold-parent": {}},
		"hold-parent":      {"hold-child": {}},
	})
	seedRunningHoldDelegate(c, "hold-parent", "hold-grandparent", "parent-session")
	seedRunningHoldDelegate(c, "hold-child", "hold-parent", "child-session")
	c.durable["hold-grandparent"] = tallyAggregate("hold-grandparent", "", true)

	grandparent := &Session{id: "grandparent-session"}
	grandparent.drainHeld.Store(true)
	c.live["hold-grandparent"] = &delegateLiveState{runtime: grandparent}
	// The immediate parent is mid-turn: no hold of its own to publish.
	parent := &Session{id: "parent-session", owningDelegateID: "hold-parent", delegateController: c}
	c.live["hold-parent"] = &delegateLiveState{runtime: parent}
	var published []delegateUpdatePlan
	c.emitUpdate = func(plan delegateUpdatePlan) {
		published = append(published, plan)
	}

	if got := c.sampleDrainHoldLocked("hold-grandparent"); !got.heldSubagents || got.subagentCount != 2 {
		t.Fatalf("hold sample before the abandonment = %+v, want both descendants", got)
	}
	parent.recordDrainAbandonedChild("child-session", "hold-child", 1, "test")
	if got := c.sampleDrainHoldLocked("hold-grandparent"); !got.heldSubagents || got.subagentCount != 1 {
		t.Fatalf("hold sample after the abandonment = %+v, want only the parent branch", got)
	}
	if len(published) != 1 || len(published[0].rows) != 1 || published[0].rows[0].id != "hold-child" {
		t.Fatalf("abandonment published %+v, want one plan seeded from the abandoned row", published)
	}
}

// TestDelegateSendParkedDelegateSteerIsConsumed pins #2796. A delegate whose
// turn has ended while its run is parked in the owned-job drain reports
// Action "steered"; before the fix that admission sat unread until the owned
// job ended, so the caller's success was a silent no-op. The drain now stops
// parking when a steer is owed, letting the run take its steering continuation
// and bind the admission into a model request. The owned shell is deliberately
// NOT released until the assertion, so the message must be acted on while the
// delegate is still parked — the exact case the field reported.
func TestDelegateSendParkedDelegateSteerIsConsumed(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	// The fixture's construction already consumed its first two scripted steps
	// (the owned shell call and the interim result). Answer by request content so
	// the assertion does not depend on the exact turn count: every turn here
	// reports a result; the shell-completion turn reports its own.
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		respond2796, respond2796, respond2796, respond2796, respond2796, respond2796,
	})

	fixture.child.mu.Lock()
	finalizing := fixture.child.finalizing
	running := fixture.child.running
	fixture.child.mu.Unlock()
	if !running || !finalizing {
		t.Fatalf("fixture child state = running %v finalizing %v, want a parked finalization drain", running, finalizing)
	}

	outcome := (delegateRuntime{owner: fixture.parent}).send(context.Background(), fixture.result.DelegateID, "follow-up while parked", 0)
	if outcome.result.Err != nil {
		t.Fatalf("send to parked delegate: %v", outcome.result.Err)
	}
	if outcome.result.Action != "steered" {
		t.Fatalf("send action = %q, want steered (the generation is live)", outcome.result.Action)
	}

	// The owned shell is still held: only the steering itself can drive the run.
	// The parked run consumes the steer on its next drain re-check.
	testwait.Until(t, "parked delegate consumes the steered message", func() bool {
		return requestsContain(fixture.adapter.Requests(), "follow-up while parked")
	})

	// Release the owned shell so the run settles and the fixture tears down
	// cleanly; the steer was already consumed above.
	fixture.env.releaseJob()
	select {
	case <-fixture.runDone:
	case <-time.After(30 * time.Second):
		t.Fatalf("delegate did not settle after its owned shell exited (requests=%d)", len(fixture.adapter.Requests()))
	}
}

// respond2796 answers any finalization turn with a reported result; it lets the
// parked-delegate test key assertions on the request contents rather than on the
// exact number of turns.
func respond2796(req llm.Request) llm.Response {
	if requestContainsText(req, "child shell complete") {
		return agenttest.FinalResponse("owned shell handled")
	}
	return agenttest.FinalResponse("turn handled")
}

// TestDelegateSendRunningDelegateSteerStaysSteered pins the other half of
// #2796: steering a delegate with a live consuming turn must keep working and
// must still report "steered" rather than starting a successor generation. The
// run is blocked inside its first model call when the steer lands, so the
// admission is consumed by the turn's next model request.
func TestDelegateSendRunningDelegateSteerStaysSteered(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(entered)
			<-release
			return agenttest.FinalResponse("first result")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("continued after steer") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)

	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start", 0)
	if started.result.Err != nil {
		t.Fatalf("start delegate: %v", started.result.Err)
	}
	if started.result.Action != "started" {
		t.Fatalf("start action = %q, want started", started.result.Action)
	}
	<-entered

	steered := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "new steering", 0)
	if steered.result.Err != nil || steered.result.Action != "steered" {
		t.Fatalf("steer running delegate = %+v, want steered", steered.result)
	}
	if generation := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID).Generation; generation != 1 {
		t.Fatalf("steer started a successor generation: got %d, want 1", generation)
	}
	close(release)
	waitForStableSupervisionRun(t, root, fixture.childID)

	requests := fixture.adapter.Requests()
	if !requestsContain(requests, "new steering") {
		t.Fatalf("running delegate never consumed the steered message; requests = %d", len(requests))
	}
}

// A delegate created by a delegate belongs to its creator's own roster and to
// its ancestors' descendant trees. Creation records OwnerSessionID as the
// physical tree root and ParentDelegateID as the creating delegate, so row
// visibility must key on the descriptor's VisibleSessionID (the session that
// ran the create), never on the root that admitted the runtime.
func TestDelegateVisibility_NestedCreatorAndAncestorSeeCreatedDelegate(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)

	// The creator's own roster lists the delegate it made, with no descendant
	// flag: it is a direct child of that delegate.
	creatorRows := jobListState(t, tree.parentRuntime, map[string]any{"type": []any{"delegate"}})
	if got := delegateVisibilityRowIDs(creatorRows); !slices.Equal(got, []string{tree.grandchildID}) {
		t.Errorf("creator job_list(delegate) rows = %v, want its own delegate %s", got, tree.grandchildID)
	}
	if _, err := jobStatusTool(tree.parentRuntime, map[string]any{"job_id": tree.grandchildID}, 1<<20); err != nil {
		t.Errorf("creator job_status for its own delegate: %v", err)
	}

	// The ancestor's descendant tree reaches the delegate through its parent.
	ancestorRows := jobListState(t, tree.s, map[string]any{"type": []any{"delegate"}, "include_nested": true})
	wantAncestor := delegateVisibilitySortedIDs(tree.parent.DelegateID, tree.grandchildID)
	if got := delegateVisibilityRowIDs(ancestorRows); !slices.Equal(got, wantAncestor) {
		t.Errorf("ancestor job_list(include_nested, delegate) rows = %v, want %v", got, wantAncestor)
	}
	for _, row := range ancestorRows.Items {
		wantDepth := 0
		if row.ID == tree.grandchildID {
			wantDepth = 1
		}
		if row.Depth != wantDepth {
			t.Errorf("ancestor row %s depth = %d, want %d", row.ID, row.Depth, wantDepth)
		}
	}
	if _, err := jobStatusTool(tree.s, map[string]any{"job_id": tree.grandchildID}, 1<<20); err != nil {
		t.Errorf("ancestor job_status for a descendant delegate: %v", err)
	}

	// The ancestor's plain roster stays its direct delegates only.
	baseRows := jobListState(t, tree.s, map[string]any{"type": []any{"delegate"}})
	wantBase := delegateVisibilitySortedIDs(tree.parent.DelegateID)
	if got := delegateVisibilityRowIDs(baseRows); !slices.Equal(got, wantBase) {
		t.Errorf("ancestor job_list(delegate) base rows = %v, want %v", got, wantBase)
	}

	// The same visibility rule is what lets a watch wait on a nested child:
	// the creator must resolve its own child session as a resumable delegate.
	if !tree.parentRuntime.childResumable(tree.grandchildSessionID) {
		t.Errorf("creator does not resolve its own delegate child session %s as resumable", tree.grandchildSessionID)
	}
}

// Cold restore rebuilds the controller from the durable journal. The creator
// rows stay visible to the root's descendant tree without any live runtime.
func TestDelegateVisibility_NestedRowsSurviveRootColdRestore(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	if err := schema.SaveSessionMeta(tree.s.stateDir, tree.s.Meta()); err != nil {
		t.Fatalf("save root session meta: %v", err)
	}
	rootID := tree.s.ID()
	tree.s.Close()

	restored := restoreQueuePersistTestSession(t, tree.s.stateDir, rootID)
	t.Cleanup(restored.Close)

	rows := jobListState(t, restored, map[string]any{"type": []any{"delegate"}, "include_nested": true})
	want := delegateVisibilitySortedIDs(tree.parent.DelegateID, tree.grandchildID)
	if got := delegateVisibilityRowIDs(rows); !slices.Equal(got, want) {
		t.Errorf("restored root job_list(include_nested, delegate) rows = %v, want %v", got, want)
	}
	if _, err := jobStatusTool(restored, map[string]any{"job_id": tree.grandchildID}, 1<<20); err != nil {
		t.Errorf("restored root job_status for a descendant delegate: %v", err)
	}
}

// Ownership edges: a row under a delegate's own slot belongs to that delegate
// even when a non-delegate subagent of it ran the create (ParentDelegateID is
// the logical owner), and the physical root keeps root-slot rows a subagent of
// it created (OwnerSessionID names the root).
func TestDelegateVisibility_CreatorSlotOwnershipIsTheLogicalOwner(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	rootID := tree.s.ID()

	subagentChild := "dlg_visibility_subagent_child"
	seedVisibilityDelegate(t, tree.c, subagentChild, tree.parent.DelegateID, rootID, "subagent-session")
	creatorRows := jobListState(t, tree.parentRuntime, map[string]any{"type": []any{"delegate"}})
	if !slices.Contains(delegateVisibilityRowIDs(creatorRows), subagentChild) {
		t.Errorf("creator job_list(delegate) rows = %v, want the row created under its slot (%s)", delegateVisibilityRowIDs(creatorRows), subagentChild)
	}

	rootChild := "dlg_visibility_root_subagent_child"
	seedVisibilityDelegate(t, tree.c, rootChild, "", rootID, "subagent-session")
	rootRows := jobListState(t, tree.s, map[string]any{"type": []any{"delegate"}})
	if !slices.Contains(delegateVisibilityRowIDs(rootRows), rootChild) {
		t.Errorf("root job_list(delegate) rows = %v, want the root-slot row its subagent created (%s)", delegateVisibilityRowIDs(rootRows), rootChild)
	}
	if _, err := jobStatusTool(tree.s, map[string]any{"job_id": rootChild}, 1<<20); err != nil {
		t.Errorf("root job_status for a root-slot row its subagent created: %v", err)
	}
}

func seedVisibilityDelegate(t *testing.T, c *delegateTreeController, id, parentID, ownerID, visibleSessionID string) {
	t.Helper()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   "child-" + id,
		TranscriptRef:    "local:child-" + id,
		ParentDelegateID: parentID,
		OwnerSessionID:   ownerID,
		VisibleSessionID: visibleSessionID,
		Task:             "visibility ownership edge",
		AgentType:        "general",
		ToolNameCeiling:  []string{"communicate"},
		ResolvedModel:    "gpt-5.2",
		Resumable:        true,
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: id,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed visibility delegate %s: %v", id, err)
	}
}

func delegateVisibilityRowIDs(rows delegatetree.JobListResult) []string {
	ids := make([]string, 0, len(rows.Items))
	for _, row := range rows.Items {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

func delegateVisibilitySortedIDs(ids ...string) []string {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	return sorted
}

func stopOwnershipHeld(stateDir, sessionID string) (apiHeld, livelockHeld bool, err error) {
	contender, err := llm.NewSessionOwnershipAPILogger(stateDir)
	if err != nil {
		return false, false, fmt.Errorf("ownership contender: %w", err)
	}
	defer func() { _ = contender.Close() }()
	switch err := contender.ReserveSession(sessionID); {
	case err == nil:
		if releaseErr := contender.ReleaseSession(sessionID); releaseErr != nil {
			return false, false, fmt.Errorf("release ownership probe: %w", releaseErr)
		}
	case errors.Is(err, llm.ErrAPILogTargetLocked):
		apiHeld = true
	default:
		return false, false, fmt.Errorf("reserve ownership probe: %w", err)
	}
	livelockHeld, _, err = schema.SessionLivelockHeld(stateDir, sessionID)
	if err != nil {
		return false, false, fmt.Errorf("probe session livelock: %w", err)
	}
	return apiHeld, livelockHeld, nil
}

func countDelegateDeliveryAcks(t *testing.T, stateDir, rootSessionID, deliveryID string) int {
	t.Helper()
	events, err := delegatestore.ReadEvents(schema.SessionDelegateJournalPath(stateDir, rootSessionID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	acks := 0
	for _, event := range events {
		if event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == deliveryID {
			acks++
		}
	}
	return acks
}

// checkPublicTranscriptBytes verifies the public transcript equals the exact
// bytes pinned from the original file at the paused open.
func checkPublicTranscriptBytes(publicPath string, want []byte) error {
	got, err := os.ReadFile(publicPath)
	if err != nil {
		return fmt.Errorf("read public transcript: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("public transcript differs: got %d bytes, want %d", len(got), len(want))
	}
	return nil
}

// TestStopDriverColdDeliveryClose exercises the ordinary stop reconciliation
// driver outside the input loop. A pending report to an idle delegate parent
// has no resident receiver, so the driver plans and executes a cold transcript
// delivery itself. The test pauses that delivery at its real transcript open,
// holds the writer open until natural close releases both root locks, and
// requires the recorded delivery entry to remain exactly once before any retry
// and after recovery, independently of its journal acknowledgement.
func TestStopDriverColdDeliveryClose(t *testing.T) {
	// Not parallel: close cascade budget and the stop-join observer are shared.
	const (
		parentDelegate = "dlg_parent"
		childDelegate  = "dlg_child"
		stopTarget     = "dlg_stop"
		waitLimit      = 10 * time.Second
	)
	shortenCloseCascadeBudget(t, 500*time.Millisecond)
	stateDir := realTempDirForTest(t)
	workspace := realTempDirForTest(t)

	ownerLog, err := llm.NewSessionOwnershipAPILogger(stateDir)
	if err != nil {
		t.Fatalf("create session ownership logger: %v", err)
	}
	client := llm.NewClient()
	client.Use(ownerLog)
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})

	parentSessionID := "child-" + parentDelegate
	parentPath := transcriptPath(stateDir, parentSessionID)
	deliveryID := delegatetree.DeliveryID(childDelegate, 1)
	attentionID := delegateAttentionID(deliveryID)

	type coldOpenObservation struct {
		path, sessionID, stack string
		fromDriver             bool
		prefix                 []byte
		pinned                 *os.File
		writer                 *transcript.Writer
		err                    error
	}
	opened := make(chan coldOpenObservation, 1)
	sendOpen := func(obs coldOpenObservation) {
		select {
		case opened <- obs:
		default:
		}
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblockOpen := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblockOpen)

	records := make(chan transcript.Record, 4)

	open := func(path, sessionID string) (*transcript.Writer, []transcript.Entry, error) {
		w, entries, err := transcript.OpenWriterForSession(path, sessionID)
		if err != nil || sessionID != parentSessionID {
			return w, entries, err
		}
		stack := string(debug.Stack())
		fromDriver := strings.Contains(stack, "runStopReconcileDriver")
		pinned, pinErr := os.Open(path)
		if pinErr != nil {
			cause := errors.Join(w.Close(), fmt.Errorf("pin parent transcript: %w", pinErr))
			sendOpen(coldOpenObservation{err: cause})
			return nil, nil, cause
		}
		prefix, prefixErr := io.ReadAll(pinned)
		if prefixErr != nil {
			cause := errors.Join(w.Close(), pinned.Close(), fmt.Errorf("read pinned prefix: %w", prefixErr))
			sendOpen(coldOpenObservation{err: cause})
			return nil, nil, cause
		}
		w.OnRecorded(func(rec transcript.Record) {
			select {
			case records <- rec:
			default:
			}
		})
		sendOpen(coldOpenObservation{
			path:       path,
			sessionID:  sessionID,
			stack:      stack,
			fromDriver: fromDriver,
			prefix:     prefix,
			pinned:     pinned,
			writer:     w,
		})
		if !fromDriver {
			return nil, nil, errors.Join(w.Close(), pinned.Close(), errors.New("cold open outside the stop reconcile driver"))
		}
		select {
		case <-release:
		case <-time.After(waitLimit):
			return nil, nil, errors.Join(w.Close(), pinned.Close(), errors.New("cold open release timeout"))
		}
		return w, entries, nil
	}

	s, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:                stateDir,
		MaxSubagentDepth:        2,
		ForceRealIO:             true,
		AcquireSessionOwnership: ownerLog.ReserveSession,
		testOnly: testConfig{
			skipGitSnapshot:             true,
			minimalSystemPrompt:         true,
			sandboxProber:               bwrapCapableProber(workspace),
			delegateAttentionOpenWriter: open,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = ownerLog.Close() })
	t.Cleanup(func() {
		if c := s.delegateController; c != nil && c.store != nil {
			_ = c.store.Close()
		}
	})
	previousObserver := ObserveCloseStopJoinBudget
	t.Cleanup(func() { ObserveCloseStopJoinBudget = previousObserver })
	t.Cleanup(s.Close)
	t.Cleanup(func() {
		unblockOpen()
		c := s.delegateController
		c.mu.Lock()
		driver := c.stopDriver
		c.mu.Unlock()
		if driver != nil {
			select {
			case <-driver.done:
			case <-time.After(waitLimit):
			}
		}
	})

	c := s.delegateController
	seedDelegateControllerIdle(t, c, parentDelegate, "")
	seedDelegateControllerIdle(t, c, childDelegate, parentDelegate)
	seedDelegateControllerIdle(t, c, stopTarget, "")
	for _, delegateID := range []string{parentDelegate, childDelegate, stopTarget} {
		transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: "child-" + delegateID})
	}
	seedDelegateControllerDelivery(t, c, childDelegate)

	requireRootOwnership := func(when string, held bool) {
		t.Helper()
		api, livelock, err := stopOwnershipHeld(stateDir, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		if api != held || livelock != held {
			t.Fatalf("root ownership %s: api=%t livelock=%t, want both held=%t", when, api, livelock, held)
		}
		t.Logf("root ownership %s: api=%t livelock=%t", when, api, livelock)
	}
	requireRootOwnership("before stop", true)

	stop, cancelPlan, plans, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(s.ID()), stopTarget)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute stop admission plans: %v", err)
	}
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver == nil || stop.requestSeq == 0 {
		t.Fatal("StopSubtreeAndDrive started no stop reconcile driver")
	}

	openObs := testwait.Receive(t, "stop driver cold open", opened)
	if openObs.err != nil {
		t.Fatal(openObs.err)
	}
	if openObs.path != parentPath || openObs.sessionID != parentSessionID {
		t.Fatalf("cold open target = (%q, %q), want (%q, %q)", openObs.path, openObs.sessionID, parentPath, parentSessionID)
	}
	if !openObs.fromDriver {
		t.Fatalf("cold open was not on the stop reconcile driver:\n%s", openObs.stack)
	}
	defer func() { _ = openObs.pinned.Close() }()

	stopDeadlines := make(chan time.Time, 1)
	ObserveCloseStopJoinBudget = func(stopDeadline, _ time.Time, _ time.Duration) {
		select {
		case stopDeadlines <- stopDeadline:
		default:
		}
	}

	// The stop deadline leaves time for a separate driver join. Keep the
	// cold open gated through both waits and the root's actual lock release.
	closeStart := time.Now()
	closeDone := make(chan time.Time, 1)
	go func() {
		s.Close()
		closeDone <- time.Now()
	}()

	var closeReturnedAt time.Time
	select {
	case closeReturnedAt = <-closeDone:
	case <-time.After(waitLimit):
		t.Fatal("root close exceeded its finite timeout")
	}
	select {
	case stopDeadline := <-stopDeadlines:
		if closeReturnedAt.Before(stopDeadline) {
			t.Fatal("root close returned before its stop deadline elapsed")
		}
	default:
		t.Fatal("root close returned before minting a stop-join deadline")
	}

	requireRootOwnership("after close with cold open paused", false)
	pausedAcks := countDelegateDeliveryAcks(t, stateDir, s.ID(), deliveryID)
	stat, err := openObs.writer.Stat()
	if err != nil {
		t.Fatalf("writer no longer open when root ownership released: %v; records=%d ack=%d", err, len(records), pausedAcks)
	}
	pinned, err := openObs.pinned.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(stat, pinned) || stat.Size() != int64(len(openObs.prefix)) {
		t.Fatalf("paused cold writer: same file=%t bytes=%d want=%d", os.SameFile(stat, pinned), stat.Size(), len(openObs.prefix))
	}
	if err := checkPublicTranscriptBytes(parentPath, openObs.prefix); err != nil {
		t.Fatalf("before releasing cold open: %v", err)
	}
	if len(records) != 0 || pausedAcks != 0 {
		t.Fatalf("before releasing cold open: records=%d ack=%d, want neither", len(records), pausedAcks)
	}
	if supervision.ChannelClosed(driver.done) {
		t.Fatal("stop driver ended before releasing cold open")
	}
	t.Logf("cold open %s on stop reconcile driver; close returned after %s; writer open bytes=%d records=%d ack=%d",
		parentSessionID, closeReturnedAt.Sub(closeStart).Round(time.Millisecond), stat.Size(), len(records), pausedAcks)
	unblockOpen()

	rec := testwait.Receive(t, "cold delivery record", records)
	if !rec.Recorded || rec.Length <= 0 {
		t.Fatalf("cold delivery recorded no entry: recorded=%t length=%d", rec.Recorded, rec.Length)
	}
	select {
	case <-driver.done:
	case <-time.After(waitLimit):
		t.Fatal("stop driver did not end after its cold open was released")
	}

	recordBytes := make([]byte, rec.Length)
	if _, err := openObs.pinned.ReadAt(recordBytes, rec.Offset); err != nil {
		t.Fatalf("read recorded bytes from pinned descriptor: %v", err)
	}
	if rec.Offset != int64(len(openObs.prefix)) {
		t.Fatalf("record offset = %d, want original prefix length %d", rec.Offset, len(openObs.prefix))
	}
	var recordedEntry transcript.Entry
	if err := json.Unmarshal(recordBytes, &recordedEntry); err != nil {
		t.Fatalf("decode pinned record: %v", err)
	}
	stableTurnID := rec.Turn.StableTurnID
	if stableTurnID == "" || recordedEntry.Turn.StableTurnID != stableTurnID || recordedEntry.Turn.AttentionID != attentionID {
		t.Fatalf("pinned record identity = stable:%q attention:%q, want stable:%q attention:%q",
			recordedEntry.Turn.StableTurnID, recordedEntry.Turn.AttentionID, stableTurnID, attentionID)
	}
	expected := append(append([]byte(nil), openObs.prefix...), recordBytes...)
	requirePublic := func(what string) {
		t.Helper()
		if err := checkPublicTranscriptBytes(parentPath, expected); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	requirePublic("before replay")
	acks := countDelegateDeliveryAcks(t, stateDir, s.ID(), deliveryID)

	recoveryWriter, entries, err := transcript.OpenWriterForSession(parentPath, parentSessionID)
	if err != nil {
		t.Fatalf("recovery open parent transcript: %v", err)
	}
	if err := recoveryWriter.Close(); err != nil {
		t.Fatalf("close recovery writer: %v", err)
	}
	if len(entries) != 1 || entries[0].Turn.AttentionID != attentionID || entries[0].Turn.StableTurnID != stableTurnID {
		t.Fatalf("recovered entries = %d, want the single attention %q stable turn %q", len(entries), attentionID, stableTurnID)
	}
	requirePublic("after recovery")

	fold, err := attentionfold.Read(parentPath, parentSessionID)
	if err != nil {
		t.Fatalf("read recovered attention fold: %v", err)
	}
	content, ok := fold.Content[attentionID]
	if !ok {
		t.Fatalf("recovered attention fold missing %q", attentionID)
	}
	appended, err := delivery.AppendColdNotification(parentPath, parentSessionID, attentionID, content.Text(), time.Unix(200, 0).UTC(), transcript.OpenWriterForSession)
	if err != nil || appended {
		t.Fatalf("idempotent retry = appended:%t err:%v, want no-op", appended, err)
	}
	requirePublic("after idempotent retry")

	if acks != 1 {
		t.Fatalf("delegate delivery acknowledgements = %d, want 1", acks)
	}
	requireRootOwnership("after driver completion", false)
	t.Logf("verified pinned record stableID=%q attentionID=%q offset=%d length=%d bytes=%d before replay, after recovery and after idempotent retry; ack=%d",
		stableTurnID, attentionID, rec.Offset, rec.Length, len(expected), acks)
}

// refuseDelegateEvents makes c's journal refuse every batch that holds an event
// of kind until the returned heal runs.
func refuseDelegateEvents(c *delegateTreeController, kind delegatestore.EventKind) (heal func()) {
	set := func(fault func([]delegatestore.Event) error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.appendFault = fault
	}
	set(func(events []delegatestore.Event) error {
		if slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == kind }) {
			return syscall.ENOSPC
		}
		return nil
	})
	return func() { set(nil) }
}

// replaceWithDirectory puts a directory in the place of the file at path until
// the returned restore runs.
func replaceWithDirectory(t *testing.T, path string) (restore func()) {
	t.Helper()
	if err := errors.Join(os.Rename(path, path+".aside"), os.Mkdir(path, 0o700)); err != nil {
		t.Fatalf("replace %s: %v", path, err)
	}
	return func() {
		if err := errors.Join(os.Remove(path), os.Rename(path+".aside", path)); err != nil {
			t.Errorf("restore %s: %v", path, err)
		}
	}
}

// stopDriverEnd waits for the driver of c's pending stop to end and returns it.
func stopDriverEnd(t *testing.T, c *delegateTreeController) *delegateStopDriver {
	t.Helper()
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	select {
	case <-driver.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop's driver never ended")
	}
	return driver
}

// stopUnsettledDelegate stops u's delegate the way job_stop does.
func stopUnsettledDelegate(t *testing.T, u *unsettledDelegate) delegateStopResult {
	t.Helper()
	stop, cancelPlan, plans, err := u.s.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), u.delegateID)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	if err := u.s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute the stop's plans: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	return stop
}

// A stop whose reconciliation fails goes on by itself once what failed works
// again: the stopped run ends once, its owner hears of it once, other delegates
// can be stopped again and the daemon can retire. Whoever waits for the driver
// hears of its failure at once.
func TestDelegateStopDriverGoesOnOnceItsFailurePasses(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(*testing.T, *unsettledDelegate) (heal func()){
		"the stopped run's end": func(_ *testing.T, u *unsettledDelegate) func() {
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateRunFinished)
		},
		"the stop's completion": func(_ *testing.T, u *unsettledDelegate) func() {
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateSubtreeStopCompleted)
		},
		"the discard of owed attention": func(t *testing.T, u *unsettledDelegate) func() {
			if appended, err := u.child.appendDelegateNotificationDurably("attention:owed", "inspect"); err != nil || !appended {
				t.Fatalf("append attention = %t, %v", appended, err)
			}
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateAttentionResolved)
		},
		"the stopped transcript": func(t *testing.T, u *unsettledDelegate) func() {
			return replaceWithDirectory(t, transcriptPath(u.s.stateDir, u.child.ID()))
		},
		"a lost shell command's repair": func(t *testing.T, u *unsettledDelegate) func() {
			started := u.clock.Now()
			if err := u.child.jobManager.store.Append(jobstore.Event{
				Kind: jobstore.EventJobStarted, TS: started, StartedAt: &started, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: u.child.ID(),
			}); err != nil {
				t.Fatalf("append the lost command: %v", err)
			}
			// Once the run has ended, the repair is the next to read the clock:
			// it finds the journal gone that its evidence came from.
			c := u.s.delegateController
			c.mu.Lock()
			defer c.mu.Unlock()
			now := c.now
			restore := func() { t.Error("the stop never came to the repair") }
			replaced := false
			c.now = func() time.Time {
				if !replaced && len(u.finishes(t)) != 0 {
					replaced = true
					restore = replaceWithDirectory(t, filepath.Join(jobsDir(u.s.stateDir, u.child.ID()), "jobs.jsonl"))
				}
				return now()
			}
			return func() { restore() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
			u.full.Store(false)
			c := u.s.delegateController
			seedDelegateControllerIdle(t, c, "dlg_other", "")
			heal := fail(t, u)
			drainWarningEvents(u.s.Events())

			stop := stopUnsettledDelegate(t, u)
			failed := stopDriverEnd(t, c)
			if failed.err == nil || supervision.ChannelClosed(stop.done) {
				t.Fatalf("driver error = %v, stop done = %t; want the failure and a pending stop", failed.err, supervision.ChannelClosed(stop.done))
			}
			t.Logf("the driver failed with %v", failed.err)
			var warnings int
			testwait.Until(t, "the failure's warning", func() bool {
				warnings += len(drainWarningEvents(u.s.Events()))
				return warnings != 0
			})
			for range 3 {
				u.retry()
				next := stopDriverEnd(t, c)
				if next == failed || next.err == nil {
					t.Fatalf("driver after one longest pause = %p (error %v), want one that followed %p and failed", next, next.err, failed)
				}
				failed = next
			}
			if warnings += len(drainWarningEvents(u.s.Events())); warnings != 1 {
				t.Fatalf("warnings = %d, want the first failure's alone", warnings)
			}
			other := func() (delegateStopResult, error) {
				result, _, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), "dlg_other")
				return result, err
			}
			if _, err := other(); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("another delegate's stop meanwhile = %v, want busy", err)
			}
			if blockers := delegateOwnerBlockers(c); len(blockers) == 0 {
				t.Fatal("the pending stop does not hold the daemon")
			}

			heal()
			u.retry()
			if driver := stopDriverEnd(t, c); driver.err != nil || !supervision.ChannelClosed(stop.done) {
				t.Fatalf("driver error = %v, stop done = %t; want the stop complete", driver.err, supervision.ChannelClosed(stop.done))
			}
			if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
				t.Fatalf("finishes = %#v, want the stop's alone", got)
			}
			testwait.Until(t, "the report's acknowledgment", func() bool {
				return len(delegateAggregateSnapshot(t, c, u.delegateID).PendingDeliveries) == 0
			})
			if got := u.reports(t); got != 1 {
				t.Fatalf("reports in the parent's transcript = %d, want 1", got)
			}
			assertStartAdmitted(t, c, u.delegateID, "after its stop completed")
			if blockers := delegateOwnerBlockers(c); len(blockers) != 0 {
				t.Fatalf("delegates that hold the daemon after the stop = %v, want none", blockers)
			}
			result, err := other()
			if err != nil {
				t.Fatalf("another delegate's stop afterwards: %v", err)
			}
			if driver := stopDriverEnd(t, c); driver.err != nil || !supervision.ChannelClosed(result.done) {
				t.Fatalf("another delegate's stop did not complete: %v", driver.err)
			}
		})
	}
}

// delegateOwnerBlockers returns what in c keeps the daemon from retiring.
func delegateOwnerBlockers(c *delegateTreeController) []RetirementBlocker {
	c.mu.Lock()
	defer c.mu.Unlock()
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, _, _, _, _ := c.retirementOwnerScanLocked(members)
	return blockers
}

// A close takes a stop over that waits for its next driver: the stop completes
// with the close, and no driver follows it.
func TestDelegateStopDriverRetryEndsWithItsSession(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.full.Store(false)
	c := u.s.delegateController
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateRunFinished)
	stop := stopUnsettledDelegate(t, u)
	stopDriverEnd(t, c)
	heal()

	u.s.Close()
	if !supervision.ChannelClosed(stop.done) {
		t.Fatal("the close left the stop pending")
	}
	u.retry()
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver != nil {
		t.Fatalf("driver after the close = %#v, want none", driver)
	}
	if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finishes = %#v, want the stop's alone", got)
	}
}

// A pass that fails after it planned a delivery leaves that delivery to the next
// pass.
func TestDelegateStopPassThatFailsKeepsTheDeliveriesItPlanned(t *testing.T) {
	t.Parallel()
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true})
	c := f.controller
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateSubtreeStopCompleted)
	if err := f.drain(t, 30*time.Second); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("stop drain error = %v, want the refused completion", err)
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("delivery claims the failed pass kept = %d, want none", claims)
	}
	heal()
	if err := f.drain(t, 30*time.Second); err != nil {
		t.Fatalf("stop drain after the journal recovered: %v", err)
	}
	if other := delegatetree.DeliveryID("dlg_other", 1); !f.acknowledged(t)[other] {
		t.Fatalf("delivery %q was never made", other)
	}
}

// seedStopAttentionMembers seeds the member tree a scoped stop reads
// attention for, leaving each delegate idle.
func seedStopAttentionMembers(t *testing.T, c *delegateTreeController) {
	t.Helper()
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_target")
	seedDelegateControllerIdle(t, c, "dlg_unrelated", "")
}

// A root's stop must not repeatedly parse every unrelated root's transcript.
// The general reconciliation path still validates the full attention set.
func TestDelegateStopDrainScopesAttentionToMembers(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedStopAttentionMembers(t, c)
	unrelatedPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_unrelated.transcript.jsonl")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "target-attention")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", "child-attention")
	// A complete invalid record makes an unwanted read observable, without
	// timing assertions or replacing transcript/reconciliation internals.
	corrupt := []byte("not-json\n")
	if err := os.WriteFile(unrelatedPath, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
		t.Fatal("general reconciliation omitted unrelated corrupt attention")
	}
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatal(err)
	}
	stop := c.stopForResult(result)
	if err := c.drainStopForClose(context.Background(), stop); err != nil {
		t.Fatalf("stop read attention outside its subtree: %v", err)
	}
	c.mu.Lock()
	aggregates := make(map[string]*delegatestore.Aggregate, 3)
	for _, id := range []string{"dlg_target", "dlg_child", "dlg_unrelated"} {
		aggregates[id] = c.durable[id]
	}
	c.mu.Unlock()
	for _, input := range []struct{ id, attentionID string }{{"dlg_target", "target-attention"}, {"dlg_child", "child-attention"}} {
		aggregate := aggregates[input.id]
		if aggregate == nil {
			t.Fatalf("stop dropped delegate %q from the journal", input.id)
		}
		if _, resolved := aggregate.ResolvedAttention[input.attentionID]; !resolved {
			t.Fatalf("stop left member attention %q unresolved in delegatestore", input.attentionID)
		}
		for _, row := range aggregate.PendingAttention {
			if row.AttentionID == input.attentionID {
				t.Fatalf("stop left member attention %q pending in delegatestore", input.attentionID)
			}
		}
		if aggregate.NeedsAttention {
			t.Fatalf("stop left delegate %q needing attention", input.id)
		}
	}
	if c.stop != nil {
		t.Fatal("stop did not complete")
	}
	if a := aggregates["dlg_unrelated"]; a == nil || a.Phase != delegatestore.PhaseIdle || !a.Resumable {
		t.Fatal("stop changed unrelated delegate status")
	}
	got, err := os.ReadFile(unrelatedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, corrupt) {
		t.Fatal("stop modified unrelated transcript")
	}
	if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
		t.Fatal("general reconciliation no longer checks unrelated attention")
	}
}

func TestDelegateStopDrainStillCollectsAllShellEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerIdle(t, c, "dlg_unrelated", "")
	storePath := filepath.Join(jobsDir(c.stateDir, "child-dlg_unrelated"), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(storePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, []byte("not-json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.drainStopForClose(context.Background(), c.stopForResult(result)); err == nil {
		t.Fatal("stop omitted unrelated shell evidence")
	}
}

func TestDelegateStopReconcileRejectsScopedEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*delegateTreeController, *delegateReconcileEvidence)
	}{
		{"request sequence mismatch", func(_ *delegateTreeController, evidence *delegateReconcileEvidence) {
			evidence.StopRequestSeq++
		}},
		{"same count different member", func(_ *delegateTreeController, evidence *delegateReconcileEvidence) {
			delete(evidence.Attention, "dlg_child")
			evidence.Attention["dlg_unrelated"] = nil
		}},
		{"missing member", func(_ *delegateTreeController, evidence *delegateReconcileEvidence) {
			delete(evidence.Attention, "dlg_child")
		}},
		{"stale evidence version", func(c *delegateTreeController, _ *delegateReconcileEvidence) {
			c.mu.Lock()
			c.evidenceVersion++
			c.mu.Unlock()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, storePath := newDelegateControllerTestHarness(t, 2, 1)
			seedStopAttentionMembers(t, c)
			writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", "child-attention")
			result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
			if err != nil {
				t.Fatal(err)
			}
			stop := c.stopForResult(result)
			requirements, current := c.stopReconcileRequirements(stop)
			if !current || requirements.StopRequestSeq == 0 || requirements.StopRequestSeq != stop.requestSeq {
				t.Fatal("requirements are not bound to the current stop")
			}
			evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
			if err != nil {
				t.Fatal(err)
			}
			if len(evidence.Shells) != 3 || len(evidence.Attention) != 2 {
				t.Fatal("scoped evidence omitted shells or included unrelated attention")
			}
			if _, included := evidence.Attention["dlg_unrelated"]; included {
				t.Fatal("scoped evidence included unrelated attention")
			}
			test.change(c, &evidence)
			before := cloneDelegateControllerState(t, c.durable)
			if !reflect.DeepEqual(c.durable, before) {
				t.Fatal("snapshot differs before Reconcile")
			}
			beforeBytes := readDelegateControllerFile(t, storePath)
			beforeVersion := c.evidenceVersion
			plans, err := c.Reconcile(evidence)
			if !errors.Is(err, errDelegateTargetBusy) || !reflect.DeepEqual(plans, delegateMutationPlans{}) {
				t.Fatalf("invalid scoped evidence: error=%v plans=%#v", err, plans)
			}
			if c.stop != stop || delegateStopDone(stop) || c.evidenceVersion != beforeVersion || !reflect.DeepEqual(c.durable, before) || !bytes.Equal(readDelegateControllerFile(t, storePath), beforeBytes) {
				t.Fatal("rejected scoped evidence changed controller or durable state")
			}
			// Fresh, complete evidence must reach the scoped attention branch,
			// proving rejection above is not an invalid fixture or blanket refusal.
			requirements, current = c.stopReconcileRequirements(stop)
			if !current {
				t.Fatal("rejection displaced the active stop")
			}
			evidence, err = collectDelegateReconcileEvidence(c.stateDir, requirements)
			if err != nil {
				t.Fatal(err)
			}
			plans, err = c.Reconcile(evidence)
			if err != nil || len(plans.attention) != 1 || plans.attention[0].delegateID != "dlg_child" || plans.attention[0].attentionID != "child-attention" {
				t.Fatalf("fresh scoped evidence: error=%v attention=%#v", err, plans.attention)
			}
		})
	}
}

// startDelegateCommand starts a command the way a running helper does, with a
// receipt for its process in the tree's controller.
func startDelegateCommand(t *testing.T, jm *jobManager, jobID string) *job.Run {
	t.Helper()
	jm.newJobID = func(string) (string, error) { return jobID, nil }
	createDelegateShell(t, jm, jobID)
	_, _, begin := jm.currentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin the receipt of %s: %v", jobID, err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit the receipt of %s: %v", jobID, err)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	run.DelegateShell = receipt
	return run
}

func delegateJournalEvents(t *testing.T, jm *jobManager) []jobstore.Event {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", jm.sessionID, err)
	}
	return events
}

// requireOneWriter fails when the numbers of a journal do not rise from record
// to record, which only a second writer can cause.
func requireOneWriter(t *testing.T, jms ...*jobManager) {
	t.Helper()
	for _, jm := range jms {
		last := int64(0)
		for _, event := range delegateJournalEvents(t, jm) {
			if event.Seq <= last {
				t.Fatalf("journal of %s: %s of %s has number %d after %d", jm.sessionID, event.Kind, event.JobID, event.Seq, last)
			}
			last = event.Seq
		}
	}
}

// recordedEnds lists every end the journal holds for the job.
func recordedEnds(t *testing.T, jm *jobManager, jobID string) []jobstore.Status {
	t.Helper()
	var ends []jobstore.Status
	for _, event := range delegateJournalEvents(t, jm) {
		if event.Kind == jobstore.EventJobFinished && event.JobID == jobID {
			ends = append(ends, event.Status)
		}
	}
	return ends
}

// reconcileStopOnce runs one pass of the stop's drain.
func reconcileStopOnce(t *testing.T, c *delegateTreeController, stop *delegateStopState) {
	t.Helper()
	requirements, current := c.stopReconcileRequirements(stop)
	if !current {
		t.Fatal("the stop is over")
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
	if err != nil {
		t.Fatalf("collect the stop's evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if plans.retirementRelease != nil {
		defer plans.retirementRelease()
	}
	if err != nil {
		t.Fatalf("reconcile the stop: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, c.now()); err != nil {
			t.Fatalf("repair the journal of %s: %v", plan.DelegateID, err)
		}
	}
}

func beginDelegateStop(t *testing.T, tree *delegateShellTree, id string) *delegateStopState {
	t.Helper()
	result, _, _, err := tree.controller.StopSubtree(rootDelegateActor(tree.root.ID()), id)
	if err != nil {
		t.Fatalf("stop %s: %v", id, err)
	}
	stop := tree.controller.stopForResult(result)
	if stop == nil {
		t.Fatalf("stop of %s is not under way", id)
	}
	return stop
}

func TestStoppingAHelperLeavesTheCommandsOfOthersRunning(t *testing.T) {
	tree := newDelegateShellTree(t)
	seedDelegateControllerIdle(t, tree.controller, "dlg_other", "")
	answered := startDelegateCommand(t, tree.childJM, "job_answered")
	code := 0
	// The helper has this command's whole result already, so no notice is due.
	if err := tree.childJM.finalizeKeptSync(answered, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finish the answered command: %v", err)
	}
	startDelegateCommand(t, tree.childJM, "job_of_child")
	startDelegateCommand(t, tree.grandJM, "job_of_grandchild")
	journals := []*jobManager{tree.childJM, tree.grandJM}
	before := [][]jobstore.Event{delegateJournalEvents(t, tree.childJM), delegateJournalEvents(t, tree.grandJM)}

	stop := beginDelegateStop(t, tree, "dlg_other")
	if err := tree.controller.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	for i, jm := range journals {
		if after := delegateJournalEvents(t, jm); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("the stop of another helper wrote to the journal of %s: %+v", jm.sessionID, after[len(before[i]):])
		}
	}
	finishDelegateShell(t, tree.grandJM, "job_of_grandchild")
	finishDelegateShell(t, tree.childJM, "job_of_child")
	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm    *jobManager
		jobID string
	}{{tree.childJM, "job_of_child"}, {tree.childJM, "job_of_grandchild"}, {tree.grandJM, "job_of_grandchild"}} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
			t.Errorf("journal of %s: ends of %s = %v, want the one it had", end.jm.sessionID, end.jobID, ends)
		}
	}
}

func TestStoppingAHelperSettlesEachCommandBelowItOnce(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_stopped")
	startDelegateCommand(t, tree.grandJM, "job_completed")

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop) // both processes still run

	finishDelegateShell(t, tree.grandJM, "job_completed")
	reconcileStopOnce(t, c, stop)
	if err := tree.childJM.finalize("job_stopped", jobstore.StatusStopped, "cancelled", nil); err != nil {
		t.Fatalf("finish the stopped command: %v", err)
	}
	for _, id := range []string{"dlg_grandchild", "dlg_child"} {
		if _, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{}); err != nil {
			t.Fatalf("finish the run of %s: %v", id, err)
		}
	}
	if err := c.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm     *jobManager
		jobID  string
		status jobstore.Status
		reason string
	}{
		{tree.childJM, "job_stopped", jobstore.StatusStopped, "cancelled"},
		{tree.childJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
		{tree.grandJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
	} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{end.status}) {
			t.Errorf("journal of %s: ends of %s = %v, want one", end.jm.sessionID, end.jobID, ends)
		}
		if rec := loadStableShellRecord(t, end.jm, end.jobID); rec.Status != end.status || rec.Reason != end.reason {
			t.Errorf("journal of %s: %s ended %s/%s, want %s/%s", end.jm.sessionID, end.jobID, rec.Status, rec.Reason, end.status, end.reason)
		}
	}
}

// A command is admitted before its job is known, and its parent's journal can
// hold the start by then.
func TestStoppingAHelperWaitsForACommandThatIsStarting(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	_, _, begin := tree.grandJM.currentJobParent()
	receipt, err := begin("job_starting")
	if err != nil {
		t.Fatalf("begin the receipt: %v", err)
	}
	tree.grandJM.newJobID = func(string) (string, error) { return "job_starting", nil }
	createDelegateShell(t, tree.grandJM, "starting")
	before := delegateJournalEvents(t, tree.childJM)

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if after := delegateJournalEvents(t, tree.childJM); !reflect.DeepEqual(after, before) {
		t.Fatalf("the stop settled a command that is starting: %+v", after[len(before):])
	}
	receipt.Abort()
}

func TestStoppingAHelperKeepsTheOneWriterOfALiveJournal(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_running")
	// The helper that ran this one is gone, and nothing will report its end.
	started := c.now()
	if err := tree.childJM.forwardEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_lost", Type: jobstore.JobShell,
		OwnerSessionID: "child-dlg_gone", ParentDelegateID: "dlg_gone", StartedAt: &started,
	}); err != nil {
		t.Fatalf("record the lost command: %v", err)
	}

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if rec := loadStableShellRecord(t, tree.childJM, "job_lost"); !rec.Status.IsTerminal() {
		t.Fatalf("the lost command is %s after the stop, want an end", rec.Status)
	}
	finishDelegateShell(t, tree.childJM, "job_running")
	requireOneWriter(t, tree.childJM)
	if ends := recordedEnds(t, tree.childJM, "job_running"); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
		t.Fatalf("ends of the running command = %v, want the one it had", ends)
	}
}

// A construct failure that races a stop settles the delegate as stopped, and
// failCommittedStart takes its stop-won exit. Nothing else ever disposes what
// the isolation step built for the construction: the lane's clone environment
// (whose scratch the construction's own git snapshot mints) and the isolation
// worktree itself. That exit has to run the isolation cleanup like every other
// failure exit, or a stop that lands mid-construct leaves a directory, a held
// lease, and a registered lane behind.
func TestDelegateResourceCreate_StopWinningConstructFailureCleansIsolation(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	ctx := context.Background()
	runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "stop mid-construct")
	isolation, err := runtime.prepareIsolation(ctx, reservation, project, nil)
	if err != nil {
		t.Fatalf("prepareIsolation: %v", err)
	}
	if !isolation.ownsFreshEnv || isolation.worktreePath == "" || !worktree.CheckoutPresent(isolation.worktreePath) {
		t.Fatalf("isolation = %+v, want an owned lane clone on a present worktree", isolation)
	}
	// The construction's git snapshot is what mints the lane clone's scratch;
	// one command on the clone stands in for it.
	lane, ok := isolation.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("isolation env = %T, want a local environment", isolation.env)
	}
	if _, err := lane.ExecCommand(ctx, "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the lane clone: %v", err)
	}
	scratch := lane.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the lane clone minted no session scratch, so there is nothing to clean up")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	constructErr := errors.New("construct failed under the stop")
	result := runtime.failCommittedStart(started, isolation, nil, false, constructErr, "construction_failed")

	if !errors.Is(result.Err, constructErr) {
		t.Fatalf("failed create error = %v, want the construct failure %v", result.Err, constructErr)
	}
	// The stop won: the generation settled as stopped with resumability retained,
	// where a plain construct failure would have closed it.
	aggregate := delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID)
	if !aggregate.Resumable || aggregate.CurrentRunOpen {
		t.Fatalf("stop-racing delegate = %#v, want settled with durable resumability retained", aggregate)
	}
	// The stopped delegate stays resumable, so its named scratch is kept for
	// that resume and its root's archive.
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("the stop-won construct failure removed the resumable delegate's scratch %s: %v", scratch, err)
	}
	if worktree.CheckoutPresent(isolation.worktreePath) {
		t.Errorf("the isolation lane %s survived the stop-won construct failure", isolation.worktreePath)
	}
}

// Stopping a subagent ends that subagent's own run and nothing else (S6,
// Jesse's ruling): its run context is cancelled, while a subagent it started
// keeps running under a context of its own.
func TestUserStopCancelsOnlyTheTargetsRun(t *testing.T) {
	root := newTestSession(t)
	parentSession := newTestSession(t)
	childSession := newTestSession(t)
	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	parent := &subagent{id: "child-session-a", sess: parentSession, running: true, cancel: cancelParent}
	child := &subagent{id: "child-session-b", sess: childSession, running: true, cancel: cancelChild}
	root.subagents.track(parent)
	parentSession.subagents.track(child)

	if found := root.subagentForChild("child-session-b"); found != child {
		t.Fatalf("subagentForChild found %p, want the nested subagent %p", found, child)
	}
	if _, got := root.subagentForChild("child-session-a").requestRunCancel(true); got != nil {
		t.Fatalf("requestRunCancel = %v, want the run stopping", got)
	}
	if parentCtx.Err() == nil {
		t.Fatal("the target's run context is still live")
	}
	if childCtx.Err() != nil {
		t.Fatal("stopping the target cancelled the subagent it started")
	}
	parent.mu.Lock()
	requested := parent.cancelRequested
	parent.mu.Unlock()
	child.mu.Lock()
	childRequested := child.cancelRequested
	child.mu.Unlock()
	if !requested || childRequested {
		t.Fatalf("cancelRequested target=%v child=%v, want only the target", requested, childRequested)
	}
}

// A run that is not running, or is already settling, has nothing to stop.
func TestUserStopRefusesARunThatIsNotRunning(t *testing.T) {
	idle := &subagent{id: "idle"}
	if _, err := idle.requestRunCancel(true); !errors.Is(err, errSubagentNotRunning) {
		t.Fatalf("idle requestRunCancel = %v, want errSubagentNotRunning", err)
	}
	settling := &subagent{id: "settling", running: true, settlementClaimed: true}
	if _, err := settling.requestRunCancel(true); !errors.Is(err, errSubagentSettling) {
		t.Fatalf("settling requestRunCancel = %v, want errSubagentSettling", err)
	}
	// A second stop while the first is still unwinding the run finds it
	// already stopping, so a retry answers notRunning rather than stopping.
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := &subagent{id: "stopping", running: true, cancel: cancel}
	if _, err := stopping.requestRunCancel(true); err != nil {
		t.Fatalf("first requestRunCancel = %v", err)
	}
	if _, err := stopping.requestRunCancel(true); !errors.Is(err, errSubagentSettling) {
		t.Fatalf("repeated requestRunCancel = %v, want errSubagentSettling", err)
	}
}

// requestRunCancel captures the run's own done channel under the same lock
// as its admission check, so a caller cannot be handed a channel a
// concurrent run reset invalidates between the check and the wait. Found by
// RoboRev on this PR: the caller used to read sub.done separately, before
// this admission check, which can race a settle-and-resume in between.
func TestRequestRunCancelReturnsTheAdmittedRunsDoneChannelAtomically(t *testing.T) {
	original := make(chan struct{})
	sub := &subagent{id: "atomic", running: true, done: original, cancel: func() {}}
	done, err := sub.requestRunCancel(false)
	if err != nil {
		t.Fatalf("requestRunCancel = %v", err)
	}
	if done != original {
		t.Fatal("requestRunCancel returned a different channel than the run it admitted")
	}
	// Simulate a concurrent reset for a new run (resetSubagentForRunLocked):
	// the channel already handed back must stay this run's own, not track
	// whatever sub.done now holds.
	sub.mu.Lock()
	sub.done = make(chan struct{})
	sub.mu.Unlock()
	select {
	case <-done:
		t.Fatal("the returned channel must not be the reset run's channel")
	default:
	}
}

// A cancellation is credited to the user in the coordinator's packet only
// when the caller marks it a direct user stop (S6, StopDelegateRun):
// any other cancel leaves the run error's own text, so it is never
// misattributed as "Stopped by the user." Found by RoboRev on this PR.
func TestDelegateFinish_OnlyADirectUserStopReadsStoppedByTheUser(t *testing.T) {
	readPacketMessage := func(t *testing.T, finish delegateFinish) string {
		t.Helper()
		var message string
		if finish.packet == nil || json.Unmarshal(finish.packet.Message, &message) != nil {
			t.Fatalf("packet = %+v, want a decodable message", finish.packet)
		}
		return message
	}

	notUserStop := &subagent{id: "not-user-stop", sess: newTestSession(t), running: true, done: make(chan struct{}), cancel: func() {}}
	if _, err := notUserStop.requestRunCancel(false); err != nil {
		t.Fatalf("requestRunCancel(false) = %v", err)
	}
	if got := readPacketMessage(t, notUserStop.buildDelegateFinish("", context.Canceled, nil)); got != context.Canceled.Error() {
		t.Fatalf("cancelled without a direct user stop = %q, want the run error's own text %q", got, context.Canceled.Error())
	}

	userStop := &subagent{id: "user-stop", sess: newTestSession(t), running: true, done: make(chan struct{}), cancel: func() {}}
	if _, err := userStop.requestRunCancel(true); err != nil {
		t.Fatalf("requestRunCancel(true) = %v", err)
	}
	if got := readPacketMessage(t, userStop.buildDelegateFinish("", context.Canceled, nil)); got != delegateUserStopMessage {
		t.Fatalf("cancelled with a direct user stop = %q, want %q", got, delegateUserStopMessage)
	}
}

// End to end on a stable delegate: the stop ends its run as cancelled, with
// no durable subtree stop, the delegate idle and still resumable, and the
// coordinator told the user stopped it. A second stop finds nothing running,
// and an unknown delegate is an error.
func TestStopDelegateRunEndsTheRunAsCancelledByTheUser(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	root, delegateID := harness.root, harness.fixture.delegateID

	got, err := root.StopDelegateRun(delegateID)
	if err != nil || got != appwire.DelegateStopStopping {
		t.Fatalf("StopDelegateRun = %q, %v; want stopping", got, err)
	}
	harness.release()
	testwait.Until(t, "the stopped run to settle", func() bool {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		aggregate := root.delegateController.durable[delegateID]
		return aggregate != nil && !aggregate.CurrentRunOpen && aggregate.LatestOutcome != nil
	})

	root.delegateController.mu.Lock()
	aggregate := *root.delegateController.durable[delegateID]
	root.delegateController.mu.Unlock()
	if aggregate.LatestOutcome.Status != delegatestore.OutcomeCancelled || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.PendingStopSeq != 0 {
		t.Fatalf("stopped delegate = outcome %+v phase %q resumable %v pending stop %d; want cancelled, idle, resumable, no stop fence",
			aggregate.LatestOutcome, aggregate.Phase, aggregate.Resumable, aggregate.PendingStopSeq)
	}
	var message string
	if aggregate.LatestPacket == nil || json.Unmarshal(aggregate.LatestPacket.Message, &message) != nil || message != delegateUserStopMessage {
		t.Fatalf("the coordinator's packet = %+v, want %q", aggregate.LatestPacket, delegateUserStopMessage)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.SubtreeStopRequested != nil {
			t.Fatalf("a user stop wrote a durable subtree stop: %+v", event)
		}
	}

	if again, err := root.StopDelegateRun(delegateID); err != nil || again != appwire.DelegateStopNotRunning {
		t.Fatalf("second StopDelegateRun = %q, %v; want notRunning", again, err)
	}
	if _, err := root.StopDelegateRun("dlg_unknown"); !errors.Is(err, ErrUnknownDelegate) {
		t.Fatalf("unknown delegate = %v, want ErrUnknownDelegate", err)
	}
}

// Stopping a delegate ends only its own run: the subagents it started keep
// working and report to it. What one of them sent while the stopped turn was
// still running, and the report it sends afterwards, both reach the stopped
// delegate, whose next run presents them in the order they were sent.
func TestStoppedDelegateStillReceivesWhatItsSubagentSends(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
		coordinatorWorking, updateDeferred, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		var root *Session
		var deferOnce sync.Once
		stopCoordinator := func() {
			rows := root.delegateController.snapshotsForChildSession(root.subagents.sessions()[0].ID())
			if len(rows) != 1 {
				t.Errorf("the root holds %d rows for its coordinator, want 1", len(rows))
				return
			}
			if got, err := root.StopDelegateRun(rows[0].id); err != nil || got != appwire.DelegateStopStopping {
				t.Errorf("StopDelegateRun = %q, %v; want stopping", got, err)
			}
		}
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate and keep working.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("worker", "WORKER-BRIEF: send an update, then finish.")
			},
			// The user's stop lands while this turn still runs, after the
			// worker's update was put aside for the turn's end.
			func(llm.Request) llm.Response {
				close(coordinatorWorking)
				awaitSignal(t, updateDeferred, "the worker's update to wait for the coordinator's turn")
				stopCoordinator()
				return jobListResponse("cut")
			},
		)
		adapter.script("WORKER-BRIEF",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorWorking, "the coordinator's second request")
				return updateResponse("upd", "WORKER_UPDATE")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the coordinator's stopped run to settle")
				return agenttest.FinalResponse("WORKER_REPORT")
			},
		)
		root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
			cfg.testOnly.delegateDeliveryClassified = func(s *Session, isDeferred bool) {
				if s != root && isDeferred {
					deferOnce.Do(func() { close(updateDeferred) })
				}
			}
		})
		serveSupervisionRootWakes(t, root)
		if _, err := root.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		adapter.waitForRequests(t, "COORD-BRIEF", 2)
		synctest.Wait()
		releaseReport()
		time.Sleep(drainRecheckInterval)
		synctest.Wait()

		coordinator := root.subagents.sessions()[0]
		worker := coordinator.subagents.sessions()[0]
		root.delegateController.mu.Lock()
		waiting := len(root.delegateController.durable[worker.owningDelegateID].PendingDeliveries)
		root.delegateController.mu.Unlock()
		if waiting != 0 {
			t.Errorf("%d deliveries of the worker still wait for the stopped coordinator", waiting)
		}
		requests := adapter.requestsFor("COORD-BRIEF")
		last := messagesText(requests[len(requests)-1].Messages)
		update, report := strings.Index(last, "WORKER_UPDATE"), strings.Index(last, "WORKER_REPORT")
		if len(requests) < 3 || update < 0 || report < update {
			t.Fatalf("the coordinator made %d requests; the last holds the update at %d and the report at %d, want a later run showing both in order:\n%s", len(requests), update, report, last)
		}
	})
}

// silentRecheckClock is a real clock whose job-tree drain ticker never fires,
// so a parked drain moves only when something wakes it.
type silentRecheckClock struct{ clock.Clock }

type silentTicker struct{ clock.Ticker }

func (silentTicker) C() <-chan time.Time { return nil }

func (c silentRecheckClock) NewTicker(d time.Duration) clock.Ticker {
	ticker := c.Clock.NewTicker(d)
	if d == drainRecheckInterval {
		return silentTicker{ticker}
	}
	return ticker
}

// heldReleaseTree is a one-shot run whose finished delegates have announced
// their result and wait for the test to release them. Its tests run in a
// synctest bubble.
type heldReleaseTree struct {
	adapter *messagingAdapter
	root    *Session
	// quietRow leaves a finished delegate's delegate an attention row that a
	// stop quieted: it stays queued, and nothing drives the delegate for it.
	quietRow bool
	// beforeScan and parked observe the drains of sessions with a live shell.
	beforeScan func()
	parked     atomic.Int32
	mu         sync.Mutex
	held       []chan struct{}
}

func newHeldReleaseTree(t *testing.T, markers ...string) *heldReleaseTree {
	t.Helper()
	tree := &heldReleaseTree{adapter: newMessagingAdapter(markers...), beforeScan: func() {}}
	env := newHeldJobEnvironment(t.TempDir())
	stopped := make(chan struct{})
	tree.root = newMessagingRootIn(t, tree.adapter, env, func(cfg *SessionConfig) {
		cfg.TurnEndsProcess = true
		cfg.clock = silentRecheckClock{clock.Real()}
		cfg.testOnly.subagentBeforeGenerationReleased = func(a *subagent, lease delegateLease) {
			if tree.quietRow && a.stableDescriptor.ParentDelegateID != "" {
				c := a.sess.delegateController
				c.mu.Lock()
				_, err := c.appendLocked(
					attentionQueuedEvent(lease.delegateID, "quiet", true),
					attentionHeldEvent(lease.delegateID, "quiet", lease.generation),
				)
				c.mu.Unlock()
				if err != nil {
					t.Errorf("queue the quiet row: %v", err)
				}
			}
			letGo := make(chan struct{})
			tree.mu.Lock()
			tree.held = append(tree.held, letGo)
			tree.mu.Unlock()
			select {
			case <-letGo:
			case <-stopped:
			}
		}
		cfg.testOnly.jobTreeDrainBeforeOutstanding = func(s *Session) {
			if s.jobManager.hasRunningDrainJob() {
				tree.beforeScan()
			}
		}
		cfg.testOnly.jobTreeDrainParked = func(s *Session) {
			if s.jobManager.hasRunningDrainJob() {
				tree.parked.Add(1)
			}
		}
	})
	t.Cleanup(func() {
		env.releaseJob()
		close(stopped)
	})
	return tree
}

// start runs the root's turn and waits until every delegate is blocked.
func (h *heldReleaseTree) start(t *testing.T) {
	t.Helper()
	if _, err := h.root.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	synctest.Wait()
}

// release lets go every finished delegate that waits, waits until everything is
// blocked again, and returns how many it let go.
func (h *heldReleaseTree) release() int {
	h.mu.Lock()
	held := h.held
	h.held = nil
	h.mu.Unlock()
	for _, letGo := range held {
		close(letGo)
	}
	synctest.Wait()
	return len(held)
}

func startShellResponse(llm.Request) llm.Response {
	args, _ := json.Marshal(map[string]any{"command": idleShellCommand, "mode": "background"})
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: args, Type: "function"})
}

func reportResponse(llm.Request) llm.Response {
	return agenttest.CommunicateResponse(true, "report")
}

func startDelegate(marker string) func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response { return delegateToolResponse(marker, marker+": work") }
}

// A drain waits for a delegate until the delegate's finished generation is
// released, which can come after the drain has handled the result. The release
// must wake it, whether it is the root's drain or a delegate's own.
func TestDelegateReleaseWakesParkedDrains(t *testing.T) {
	t.Parallel()
	for name, quietRow := range map[string]bool{"nothing owed": false, "a quiet row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tree := newHeldReleaseTree(t, "HOLDER", "WORKER")
				tree.quietRow = quietRow
				tree.adapter.script("root", startDelegate("HOLDER"), reportResponse)
				tree.adapter.script("HOLDER", startDelegate("WORKER"), reportResponse)
				tree.start(t)
				drained := make(chan error, 1)
				go func() {
					_, err := tree.root.DrainJobTree(t.Context())
					drained <- err
				}()
				synctest.Wait()
				released := 0
				for n := tree.release(); n != 0; n = tree.release() {
					released += n
				}
				select {
				case err := <-drained:
					if err != nil {
						t.Fatalf("DrainJobTree: %v", err)
					}
				default:
					t.Fatalf("the root's drain is still parked after %d releases, and no delegate is left to release", released)
				}
			})
		})
	}
}

// A model hears about its background job only once the job has outlasted a
// whole park of the drain. The release of a delegate the drain does not wait
// for must leave that park alone.
func TestDelegateReleaseLeavesUnrelatedDrainsParked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tree := newHeldReleaseTree(t, "HOLDER", "SIBLING")
		tree.adapter.script("root", startDelegate("HOLDER"), startDelegate("SIBLING"), reportResponse)
		tree.adapter.script("HOLDER", startShellResponse, reportResponse)
		tree.start(t)
		calls, parked := len(tree.adapter.requestsFor("HOLDER")), tree.parked.Load()
		if parked != 1 {
			t.Fatalf("the holder's drain parked %d times before the release, want once", parked)
		}
		if n := tree.release(); n != 1 {
			t.Fatalf("%d delegates were released, want only the sibling", n)
		}
		if got := len(tree.adapter.requestsFor("HOLDER")); got != calls {
			t.Errorf("the sibling's release cost the holder %d model calls, want none", got-calls)
		}
		if got := tree.parked.Load(); got != parked {
			t.Errorf("the sibling's release woke the holder's drain %d times, want none", got-parked)
		}
	})
}

// A release can land inside a pass of the drain that waits for it, after the
// pass took its wake and before it looked at the tree. The pass then finds only
// the background job, and the pending wake ends the next park at once. The job
// has not outlasted a whole park, so the model must not hear about it.
func TestDelegateReleaseDoesNotCutTheBackgroundJobsPark(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tree := newHeldReleaseTree(t, "HOLDER", "WORKER")
		tree.adapter.script("root", startDelegate("HOLDER"), reportResponse)
		tree.adapter.script("HOLDER", startDelegate("WORKER"), startShellResponse, reportResponse)
		tree.start(t)
		calls := len(tree.adapter.requestsFor("HOLDER"))

		released := make(chan int, 1)
		tree.beforeScan = sync.OnceFunc(func() { released <- tree.release() })
		for _, holder := range tree.root.subagents.sessions() {
			holder.notify()
		}
		if n := <-released; n != 1 {
			t.Fatalf("%d delegates were released inside the pass, want only the worker", n)
		}
		synctest.Wait()
		if got := len(tree.adapter.requestsFor("HOLDER")); got != calls {
			t.Fatalf("the worker's release cost the holder %d model calls, want none", got-calls)
		}
	})
}

func TestAcceptDelegateDeliveryPlanWhileProcessing(t *testing.T) {
	t.Run("claimed inline waiter resolves immediately", func(t *testing.T) {
		controller, _ := newDelegateControllerTestHarness(t, 1, 1)
		root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
		controller.rootRuntime = root
		seedDelegateControllerIdle(t, controller, "dlg_target", "")
		lease, waiter := startDelegateDeliveryGeneration(t, controller, "dlg_target", true)
		plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished inline").deliveries[0]

		plans, deferred, err := root.acceptDelegateDeliveryPlan(plan)
		if err != nil {
			t.Fatalf("acceptDelegateDeliveryPlan: %v", err)
		}
		if deferred {
			t.Fatal("waiter-bearing delivery was deferred behind its own processing turn")
		}
		root.delegateDeliveryMu.Lock()
		queued := len(root.pendingDelegateDeliveries)
		root.delegateDeliveryMu.Unlock()
		if queued != 0 {
			t.Fatalf("pending deliveries = %d, want no queued inline plan", queued)
		}
		select {
		case resolution := <-waiter.resolution:
			if resolution.fallback || resolution.packet == nil || resolution.commit == nil {
				t.Fatalf("inline resolution = %#v", resolution)
			}
			if _, err := resolution.commit.Complete(false); err != nil {
				t.Fatalf("abort inline commit: %v", err)
			}
		default:
			t.Fatal("accepted inline waiter was not resolved synchronously")
		}
		if len(plans.updates) != 0 || len(plans.deliveries) != 0 {
			t.Fatalf("inline acceptance plans = %#v, want handoff only", plans)
		}
	})

	t.Run("ordinary delivery remains deferred", func(t *testing.T) {
		controller, _ := newDelegateControllerTestHarness(t, 1, 1)
		root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
		controller.rootRuntime = root
		seedDelegateControllerIdle(t, controller, "dlg_target", "")
		lease, _ := startDelegateDeliveryGeneration(t, controller, "dlg_target", false)
		plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished in background").deliveries[0]

		plans, deferred, err := root.acceptDelegateDeliveryPlan(plan)
		if err != nil {
			t.Fatalf("acceptDelegateDeliveryPlan: %v", err)
		}
		if !deferred {
			t.Fatal("ordinary delivery bypassed processing-turn deferral")
		}
		root.delegateDeliveryMu.Lock()
		defer root.delegateDeliveryMu.Unlock()
		if len(root.pendingDelegateDeliveries) != 1 || root.pendingDelegateDeliveries[0].deliveryID != plan.deliveryID {
			t.Fatalf("pending deliveries = %#v, want ordinary plan queued", root.pendingDelegateDeliveries)
		}
		if len(plans.updates) != 0 || len(plans.deliveries) != 0 {
			t.Fatalf("deferred acceptance plans = %#v", plans)
		}
	})
}

func TestCanceledToolResultPersistenceAbortsClaimedInlineDelivery(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
	controller.rootRuntime = root
	seedDelegateControllerIdle(t, controller, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, controller, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished inline").deliveries[0]
	if _, err := deliverDelegatePacket(plan, root); err != nil {
		t.Fatalf("deliverDelegatePacket: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.commit == nil {
		t.Fatalf("inline resolution = %#v, want a delivery commit", resolution)
	}
	t.Cleanup(func() { _, _ = resolution.commit.Complete(false) })
	root.queueDelegateDeliveryCommit("send-call", resolution.commit)

	call := llm.ToolCallData{ID: "send-call", Name: "delegate_send", Type: "function"}
	result := tool.ExecResult{ToolName: "delegate_send", CallID: call.ID, Output: "finished inline", FullOutput: "finished inline"}
	part := llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    result.Output,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := root.appendToolResults(ctx, []llm.ToolCallData{call}, []tool.ExecResult{result}, []llm.ContentPart{part}); !errors.Is(err, context.Canceled) {
		t.Fatalf("appendToolResults error = %v, want context canceled", err)
	}

	root.delegateDeliveryMu.Lock()
	queuedCommits := len(root.delegateDeliveryCommits[call.ID])
	root.delegateDeliveryMu.Unlock()
	if queuedCommits != 0 {
		t.Fatalf("queued commits after canceled persistence = %d, want none", queuedCommits)
	}
	controller.mu.Lock()
	admissions := len(controller.deliveries)
	pending := len(controller.durable["dlg_target"].PendingDeliveries)
	controller.mu.Unlock()
	if admissions != 0 {
		t.Fatalf("delivery admissions after canceled persistence = %d, want aborted", admissions)
	}
	if pending != 1 {
		t.Fatalf("durable pending deliveries = %d, want delivery retained for replay", pending)
	}
	replay := controller.ReplayDeliveries()
	if len(replay) != 1 || replay[0].deliveryID != plan.deliveryID || replay[0].waiter != nil {
		t.Fatalf("replay after canceled persistence = %#v, want one ordinary delivery", replay)
	}
}

func TestCanceledAfterTakingInlineCommitAbortsBeforeDurableToolResult(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
	controller.rootRuntime = root
	path := transcriptPath(controller.stateDir, root.ID())
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: root.ID()})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	root.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = writer.Close() })

	seedDelegateControllerIdle(t, controller, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, controller, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished inline").deliveries[0]
	if _, err := deliverDelegatePacket(plan, root); err != nil {
		t.Fatalf("deliverDelegatePacket: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.commit == nil {
		t.Fatalf("inline resolution = %#v, want a delivery commit", resolution)
	}
	t.Cleanup(func() { _, _ = resolution.commit.Complete(false) })
	root.queueDelegateDeliveryCommit("send-call", resolution.commit)

	controller.mu.Lock()
	beforeEvidence := controller.evidenceVersion
	controller.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	hookCalls := 0
	root.cfg.testOnly.delegateDeliveryCommitsTaken = func() {
		hookCalls++
		cancel()
	}
	call := llm.ToolCallData{ID: "send-call", Name: "delegate_send", Type: "function"}
	result := tool.ExecResult{ToolName: call.Name, CallID: call.ID, Output: "finished inline", FullOutput: "finished inline"}
	part := llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    result.Output,
		},
	}
	appendErr := root.appendToolResults(ctx, []llm.ToolCallData{call}, []tool.ExecResult{result}, []llm.ContentPart{part})
	if !errors.Is(appendErr, context.Canceled) {
		t.Errorf("appendToolResults error = %v, want context canceled", appendErr)
	}
	if hookCalls != 1 {
		t.Errorf("post-take hook calls = %d, want 1", hookCalls)
	}

	controller.mu.Lock()
	evidenceDelta := controller.evidenceVersion - beforeEvidence
	admissions := len(controller.deliveries)
	pending := len(controller.durable["dlg_target"].PendingDeliveries)
	controller.mu.Unlock()
	if evidenceDelta != 1 {
		t.Errorf("controller evidence delta = %d, want one exact abort", evidenceDelta)
	}
	if admissions != 0 {
		t.Errorf("delivery admissions after cancellation = %d, want none", admissions)
	}
	if pending != 1 {
		t.Errorf("durable pending deliveries = %d, want delivery retained", pending)
	}
	fold, err := attentionfold.Read(path, root.ID())
	if err != nil {
		t.Fatalf("read root transcript fold: %v", err)
	}
	if callID := fold.DeliveryCommits[plan.deliveryID]; callID != "" {
		t.Errorf("persisted delivery commit = %q for %q, want none", callID, plan.deliveryID)
	}
	replay := controller.ReplayDeliveries()
	if len(replay) != 1 || replay[0].deliveryID != plan.deliveryID || replay[0].waiter != nil {
		t.Errorf("replay after post-take cancellation = %#v, want one ordinary delivery", replay)
	}
}

// lostCrew is what a daemon leaves behind that died while a delegate and that
// one's own delegate were at work, each with commands in the background.
type lostCrew struct {
	coldDelegateFixture
	outer, inner lostDelegate
}

// lostDelegate is one delegate of a lostCrew. running has no end in any
// journal. ended has one its delegate was told of, in the delegate's own
// journal alone: the daemon died before the parent's copy got it.
type lostDelegate struct {
	delegateID, sessionID, parentSessionID string
	running, ended                         string
}

func newLostCrew(t *testing.T) *lostCrew {
	t.Helper()
	crew := &lostCrew{coldDelegateFixture: newColdDelegateFixture(t, "")}
	crew.outer = lostDelegate{delegateID: crew.delegateID, sessionID: crew.childID, parentSessionID: crew.meta.ID}
	crew.inner = lostDelegate{delegateID: identifier.MustNewDelegateID(), sessionID: identifier.MustNewSessionID(), parentSessionID: crew.childID}
	at := time.Unix(1_700_000_300, 0).UTC()

	stored, err := delegatestore.ReadEvents(delegateResourceStorePath(crew.stateDir, crew.meta.ID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	state, err := delegatestore.Fold(stored)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	descriptor := cloneDelegateStartDescriptor(state[crew.outer.delegateID].Descriptor)
	descriptor.ChildSessionID = crew.inner.sessionID
	descriptor.TranscriptRef = bucketref.RefFor("", crew.inner.sessionID)
	descriptor.OwnerSessionID = crew.outer.sessionID
	descriptor.ParentDelegateID = crew.outer.delegateID
	started := func(delegateID string) delegatestore.Event {
		return delegatestore.Event{
			Kind: delegatestore.EventDelegateRunStarted, TS: at, DelegateID: delegateID,
			RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: at},
		}
	}
	appendColdFixtureEvents(t, crew.coldDelegateFixture,
		started(crew.outer.delegateID),
		delegatestore.Event{
			Kind: delegatestore.EventDelegateCreated, TS: at, DelegateID: crew.inner.delegateID,
			Created: &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		started(crew.inner.delegateID),
	)
	meta := crew.meta
	meta.ID, meta.ParentSessionID, meta.IsSubagent = crew.inner.sessionID, crew.outer.sessionID, true
	if err := schema.SaveSessionMeta(crew.stateDir, meta); err != nil {
		t.Fatalf("save inner session meta: %v", err)
	}
	writer, err := transcript.NewWriter(transcriptPath(crew.stateDir, crew.inner.sessionID), transcript.Header{
		SessionID: crew.inner.sessionID, ParentSessionID: crew.outer.sessionID, Task: descriptor.Task,
		ProfileID: descriptor.ResolvedProfileID, Model: descriptor.ResolvedModel, WorkingDir: crew.workspace, Depth: 2,
	})
	if err != nil {
		t.Fatalf("create inner transcript: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close inner transcript: %v", err)
	}

	crew.startCommands(t, &crew.outer, &crew.inner)
	return crew
}

// startCommands gives every delegate its commands, each copied to the parent.
// Parents come before their own delegates.
func (crew *lostCrew) startCommands(t *testing.T, delegates ...*lostDelegate) {
	t.Helper()
	at := time.Unix(1_700_000_300, 0).UTC()
	journals := make(map[string]*jobManager)
	open := func(sessionID, delegateID string) *jobManager {
		jm, err := newJobManagerNoSync(crew.stateDir, sessionID, nil)
		if err != nil {
			t.Fatalf("open the journal of %s: %v", sessionID, err)
		}
		jm.now = func() time.Time { return at }
		jm.parentDelegateID = delegateID
		journals[sessionID] = jm
		return jm
	}
	open(crew.meta.ID, "")
	for _, delegate := range delegates {
		jm := open(delegate.sessionID, delegate.delegateID)
		jm.forward = journals[delegate.parentSessionID].forwardEvent
		delegate.startCommands(t, jm)
	}
	for _, jm := range journals {
		if err := jm.closeStoreOnly(); err != nil {
			t.Fatalf("close a journal: %v", err)
		}
	}
}

// damageJournal leaves of a session's record of its commands one line that is
// no record.
func (crew *lostCrew) damageJournal(t *testing.T, sessionID string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(jobsDir(crew.stateDir, sessionID), "jobs.jsonl"), []byte("damaged\n{}\n"), 0o600); err != nil {
		t.Fatalf("damage the journal of %s: %v", sessionID, err)
	}
}

func (d *lostDelegate) startCommands(t *testing.T, jm *jobManager) {
	t.Helper()
	for _, id := range []*string{&d.running, &d.ended} {
		rec, err := jm.createShell(createShellOpts{Command: "sleep 600"})
		if err != nil {
			t.Fatalf("start a command: %v", err)
		}
		*id = rec.JobID
		run, _, _ := jm.recordForRead(rec.JobID)
		if err := run.Output.Close(); err != nil {
			t.Fatalf("close a command's output: %v", err)
		}
	}
	at := jm.now()
	const generation = "seen-end"
	for _, event := range []jobstore.Event{
		{Kind: jobstore.EventJobFinished, TS: at, JobID: d.ended, Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: generation},
		{Kind: jobstore.EventJobNotificationPending, TS: at, JobID: d.ended, TerminalGen: generation},
		{Kind: jobstore.EventJobNotificationDelivered, TS: at, JobID: d.ended, TerminalGen: generation},
	} {
		if err := jm.store.Append(event); err != nil {
			t.Fatalf("record a command's end: %v", err)
		}
	}
}

// recorded returns what the journal of a session says of a job, and how often
// it says that the job ended.
func (crew *lostCrew) recorded(t *testing.T, sessionID, jobID string) (*jobstore.JobRecord, int) {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jobsDir(crew.stateDir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", sessionID, err)
	}
	rec := jobstore.Fold(events)[jobID]
	if rec == nil {
		t.Fatalf("the journal of %s has no job %s", sessionID, jobID)
	}
	ends := 0
	for _, event := range events {
		if event.JobID == jobID && event.Kind == jobstore.EventJobFinished {
			ends++
		}
	}
	return rec, ends
}

// requireSettled requires that each command of the crew ended once, in its
// delegate's journal and in the copy the parent has, and that nobody is woken for it.
func (crew *lostCrew) requireSettled(t *testing.T, root *Session) {
	t.Helper()
	for name, delegate := range map[string]lostDelegate{"outer": crew.outer, "inner": crew.inner} {
		for jobID, want := range map[string]jobstore.Status{delegate.running: jobstore.StatusStopped, delegate.ended: jobstore.StatusCompleted} {
			for journal, sessionID := range map[string]string{"own": delegate.sessionID, "parent's": delegate.parentSessionID} {
				if rec, ends := crew.recorded(t, sessionID, jobID); rec.Status != want || ends != 1 {
					t.Errorf("%s delegate's %s journal has a command as %s with %d ends, want %s with one", name, journal, rec.Status, ends, want)
				}
			}
		}
		if rec, _ := crew.recorded(t, delegate.sessionID, delegate.running); rec.Reason != "runtime_lost" {
			t.Errorf("%s delegate's lost command ended for the reason %q", name, rec.Reason)
		}
		if root.subagents.get(delegate.sessionID) != nil {
			t.Errorf("the restart opened the %s delegate", name)
		}
		// What the outer delegate is owed is the report on its own lost delegate.
		for _, id := range root.delegateController.unheldDelegateAttentionIDs(delegate.delegateID) {
			if !strings.HasPrefix(id, delegateAttentionID("")) {
				t.Errorf("the restart owes the %s delegate a wake for %s", name, id)
			}
		}
	}
	if got := len(crew.adapter.Requests()); got != 0 {
		t.Errorf("the restart made %d model requests", got)
	}
}

// A daemon that settles the delegates its predecessor lost ends their commands
// too, whichever start gets that far, and the next one finds nothing to do.
func TestRestartEndsTheCommandsOfLostDelegates(t *testing.T) {
	t.Parallel()
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("a start died behind the runs=%v", interrupted), func(t *testing.T) {
			t.Parallel()
			crew := newLostCrew(t)
			if interrupted {
				crew.settleRunsOnly(t)
			}
			for range 2 {
				root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
				crew.requireSettled(t, root)
				root.Close()
			}
		})
	}
}

// settleRunsOnly is a start that settled the lost runs and got no further.
func (crew *lostCrew) settleRunsOnly(t *testing.T) {
	t.Helper()
	store, err := delegatestore.Open(delegateResourceStorePath(crew.stateDir, crew.meta.ID))
	if err != nil {
		t.Fatalf("open delegate journal: %v", err)
	}
	defer func() { _ = store.Close() }()
	controller, err := openDelegateTreeController(delegateTreeControllerConfig{store: store, rootSessionID: crew.meta.ID, stateDir: crew.stateDir})
	if err != nil {
		t.Fatalf("open delegate controller: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(crew.stateDir, controller.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := controller.Reconcile(evidence)
	if err != nil {
		t.Fatalf("settle the lost runs: %v", err)
	}
	if plans.retirementRelease != nil {
		plans.retirementRelease()
	}
}

// A session takes the ends its copies missed from every owner it can read. One
// that the delegate journal does not name, and whose commands cannot be read,
// keeps neither these back nor the session, which says so once at each start.
func TestSessionOpensBesideAnOwnerWhoseCommandsCannotBeRead(t *testing.T) {
	t.Parallel()
	crew := &lostCrew{coldDelegateFixture: newColdDelegateFixture(t, "")}
	for _, owner := range []*lostDelegate{&crew.outer, &crew.inner} {
		*owner = lostDelegate{delegateID: identifier.MustNewDelegateID(), sessionID: identifier.MustNewSessionID(), parentSessionID: crew.meta.ID}
	}
	crew.startCommands(t, &crew.outer, &crew.inner)
	crew.damageJournal(t, crew.outer.sessionID)
	for range 2 {
		root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
		if rec, ends := crew.recorded(t, crew.meta.ID, crew.inner.ended); rec.Status != jobstore.StatusCompleted || ends != 1 {
			t.Errorf("the copy with a readable owner is %s with %d ends, want %s with one", rec.Status, ends, jobstore.StatusCompleted)
		}
		if rec, ends := crew.recorded(t, crew.meta.ID, crew.outer.ended); rec.Status != jobstore.StatusRunning || ends != 0 {
			t.Errorf("the copy with an unreadable owner is %s with %d ends, want it untouched", rec.Status, ends)
		}
		if warnings := drainSessionWarnings(root); len(warnings) != 1 {
			t.Errorf("the session gave the warnings %+v, want one", warnings)
		}
		root.Close()
	}
}

// A lost delegate hears of its commands when somebody writes to it, once.
func TestMessageToALostDelegateTellsItOfItsCommandsOnce(t *testing.T) {
	t.Parallel()
	crew := newLostCrew(t)
	notices := 0
	answer := func(request llm.Request) llm.Response {
		notices = 0
		for _, message := range request.Messages {
			notices += strings.Count(message.Text(), `<job-notification job_id="`+crew.outer.running+`"`)
		}
		return agenttest.CommunicateResponse(true, "done")
	}
	crew.adapter.setSteps([]func(llm.Request) llm.Response{answer, answer, answer, answer})
	root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
	call := root.reg.ExecuteCall(context.Background(), root.env, llm.ToolCallData{
		ID: "go-on", Name: "delegate_send",
		Arguments: json.RawMessage(fmt.Sprintf(`{"to":%q,"content":"go on"}`, crew.outer.delegateID)),
	})
	if call.IsError {
		t.Fatalf("write to the lost delegate: %s", call.Output)
	}
	waitForStableSupervisionRun(t, root, crew.outer.sessionID)
	if notices != 1 {
		t.Errorf("the delegate's last request shows its lost command's notice %d times, want once", notices)
	}
	for _, sessionID := range []string{crew.outer.sessionID, crew.meta.ID} {
		if _, ends := crew.recorded(t, sessionID, crew.outer.running); ends != 1 {
			t.Errorf("the journal of %s says %d times that the command ended, want once", sessionID, ends)
		}
	}
}

// TestDelegateAllowanceParamElidedWhenNoOp pins that delegation_allowance is
// hidden from the delegate schema when this session can only grant 0 (own
// allowance 1) — a single legal value is a no-op knob. With allowance >= 2 the
// param is offered.
func TestDelegateAllowanceParamElidedWhenNoOp(t *testing.T) {
	t.Parallel()
	delegateProps := func(t *testing.T, depth int) map[string]any {
		t.Helper()
		c := llm.NewClient()
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"),
			execenv.NewLocalExecutionEnvironment(t.TempDir()),
			SessionConfig{MaxSubagentDepth: depth})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		for _, td := range sess.ToolDefinitions() {
			props, ok := td.Parameters["properties"].(map[string]any)
			if !ok {
				continue
			}
			// Identify delegate by its signature params.
			if _, hasPrompt := props["prompt"]; hasPrompt {
				if _, hasAgentType := props["agent_type"]; hasAgentType {
					return props
				}
			}
		}
		t.Fatal("delegate tool def not found in session")
		return nil
	}

	// Allowance 1 (depth 1): only legal grant is 0 → param elided.
	if _, ok := delegateProps(t, 1)["delegation_allowance"]; ok {
		t.Error("depth 1 (allowance 1): delegation_allowance should be elided (no-op)")
	}
	// Allowance 2 (depth 2): grants 0 or 1 are meaningful → param present.
	if _, ok := delegateProps(t, 2)["delegation_allowance"]; !ok {
		t.Error("depth 2 (allowance 2): delegation_allowance should be present")
	}
}

func TestDelegateSandboxSchemaOmitsRedundantModeProse(t *testing.T) {
	t.Parallel()
	modes := []string{sandbox.ModeWorkspaceWrite.String(), sandbox.ModeReadOnly.String(), sandbox.ModeRestricted.String()}
	enumVals := tool.DelegateSandboxEnumFromModes(modes, true, false)
	def := tool.DefDelegateWithSandbox([]string{"default", "explorer", "subagent"}, tool.DelegateSandboxSchema{
		Available:   true,
		Modes:       modes,
		SandboxEnum: enumVals,
	})
	props := def.Parameters["properties"].(map[string]any)
	sbx := props["sandbox"].(map[string]any)
	gotEnum := sbx["enum"].([]string)
	if !slices.Equal(gotEnum, enumVals) {
		t.Fatalf("sandbox enum = %v, want %v", gotEnum, enumVals)
	}
	desc := sbx["description"].(string)
	if strings.Contains(desc, "parent floor permits") {
		t.Errorf("sandbox description still appends redundant parent-floor list: %s", desc)
	}
}

func TestDelegateCapabilityRosterDistinguishingSummary(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
	}))

	// Add a plugin MCP tool and two plugin roles: one adding a specialist tool
	// and one read-only core role.
	sess.registerTool("plugin_auditor_sec__security_scan_db", "Scan a SQLite DB.", map[string]any{
		"type":       "object",
		"properties": map[string]any{},
	}, func(context.Context, any) (any, error) { return "ok", nil })
	sess.mu.Lock()
	sess.plugins.agents["auditor:sec"] = plugin.Agent{
		Name:       "sec",
		PluginName: "auditor",
		Tools:      []string{"read_file", "grep", "glob", "task_list", "use_skill", "communicate", "compact_context", "job_list", "job_status", "job_stop", "job_watch", "read_transcript", "plugin_auditor_sec__security_scan_db"},
	}
	sess.plugins.agents["minimal:core"] = plugin.Agent{
		Name:       "core",
		PluginName: "minimal",
		Tools:      []string{"read_file", "grep", "glob", "task_list", "use_skill", "communicate", "compact_context", "job_list", "job_status", "job_stop", "job_watch", "read_transcript"},
	}
	roster := sess.delegateCapabilityRoster()

	// Dropping parent delegation_allowance to 1 makes children leaves so
	// "delegate" must disappear from every role's live capability summary.
	sess.delegationAllowance = 1
	leafRoster := sess.delegateCapabilityRoster()
	sess.mu.Unlock()

	if strings.Contains(roster, "`") {
		t.Errorf("roster still wraps tool names in backticks: %s", roster)
	}
	// Shared boilerplate tools must not drown out role-distinguishing signals.
	for _, noise := range []string{"communicate", "compact_context", "job_list", "job_watch", "task_list", "use_skill"} {
		if strings.Contains(roster, noise) {
			t.Errorf("distinguishing roster still includes universal boilerplate tool %q: %s", noise, roster)
		}
	}
	// Every role must be classified accurately from live registry capabilities.
	for _, want := range []string{
		"auditor:sec (read-only, plugin_auditor_sec__security_scan_db)",
		"explorer (read-only)",
		"minimal:core (read-only)",
		"doctor (read/write, doctor_evener)",
		"subagent (read/write, delegate, web_fetch)",
	} {
		if !strings.Contains(roster, want) {
			t.Errorf("roster missing %q:\n%s", want, roster)
		}
	}
	if !strings.Contains(roster, "default (read/write, delegate, doctor_evener") {
		t.Errorf("default role summary missing live capabilities:\n%s", roster)
	}
	if strings.Contains(leafRoster, "delegate") {
		t.Errorf("leaf-allowance roster still advertises delegate capability:\n%s", leafRoster)
	}
}

func TestDelegateCapabilityRosterHonorsReadOnlyParentSandbox(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:         sandbox.ModeReadOnly,
		WriteBlocked: true,
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		NonInteractive:   true,
		TurnEndsProcess:  true,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	sess.mu.Lock()
	roster := sess.delegateCapabilityRoster()
	sess.mu.Unlock()
	if strings.Contains(roster, "read/write") {
		t.Fatalf("read-only sandboxed parent advertised read/write roles: %s", roster)
	}
	for _, want := range []string{"default (read-only", "subagent (read-only", "doctor (read-only", "explorer (read-only)"} {
		if !strings.Contains(roster, want) {
			t.Errorf("read-only parent roster missing %q:\n%s", want, roster)
		}
	}
}

func TestDelegateSendDeferredUntilDelegateStarts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	childClient := func() *llm.Client {
		c := llm.NewClient()
		c.Register(&blockingAdapter{name: "openai", blocked: make(chan struct{})})
		registerTestSessionNamer(c)
		return c
	}

	delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
	bgShellArgs := idleShellJSON(`,"mode":"background","intent":"Testing background shell disclosure"`)
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "exec_command", Arguments: bgShellArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d1", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d2", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c2", "done"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d3", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c3", "done"))
		},
	)
	c.Register(adapter)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly:         testConfig{childClientFactory: childClient},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	sess.contextMgr.PreserveRecentTurns = 24
	seedNumberedSessionHistory(t, sess, 48)
	if _, err := sess.ProcessInput(ctx, "run shell then delegate", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := sess.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(sess.delegateModelHistorySnapshot(), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnSummary || turn.Kind == schema.TurnCheckpoint
	}) {
		t.Fatal("fixture did not fold")
	}
	if _, err := sess.ProcessInput(ctx, "launch another delegate", nil); err != nil {
		t.Fatal(err)
	}
	seedNumberedSessionHistory(t, sess, 48)
	if err := sess.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ProcessInput(ctx, "launch a third delegate", nil); err != nil {
		t.Fatal(err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 7 {
		t.Fatalf("requests = %d, want 7", len(reqs))
	}

	// delegate_send stays an empty deferred stub across all captured provider requests.
	initialTools, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatal(err)
	}
	for roundIdx, req := range reqs {
		wireTools, err := json.Marshal(req.Tools)
		if err != nil || !bytes.Equal(wireTools, initialTools) {
			t.Fatalf("req[%d].Tools changed after delivery: %v", roundIdx, err)
		}
		var foundDS *llm.ToolDefinition
		for i := range req.Tools {
			if req.Tools[i].Name == "delegate_send" {
				foundDS = &req.Tools[i]
				break
			}
		}
		if foundDS == nil {
			t.Fatalf("req[%d].Tools missing delegate_send stub", roundIdx)
		}
		assertDeferredStubDef(t, *foundDS, "")
	}

	if got := len(requestNoticeSchemas(reqs[1], "job_watch")); got != 1 {
		t.Errorf("after background shell: job_watch disclosures = %d, want 1", got)
	}
	if got := len(requestNoticeSchemas(reqs[1], "delegate_send")); got != 0 {
		t.Errorf("after background shell: delegate_send disclosures = %d, want 0", got)
	}
	before := requestNoticeSchemas(reqs[2], "delegate_send")
	if len(before) != 1 || !bytes.Contains(before[0], []byte(`"max_wait_ms"`)) {
		t.Fatalf("after first launch: expected one complete delegate_send definition, got %v", before)
	}
	retained := requestNoticeSchemas(reqs[3], "delegate_send")
	if len(retained) != 1 || !bytes.Equal(retained[0], before[0]) {
		t.Fatalf("fold failed to retain the first definition: %v", retained)
	}
	after := requestNoticeSchemas(reqs[4], "delegate_send")
	if len(after) != 1 || !bytes.Equal(after[0], before[0]) {
		t.Errorf("second launch with the first definition still visible: got %d copies, want 1", len(after))
	}
	if got := requestNoticeSchemas(reqs[5], "delegate_send"); len(got) != 1 || !bytes.Equal(got[0], before[0]) {
		t.Fatalf("second fold lost the recorded delegate_send definition: got %d copies, want 1", len(got))
	}
	restored := requestNoticeSchemas(reqs[6], "delegate_send")
	if len(restored) != 1 || !bytes.Equal(restored[0], before[0]) {
		t.Errorf("third launch duplicated the retained definition: got %d copies, want 1", len(restored))
	}
}

func requestNoticeSchemas(req llm.Request, name string) []json.RawMessage {
	var found []json.RawMessage
	for _, m := range req.Messages {
		if m.Role != llm.RoleUser || !strings.Contains(m.Text(), llm.SystemNotificationOpenTag) {
			continue
		}
		found = append(found, schemaItemsInText(m.Text(), name)...)
	}
	return found
}

func schemaItemsInText(text, name string) []json.RawMessage {
	var found []json.RawMessage
	for line := range strings.SplitSeq(text, "\n") {
		var items []json.RawMessage
		if json.Unmarshal([]byte(strings.TrimSuffix(line, llm.SystemNotificationCloseTag)), &items) != nil {
			continue
		}
		for _, item := range items {
			var def liveToolSchema
			if json.Unmarshal(item, &def) == nil && def.Name == name {
				found = append(found, item)
			}
		}
	}
	return found
}

// issue6298Schema is the result_schema quoted in evener issue #6298: a valid
// draft 2020-12 schema whose rows property is an array of objects, including
// required, enum and integer properties inside items.
var issue6298Schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"counts":    map[string]any{"type": "object"},
		"notes":     map[string]any{"type": "string"},
		"rows":      map[string]any{"type": "array", "items": map[string]any{"type": "object", "required": []any{"number", "verdict", "evidence"}, "properties": map[string]any{"canonical": map[string]any{"type": "integer"}, "evidence": map[string]any{"type": "string"}, "number": map[string]any{"type": "integer"}, "verdict": map[string]any{"enum": []any{"FIXED-ON-MAIN", "DUPLICATE", "OBSOLETE", "HELD-TOOL", "DESIGN", "FEATURE-DEFERRED", "ACTIONABLE", "AMBIGUOUS"}, "type": "string"}}}},
		"surprises": map[string]any{"type": "string"},
	},
}

// launchSchemaDelegate drives root through a real delegate tool call whose
// result_schema is schema, and returns the requests the root and its child
// each made at the LLM boundary. expectChild selects the synchronization: a
// valid schema launches a child whose first model request races the root's
// final request, so it is waited for before the snapshot; an invalid schema
// must launch no child, and waiting on one would hang the tripwire.
func launchSchemaDelegate(t *testing.T, schema map[string]any, expectChild bool) (rootRequests, childRequests []llm.Request) {
	t.Helper()
	adapter := newMessagingAdapter("SCHEMA-CHILD")
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponseWithResultSchema("create-schema", "SCHEMA-CHILD: say whether the build passes.", schema)
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("root done") },
	)
	adapter.script("SCHEMA-CHILD", func(llm.Request) llm.Response { return agenttest.FinalResponse("pass") })
	root := newMessagingRoot(t, adapter, nil)
	if _, err := root.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if expectChild {
		adapter.waitForRequests(t, "SCHEMA-CHILD", 1)
	}
	return adapter.waitForRequests(t, "root", 2), adapter.requestsFor("SCHEMA-CHILD")
}

// delegateCallResult returns whether the root's follow-up request carries an
// error tool result for the delegate tool call.
func delegateCallResult(t *testing.T, reqs []llm.Request) (isError bool, found bool) {
	t.Helper()
	for _, req := range reqs[1:] {
		for _, msg := range req.Messages {
			for _, part := range msg.Content {
				if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "create-schema" {
					return part.ToolResult.IsError, true
				}
			}
		}
	}
	return false, false
}

// TestDelegateLaunchRejectsInvalidResultSchema is red-first for issue #6298.
// A delegate launched with a result_schema that is not a valid JSON Schema
// has that schema spliced verbatim into its communicate tool's output
// parameter; every provider that validates tool parameters (lunaroute's
// draft-2020-12 check among them) then rejects the child's first model call
// and the delegate dies before doing any work. The delegate tool call must
// reject the invalid schema instead, so no child session is ever created.
func TestDelegateLaunchRejectsInvalidResultSchema(t *testing.T) {
	t.Parallel()
	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}
	deepSchema := map[string]any{"type": "string"}
	for range llm.MaxUntrustedSchemaDepth + 2 {
		deepSchema = map[string]any{"not": deepSchema}
	}
	for name, schema := range map[string]map[string]any{
		// The exact rejected shape from the lunaroute 400: a properties value
		// that is a bare type string where a schema belongs.
		"property value is a bare type string": {
			"type":       "object",
			"properties": map[string]any{"rows": "array"},
		},
		// Draft-07 tuple items: an array where a single schema belongs.
		"items is a tuple array": {
			"type": "object",
			"properties": map[string]any{
				"rows": map[string]any{"type": "array", "items": []any{map[string]any{"type": "integer"}}},
			},
		},
		// required must be an array of strings, never a bare string.
		"required is a bare string": {
			"type":       "object",
			"required":   "rows",
			"properties": map[string]any{"rows": map[string]any{"type": "array"}},
		},
		// Admission must reject schemas over the untrusted byte limit before creating a child.
		"schema exceeds untrusted byte cap": {
			"type":        "object",
			"description": strings.Repeat("x", llm.MaxUntrustedSchemaBytes),
		},
		// Admission must reject schemas deeper than the untrusted depth cap before creating a child.
		"schema exceeds untrusted depth cap": deepSchema,
		// Admission must reject external file:// refs before creating a child.
		"schema contains external file ref": {
			"type": "object",
			"properties": map[string]any{
				"secret": map[string]any{"$ref": "file://" + secret},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rootRequests, childRequests := launchSchemaDelegate(t, schema, false)
			isError, found := delegateCallResult(t, rootRequests)
			if !found {
				t.Fatal("the root's follow-up request carries no tool result for the delegate call")
			}
			if !isError {
				t.Fatal("delegate launch with an invalid result_schema succeeded; the child would carry the invalid tool schema into its first model call")
			}
			if len(childRequests) != 0 {
				t.Fatalf("a child session ran %d model call(s) with the invalid spliced tool schema", len(childRequests))
			}
		})
	}
}

// TestDelegateResultSchemaSplicePreservesSchemaOnValidTool pins the
// result_schema contract for valid schemas (issue #6298): the schema a caller
// binds is spliced into the child's communicate tool as the output parameter
// verbatim, output is required, and the resulting tool parameters stay valid
// under the draft 2020-12 meta-schema — the check a provider that validates
// tool parameters applies to every tool schema it receives.
func TestDelegateResultSchemaSplicePreservesSchemaOnValidTool(t *testing.T) {
	t.Parallel()
	_, childRequests := launchSchemaDelegate(t, issue6298Schema, true)
	if len(childRequests) == 0 {
		t.Fatal("the schema delegate made no model call")
	}
	var communicate *llm.ToolDefinition
	for i := range childRequests[0].Tools {
		if childRequests[0].Tools[i].Name == "communicate" {
			communicate = &childRequests[0].Tools[i]
		}
	}
	if communicate == nil {
		t.Fatal("the child's first request offers no communicate tool")
	}
	if err := llm.ValidateSchemaDocument(communicate.Parameters); err != nil {
		t.Fatalf("the spliced communicate tool fails a draft 2020-12 meta-schema check (a provider that validates tool parameters would reject the request): %v", err)
	}
	props, _ := communicate.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	want, err := json.Marshal(issue6298Schema)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the spliced output parameter drifted from the caller's result_schema:\n got %s\nwant %s", got, want)
	}
	if req := toStringSlice(communicate.Parameters["required"]); slices.Contains(req, "output") {
		t.Fatalf("communicate parameters required = %v, want output optional", req)
	}
}

// TestDescribeRejectsInvalidResultSchemaBeforeProfileResolution pins that
// describe validates result_schema before reading profile, environment, or
// provenance state from the parent.
func TestDescribeRejectsInvalidResultSchemaBeforeProfileResolution(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	_, _, err := (delegateRuntime{owner: root}).describe(
		tripwireCtx(t),
		delegateArgs{Task: "invalid schema", ResultSchema: map[string]any{"$ref": "file:///etc/passwd"}},
		"invalid schema",
		"",
		nil,
		subagentModelSelection{},
		nil,
	)
	if !errors.Is(err, llm.ErrExternalSchemaRef) {
		t.Fatalf("describe error = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", err)
	}
}

// The delegate tool's optional `name` argument is accepted for every delegate.
// With isolation:"worktree" it names the git branch of the lane, so `git
// branch` and merges read mnemonically; without isolation it is a display-only
// label. Either way the lane directory, sidecar, and every addressing surface
// stay keyed to the delegate id. The decode test is pure over the args map; the
// spawn tests run on the real-git harness because a lane cut on a branch that
// differs from its directory is a `worktree add -b` registry effect, and the
// rollback must really delete it.

func TestDecodeDelegateArgs_Name(t *testing.T) {
	t.Parallel()
	// Absent name stays empty: the lane branch defaults to the delegate id.
	absent, err := decodeDelegateArgs(map[string]any{"prompt": "p"})
	if err != nil {
		t.Fatal(err)
	}
	if absent.Name != "" {
		t.Fatalf("absent name decoded as %q, want empty", absent.Name)
	}

	named, err := decodeDelegateArgs(map[string]any{"prompt": "p", "isolation": "worktree", "name": "parser-rename"})
	if err != nil {
		t.Fatal(err)
	}
	if named.Name != "parser-rename" {
		t.Fatalf("name decoded as %q, want parser-rename", named.Name)
	}

	// A slash is legal in a branch name and must survive decode untouched;
	// consumers resolve it from the sidecar record, never by reconstruction.
	slashed, err := decodeDelegateArgs(map[string]any{"prompt": "p", "isolation": "worktree", "name": "feat/parser"})
	if err != nil {
		t.Fatal(err)
	}
	if slashed.Name != "feat/parser" {
		t.Fatalf("slashed name decoded as %q, want feat/parser", slashed.Name)
	}

	// A name without worktree isolation is accepted as a display-only label.
	labeled, err := decodeDelegateArgs(map[string]any{"prompt": "p", "name": "parser-rename"})
	if err != nil {
		t.Fatalf("name without isolation: %v", err)
	}
	if labeled.Name != "parser-rename" {
		t.Fatalf("label decoded as %q, want parser-rename", labeled.Name)
	}

	// The same alphabet manage_worktree names use, checked before any capacity
	// is reserved — for every name, worktree or not.
	if _, err := decodeDelegateArgs(map[string]any{"prompt": "p", "isolation": "worktree", "name": "bad name!"}); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Fatalf("invalid name: err = %v, want invalid_request", err)
	}
	if _, err := decodeDelegateArgs(map[string]any{"prompt": "p", "name": "bad name!"}); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Fatalf("invalid label: err = %v, want invalid_request", err)
	}

	// The isolation value is normalized at decode, so a padded value flows
	// to every downstream consumer in the same shape as a clean one (create
	// and describe trim it; decode must not be the one place that doesn't).
	padded, err := decodeDelegateArgs(map[string]any{"prompt": "p", "isolation": "worktree ", "name": "parser-rename"})
	if err != nil {
		t.Fatalf("padded isolation with a name: %v", err)
	}
	if padded.Isolation != "worktree" || padded.Name != "parser-rename" {
		t.Fatalf("padded isolation decoded as %q/%q, want worktree/parser-rename", padded.Isolation, padded.Name)
	}
}

// describeForTest runs the select→describe sequence the spawn path uses and
// returns the descriptor describe built for args.
func describeForTest(t *testing.T, r *wtRepo, args delegateArgs) delegatestore.Descriptor {
	t.Helper()
	selection, err := r.s.selectSubagentModel(context.Background(), args.Model, args.AgentType)
	if err != nil {
		t.Fatalf("selectSubagentModel: %v", err)
	}
	descriptor, _, err := (delegateRuntime{owner: r.s}).describe(context.Background(), args, args.Task, args.Isolation, nil, selection, nil)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	return descriptor
}

// describe carries a non-worktree name as a display-only label: the
// descriptor records it as Name, and nothing is cut, so WorktreeBranch stays
// empty.
func TestDescribeDelegate_NameLabelsNonWorktreeDelegate(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	args := delegateArgs{Task: "labeled unit", Name: "research-label", DelegationAllowance: new(0)}
	descriptor := describeForTest(t, r, args)
	if descriptor.Name != "research-label" {
		t.Fatalf("descriptor name = %q, want research-label", descriptor.Name)
	}
	if descriptor.WorktreeBranch != "" {
		t.Fatalf("non-worktree descriptor branch = %q, want empty (a label cuts no branch)", descriptor.WorktreeBranch)
	}
}

// With worktree isolation the name still names the lane's branch while also
// labeling the delegate: both descriptor fields carry it.
func TestDescribeDelegate_WorktreeNameStillNamesBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	args := delegateArgs{Task: "named lane unit", Name: "parser-rename", Isolation: "worktree", DelegationAllowance: new(0)}
	descriptor := describeForTest(t, r, args)
	if descriptor.Name != "parser-rename" || descriptor.WorktreeBranch != "parser-rename" {
		t.Fatalf("descriptor name/branch = %q/%q, want parser-rename on both", descriptor.Name, descriptor.WorktreeBranch)
	}
}

// spawnIsolationLaneForTest drives the fresh-create plumbing up to and including
// prepareIsolation, reusing reserveWorktreeIsolatedDelegateArgs for the
// select→ceiling→describe→ReserveCreate sequence exactly as production runs it.
// The caller owns the returned isolation and must run its cleanup.
func spawnIsolationLaneForTest(t *testing.T, r *wtRepo, args delegateArgs) (*delegateStartReservation, delegateIsolation) {
	t.Helper()
	runtime, reservation, project := reserveWorktreeIsolatedDelegateArgs(t, r.s, args)
	if reservation.descriptor.Isolation != "worktree" || reservation.descriptor.WorktreeBranch != args.Name {
		t.Fatalf("descriptor isolation/branch = %q/%q, want worktree/%q", reservation.descriptor.Isolation, reservation.descriptor.WorktreeBranch, args.Name)
	}
	isolation, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
	if err != nil {
		t.Fatalf("prepareIsolation: %v", err)
	}
	return reservation, isolation
}

// REAL git: the lane is really cut on the named branch (`worktree add -b`),
// really checks it out, and the rollback at the end must really delete that
// branch and never reach for the delegate id.
func TestDelegateIsolation_NamedLaneBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	args := delegateArgs{Task: "named lane unit", DelegationAllowance: new(0), Isolation: "worktree", Name: "parser-rename"}
	reservation, isolation := spawnIsolationLaneForTest(t, r, args)

	lanePath := isolation.worktreePath
	if filepath.Base(lanePath) != reservation.delegateID {
		t.Fatalf("lane directory = %q, want it keyed to the delegate id %q", filepath.Base(lanePath), reservation.delegateID)
	}
	if !branchExistsInRepo(t, r.mainRoot, "parser-rename") {
		t.Fatal("lane was not cut on the named branch parser-rename")
	}
	e := r.porcelainEntry(t, lanePath)
	if e.Branch != "refs/heads/parser-rename" {
		t.Fatalf("lane's checked-out branch = %q, want refs/heads/parser-rename", e.Branch)
	}
	sc, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), reservation.delegateID)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if sc.Name != reservation.delegateID || sc.Branch != "parser-rename" {
		t.Fatalf("sidecar name/branch = %q/%q, want %s/parser-rename", sc.Name, sc.Branch, reservation.delegateID)
	}
	if isolation.laneBranch != "parser-rename" {
		t.Fatalf("isolation laneBranch = %q, want parser-rename", isolation.laneBranch)
	}

	// The rollback the spawn path owes must delete the mnemonic branch.
	isolation.cleanup(r.s, reservation.delegateID)
	if branchExistsInRepo(t, r.mainRoot, "parser-rename") {
		t.Fatal("rollback left the named branch behind")
	}
	if branchExistsInRepo(t, r.mainRoot, reservation.delegateID) {
		t.Fatal("rollback left a branch named after the delegate id")
	}
	if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), reservation.delegateID); !os.IsNotExist(err) {
		t.Fatalf("rollback left the sidecar behind: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatal("rollback left the lane directory behind")
	}
}
