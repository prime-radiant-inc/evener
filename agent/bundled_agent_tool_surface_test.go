package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/plugin"
)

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
