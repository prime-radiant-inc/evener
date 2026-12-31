package agent

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
)

// TestChildUnreachableToolsFollowTheDelegateWorkspace is the workspace half of
// the ceiling rule: the exclusion may only rest on what the startup snapshot can
// ESTABLISH about the delegate's own target workspace. Two ways it cannot:
//
//   - a worktree spawn cuts a fresh lane, and the child spawns inside it, where
//     a <lane>/.evener/mcp.json this session never read may declare any server.
//     The MCP half of the exclusion therefore does not apply to that spawn.
//   - the session's own workspace changed (a lane entered, a project config
//     added). The classification was derived from the old project layer and
//     says nothing about the new one, so it is dropped rather than carried.
//
// Both directions are asserted: the Manager half still applies to a worktree
// spawn, because no spawn path composes the hub whatever the workspace.
func TestChildUnreachableToolsFollowTheDelegateWorkspace(t *testing.T) {
	hermeticInfraEnv(t)
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	const (
		managerTool = "session_control"
		cliTool     = "svc__echo"
		ordinary    = "read_file"
	)
	env, _, evidence := workspaceCLIEvidenceFixture(t)
	newSession := func() *Session {
		s := &Session{env: env}
		s.setManagerOnlyTools(map[string]bool{managerTool: true})
		s.setCLIMCPToolNames(map[string]bool{cliTool: true})
		s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)
		return s
	}
	ceiling := []string{managerTool, cliTool, ordinary}

	t.Run("same workspace excludes both", func(t *testing.T) {
		t.Parallel()
		s := newSession()
		// The probe is this caller's answer for this caller's workspace.
		if !s.probeCLIEvidenceFresh(context.Background(), s.currentEnv()) {
			t.Fatal("fixture is wrong: the evidence did not verify against the workspace it describes")
		}
		got := s.removeChildUnreachableTools(ceiling, "", true)
		if slices.Contains(got, managerTool) || slices.Contains(got, cliTool) {
			t.Errorf("same-workspace ceiling kept an unreachable tool: %v", got)
		}
		if !slices.Contains(got, ordinary) {
			t.Errorf("the exclusion dropped an ordinary tool: %v", got)
		}
	})

	t.Run("worktree spawn keeps the MCP tool and still drops the manager tool", func(t *testing.T) {
		t.Parallel()
		// A worktree spawn does not probe at all; its ceiling ignores the MCP half.
		got := newSession().removeChildUnreachableTools(ceiling, "worktree", false)
		if !slices.Contains(got, cliTool) {
			t.Errorf("a worktree spawn excluded %q, but its lane may declare that server: %v", cliTool, got)
		}
		if slices.Contains(got, managerTool) {
			t.Errorf("a worktree spawn kept %q, which no spawn path can compose: %v", managerTool, got)
		}
	})

	// A workspace change invalidates the DECISION, not the classification. The
	// classification is what the CLI layers supply, which a swap does not change;
	// clearing it too meant an environment swap erased the exclusion for the rest
	// of the session, so returning to the unchanged original workspace could not
	// recover it and CLI-only tools stayed advertised.
	t.Run("a workspace change invalidates the decision but keeps the classification", func(t *testing.T) {
		t.Parallel()
		moved := newSession()
		moved.setRosterExclusion(true)
		moved.resetRosterExclusionForWorkspaceChange()
		got := moved.removeChildUnreachableTools(ceiling, "", moved.rosterExclusion())
		if !slices.Contains(got, cliTool) {
			t.Errorf("the reset decision left %q excluded in an environment it does not describe: %v", cliTool, got)
		}
		if slices.Contains(got, managerTool) {
			t.Errorf("a workspace change must not re-admit the Manager-only tool %q: %v", managerTool, got)
		}
		// And the classification survives, so the exclusion can come back.
		if servers := moved.cliMCPServersSnapshot(); len(servers) == 0 {
			t.Errorf("the workspace change erased the classification, so returning to the original workspace could not recover it")
		}
		if names := moved.cliMCPToolNamesSnapshot(); len(names) == 0 {
			t.Errorf("the workspace change erased the CLI tool names")
		}
	})
}

