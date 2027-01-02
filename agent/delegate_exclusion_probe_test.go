package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestWorkspaceChangeResetKeepsTheClassificationWithoutTheSessionLock is H1: the
// reset a worktree switch performs must not need s.mu, because swapEnvAndRefresh
// already holds it and s.mu is not reentrant.
//
// The old shape captured evidence by resolving the environment through
// currentEnv, which locks s.mu. A test can only show that by hanging, so the body
// runs in a goroutine behind a watchdog: holding s.mu here is the faithful
// reproduction of what the swap does, not a simulation of it.
func TestWorkspaceChangeResetKeepsTheClassificationWithoutTheSessionLock(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.setManagerOnlyTools(map[string]bool{"session_control": true})
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, mcpconfig.ConfigEvidence{
		Project: mcpconfig.LayerEvidence{Path: "/repo/.evener/mcp.json", Digest: "abc"},
	})
	s.setRosterExclusion(true)

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.resetRosterExclusionForWorkspaceChange()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("resetRosterExclusionForWorkspaceChange did not return while s.mu was held: it takes the session lock, or reads the environment, which does")
	}

	// The reset must drop the DECISION and keep the classification and the
	// Manager half. Keeping the classification is what lets the exclusion recover
	// when the session returns to the workspace its evidence describes; dropping
	// it meant an environment swap silenced the exclusion for the rest of the
	// session.
	s.delegateExclusionsMu.RLock()
	cli := s.cliMCPToolNames
	evidence := s.cliMCPEvidence
	s.delegateExclusionsMu.RUnlock()
	if len(cli) == 0 {
		t.Error("the reset erased the CLI tool names, which a workspace change does not alter")
	}
	if evidence.layers.Project.Path == "" || evidence.layers.Project.Digest == "" {
		t.Errorf("the reset erased the evidence its classification was derived from: %+v", evidence)
	}
	if s.rosterExclusion() {
		t.Error("the reset kept the decision, which was an answer about the workspace being left")
	}
	got := s.removeChildUnreachableTools(
		[]string{"session_control", "svc__echo", "read_file"}, "", s.rosterExclusion())
	if slices.Contains(got, "session_control") {
		t.Errorf("the reset re-admitted the Manager-only tool: %v", got)
	}
	if !slices.Contains(got, "svc__echo") {
		t.Errorf("after the reset the exclusion must stay inactive, so %q must be eligible: %v", "svc__echo", got)
	}
}

