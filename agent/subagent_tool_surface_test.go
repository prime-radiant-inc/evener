package agent

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

// TestTypedSubagentPolicyKeepsCompactContext pins the policy half of the rule
// ruled 2026-08-06: every subagent can manage its own context-window headroom.
// A typed agent's tools: frontmatter is an allowlist handed to
// Restrict, so any tool it omits is DELETED from the child's
// registry — which used to strip compact_context from every shipped typed
// agent, leaving those children with no way to compact but the automatic one.
func TestTypedSubagentPolicyKeepsCompactContext(t *testing.T) {
	t.Parallel()
	_, allowed, _ := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file"}}, false)
	if !slices.Contains(allowed, "compact_context") {
		t.Fatalf("typed agent allow-list = %v, want compact_context in it", allowed)
	}
}

// TestSubagentRegistryHasCompactContext is the behavioral half: a prepared
// child session's registry actually serves the tool, for both the untyped
// default surface and a typed agent whose frontmatter never mentions it.
func TestSubagentRegistryHasCompactContext(t *testing.T) {
	t.Parallel()
	for _, agentType := range []string{"", "subagent", "explorer"} {
		s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
		s.delegationAllowance = 1
		child := prepareSubagentSurfaceSession(t, s, agentType)
		if child.reg.Get("compact_context") == nil {
			t.Errorf("agent_type=%q: child registry has no compact_context", agentType)
		}
		child.Close()
	}
}

// unsandboxedProber reports a host without a usable bwrap, so a child that runs
// a shell in these tests does not depend on the runner having a sandbox wrapper
// (the CI runners have none). home must be absolute: the credential denylist
// anchor needs a resolvable home. BwrapPath points nowhere so an accidental
// wrapper exec fails here too, not only in CI.
func unsandboxedProber(home string) sandbox.Prober {
	return sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/nonexistent/bwrap", BwrapCapable: false}}
}

// TestTypedSubagentPolicyKeepsIntrinsicTools pins the policy half of #2645: a
// typed role's tools: frontmatter is an allowlist handed to
// Restrict, which DELETES every registered tool the list omits.
// A role that never named the job tools (the bundled explorer, the
// coordinator-workflow implementer) used to lose them, so a long foreground
// command promoted to a background job became work the delegate could await
// with nothing, inspect with nothing, and stop with nothing. The intrinsic tools
// are not delegation: a leaf keeps them and gains no reach over its parent's
// jobs.
func TestTypedSubagentPolicyKeepsIntrinsicTools(t *testing.T) {
	t.Parallel()
	for _, canDelegate := range []bool{false, true} {
		_, allowed, _ := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file"}}, canDelegate)
		for _, want := range intrinsicSubagentTools {
			if !slices.Contains(allowed, want) {
				t.Fatalf("typed agent allow-list (canDelegate=%v) = %v, want %q in it", canDelegate, allowed, want)
			}
		}
	}
}

// TestIntrinsicSubagentToolsAreNotRootOnly guards the two policy sets apart: an
// intrinsic tool that is also root-only would be stripped from a leaf, which is
// exactly the regression #2645 fixed.
func TestIntrinsicSubagentToolsAreNotRootOnly(t *testing.T) {
	t.Parallel()
	for _, name := range intrinsicSubagentTools {
		if slices.Contains(rootOnlySubagentTools(), name) {
			t.Errorf("intrinsic subagent tool %q is also root-only; the sets must be disjoint", name)
		}
	}
}

