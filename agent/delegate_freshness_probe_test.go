package agent

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
)

// freshnessRequestBound is deliberately SHORT: this test measures that the
// refresh ends when its caller's context does, against an environment that
// never answers, so the bound must expire while the check is still stalled.
const freshnessRequestBound = 100 * time.Millisecond

// stalledGitEnv is an environment whose git invocation never answers until its
// context ends, which is what a stalled workspace mount looks like to the
// freshness check: the call is made and the filesystem or the process never
// returns. It embeds a real local environment so every other call behaves.
type stalledGitEnv struct {
	execenv.ExecutionEnvironment
	// started is closed once git has been asked, so the test can assert the
	// check reached the I/O rather than returning at an earlier comparison.
	started chan struct{}
}

// ExecCommand is the method this environment actually uses: RunGit takes its
// ArgvExecutor fast path only when the environment implements it, and this one
// does not, so git arrives here. Blocking ExecArgv instead would leave the check
// free to answer in milliseconds and the test would pass with the refresh
// unbounded — the vacuous-fixture failure, not the property.
func (e stalledGitEnv) ExecCommand(ctx context.Context, _ string, _ int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	select {
	case <-e.started:
	default:
		close(e.started)
	}
	// Block exactly as a stalled mount does: this never returns until the caller
	// gives up. Nothing in the underlying syscall observes cancellation, so the
	// bound must come from the caller's context.
	<-ctx.Done()
	return execenv.ExecResult{}, ctx.Err()
}

// delegationDisabledProbeTripwire is far shorter than the request budget on
// purpose: the assertion is that no probe runs at all, so a session that runs
// one lands here instead of waiting out exclusionFreshnessRequestBudget.
const delegationDisabledProbeTripwire = 250 * time.Millisecond

// delegatingProbeTripwire bounds the opposite direction: how long a session that
// CAN delegate may take to resolve the roster decision. The probe it waits on is
// a filesystem read of two config layers plus one git fork in a fixture with
// neither, so a passing run finishes in milliseconds; this only fires on a
// genuine hang.
const delegatingProbeTripwire = 10 * time.Second

// probeIsolationTripwire bounds how long an unrelated probe may take while
// another one is stuck. The call under test short-circuits without I/O (no
// classified names), so a passing run finishes in microseconds; this only fires
// on a genuine queue.
const probeIsolationTripwire = 10 * time.Second

// staleProbeHoldTripwire bounds the wait for the held probe to reach its check.
// The hold itself is deliberate; this only fires when the fixture never ran it.
const staleProbeHoldTripwire = 10 * time.Second

// TestDelegationDisabledSessionSkipsTheFreshnessProbe pins that a session which
// can never offer a delegate does not pay for the delegate-reachability decision.
//
// With no delegation there is no ceiling, no roster and no delegate schema: the
// decision cannot change a byte the session sends. The probe still reads and
// hashes up to two config layers and forks git for the root, and a project or
// global config that stalls would charge that session the full twelve-second
// budget on every round for an answer nothing reads.
func TestDelegationDisabledSessionSkipsTheFreshnessProbe(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	local := execenv.NewLocalExecutionEnvironment(realTempDirForTest(t))
	stalled := newStalledGitEnv(local)

	s := &Session{env: stalled}
	// Nothing to delegate to: no allowance, so hasConfiguredDelegateCapability
	// is false and no surface this session exposes can carry the decision.
	s.delegationAllowance = 0
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})

	returned := make(chan struct{})
	go func() {
		s.refreshCachesForExclusionChangeContext(context.Background())
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(delegationDisabledProbeTripwire):
		t.Fatal("a session with delegation disabled probed delegate reachability, whose answer cannot affect any surface it exposes")
	}
	select {
	case <-stalled.started:
		t.Error("a session with delegation disabled reached the git probe")
	default:
	}
}