// TestProjectEvidenceComesFromTheParsedBytes makes the classification and its
// evidence one fact: the digest comes from the same read that supplied the parsed
// layer, so an edit between the two cannot leave a stale classification verifying
// against fresh bytes.
func TestProjectEvidenceComesFromTheParsedBytes(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	layer := filepath.Join(root, ".evener", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(layer), 0o755); err != nil {
		t.Fatal(err)
	}
	first := `{"mcpServers":{"team_tools":{"command":"one"}}}`
	if err := os.WriteFile(layer, []byte(first), 0o644); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)

	configs, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 || configs[0].Command != "one" {
		t.Fatalf("discovery did not return the project layer: %+v", configs)
	}
	if evidence.Project.Path != layer {
		t.Errorf("evidence path = %q, want %q", evidence.Project.Path, layer)
	}
	if want := mcpconfig.ConfigDigest([]byte(first)); evidence.Project.Digest != want {
		t.Errorf("evidence digest = %q, want the digest of the bytes discovery parsed (%q)", evidence.Project.Digest, want)
	}

	if !evidence.EvidenceCurrent(env) {
		t.Fatal("the evidence did not verify against the file it was read from")
	}
	if err := os.WriteFile(layer, []byte(`{"mcpServers":{"team_tools":{"command":"two"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if evidence.EvidenceCurrent(env) {
		t.Error("an edited project layer still verified the old evidence")
	}
}

// TestCLIClassificationEvidenceRequiresTheCurrentProjectPath is the medium about
// a session that started outside Git and later had a repository initialized
// around it: the recorded "no project layer" must not verify forever.
//
// Every case starts from the evidence DISCOVERY captured and asserts that the
// unmodified copy verifies, so a negative below can only come from the project
// field it changed. Evidence with an empty global half is rejected by the global
// check before the project path is ever compared, which would let both negatives
// pass without testing this at all.
func TestCLIClassificationEvidenceRequiresTheCurrentProjectPath(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	layer := filepath.Join(root, ".evener", "mcp.json")
	writeInfraFile(t, layer, `{"mcpServers":{"late_fallback":{"command":"x"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)

	configs, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("discovery did not return the project layer: %+v", configs)
	}
	if evidence.Project.Path != layer {
		t.Fatalf("discovery recorded project path %q, want %q", evidence.Project.Path, layer)
	}

	// The baseline: the evidence exactly as discovery captured it verifies. Both
	// negatives below change ONLY the project field of this same value, so the
	// global layer is known to have passed in each of them.
	if !evidence.EvidenceCurrent(env) {
		t.Fatal("evidence captured by discovery did not verify against the workspace it was read from, so the negative cases below could pass for an unrelated reason")
	}

	// A recorded "no project layer" — what a session launched outside Git holds —
	// must not verify once the workspace resolves to a real one.
	absentProject := evidence
	absentProject.Project = mcpconfig.LayerEvidence{}
	if absentProject.EvidenceCurrent(env) {
		t.Error("an empty recorded path verified while the workspace resolves to a real project layer")
	}

	// Evidence recorded for a different project path describes a different
	// workspace, so it must not verify against this one.
	movedProject := evidence
	movedProject.Project.Path = filepath.Join(t.TempDir(), ".evener", "mcp.json")
	if movedProject.EvidenceCurrent(env) {
		t.Error("evidence from a different project path verified against this workspace")
	}
}

// TestExclusionDecisionFlipRebuildsBothRosterSurfaces is the medium that a
// changed roster decision must reach BOTH cached surfaces, and it replaces the
// old assertion on a decision version counter.
//
// The counter existed to tell each cache whether it was current. It brought two
// caches and one invalidation rule into a testable coupling, and every later
// round found another way for the two to drift apart — a narrow rebuild stamping
// the shared version, a worktree spawn stamping it, a refresh that compared
// instead of recomputing. The design under test has one decision and one rebuild
// site, so the property is stated directly on the two surfaces a model reads:
// after the decision flips, the prompt roster and the delegate schema carry the
// same answer.
func TestExclusionDecisionFlipRebuildsBothRosterSurfaces(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	projectPath := filepath.Join(root, ".evener", "mcp.json")
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)

	const cliTool = "svc__echo"
	s := newSession(t, withEnv(env))
	s.pluginAgents = map[string]plugin.Agent{
		"worker": {Name: "worker", Description: "does the work"},
	}
	if err := s.reg.Register(syntheticTool(cliTool)); err != nil {
		t.Fatalf("register %s: %v", cliTool, err)
	}
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})

	// Settle both caches on the startup answer.
	s.refreshCachesForExclusionChangeContext(context.Background())
	if !s.rosterExclusion() {
		t.Fatal("fixture is wrong: the untouched evidence did not apply the exclusion, so the flip below proves nothing")
	}
	before := prepareRequestSnapshot(t, s)
	if strings.Contains(before.systemPrompt, cliTool) {
		t.Fatalf("the settled prompt roster already advertises %s", cliTool)
	}
	if strings.Contains(before.delegateRoster, cliTool) {
		t.Fatalf("the settled delegate schema already advertises %s", cliTool)
	}
	// The launch prompt's roster carries no per-role tool list: a launch-time
	// list frozen into Turn 0 would state capabilities a config edit cannot
	// correct, which is the defect this test's surfaces exist to rule out.
	if strings.Contains(before.systemPrompt, "Default tools") {
		t.Error("the request's launch system prompt carries a frozen per-role tool list, so it can contradict the current schema after a config edit")
	}
	if !s.systemPromptFrozen {
		t.Fatal("fixture is wrong: the session's launch prompt is not frozen, so this test cannot show the immutable-prompt rule")
	}
	// The settle above no longer arms anything: a roster flip cannot change a
	// byte of the frozen prompt. Clear the flag anyway so the assertion below is
	// about the flip and cannot inherit state an earlier step left set.
	s.envContextPending.Store(false)

	// The project layer changes so the classification no longer describes it: the
	// probe answers "not current", the decision must flip, and BOTH surfaces must
	// follow in one step.
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/b"}}}`, 0o644)
	s.refreshCachesForExclusionChangeContext(context.Background())
	if s.rosterExclusion() {
		t.Fatal("the request path kept the exclusion after the layer it was derived from changed")
	}
	after := prepareRequestSnapshot(t, s)
	if !strings.Contains(after.delegateRoster, cliTool) {
		t.Error("the delegate schema still omits the newly reachable tool: the decision flipped and the tool definitions were not rebuilt from it")
	}
	// The launch system prompt is Turn 0 and immutable (#6959), so the roster
	// change must NOT rewrite it. The schema assertion above keeps "the prompt was
	// not rebuilt" from being indistinguishable from "the change was dropped".
	if after.systemPrompt != before.systemPrompt {
		t.Error("the frozen launch system prompt changed when the roster decision flipped")
	}
	// Correcting the roster needs no environment diff: the schema above carries
	// the current list, and <environment_context> tracks the parent's callable
	// tools, not a role's ceiling. An armed flag here would promise the model a
	// statement it never receives.
	if s.envContextPending.Load() {
		t.Error("the roster flip armed an environment-context diff, but a role's ceiling is not part of the runtime tool inventory, so that diff would render nothing")
	}
}