// TestSubagentRegistryHasIntrinsicTools is the behavioral half: a prepared
// child session's registry actually serves every intrinsic tool, for the
// untyped default surface and for the shaped typed roles from #2645 — the
// bundled explorer and the coordinator-workflow implementer — whose frontmatter
// never mentions the job tools.
func TestSubagentRegistryHasIntrinsicTools(t *testing.T) {
	t.Parallel()
	// Load coordinator-workflow once; only the implementer subtest needs it, but
	// loading per subtest re-parses the plugin from disk four times.
	coordinatorAgents := coordinatorWorkflowPublicAgentsForTest(t)
	for _, agentType := range []string{"", "subagent", "explorer", "implementer"} {
		t.Run(agentType+"/leaf", func(t *testing.T) {
			t.Parallel()
			s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
			maps.Copy(s.pluginAgents, coordinatorAgents)
			s.delegationAllowance = 1 // child grant 0: a leaf
			child := prepareSubagentSurfaceSession(t, s, agentType)
			for _, want := range intrinsicSubagentTools {
				if child.reg.Get(want) == nil {
					t.Errorf("agent_type=%q: child registry has no %q — a session that can run jobs must be able to supervise its own jobs", agentType, want)
				}
			}
			// Literal, not read off intrinsicSubagentTools: the untyped surface
			// keeps job_list, so a typed leaf must be able to enumerate its own
			// jobs too, and this pin must fail if job_list leaves the set.
			if child.reg.Get("job_list") == nil {
				t.Errorf("agent_type=%q: child registry has no job_list to enumerate its own jobs", agentType)
			}
			child.Close()
		})
	}
}

// startBackgroundJob runs a background shell in s and returns its job id,
// stopping it at test cleanup.
func startBackgroundJob(t *testing.T, s *Session) string {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID: "background-shell", Name: "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("background shell: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil || out.JobID == "" {
		t.Fatalf("background shell output has no job_id: %v (%s)", err, res.Output)
	}
	t.Cleanup(func() { _, _ = s.jobManager.stop(out.JobID) })
	return out.JobID
}

// assertCannotReachParentJobs asserts that child is refused every job tool
// against a job owned by another session: a source="parent" watch without the
// grant, and status/stop on the parent's job id, with job_list not exposing it.
// Holding the job tools for one's own jobs must not widen access to a parent's.
func assertCannotReachParentJobs(t *testing.T, child *Session, parentJobID string) {
	t.Helper()
	ctx := context.Background()
	if res := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "watch-parent", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"parent","events":["communicate"]}`),
	}); !res.IsError {
		t.Errorf("child watched a parent without the grant: %s", res.Output)
	}
	if res := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "status-parent", Name: "job_status",
		Arguments: json.RawMessage(`{"job_id":"` + parentJobID + `"}`),
	}); !res.IsError {
		t.Errorf("child read a parent-owned job: %s", res.Output)
	}
	if res := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "stop-parent", Name: "job_stop",
		Arguments: json.RawMessage(`{"job_id":"` + parentJobID + `","max_wait_ms":0}`),
	}); !res.IsError {
		t.Errorf("child stopped a parent-owned job: %s", res.Output)
	}
	list := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "list-own", Name: "job_list", Arguments: json.RawMessage(`{}`),
	})
	if list.IsError {
		t.Errorf("child job_list failed: %s", list.Output)
	} else if strings.Contains(list.Output, parentJobID) {
		t.Errorf("child job_list exposed a parent-owned job:\n%s", list.Output)
	}
}

// TestTypedLeafCannotReachParentJobs is the isolation half of #2645: granting
// the own-job supervision tools to a typed leaf must not let it watch, read,
// list, or stop a job it does not own. Each tool authorizes its own target, so
// this pins the boundary for a typed role rather than only the untyped default
// (TestLeafDelegateWatchesItsOwnJobsOnly).
func TestTypedLeafCannotReachParentJobs(t *testing.T) {
	t.Parallel()
	s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
	parentJobID := startBackgroundJob(t, s)

	s.delegationAllowance = 1 // child grant 0: a leaf
	child := prepareSubagentSurfaceSession(t, s, "explorer")
	defer child.Close()

	assertCannotReachParentJobs(t, child, parentJobID)
}

// TestTypedLeafSupervisesItsOwnJobs is the positive half of #2645: a typed leaf
// that starts a background job must be able to enumerate, inspect, await, and
// stop it. Without this, an ownership check that also denied a leaf's own jobs
// would keep the denial tests green while leaving #2645 unfixed.
func TestTypedLeafSupervisesItsOwnJobs(t *testing.T) {
	t.Parallel()
	s := newMinimalSubagentSurfaceSession(t, unsandboxedProber(t.TempDir()))
	ctx := context.Background()
	s.delegationAllowance = 1 // child grant 0: a leaf
	child := prepareSubagentSurfaceSession(t, s, "explorer")
	defer child.Close()

	jobID := startBackgroundJob(t, child)
	list := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "list-own", Name: "job_list", Arguments: json.RawMessage(`{}`),
	})
	if list.IsError {
		t.Fatalf("job_list on the leaf's own job: %s", list.Output)
	}
	if !strings.Contains(list.Output, jobID) {
		t.Fatalf("job_list does not expose the leaf's own job %s:\n%s", jobID, list.Output)
	}
	if st := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "status-own", Name: "job_status",
		Arguments: json.RawMessage(`{"job_id":"` + jobID + `"}`),
	}); st.IsError {
		t.Fatalf("job_status on the leaf's own job: %s", st.Output)
	}
	if w := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "watch-own", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","progress_interval_ms":120000}`),
	}); w.IsError {
		t.Fatalf("job_watch on the leaf's own job: %s", w.Output)
	}
	if stop := child.reg.ExecuteCall(ctx, child.env, llm.ToolCallData{
		ID: "stop-own", Name: "job_stop",
		Arguments: json.RawMessage(`{"job_id":"` + jobID + `","max_wait_ms":5000}`),
	}); stop.IsError {
		t.Fatalf("job_stop on the leaf's own job: %s", stop.Output)
	}
}

