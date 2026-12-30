package toolcatalog

import (
	"slices"

	"primeradiant.com/evener/llm"
)

// defaultPreloaded is the set of built-in tools sent with full schemas
// upfront by default. Any other built-in tool a session counts as core is
// deferred to a minimal stub until loaded via tool_search or reactive schema
// disclosure, unless PreloadRules says its role or configuration preloads it.
// Non-built-in tools (MCP, plugin, Manager-only session_control/schedule, and
// custom caller tools) are always sent in full.
var defaultPreloaded = map[string]bool{
	"read_file":       true,
	"write_file":      true,
	"display_html":    true,
	"edit_file":       true,
	"apply_patch":     true,
	"grep":            true,
	"glob":            true,
	"list_dir":        true,
	"shell":           true,
	"web_fetch":       true,
	"use_skill":       true,
	"task_list":       true,
	"delegate":        true,
	"ask_user":        true,
	"communicate":     true,
	"update_goal":     true,
	"tool_search":     true,
	"session_control": true,
	"schedule":        true,
	"start_session":   true,
	"run_code":        true,
}

// PreloadRules are the concrete facts the preload decision reads, as they
// stand when the question is asked.
type PreloadRules struct {
	// AllPreloaded holds on a surface that sends every tool in full: the
	// result tool owns tool_search, or the session serves the code_mode_only
	// direct surface.
	AllPreloaded bool
	// ResultToolName is the session's effective result tool name; it is
	// always preloaded in full.
	ResultToolName string
	// CoreToolNames holds the built-in tools this session counts as its own;
	// a tool outside it is never deferred.
	CoreToolNames map[string]bool
	// ConfiguredPreloads are the raw PreloadTools entries the configuration
	// asked for, in canonical or provider-visible form.
	ConfiguredPreloads []string
	// InteractiveRoot reports a root session that takes interactive input;
	// it preloads its URL tools and native memory tools.
	InteractiveRoot bool
	// NativeMemoryTools holds the native memory tool names, nil when the
	// session has no memory namespace to serve them from.
	NativeMemoryTools []string
	// JobToolsPreloaded reports a session whose job tools are preloaded
	// because the hub is enabled or a parent watches it.
	JobToolsPreloaded bool
	// PeerToolsPreloaded reports a hub session, which also preloads the
	// tools that reach other sessions.
	PeerToolsPreloaded bool
}

// Preloads reports whether canonicalName is sent with its full schema upfront
// rather than deferred as a minimal stub.
func (r PreloadRules) Preloads(canonicalName string, nameMap map[string]string) bool {
	if r.AllPreloaded || canonicalName == r.ResultToolName {
		return true
	}
	if !r.CoreToolNames[canonicalName] {
		return true
	}
	if defaultPreloaded[canonicalName] {
		return true
	}
	for _, raw := range r.ConfiguredPreloads {
		if CanonicalName(raw, nameMap) == canonicalName {
			return true
		}
	}
	if r.InteractiveRoot {
		switch canonicalName {
		case "urls_add", "urls_remove":
			return true
		}
		if slices.Contains(r.NativeMemoryTools, canonicalName) {
			return true
		}
	}
	if r.JobToolsPreloaded {
		switch canonicalName {
		case "job_list", "job_status", "job_stop", "job_watch", "read_transcript":
			return true
		}
	}
	if r.PeerToolsPreloaded && (canonicalName == "model_list" || canonicalName == "delegate_send") {
		return true
	}
	return false
}

// PartitionsMCPIntoRunCode reports whether hybrid mode partitions connected
// MCP server tools out of direct req.Tools into run_code. It holds only when
// the session can run code, the mode is hybrid, run_code is advertised in
// defs, and MCP tools are connected, so restricted sessions and restored
// delegates whose ceiling excludes run_code keep their authorized MCP tools.
func PartitionsMCPIntoRunCode(defs []llm.ToolDefinition, nameMap map[string]string, runCodeCallable bool, mode Mode, mcpTools []llm.ToolDefinition) bool {
	if !runCodeCallable || mode != Hybrid || len(mcpTools) == 0 {
		return false
	}
	return slices.ContainsFunc(defs, func(td llm.ToolDefinition) bool {
		return CanonicalName(td.Name, nameMap) == "run_code"
	})
}

// WithoutMCPTools returns defs with the connected MCP server tools removed.
// A tool is an MCP tool under its wire name or its canonical name.
func WithoutMCPTools(defs []llm.ToolDefinition, nameMap map[string]string, mcpTools []llm.ToolDefinition) []llm.ToolDefinition {
	mcpSet := make(map[string]bool, len(mcpTools))
	for _, m := range mcpTools {
		mcpSet[m.Name] = true
	}
	kept := defs[:0]
	for _, td := range defs {
		canonical := CanonicalName(td.Name, nameMap)
		if mcpSet[td.Name] || mcpSet[canonical] {
			continue
		}
		kept = append(kept, td)
	}
	return kept
}