// TestNarrowRebuildCannotLeaveTheRostersDisagreeing is the medium about two
// caches and one stamp, restated on the design that removed the stamp.
//
// The prompt roster and the tool definitions are separate caches, and one rebuild
// path — SetVisionModel — touches only the definitions. With a shared decision
// VERSION, that narrow rebuild could mark the prompt current too, and the next
// request then skipped its refresh and kept serving a roster built from the old
// answer.
//
// There is no stamp now. The decision itself is the only shared fact, and the one
// place that changes it rebuilds both caches. So the fixture flips the decision
// and runs the narrow rebuild BEFORE the next request: both surfaces must still
// agree afterwards, whichever order they were rebuilt in.
func TestNarrowRebuildCannotLeaveTheRostersDisagreeing(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	projectPath := filepath.Join(root, ".evener", "mcp.json")
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)

	const cliTool = "svc__echo"
	s := newSession(t, withEnv(env))
	s.pluginAgents = map[string]plugin.Agent{
		"worker": {Name: "worker", Description: "does the work"},
	}
	if err := s.reg.Register(syntheticTool(cliTool)); err != nil {
		t.Fatalf("register %s: %v", cliTool, err)
	}
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})
	s.refreshCachesForExclusionChangeContext(context.Background())
	if !s.rosterExclusion() {
		t.Fatal("fixture is wrong: the exclusion was not applied, so the flip below proves nothing")
	}

	before := prepareRequestSnapshot(t, s)
	if !s.systemPromptFrozen {
		t.Fatal("fixture is wrong: the session's launch prompt is not frozen, so this test cannot show the immutable-prompt rule")
	}

	// The layer changes, then the user changes the vision model — a rebuild that
	// touches the tool definitions only — all BEFORE the next request.
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/b"}}}`, 0o644)
	if err := s.SetVisionModel("off"); err != nil {
		t.Fatalf("SetVisionModel: %v", err)
	}

	// The next request must carry the new answer on the surface a rebuild may
	// change: the delegate schema. The launch system prompt is Turn 0 and
	// immutable (#6959), and it no longer carries a per-role tool list at all,
	// so there is nothing in it to correct.
	next := prepareRequestSnapshot(t, s)
	if !strings.Contains(next.delegateRoster, cliTool) {
		t.Error("the delegate schema still omits the tool the layer now makes reachable")
	}
	if next.systemPrompt != before.systemPrompt {
		t.Error("the frozen launch system prompt changed when the roster decision flipped")
	}
	if s.envContextPending.Load() {
		t.Error("the roster flip armed an environment-context diff, but a role's ceiling is not part of the runtime tool inventory, so that diff would render nothing")
	}
}