// TestTypedSubagentPolicyKeepsUseSkill pins the policy half of the rule that a
// delegate must be able to follow a skill-directed brief. A typed agent's
// tools: frontmatter is an allowlist handed to Restrict, so
// any tool it omits is DELETED from the child's registry — which strips
// use_skill from every shipped typed role (subagent, explorer, the
// coordinator-workflow roles) unless the policy re-adds it. Without the tool
// the child cannot activate a skill at all; its only recourse is the untracked
// read_file fallback, which the brief-stated skill step does not describe.
func TestTypedSubagentPolicyKeepsUseSkill(t *testing.T) {
	t.Parallel()
	_, allowed, _ := baseSubagentToolPolicy(&plugin.Agent{Tools: []string{"read_file"}}, false)
	if !slices.Contains(allowed, "use_skill") {
		t.Fatalf("typed agent allow-list = %v, want use_skill in it", allowed)
	}
}

func TestRootSystemPromptRetainsProjectDocsAndAvailableAgentsWithoutSkills(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	const docSentinel = "SENTINEL-ROOT-DOC-AGENTS-MD"
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), docSentinel+"\n")

	s := newSession(t,
		withDir(dir),
		withConfig(SessionConfig{
			MaxSubagentDepth: 2,
			StateDir:         t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot: true,
			},
		}),
	)
	s.delegationAllowance = 1
	// Zero skills: clear skill entries so data.Skills is empty.
	s.skills.SetDiscovery(skill.Catalog{}, nil)

	data, _ := s.buildPromptData(s.env)
	if data.IsSubagent {
		t.Fatal("expected root session to have IsSubagent=false")
	}
	if len(data.Skills) != 0 {
		t.Fatalf("expected 0 skills, got %d", len(data.Skills))
	}
	if len(data.AvailableAgents) == 0 {
		t.Fatal("expected AvailableAgents to be populated for root with delegationAllowance=1")
	}
	if len(data.ProjectDocs) == 0 {
		t.Fatal("expected ProjectDocs to be populated from AGENTS.md")
	}

	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt warning: %s", warning)
	}
	if strings.Contains(prompt, "<skill-catalog>") {
		t.Error("prompt unexpectedly contains <skill-catalog> when zero skills exist")
	}
	if !strings.Contains(prompt, "<available_agents>") || !strings.Contains(prompt, "</available_agents>") {
		t.Error("prompt missing <available_agents> when zero skills exist")
	}
	if !strings.Contains(prompt, docSentinel) {
		t.Error("prompt missing ProjectDocs sentinel when zero skills exist")
	}
}