// TestDelegatingSessionStillProbes is the other direction: the skip is a gate on
// the delegation capability, not a refusal to ever probe. A session that CAN
// delegate must still resolve the decision, so the exclusion still applies.
func TestDelegatingSessionStillProbes(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	env := newFreshnessWorkspace(t, "")
	s := newSession(t, withEnv(env), withConfig(SessionConfig{MaxSubagentDepth: 2}))
	if !s.hasConfiguredDelegateCapability() {
		t.Fatal("fixture is wrong: the session cannot delegate, so the delegation gate would return before the probe")
	}
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	// Evidence captured from a DIFFERENT workspace, so a probe that runs answers
	// "not current" — the observable half of having probed at all.
	evidence := evidenceForOtherWorkspace(t)
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	// The decision starts applied, so the probe's "not current" answer must CLEAR
	// it: a session that skipped the probe would leave the stale denial standing.
	s.setRosterExclusion(true)

	done := make(chan struct{})
	go func() {
		s.refreshCachesForExclusionChangeContext(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(delegatingProbeTripwire):
		t.Fatal("a delegating session never resolved its reachability decision, so the exclusion would never lift")
	}
	if s.rosterExclusion() {
		t.Error("a delegating session kept a decision its own probe contradicts, so it did not probe the installed workspace")
	}
}

// TestPluginMCPSourceSkipsTheFreshnessProbe pins the third gate: a session whose
// plugin sources the evidence cannot verify does not probe at all.
//
// A child reloads every plugin directory from disk, so a plugin-supplied server
// can make a name this session believes is CLI-only reachable, and no fingerprint
// of the global and project layers can rule that out. With such a source present
// the CLI half of the exclusion is never applied, so the probe's answer cannot
// change a ceiling this session builds — and the check still reads and hashes two
// config layers and forks git for the root on every model round. The Manager-only
// half is not part of that answer and must keep applying.
func TestPluginMCPSourceSkipsTheFreshnessProbe(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	const cliTool = "svc__echo"
	local := newFreshnessWorkspace(t, "")
	s := newSession(t, withEnv(local), withConfig(SessionConfig{
		MaxSubagentDepth: 2,
		// An empty but CONFIGURED directory: the child scans it again, so a
		// server it gains during the session is one this session never saw.
		PluginDirs: []string{t.TempDir()},
	}))
	if !s.hasConfiguredDelegateCapability() {
		t.Fatal("fixture is wrong: the session cannot delegate, so the delegation gate would return before the probe")
	}
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})
	s.setManagerOnlyTools(map[string]bool{"session_control": true})
	// Evidence of this workspace, so a probe gets past the layer comparisons and
	// asks git for the root, which the stalled environment below records.
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidenceFor(t, local))
	s.setRosterExclusion(true)

	// The ceiling is asserted BEFORE the refresh, because the refresh rebuilds the
	// tool-defs cache and that recomposes the hub registry, which re-derives
	// managerOnlyTools from the session's own configuration. Reading the ceiling
	// afterwards would test the recomposition, not this gate.
	//
	// What the gate must not have cost: the CLI-only name stays eligible for a
	// child, because the plugin source makes its reachability unknown.
	got := s.removeChildUnreachableTools([]string{cliTool, "session_control"}, "", true)
	if !slices.Contains(got, cliTool) {
		t.Errorf("the unverifiable plugin source did not keep the CLI-only name eligible: %v", got)
	}
	// And the Manager-only half still applies: no spawn path composes the hub,
	// whatever the plugins declare, and that answer never came from the probe.
	if slices.Contains(got, "session_control") {
		t.Errorf("the Manager-only name survived a plugin source: %v", got)
	}

	stalled := newStalledGitEnv(local)
	s.mu.Lock()
	s.env = stalled
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan struct{})
	go func() {
		s.refreshCachesForExclusionChangeContext(ctx)
		close(returned)
	}()
	select {
	case <-returned:
	case <-stalled.started:
		cancel()
		<-returned
		t.Fatal("a session with an unverifiable plugin source probed for an answer its ceiling never reads")
	}
}