// TestAbsentProjectLayerStillVerifiesItsEvidence is M1: absent is not
// unreadable. In a git checkout with no project MCP file, discovery records the
// RESOLVED path with an empty digest. A freshness check that instead recorded
// nothing would find a nonempty current path, reject the evidence, and leave a
// CLI-only server's tools in the roster and the frozen descriptor for every
// workspace that has no project layer — which is most of them.
func TestAbsentProjectLayerStillVerifiesItsEvidence(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	env := execenv.NewLocalExecutionEnvironment(root)

	configs, reach, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 0 || len(reach.CLIServers) != 0 || len(reach.OtherLayerNamespaces) != 0 {
		t.Fatalf("fixture expected no config layers: configs=%v reach=%+v", configs, reach)
	}
	wantPath := filepath.Join(root, ".evener", "mcp.json")
	if evidence.Project.Path != wantPath {
		t.Fatalf("an absent project layer recorded path %q, want the resolved %q", evidence.Project.Path, wantPath)
	}
	if evidence.Project.Digest != "" {
		t.Errorf("an absent project layer recorded a digest %q, want empty", evidence.Project.Digest)
	}
	if !evidence.EvidenceCurrent(env) {
		t.Error("the evidence for an absent project layer did not verify while the layer is still absent")
	}

	// The other half: the file APPEARING is what invalidates it.
	writeInfraFile(t, wantPath, `{"mcpServers":{"late":{"command":"x"}}}`, 0o644)
	if evidence.EvidenceCurrent(env) {
		t.Error("a project layer that appeared still verified the evidence recorded for its absence")
	}
}

// TestGlobalLayerParticipatesInTheEvidence is M6: a matching server added to the
// user-global MCP config after startup is a new layer a child reads, so a
// classification that verified only the project layer would exclude a tool the
// child registers through it.
func TestGlobalLayerParticipatesInTheEvidence(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	globalDir := realTempDirForTest(t)
	t.Setenv("XDG_CONFIG_HOME", globalDir)
	globalPath := filepath.Join(globalDir, "evener", "mcp.json")

	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	env := execenv.NewLocalExecutionEnvironment(root)

	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Global.Path != globalPath {
		t.Fatalf("absent global layer recorded path %q, want %q", evidence.Global.Path, globalPath)
	}
	if !evidence.EvidenceCurrent(env) {
		t.Fatal("the evidence did not verify with both layers unchanged")
	}

	writeInfraFile(t, globalPath, `{"mcpServers":{"team_tools":{"command":"x"}}}`, 0o644)
	if evidence.EvidenceCurrent(env) {
		t.Error("a server added to the global layer still verified the startup evidence, so the ceiling would keep a name that layer makes reachable")
	}
}

