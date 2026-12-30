package goal

import (
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
)

// ToolResultsMadeProgress credits successful mutations, excluding communication
// and plan updates. Only a persisted code checkpoint needs a workspace lookup.
func ToolResultsMadeProgress(results []tool.ExecResult, resultName string, registry *tool.Registry, workspace func() (*codemode.WorkspaceStore, string)) bool {
	for _, r := range results {
		if r.ToolName == "run_code" {
			if codeCallMadeProgress(r, resultName, registry, workspace) {
				return true
			}
			continue
		}
		if r.ToolName == resultName || r.ToolName == "task_list" {
			continue
		}
		t := registry.Get(r.ToolName)
		if t == nil || t.ReadOnly {
			continue
		}
		if r.IsError {
			continue
		}
		return true
	}
	return false
}

// codeCallMadeProgress reports whether a run_code cell completed at least one
// real mutating nested action (a succeeded !ReadOnly nested tool other than the
// result tool and task_list, or a mutating nested child agent, even if outer JS
// later threw) OR successfully persisted a changed workspace checkpoint
// relative to the committed head.
func codeCallMadeProgress(r tool.ExecResult, resultName string, registry *tool.Registry, workspace func() (*codemode.WorkspaceStore, string)) bool {
	ev := r.CodeCallEvidence
	if ev == nil || registry == nil {
		return false
	}
	for _, tc := range ev.ToolCalls {
		if !tc.OK || tc.Tool == resultName || tc.Tool == "task_list" || tc.Tool == "run_code" {
			continue
		}
		if t := registry.Get(tc.Tool); t != nil && !t.ReadOnly {
			return true
		}
	}
	for _, ac := range ev.AgentCalls {
		if ac.Mutated {
			return true
		}
	}
	if r.IsError || ev.WorkspaceGenID == "" {
		return false
	}
	ws, prevGen := workspace()
	if ws != nil {
		if headGen, _, err := ws.LoadHead(); err == nil && headGen != "" {
			prevGen = headGen
		}
	}
	if prevGen != "" {
		return ev.WorkspaceGenID != prevGen
	}
	if ws != nil {
		if hasBindings, ok := ws.GenerationHasBindings(ev.WorkspaceGenID); ok {
			return hasBindings
		}
	}
	return ev.WorkspaceManifest != ""
}