// TestRequestFreshnessRefreshIsBoundedByTheTurnContext pins that request
// preparation cannot be wedged by a workspace that stops answering.
//
// The refresh probes the CLI-MCP layers before every model request. That probe
// reads files and forks git, and nothing in it observes cancellation, so an
// unbounded refresh hangs request preparation with no way for Stop to interrupt
// it. The refresh therefore runs under the turn's context, and treats the
// expired wait as UNKNOWN.
//
// The assertion is that the call RETURNS once its bound passes, and that it
// leaves the names eligible rather than recording a negative it never observed.
// A fixture that never reached the git call would pass with the refresh
// unbounded, so the test also asserts the call was actually made.
func TestRequestFreshnessRefreshIsBoundedByTheTurnContext(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	local := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`)
	// REAL evidence, captured from this environment: a hand-built value leaves the
	// global layer's recorded path empty while hermeticInfraEnv resolves a nonempty
	// one, so the check returns at the GLOBAL comparison and never reaches the git
	// call this test exists to bound. That is the false green the assertion below
	// on env.started rules out.
	evidence := evidenceFor(t, local)
	// The wrapper, not the local environment: a *LocalExecutionEnvironment makes
	// the root resolution answer structurally and never fork git.
	env := newStalledGitEnv(local)

	// A REAL session, because the refresh rebuilds both caches after a flip and
	// that needs the profile and registry a session is built with. It is
	// constructed against the healthy environment and the stalled one is installed
	// afterwards, so session init does not pay a stall of its own.
	s := newSession(t, withEnv(local))
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	// The startup answer was the exclusion, which is the ordinary case this bound
	// protects: a session that has something to lose.
	s.setRosterExclusion(true)

	// A short bound, so the test measures the BOUND rather than the suite's
	// patience. Production uses exclusionFreshnessRequestBudget; what is under
	// test is that the bound exists and comes from the caller's context.
	ctx, cancel := context.WithTimeout(context.Background(), freshnessRequestBound)
	defer cancel()

	returned := make(chan struct{})
	go func() {
		s.refreshCachesForExclusionChangeContext(ctx)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("request freshness refresh outlived its context against a stalled environment: preparation can be wedged with no interruption")
	}
	select {
	case <-env.started:
	default:
		t.Fatal("the refresh never reached the git call, so this fixture did not exercise the stall it claims to")
	}

	// A probe that never finished established nothing, so the answer is UNKNOWN
	// and the names stay eligible. Recording "not fresh" as a decision here would
	// let a stalled workspace permanently exclude a tool the child can register.
	if s.rosterExclusion() {
		t.Error("a probe that could not finish cleared the roster decision; unknown reachability must leave the names eligible")
	}
}

// TestSpawnProbeIsBoundedByTheCallersContext pins the same bound on the SPAWN
// path, which derives it from the delegate call's own context.
//
// A delegate tool call runs on the turn's context. A spawn probe that ignored it
// would sit on a check stalled against a dead mount until the filesystem
// answered — past Stop cancelling the turn. The ceiling still gets built, with
// reachability unknown, and the spawn proceeds.
func TestSpawnProbeIsBoundedByTheCallersContext(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	local := newFreshnessWorkspace(t, "")
	evidence := evidenceFor(t, local)
	env := newStalledGitEnv(local)

	s := &Session{env: env}
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)

	// The waiter's own bound is short. A probe through Background() ignores it and
	// blocks here instead.
	ctx, cancel := context.WithTimeout(context.Background(), freshnessRequestBound)
	defer cancel()

	returned := make(chan struct{})
	go func() {
		s.probeExclusionForSpawn(ctx, "")
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("a spawn probe outlived its caller's context: a delegate call can be held past Stop by a probe it started")
	}
}

// TestWorktreeSpawnDoesNotProbeAtAll pins that a fresh lane does not pay for an
// answer its ceiling ignores.
//
// A worktree ceiling never applies the CLI-MCP half (removeChildUnreachableTools),
// so probing for it made every spawn wait on a check whose result it would
// discard. Against a config that had been readable and then stalled, that wait
// ends only when the mount answers or the user presses Stop.
func TestWorktreeSpawnDoesNotProbeAtAll(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	local := execenv.NewLocalExecutionEnvironment(realTempDirForTest(t))
	stalled := newStalledGitEnv(local)

	s := &Session{env: stalled}
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})

	returned := make(chan bool, 1)
	go func() {
		returned <- s.probeExclusionForSpawn(context.Background(), "worktree")
	}()
	select {
	case got := <-returned:
		if got {
			t.Error("a worktree spawn reported an exclusion; its lane may declare any server")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a worktree spawn probed reachability, whose answer its ceiling ignores")
	}
	select {
	case <-stalled.started:
		t.Error("a worktree spawn reached the git call: it probed for an answer it discards")
	default:
	}
}

// TestProbeDoesNotQueueBehindAnotherWorkspacesStall pins that a probe is ONE
// caller's question, so a stall in one workspace cannot charge another.
//
// The old design coalesced probes through a slot keyed on an environment
// revision. Two rounds of fixes went into deciding who could occupy or replace
// that slot, and the last defect was exactly this: a probe stalled on the
// workspace the session LEFT charged every request in the workspace it moved TO,
// because the sampler joined whatever occupied the slot and only discarded the
// answer afterwards.
//
// There is no slot now. Each call runs its own probe, so a stuck read for one
// workspace holds nothing but its own goroutine, and a caller asking a different
// question gets its own answer.
func TestProbeDoesNotQueueBehindAnotherWorkspacesStall(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	local := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`)
	evidence := evidenceFor(t, local)
	stalled := newStalledGitEnv(local)

	// A probe against the stalled workspace is in flight and never finishes. Its
	// goroutine is deliberately left running: it holds no session state, only a
	// buffered channel nobody reads.
	go func() {
		(&Session{}).boundedEvidenceCurrent(context.Background(), cliMCPClassificationEvidence{layers: evidence}, stalled)
	}()
	select {
	case <-stalled.started:
	case <-time.After(probeIsolationTripwire):
		t.Fatal("the stalled probe never reached its git call, so this fixture did not exercise a stall")
	}

	// A different question must be answered on its own rather than waiting for the
	// stuck probe. No classified names is the cheapest such question: it
	// short-circuits with no I/O at all.
	other := &Session{}
	answered := make(chan bool, 1)
	go func() {
		answered <- other.probeCLIEvidenceFresh(context.Background(), nil)
	}()
	select {
	case got := <-answered:
		if got {
			t.Error("a session with no classified names answered \"exclude\"")
		}
	case <-time.After(probeIsolationTripwire):
		t.Fatal("a probe for one workspace waited on a probe stuck in another")
	}
}