// TestNoUserSkillsSuppressionKeepsCLIExclusionWorking pins that discovery and
// freshness honor the same global-config suppression.
//
// With EVENER_NO_USER_SKILLS=1, discovery deliberately skips the global MCP layer
// and records no path for it, so the freshness check must skip it too. When the
// two disagree about whether a layer exists, the recorded empty path never
// matches a path freshness resolves, every check answers "not current", and the
// CLI-only exclusion is disabled for the whole session — both the roster and the
// frozen descriptor keep listing tools the child can never register.
//
// The rule is that discovery and freshness resolve the SAME path under the SAME
// suppression. This test states both halves: the evidence verifies (so the
// exclusion applies), and it stops verifying when the project layer changes (so
// the agreement is not a blanket "always current").
func TestNoUserSkillsSuppressionKeepsCLIExclusionWorking(t *testing.T) {
	// Not parallel: hermeticInfraEnv and t.Setenv both need exclusive env.
	hermeticInfraEnv(t)
	t.Setenv("EVENER_NO_USER_SKILLS", "1")
	env, projectPath, evidence := workspaceCLIEvidenceFixture(t)
	// The precondition: the global layer is suppressed, so discovery resolved no
	// path for it. Without this the test would not exercise the suppression.
	if evidence.Global.Path != "" {
		t.Fatalf("fixture is wrong: discovery recorded a global path %q under EVENER_NO_USER_SKILLS=1", evidence.Global.Path)
	}

	s := &Session{env: env}
	s.setManagerOnlyTools(nil)
	s.setCLIMCPToolNames(map[string]bool{"svc__echo": true})
	s.setCLIMCPServers(map[string]bool{"svc": true}, evidence)

	exclude := s.probeCLIEvidenceFresh(context.Background(), s.currentEnv())
	if !exclude {
		t.Fatal("the suppressed global layer did not verify, so the exclusion was never applied and the negative below proves nothing")
	}
	got := s.removeChildUnreachableTools([]string{"svc__echo", "read_file"}, "", exclude)
	if slices.Contains(got, "svc__echo") {
		t.Errorf("the suppressed global layer was resolved anyway, so the evidence never verified and %q stayed advertised; discovery and freshness must apply the same suppression: %v", "svc__echo", got)
	}

	// The other direction: agreement must not become "always current". A real
	// project-layer edit still invalidates the answer.
	writeInfraFile(t, projectPath, `{"mcpServers":{"svc":{"command":"/bin/b"}}}`, 0o644)
	exclude = s.probeCLIEvidenceFresh(context.Background(), s.currentEnv())
	got = s.removeChildUnreachableTools([]string{"svc__echo", "read_file"}, "", exclude)
	if !slices.Contains(got, "svc__echo") {
		t.Errorf("the project layer changed, so reachability is unknown and %q must stay eligible: %v", "svc__echo", got)
	}
}

// workspaceCLIEvidenceFixture builds a real workspace whose project layer says
// what the CLI reachability classification was derived from. The exclusion rests
// on the evidence verifying, and evidence covers every layer a child reads, so
// the fixture records what discovery actually read rather than a hand-built
// project-only value that could never verify.
func workspaceCLIEvidenceFixture(t *testing.T) (execenv.ExecutionEnvironment, string, mcpconfig.ConfigEvidence) {
	t.Helper()
	root := realTempDirForTest(t)
	runInfraGit(t, root, "init", "-q")
	projectPath := writeInfraFile(t, filepath.Join(root, ".evener", "mcp.json"),
		`{"mcpServers":{"svc":{"command":"/bin/a"}}}`, 0o644)
	env := execenv.NewLocalExecutionEnvironment(root)
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return env, projectPath, evidence
}
