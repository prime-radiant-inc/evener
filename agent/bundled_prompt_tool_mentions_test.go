package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/plugin"
)

// toolShapedMention matches the two forms a shipped prompt uses to name a tool:
// a snake_case identifier (use_skill, delegate_send — no English word looks like
// that), and a backticked bare name (`shell`, `communicate`), which is how the
// prompts distinguish the tool from the ordinary word.
var toolShapedMention = regexp.MustCompile("`([a-z][a-z0-9_]*)`|\\b([a-z][a-z0-9]*(?:_[a-z0-9]+)+)\\b")

// mentionsAllowedWithoutTheTool records the audited exceptions: prompt text
// that names a tool the agent does NOT have, because it is talking about the
// name rather than instructing a call. Every entry needs a reason; anything not
// listed here must be in the agent's own surface.
var mentionsAllowedWithoutTheTool = map[string][]string{
	// The doctor's forensic contract is that a tool NAME appearing in assistant
	// text is not evidence the tool ran. It has to print the name to say so.
	"internal/bundled/agents/doctor.md": {"delegate_send"},
}

// mentionCapWithoutTheTool is how many times every assembled prompt may name a
// tool the agent lacks because the text talks about the name. A mention past
// the cap is an instruction to call the tool, so a gate that stops working
// cannot hide behind the audited mention.
var mentionCapWithoutTheTool = map[string]int{
	// communicate.md.tmpl names the job_watch FRAME kind, not the tool: a
	// delegate spawned with watch_parent receives watch frames without ever
	// being able to create a watch, and that paragraph tells it how to answer
	// one.
	"job_watch": 1,
}

// TestShippedPromptsOnlyNameToolsTheSessionHas is the prompt half of the rule
// ruled 2026-08-06: a canned instruction may not name a tool the session does
// not have. It sweeps the ASSEMBLED system prompt of a real delegate for each
// shipped agent type — base sections, provider appends, and the agent's own
// role body, exactly what the model is handed — against that delegate's real
// registry. Sweeping the role body alone cannot see this: the base sections are
// the bulk of the prompt and were the bulk of the bug (a page of transcript-tool
// instructions handed to ten agents that have no transcript tool).
func TestShippedPromptsOnlyNameToolsTheSessionHas(t *testing.T) {
	t.Parallel()
	parent := promptSweepParentSession(t)

	var findings []string
	for source, agent := range bundledTypedAgentsForTest(t) {
		agentType := agent.Name
		parent.plugins.agents[agentType] = agent

		prepared := prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType})
		child := prepared.sub.sess
		surface := child.reg.RegisteredNames()
		for _, visible := range child.providerVisibleToolNames(child.reg.Names()) {
			surface[visible] = true
		}
		prompt := stripToolInventory(child.cachedSystemPrompt)
		if strings.TrimSpace(prompt) == "" {
			t.Fatalf("%s: rendered no system prompt to sweep", source)
		}
		for name, n := range toolMentionCounts(prompt, parent.reg.RegisteredNames()) {
			if surface[name] || hasString(mentionsAllowedWithoutTheTool[source], name) {
				continue
			}
			if n > mentionCapWithoutTheTool[name] {
				findings = append(findings, fmt.Sprintf("%s (%s): %s, named %d time(s), audited cap %d",
					source, agentType, name, n, mentionCapWithoutTheTool[name]))
			}
		}
		child.Close()
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("%d assembled prompt(s) instruct a tool the agent cannot call. Gate the "+
			"section on {{ if .HasTool \"<name>\" }}, add the tool to that agent's tools: "+
			"list, or — if the text only talks ABOUT the name — record it in "+
			"mentionsAllowedWithoutTheTool or mentionCapWithoutTheTool with a reason:\n%s",
			len(findings), strings.Join(findings, "\n"))
	}
}

// promptSweepParentSession is a root session that renders REAL system prompts
// (no minimalSystemPrompt shortcut) and can delegate, so its children render
// theirs too.
func promptSweepParentSession(t *testing.T) *Session {
	t.Helper()
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		// A state dir registers find_session_transcripts, which puts that name in
		// the sweep's vocabulary and so checks its gate.
		StateDir: t.TempDir(),
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
			sandboxProber:   bwrapCapableProber(t.TempDir()),
		},
	}))
	s.delegationAllowance = 2
	return s
}