// TestStaleProbeCannotEraseANewerWorkspaceDecision is the regression test for
// the whole spiraling finding.
//
// Three rounds of fixes grew out of ONE shape — a probe PUBLISHING its answer
// into session state — and each round patched a different way that publication
// could go wrong: a timed-out caller erased a newer verdict, a completed obsolete
// caller erased it too, and a caller holding an old revision could replace the
// new revision's probe slot.
//
// The design under test removes the publication. A probe returns its answer to
// its caller, and only request preparation — under s.mu, after confirming the
// workspace it probed is still installed — writes the one roster decision. So
// this test runs the obsolete caller to completion against the workspace the
// session has left, and then drives a real model request for the installed
// workspace. The decision the installed workspace established must survive both.
func TestStaleProbeCannotEraseANewerWorkspaceDecision(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	envA := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`)
	envB := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/b"}}}`)

	// Evidence for each workspace's own layers.
	evidenceA := evidenceFor(t, envA)
	evidenceB := evidenceFor(t, envB)
	// A's evidence must NOT verify against B, or the obsolete probe's answer
	// would be indistinguishable from a current one and the test would prove
	// nothing.
	if evidenceA.EvidenceCurrent(envB) {
		t.Fatal("fixture is wrong: A's evidence verifies against B, so the two workspaces cannot be told apart")
	}

	const cliTool = "svc__echo"
	s := newSession(t, withEnv(envB))
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidenceB)
	s.setRosterExclusion(true)
	// Hold B's first probe after its check has answered, before its caller
	// collects the answer. The claim covers the check, not the delivery: a
	// completed check must release it before publishing, because the request
	// path below can ask the workspace again in this window. It must ask the
	// workspace again rather than read the probe's bookkeeping as "unknown" and
	// clear the standing decision.
	checked := make(chan struct{})
	release := make(chan struct{})
	var held atomic.Bool
	s.cfg.testOnly.evidenceProbeChecked = func() {
		if held.CompareAndSwap(false, true) {
			close(checked)
			<-release
		}
	}
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProbe)

	// B's own answer really is "exclude", so the request path below has a
	// standing decision to preserve rather than one it would clear anyway.
	firstAnswer := make(chan bool, 1)
	go func() { firstAnswer <- s.probeCLIEvidenceFresh(context.Background(), envB) }()
	select {
	case <-checked:
	case <-time.After(staleProbeHoldTripwire):
		t.Fatal("the first probe never finished its check, so this fixture did not exercise the held window")
	}

	// The obsolete caller finishes its own question about A.
	if !s.boundedEvidenceCurrent(context.Background(), cliMCPClassificationEvidence{layers: evidenceA}, envA) {
		t.Fatal("fixture is wrong: A's evidence did not verify against A, so the obsolete caller had no answer at all")
	}
	// It wrote nothing. There is no shared verdict for it to erase.
	if !s.rosterExclusion() {
		t.Fatal("an obsolete probe erased the installed workspace's roster decision, so the next request would advertise tools that workspace's children cannot register")
	}

	// And the real request path, which probes the INSTALLED workspace, keeps it:
	// B's evidence verifies, so the standing decision is confirmed, not cleared.
	s.refreshCachesForExclusionChangeContext(context.Background())
	if !s.rosterExclusion() {
		t.Error("the request path cleared the installed workspace's decision after an obsolete probe ran")
	}
	if got := s.removeChildUnreachableTools([]string{cliTool, "read_file"}, "", s.rosterExclusion()); slices.Contains(got, cliTool) {
		t.Errorf("the roster re-admitted %q after an obsolete probe ran: %v", cliTool, got)
	}
	releaseProbe()
	if !<-firstAnswer {
		t.Fatal("fixture is wrong: B's evidence does not verify against B, so there is no current answer to preserve")
	}
}