// TestFreshEvidenceSeesARepositoryInitializedAroundTheSession is M5: a session
// launched outside git caches an empty git root in its own environment. Once a
// repository is initialized around it with a project MCP fallback, a sandboxed
// child gets a fresh environment and discovers that layer — so the parent's
// startup classification no longer describes what the child reads.
//
// The property is that the check ANSWERS RELATIVELY TO NOW, not that the
// evidence still verifies. The startup evidence for this workspace recorded no
// project layer, because there was none; the layer appearing is exactly what must
// stop that evidence from being trusted, so the names stay eligible and the child
// is allowed to try. Verifying through the memoized root would keep answering
// "still no project layer" for the rest of the session and the ceiling would keep
// excluding a tool the child registers.
func TestFreshEvidenceSeesARepositoryInitializedAroundTheSession(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	env := execenv.NewLocalExecutionEnvironment(root)

	// Populate the memo while this is not yet a repository, exactly as a session
	// launched outside git does.
	if got := execenv.GitRootOrEmpty(env, root); got != "" {
		t.Fatalf("outside git the memoized root should be empty, got %q", got)
	}
	_, _, startupEvidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	if startupEvidence.Project.Path != "" {
		t.Fatalf("a launch outside git recorded a project layer: %+v", startupEvidence.Project)
	}
	if !startupEvidence.EvidenceCurrent(env) {
		t.Fatal("the startup evidence did not verify while nothing had changed")
	}

	// The repository appears around the running session, with a fallback server.
	runInfraGit(t, root, "init", "-q")
	writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"),
		`{"mcpServers":{"late_fallback":{"command":"x"}}}`, 0o644)

	if got := mcpconfig.ProjectConfigPath(env); got == "" {
		t.Fatal("the project layer resolution still reported no config after a repository was initialized around the session")
	}
	// The memo is what a child sharing this environment would read, and it still
	// answers "no repository". That stale answer is the reason the project path
	// must be resolved WITHOUT it: with it, the child discovers no project layer
	// while the parent's freshness check makes the tool eligible.
	if execenv.GitRootOrEmpty(env, root) != "" {
		t.Fatal("the memoized root already sees the new repository; this test could not show a stale lookup")
	}
	if startupEvidence.EvidenceCurrent(env) {
		t.Error("the startup evidence still verified through a memoized root, so the ceiling would keep excluding a tool the new project layer makes reachable")
	}
	if mcpconfig.ProjectConfigPath(env) == "" {
		t.Error("the project path resolution lost the project layer")
	}
}

// TestConfigEditAloneInvalidatesTheCachedAnswer is M2: the invalidation must not
// wait for a ceiling build. Nothing but the request path recomputes the roster
// decision, so a session whose project layer gained a fallback server must see the
// edit on its very next request with no delegate spawned anywhere.
//
// This drives the real request path (refreshCachesForExclusionChangeContext) on a
// real session: the only thing that happens between the two observations is a
// file edit.
func TestConfigEditAloneInvalidatesTheCachedAnswer(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	projectPath := filepath.Join(root, ".evener", "mcp.json")
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)

	const cliTool = "svc__echo"
	s := newSession(t, withEnv(env))
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})

	// The startup answer, reached through the request path itself.
	s.refreshCachesForExclusionChangeContext(context.Background())
	if !s.rosterExclusion() {
		t.Fatal("the fixture did not start with the exclusion applied")
	}
	if got := s.removeChildUnreachableTools([]string{cliTool, "read_file"}, "", s.rosterExclusion()); slices.Contains(got, cliTool) {
		t.Fatalf("the settled ceiling kept %q, so the edit below could not show it being re-admitted: %v", cliTool, got)
	}

	// The branch switches in place: the layer now declares a server the startup
	// snapshot never saw. No environment swap runs, and no delegate is spawned.
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/b"}}}`, 0o644)

	// The next model request.
	s.refreshCachesForExclusionChangeContext(context.Background())

	if s.rosterExclusion() {
		t.Error("the decision still applies the startup exclusion after the layer changed")
	}
	got := s.removeChildUnreachableTools([]string{cliTool, "read_file"}, "", s.rosterExclusion())
	if !slices.Contains(got, cliTool) {
		t.Errorf("the ceiling still excludes %q after the config edit: %v", cliTool, got)
	}
}