// stripToolInventory removes the tools section's two generated name lists. They
// are an inventory, not an instruction — and the second one exists precisely to
// tell the model which provider tools it CANNOT call here, so sweeping it would
// flag the very mechanism that reports unavailability.
func stripToolInventory(prompt string) string {
	var out []string
	inInventory := false
	for line := range strings.SplitSeq(prompt, "\n") {
		switch {
		case strings.HasPrefix(line, "Currently callable tools:"),
			strings.HasPrefix(line, "Provider tools currently unavailable here:"):
			inInventory = true
			continue
		case inInventory && strings.HasPrefix(line, "- `"):
			continue
		default:
			inInventory = false
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// toolMentionCounts counts, by name, how often a prompt body names each
// registered tool.
func toolMentionCounts(body string, registered map[string]bool) map[string]int {
	counts := map[string]int{}
	for _, m := range toolShapedMention.FindAllStringSubmatch(body, -1) {
		name := m[1]
		if name == "" {
			name = m[2]
		}
		if registered[name] {
			counts[name]++
		}
	}
	return counts
}

// TestBundledPromptBodiesOnlyNameToolsTheirAgentHas keeps the cheap, direct
// check on the role bodies themselves, so a bad frontmatter/body pair is named
// as such rather than found buried in an assembled prompt.
func TestBundledPromptBodiesOnlyNameToolsTheirAgentHas(t *testing.T) {
	t.Parallel()
	registered := newTestSession(t).reg.RegisteredNames()

	var findings []string
	for source, agent := range bundledTypedAgentsForTest(t) {
		surface := bundledAgentSurfaceForTest(agent, registered)
		for name := range toolMentionCounts(agent.SystemPrompt, registered) {
			if surface[name] || hasString(mentionsAllowedWithoutTheTool[source], name) {
				continue
			}
			findings = append(findings, source+": "+name)
		}
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("%d shipped role prompt(s) instruct a tool their own agent cannot call:\n%s",
			len(findings), strings.Join(findings, "\n"))
	}
}

// bundledAgentSurfaceForTest returns the tool names a delegate running this
// agent can actually call, via the same policy the spawn path uses.
func bundledAgentSurfaceForTest(agent plugin.Agent, registered map[string]bool) map[string]bool {
	allTools, allowed, denied := baseSubagentToolPolicy(&agent, true)
	surface := map[string]bool{}
	if allTools || len(allowed) == 0 {
		for name := range registered {
			surface[name] = true
		}
		for _, name := range denied {
			delete(surface, name)
		}
		return surface
	}
	for _, name := range allowed {
		surface[name] = true
	}
	// Restrict never removes the result tool; a session may
	// rename it, so ask the default rather than hardcoding "communicate".
	surface[(&Session{}).resultToolName()] = true
	return surface
}

// bundledTypedAgentsForTest returns every agent shipped inside the binary that
// declares an explicit tools: allowlist — the built-in agents plus the
// coordinator-workflow plugin's agents — keyed by a label naming its source.
func bundledTypedAgentsForTest(t *testing.T) map[string]plugin.Agent {
	t.Helper()
	out := map[string]plugin.Agent{}
	builtins, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	for name, agent := range builtins {
		out["internal/bundled/agents/"+name+".md"] = agent
	}
	for name, agent := range coordinatorWorkflowPublicAgentsForTest(t) {
		out["internal/bundled/plugins/coordinator-workflow/agents/"+name+".md"] = agent
	}
	return out
}

// TestBundledAgentToolListsNameRegisteredTools keeps a shipped agent's tools:
// frontmatter honest. That list is an ALLOWLIST: baseSubagentToolPolicy hands
// it to Registry.Restrict, which DELETES every registered tool
// not in the list and does nothing at all for a listed name it cannot find. A
// name that is not a registered tool is therefore a silent no-op — the agent
// ships without the capability its own frontmatter claims, no error is raised,
// and nothing reports it. Kata eb5m found the coordinator naming
// job_read_output, unregistered since cf84923c6 (2026-06-23).
func TestBundledAgentToolListsNameRegisteredTools(t *testing.T) {
	cfg := minimalTestSessionConfig(t)
	cfg.CodeMode = true
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return nil, errors.New("unused stub")
		},
	})
	t.Cleanup(pool.Close)
	cfg.codeWorkerPool = pool
	registered := newSession(t, withConfig(cfg)).reg.RegisteredNames()
	var findings []string
	for source, agent := range bundledTypedAgentsForTest(t) {
		for _, name := range agent.Tools {
			if !registered[name] {
				findings = append(findings, source+": "+name)
			}
		}
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("bundled agents name %d tool(s) that are not in the registry. A "+
			"tools: entry is an allowlist intersected with the registry, so an "+
			"unregistered name grants nothing and reports nothing (kata eb5m):\n%s",
			len(findings), strings.Join(findings, "\n"))
	}
}

// TestCoordinatorWorkflowCoordinatorCanReadAJob pins the capability the
// coordinator lost when job_read_output was unregistered and its frontmatter
// was not updated: with no job_status and no read_transcript, a coordinator
// that starts a job can never see the job's state or its output, and the
// delegate result is the only evidence it ever gets. Those two tools are the
// landed replacement surface (docs/internals/job-control.md, "Reading job output").
func TestCoordinatorWorkflowCoordinatorCanReadAJob(t *testing.T) {
	t.Parallel()
	coord := coordinatorWorkflowAgentForTest(t, "coordinator")
	for _, want := range []string{"job_status", "read_transcript"} {
		if !hasString(coord.Tools, want) {
			t.Fatalf("coordinator tools = %+v, want %q so it can read a job it started", coord.Tools, want)
		}
	}
}

func TestBundledExplicitToolSurfaceIncludesRecoveryReader(t *testing.T) {
	s := newTestSession(t)
	var findings []string
	for source, agentDef := range bundledTypedAgentsForTest(t) {
		if len(agentDef.Tools) == 0 || !s.reg.RequiresOutputRecovery(agentDef.Tools) {
			continue
		}
		effective := ensureRecoveryReader(agentDef.Tools, s.reg)
		if !hasString(effective, "read_transcript") {
			findings = append(findings, source)
		}
	}
	if len(findings) > 0 {
		slices.Sort(findings)
		t.Fatalf("explicit bundled tool surfaces can truncate output without read_transcript:\n%s", strings.Join(findings, "\n"))
	}
}