func TestSubagentSystemPromptIncludesSkillCatalogWhenSkillsPresent(t *testing.T) {
	t.Parallel()
	skillsDir := t.TempDir()
	writeSkillDirect(t, skillsDir, "scout-skill", "---\nname: scout-skill\ndescription: Scout the workspace\n---\nBody.\n")

	for _, agentType := range []string{"default", "subagent", "explorer"} {
		t.Run(agentType, func(t *testing.T) {
			t.Parallel()
			agentArg := agentType
			if agentArg == "default" {
				agentArg = ""
			}
			parent := newSubagentSurfaceParent(t, []string{skillsDir}, testConfig{
				skipGitSnapshot: true,
				sandboxProber:   bwrapCapableProber(t.TempDir()),
			})
			parent.delegationAllowance = 1

			child := prepareSubagentSurfaceSession(t, parent, agentArg)
			defer child.Close()

			data, _ := child.buildPromptData(child.env)
			if !data.IsSubagent {
				t.Fatalf("agent_type=%q: expected IsSubagent=true", agentType)
			}
			if !data.HasUseSkill {
				t.Fatalf("agent_type=%q: expected HasUseSkill=true", agentType)
			}
			if len(data.Skills) == 0 {
				t.Fatalf("agent_type=%q: expected non-empty child.Skills", agentType)
			}
			var foundScout bool
			for _, sk := range data.Skills {
				if sk.CatalogName == "scout-skill" {
					foundScout = true
					break
				}
			}
			if !foundScout {
				t.Fatalf("agent_type=%q: expected scout-skill in child.Skills: %+v", agentType, data.Skills)
			}

			prompt, warning, _ := child.renderSystemPrompt(child.env)
			if warning != "" {
				t.Fatalf("agent_type=%q: renderSystemPrompt warning: %s", agentType, warning)
			}
			if !strings.Contains(prompt, "<skill-catalog>") || !strings.Contains(prompt, "</skill-catalog>") {
				t.Fatalf("agent_type=%q: rendered prompt missing structural <skill-catalog> tags", agentType)
			}

			call := child.reg.ExecuteCall(context.Background(), child.currentEnv(), llm.ToolCallData{
				ID:        "activate-scout",
				Name:      "use_skill",
				Arguments: json.RawMessage(`{"skill_name": "scout-skill"}`),
			})
			if call.IsError {
				t.Fatalf("agent_type=%q: use_skill call failed: %s", agentType, call.Output)
			}
		})
	}
}

// TestSubagentRegistryHasUseSkill is the behavioral half: a prepared child
// session's registry actually serves use_skill, for both the untyped default
// surface and a typed agent whose frontmatter never mentions it (subagent and
// explorer are the shipped built-ins the issue names).
func TestSubagentRegistryHasUseSkill(t *testing.T) {
	t.Parallel()
	for _, agentType := range []string{"", "subagent", "explorer"} {
		s := newMinimalSubagentSurfaceSession(t, bwrapCapableProber(t.TempDir()))
		s.delegationAllowance = 1
		child := prepareSubagentSurfaceSession(t, s, agentType)
		if child.reg.Get("use_skill") == nil {
			t.Errorf("agent_type=%q: child registry has no use_skill", agentType)
		}
		child.Close()
	}
}

// newSubagentSurfaceParent builds a parent session with the subagent depth and
// test configuration shared by the tool surface cases.
func newSubagentSurfaceParent(t *testing.T, skillsDirs []string, testCfg testConfig) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
		SkillsDirs:       skillsDirs,
		testOnly:         testCfg,
	}))
}

// newMinimalSubagentSurfaceSession builds a parent with the minimal test
// configuration used by the registry surface cases.
func newMinimalSubagentSurfaceSession(t *testing.T, prober sandbox.Prober) *Session {
	t.Helper()
	return newSubagentSurfaceParent(t, nil, testConfig{
		skipGitSnapshot:     true,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
		sandboxProber:       prober,
	})
}

// prepareSubagentSurfaceSession prepares a stable child for a tool surface
// case and returns its session.
func prepareSubagentSurfaceSession(t *testing.T, parent *Session, agentType string) *Session {
	t.Helper()
	return prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType}).sub.sess
}