// TestTimedOutProbeLeavesTheRosterDecisionStanding is the timing half: a probe
// whose caller gives up must not clear a decision that is already in force.
//
// The old design forgot the verdict on a timeout, which left the roster
// permissive — a safe direction in isolation, but the same write raced a newer
// publication and erased it. Both are impossible here because the only writer of
// the decision is the request path, and it writes only from a probe that ANSWERED
// for the installed workspace.
func TestTimedOutProbeLeavesTheRosterDecisionStanding(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	local := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`)
	evidence := evidenceFor(t, local)
	env := newStalledGitEnv(local)

	s := &Session{env: env}
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	s.setRosterExclusion(true)

	// A bound far below the stall, so the probe returns while the read is stuck.
	ctx, cancel := context.WithTimeout(context.Background(), freshnessRequestBound)
	defer cancel()
	if s.probeCLIEvidenceFresh(ctx, s.currentEnv()) {
		t.Fatal("a probe that could not finish answered true; an unobserved layer is unknown, never current")
	}
	select {
	case <-env.started:
	default:
		t.Fatal("the probe never reached the git call, so this fixture did not exercise the stall it claims to")
	}

	if !s.rosterExclusion() {
		t.Error("a timed-out probe cleared the standing roster decision")
	}
}

// TestProbeReturnsTheAnswerToItsCaller pins that the probe is a QUESTION with an
// ANSWER, not a state transition.
//
// This is the property that makes the whole design work, and it is worth its own
// test because every previous round lost it: the probe returned nothing and
// published instead, so its only observable effect was on shared state — which is
// exactly what made the ordering cases possible.
func TestProbeReturnsTheAnswerToItsCaller(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	env := newFreshnessWorkspace(t, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`)
	layer := filepath.Join(env.RootDir, ".evener", "mcp.json")
	evidence := evidenceFor(t, env)

	s := &Session{env: env}
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)

	if !s.probeCLIEvidenceFresh(context.Background(), env) {
		t.Fatal("the probe did not report current evidence for the workspace the evidence describes")
	}
	// The answer did not become state: the roster decision is still the safe
	// default, so a later caller is free to reach its own answer.
	if s.rosterExclusion() {
		t.Error("the probe wrote the roster decision; only the request path may, under s.mu, after confirming the workspace is still installed")
	}

	// The other direction: evidence for a layer that has since changed answers
	// false, and again writes nothing.
	writeInfraFile(t, layer, `{"mcpServers":{"svc":{"command":"/bin/changed"}}}`, 0o644)
	if s.probeCLIEvidenceFresh(context.Background(), env) {
		t.Error("the probe reported current evidence for a layer that changed")
	}
	if s.rosterExclusion() {
		t.Error("the probe wrote the roster decision")
	}
}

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
			sess: &Session{pluginMCPConfigs: []mcpconfig.ServerConfig{{Name: "plugin_svc"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := newFreshnessWorkspace(t, "")
			env := newStalledGitEnv(local)
			tc.sess.setCLIMCPToolNames(tc.names)
			tc.sess.setCLIMCPServers(map[string]bool{"svc": true}, evidenceFor(t, local))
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
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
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