// TestWorktreeSpawnIsAPerSpawnExceptionNotARosterChange pins that a fresh lane's
// ceiling and the session's own roster decision are separate answers.
//
// A worktree spawn is a per-lane exception, not a change to the session's
// shared-workspace decision. Under the old design the exception was recorded in a
// shared version, which stamped both roster caches stale, so the next model
// request rebuilt them although the shared-workspace roster was unchanged.
//
// Now nothing a spawn computes is written anywhere: the boolean travels in the
// call and reaches the descriptor, and the roster decision is exactly what the
// last request left behind.
func TestWorktreeSpawnIsAPerSpawnExceptionNotARosterChange(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	// A real git root, because the project layer only resolves inside one: without
	// it the evidence is never fresh and the exclusion never applies, which made
	// this fixture pass while testing nothing.
	runInfraGit(t, root, "init", "-q")
	writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"), `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)

	const cliTool = "svc__echo"
	s := newSession(t, withEnv(env))
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})

	// Settle the roster decision on the shared-workspace answer.
	s.refreshCachesForExclusionChangeContext(context.Background())
	if !s.rosterExclusion() {
		t.Fatal("fixture is wrong: the exclusion was not applied, so the worktree half proves nothing")
	}

	// The lane's own ceiling keeps the CLI-only name: the startup snapshot
	// describes the session's workspace, not the fresh lane's, so reachability
	// there is unknown and unknown means the child gets to try.
	spawnExclude := s.probeExclusionForSpawn(context.Background(), "worktree")
	if got := s.removeChildUnreachableTools([]string{cliTool, "read_file"}, "worktree", spawnExclude); !slices.Contains(got, cliTool) {
		t.Fatalf("a fresh worktree lane dropped a CLI-only name whose reachability there is unknown: %v", got)
	}
	// The shared workspace still applies the exclusion.
	if got := s.removeChildUnreachableTools([]string{cliTool, "read_file"}, "", s.rosterExclusion()); slices.Contains(got, cliTool) {
		t.Fatalf("the shared workspace stopped applying the exclusion: %v", got)
	}

	// And the spawn changed nothing the next request renders from.
	if !s.rosterExclusion() {
		t.Error("deriving a worktree lane's ceiling changed the session's roster decision, so the next request would rebuild both caches for an unchanged shared roster")
	}
}

// TestPluginMCPSourceKeepsCLINamesEligible pins the plugin half of the exclusion
// soundness rule.
//
// A spawned child clears the CLI layers and reloads every plugin directory from
// disk, so a plugin source can supply a name this session believes only a CLI
// server provides. The freshness evidence fingerprints the global and project
// layers, and that is all it can: plugin MCP configs arrive here already merged,
// with no path or digest to compare. A plugin directory that gains a matching
// server after startup therefore makes a CLI-only name reachable with nothing able
// to notice, so the CLI half is not applied and its names stay eligible.
//
// The MANAGER half is unaffected: no spawn path composes the hub, whatever the
// plugins declare.
func TestPluginMCPSourceKeepsCLINamesEligible(t *testing.T) {
	t.Parallel()
	const cliTool = "svc__echo"

	// No plugin MCP sources: the evidence describes every layer the child reads,
	// so a decision to exclude is honored.
	plain := &Session{}
	plain.setCLIMCPToolNames(map[string]bool{cliTool: true})
	plain.setManagerOnlyTools(map[string]bool{"session_control": true})
	if got := plain.removeChildUnreachableTools([]string{cliTool}, "", true); slices.Contains(got, cliTool) {
		t.Fatalf("with no plugin source the CLI-only name survived: %v", got)
	}

	// A plugin source the child reloads but the evidence cannot verify: the CLI
	// half is inapplicable, so the name stays eligible while the Manager half still
	// excludes. The probe reports false for such a session by construction.
	withPlugin := &Session{pluginMCPConfigs: []mcpconfig.ServerConfig{{Name: "plugin_svc"}}}
	withPlugin.setCLIMCPToolNames(map[string]bool{cliTool: true})
	withPlugin.setManagerOnlyTools(map[string]bool{"session_control": true})
	if withPlugin.probeCLIEvidenceFresh(context.Background(), nil) {
		t.Fatal("a session with an unverifiable plugin source probed")
	}
	got := withPlugin.removeChildUnreachableTools([]string{cliTool, "session_control"}, "", false)
	if !slices.Contains(got, cliTool) {
		t.Errorf("an unverifiable plugin source did not keep the CLI-only name eligible: %v", got)
	}
	if slices.Contains(got, "session_control") {
		t.Errorf("the Manager-only name survived a plugin source: %v", got)
	}

	// A configured plugin directory that supplied NO MCP entries at startup is the
	// case a check on the merged configs alone misses. The child reloads the
	// directory from disk, so it can gain a first .mcp.json during the session and
	// register a name this session still believes is CLI-only. Empty
	// pluginMCPConfigs says nothing about that, so the directory itself makes the
	// source unverified — and the Manager half stays excluded regardless.
	emptyPlugin := &Session{cfg: SessionConfig{PluginDirs: []string{"/plugins/quiet"}}}
	emptyPlugin.setCLIMCPToolNames(map[string]bool{cliTool: true})
	emptyPlugin.setManagerOnlyTools(map[string]bool{"session_control": true})
	if emptyPlugin.probeCLIEvidenceFresh(context.Background(), nil) {
		t.Fatal("a session with a configured plugin directory probed")
	}
	got = emptyPlugin.removeChildUnreachableTools([]string{cliTool, "session_control"}, "", false)
	if !slices.Contains(got, cliTool) {
		t.Errorf("a plugin directory with no startup MCP entries did not keep the CLI-only name eligible: %v", got)
	}
	if slices.Contains(got, "session_control") {
		t.Errorf("the Manager-only name survived a plugin directory that is merely unverifiable: %v", got)
	}
}

