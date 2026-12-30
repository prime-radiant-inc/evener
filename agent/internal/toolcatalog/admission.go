package toolcatalog

import (
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// Admitted captures the exact direct-wire tool surface advertised on a
// prepared model request, keyed by canonical tool name -> wire name. A model
// may call only what the request it answered advertised; a nil Admitted
// admits everything.
type Admitted struct {
	canonicalToWire map[string]string
}

// SnapshotAdmitted keys the advertised definitions by canonical name. Blank
// wire names name no tool and are skipped.
func SnapshotAdmitted(defs []llm.ToolDefinition, nameMap map[string]string) *Admitted {
	admitted := &Admitted{
		canonicalToWire: make(map[string]string, len(defs)),
	}
	for _, td := range defs {
		wire := strings.TrimSpace(td.Name)
		if wire == "" {
			continue
		}
		canonical := CanonicalName(wire, nameMap)
		admitted.canonicalToWire[canonical] = wire
	}
	return admitted
}

// AllowsCanonical reports whether canonicalName was advertised on the
// request this snapshot came from.
func (a *Admitted) AllowsCanonical(canonicalName string) bool {
	if a == nil {
		return true
	}
	_, ok := a.canonicalToWire[canonicalName]
	return ok
}

// VisibleRegisteredNames returns the wire names in this snapshot that reg
// holds a tool for, sorted, so an unknown-tool diagnosis suggests only names
// the model could have called.
func (a *Admitted) VisibleRegisteredNames(reg *tool.Registry) []string {
	if a == nil || reg == nil {
		return nil
	}
	seen := make(map[string]bool, len(a.canonicalToWire))
	out := make([]string, 0, len(a.canonicalToWire))
	for canonical, wire := range a.canonicalToWire {
		if reg.Get(canonical) == nil || wire == "" || seen[wire] {
			continue
		}
		seen[wire] = true
		out = append(out, wire)
	}
	slices.Sort(out)
	return out
}

// IsDirectControlTool reports whether a tool in the fixed control and
// lifecycle set, or the session's result tool, stays directly callable on the
// code_mode_only surface. Everything else the session can do reaches the model
// only through run_code. The control and lifecycle tools need their own
// recorded tool call in the transcript. update_goal follows the goal and is
// not decided here.
func IsDirectControlTool(canonicalName, resultToolName string) bool {
	switch canonicalName {
	case "run_code", "communicate", "ask_user", "compact_context", "use_skill", "display_html", "start_session":
		return true
	}
	return canonicalName == resultToolName
}