// TestModelRequestRefreshesTheExclusionCachesWithoutASpawn pins the WIRING, not
// the helper: a project config edited mid-session must reach the next model
// request's cached prompt and delegate schema with no delegate spawned and no
// test call into the refresh path.
//
// The defect it covers is a refresh nobody called. A test that invokes
// refreshCachesForExclusionChangeContext itself proves the helper works and says
// nothing about whether the request path uses it, so this test reaches the
// caches only through prepareModelRequestWithError.
func TestModelRequestRefreshesTheExclusionCachesWithoutASpawn(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	projectPath := filepath.Join(root, ".evener", "mcp.json")
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)

	const cliTool = "svc__echo"
	s := newSession(t, withEnv(env))
	s.pluginAgents = map[string]plugin.Agent{
		"worker": {Name: "worker", Description: "does the work"},
	}
	// The name must exist in this session's own registry for the classification
	// to have anything to exclude, so it is registered here as a CLI server's
	// tool would be.
	if err := s.reg.Register(syntheticTool(cliTool)); err != nil {
		t.Fatalf("register %s: %v", cliTool, err)
	}

	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatal(err)
	}
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
	s.setCLIMCPToolNames(map[string]bool{cliTool: true})
	// Settle the caches on the startup answer, so the edit below is the only
	// thing that can move them.
	s.refreshCachesForExclusionChangeContext(context.Background())
	if !s.rosterExclusion() {
		t.Fatal("the fixture did not start with the exclusion applied")
	}

	before := prepareRequestSnapshot(t, s)
	if !before.rosterExcludesCLIMCP {
		t.Fatal("the request path did not carry the applied roster decision, so the fixture cannot observe a flip")
	}
	// The WIRE is what this test is for. The tool must be absent from the
	// request before the edit, in the one place a model reads capabilities: the
	// delegate schema's agent_type description inside the request's tool list.
	if strings.Contains(before.systemPrompt, cliTool) {
		t.Fatalf("the startup request's system prompt already advertises %s, so the edit cannot change what the model sees", cliTool)
	}
	if strings.Contains(before.delegateRoster, cliTool) {
		t.Fatalf("the startup request's delegate schema already advertises %s, so the edit cannot change what the model sees", cliTool)
	}
	if !s.systemPromptFrozen {
		t.Fatal("fixture is wrong: the session's launch prompt is not frozen, so this test cannot show the immutable-prompt rule")
	}
	// The launch prompt's roster must carry NO per-role tool list at all. This is
	// the half that made the original defect possible: a launch-time tool list
	// frozen into the prompt states capabilities a config edit cannot correct, so
	// the model would read it beside the current list in the schema above.
	if strings.Contains(before.systemPrompt, "Default tools") {
		t.Error("the request's launch system prompt still carries a frozen per-role tool list, so it can contradict the current schema after a config edit")
	}

	// The branch switches in place: the project layer now declares the server
	// the CLI entry replaces, which makes the tool reachable for a child. No
	// environment swap runs and no delegate is spawned.
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/b"}}}`, 0o644)

	after := prepareRequestSnapshot(t, s)
	if s.rosterExclusion() {
		t.Error("the request path kept applying the startup exclusion after an in-place config edit")
	}
	if after.rosterExcludesCLIMCP {
		t.Fatal("the model request still carries the startup roster decision after a config edit, so the refresh is not wired into the request path")
	}
	// The delegate schema must now carry the name, read from the RETURNED
	// request. Recomputing the roster from live session state is what let an
	// earlier version of this test pass while the request itself was stale: the
	// session can be right and the wire wrong, and the wire is what the model
	// acts on.
	//
	// The system prompt is the one surface that must NOT change: it is the
	// immutable launch prompt from Turn 0 (#6959), and it carries no per-role
	// tool list for the change to correct. The roster answer reaches the model
	// through the delegate schema below and nowhere else.
	if !strings.Contains(after.delegateRoster, cliTool) {
		t.Error("the next model request's delegate schema still omits the newly reachable tool, so the tool-definition cache was not rebuilt from the new answer")
	}
	if after.systemPrompt != before.systemPrompt {
		t.Error("the config edit rewrote the frozen launch system prompt instead of delivering the roster change as an appended diff")
	}
}

// requestSnapshot is what one prepared model request would send, taken from the
// request prepareModelRequestWithError RETURNED, not from session state.
type requestSnapshot struct {
	systemPrompt   string
	delegateRoster string
	// rosterExcludesCLIMCP is the decision the rendered caches were built from,
	// which is how a rebuild on the request path is observable.
	rosterExcludesCLIMCP bool
}

// prepareRequestSnapshot drives one real model request and reads the request it
// produced.
//
// The system prompt and the delegate schema both come from the returned
// request. Reading session caches instead — or recomputing the roster from
// current state — answers whether the SESSION knows the new capability, which
// is not the question: a request built before the refresh carries the old
// roster even though the state behind it has moved.
func prepareRequestSnapshot(t *testing.T, s *Session) requestSnapshot {
	t.Helper()
	var timings events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
	sys, req := prepared.systemPrompt, prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	snapshot := requestSnapshot{systemPrompt: sys}
	for _, def := range req.Tools {
		if def.Name != "delegate" {
			continue
		}
		properties, _ := def.Parameters["properties"].(map[string]any)
		agentType, _ := properties["agent_type"].(map[string]any)
		description, _ := agentType["description"].(string)
		snapshot.delegateRoster = description
	}
	if snapshot.delegateRoster == "" {
		t.Fatal("the prepared request has no delegate tool definition with an agent_type description, so the schema half cannot be observed")
	}
	snapshot.rosterExcludesCLIMCP = s.rosterExclusion()
	return snapshot
}

// syntheticTool builds a registry entry for a name this session is meant to
// hold, so the CLI-only classification has a registered name to exclude.
func syntheticTool(name string) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        name,
			Description: "synthetic",
			Parameters:  map[string]any{"type": "object"},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}
}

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
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)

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
	if !s.boundedEvidenceCurrent(context.Background(), cliMCPClassificationEvidence{layers: healthyEvidence}, healthy) {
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
	if _, err := delegateStatusTool(tree.parentRuntime, tree.grandchildID, 1<<20); err != nil {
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
	if _, err := delegateStatusTool(tree.s, tree.grandchildID, 1<<20); err != nil {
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
	if _, err := delegateStatusTool(restored, tree.grandchildID, 1<<20); err != nil {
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
	if _, err := delegateStatusTool(tree.s, rootChild, 1<<20); err != nil {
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

func delegateVisibilityRowIDs(rows jobListResult) []string {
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
