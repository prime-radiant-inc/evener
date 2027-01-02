// Package toolcatalog owns the advertised tool surface a session sends with
// its model requests: the immutable version of that surface, the canonical
// and provider-visible names it is keyed by, the direct-call admission a
// request snapshot grants, the provider-visible wire form of a tool schema,
// and the rules that decide which tools are preloaded in full, deferred, or
// partitioned into run_code, and the capability facts about its sandbox,
// PATH and toolchain that a session's workspace section states, and the
// registry seeded from a profile's tool definitions ahead of their real
// executors. The session supplies concrete facts to these rules; none of
// them reads a session.
package toolcatalog

import (
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// Advertisement is one version of the tool surface a session advertises:
// the provider-visible list sent as req.Tools (full schemas for preloaded tools
// and open-object stubs for deferred ones), the full provider-facing schemas
// behind those stubs by canonical name, the serialized length of exactly that
// list, and the number of versions installed before it.
//
// A version is immutable once installed. Session builds the next one in full
// and installs it with a single assignment under Session.mu; readers under that
// lock copy it by value, so a request, a measurement, or a tool_search cannot
// see a list from one rebuild beside a byte count or deferred schema from
// another. The generation travels with the content because a saved input
// count covers the list it was measured with, and settlement compares the two
// to notice a list that changed while a reply streamed.
type Advertisement struct {
	Advertised   []llm.ToolDefinition
	DeferredFull map[string]llm.ToolDefinition
	JSONBytes    int
	Generation   int
}

// Rebuilt returns the version that replaces this one with the given advertised
// list and deferred full schemas, measured and counted before anyone installs
// it. An identical list still yields a new generation: a rebuild ran, and a
// measurement taken before it describes an earlier request.
func (a Advertisement) Rebuilt(advertised []llm.ToolDefinition, deferredFull map[string]llm.ToolDefinition) Advertisement {
	return Advertisement{
		Advertised:   advertised,
		DeferredFull: deferredFull,
		JSONBytes:    llm.ToolsJSONBytes(advertised),
		Generation:   a.Generation + 1,
	}
}

// Cleared returns the empty version that replaces this one.
func (a Advertisement) Cleared() Advertisement {
	return a.Rebuilt(nil, nil)
}

// Definitions returns a copy of the advertised list for a caller that will use
// it outside Session.mu.
func (a Advertisement) Definitions() []llm.ToolDefinition {
	return append([]llm.ToolDefinition(nil), a.Advertised...)
}

// DeferredDefinition returns the full provider-facing schema advertised for a
// deferred tool, by canonical name.
func (a Advertisement) DeferredDefinition(canonical string) (llm.ToolDefinition, bool) {
	def, ok := a.DeferredFull[canonical]
	return def, ok
}

// HasDeferredTools reports whether any advertised tool is deferred.
func (a Advertisement) HasDeferredTools() bool {
	return len(a.DeferredFull) > 0
}

// PreloadedWireName reports the provider-visible wire name of an advertised
// preloaded tool. A deferred tool advertises only a stub, so it has none here.
func (a Advertisement) PreloadedWireName(canonical string, nameMap map[string]string) (string, bool) {
	if _, deferred := a.DeferredFull[canonical]; deferred {
		return "", false
	}
	for _, td := range a.Advertised {
		if CanonicalName(td.Name, nameMap) == canonical {
			return td.Name, true
		}
	}
	return "", false
}

// AdvertisementInput captures the immutable per-rebuild snapshot passed to
// ComposeAdvertisement so catalog composition stays pure and lock-free.
type AdvertisementInput struct {
	Registered               map[string]bool
	ProfileDefs              []llm.ToolDefinition
	RegistryDefs             []llm.ToolDefinition
	MCPTools                 []llm.ToolDefinition
	NameMap                  map[string]string
	HasDelegateDef           bool
	DelegateDef              llm.ToolDefinition
	ShellDef                 llm.ToolDefinition
	ReadFileDef              llm.ToolDefinition
	MemoryReadDef            llm.ToolDefinition
	RunCodeDef               llm.ToolDefinition
	HubEnabled               bool
	HubOrdinary              map[string]bool
	ToolMode                 Mode
	CodeModeOnlySurface      bool
	RunCodeCallable          bool
	HasGoal                  bool
	ResultToolOwnsToolSearch bool
	CanAwaitAnswer           bool
	ReportsToParent          bool
	CanMessageDelegates      bool
	PreloadRules             PreloadRules
}

// ComposeAdvertisement builds the next advertised tool list and deferred
// full-schema map from an immutable snapshot without mutating the registry or
// appending tool_search.
func ComposeAdvertisement(in AdvertisementInput) ([]llm.ToolDefinition, map[string]llm.ToolDefinition) {
	regByName := make(map[string]llm.ToolDefinition, len(in.RegistryDefs))
	for _, td := range in.RegistryDefs {
		regByName[td.Name] = td
	}

	var defs []llm.ToolDefinition
	included := make(map[string]bool)
	for _, td := range in.ProfileDefs {
		if !in.Registered[td.Name] {
			continue
		}
		// Manager composition already owns both the ordinary and hub branches.
		// Keep its parameters as well as its description on provider requests.
		if in.HubEnabled && in.HubOrdinary[td.Name] {
			td = regByName[td.Name]
		}
		if td.Name == "delegate" && in.HasDelegateDef {
			td = in.DelegateDef
		}
		switch td.Name {
		case "shell":
			td = in.ShellDef
		case "read_file":
			td = in.ReadFileDef
		case "memory_read":
			td = in.MemoryReadDef
		case "job_list", "delegate_send":
			// Registration also decides whether the schema offers peers.
			td = regByName[td.Name]
		default:
			// Registration builds descriptions that name the session's result
			// tool; the profile's copy names the default.
			td.Description = regByName[td.Name].Description
		}
		wire := td
		if mapped, ok := in.NameMap[td.Name]; ok {
			wire.Name = mapped
		}
		defs = append(defs, wire)
		included[td.Name] = true // canonical
		// Also track the provider-mapped name so loop 3 (registry tools)
		// won't add a registry tool whose canonical name collides with
		// another tool's provider-mapped wire name.
		included[wire.Name] = true
	}
	for _, td := range in.MCPTools {
		if in.Registered[td.Name] && !included[td.Name] {
			defs = append(defs, td)
			included[td.Name] = true
		}
	}
	// Include any tools registered directly on the registry (e.g. approve/reject
	// on reviewer sessions) that weren't already covered by profile or MCP.
	for _, td := range in.RegistryDefs {
		if included[td.Name] {
			continue
		}
		if td.Name == "tool_search" && !in.ResultToolOwnsToolSearch {
			continue
		}
		if td.Name == "run_code" && in.ToolMode == Direct {
			continue
		}
		// Never expose both apply_patch and edit_file in the same session; both
		// stay registered for mid-session model switching.
		if (td.Name == "apply_patch" && included["edit_file"]) || (td.Name == "edit_file" && included["apply_patch"]) {
			continue
		}
		if td.Name == "update_goal" && !in.HasGoal {
			continue
		}
		switch td.Name {
		case "shell":
			td = in.ShellDef
		case "read_file":
			td = in.ReadFileDef
		case "memory_read":
			td = in.MemoryReadDef
		case "run_code":
			td = in.RunCodeDef
		}
		if in.HubEnabled && (td.Name == "job_list" || td.Name == "job_status") {
			if mapped, ok := in.NameMap[td.Name]; ok {
				td.Name = mapped
			}
		}
		defs = append(defs, NormalizeRegistryToolDefinition(td))
		included[td.Name] = true
	}
	if in.CodeModeOnlySurface {
		filtered := defs[:0]
		for _, td := range defs {
			canonical := CanonicalName(td.Name, in.NameMap)
			var direct bool
			if canonical == "update_goal" {
				direct = in.HasGoal
			} else {
				direct = IsDirectControlTool(canonical, in.PreloadRules.ResultToolName)
			}
			if direct {
				filtered = append(filtered, td)
			}
		}
		defs = filtered
	} else if PartitionsMCPIntoRunCode(defs, in.NameMap, in.RunCodeCallable, in.ToolMode, in.MCPTools) {
		// In hybrid mode, connected MCP server tools are partitioned into
		// run_code (tools.<server>__<tool>) only when run_code is actually in
		// the session's tool catalog, so a delegate whose tool ceiling excludes
		// run_code keeps its authorized MCP tools directly callable.
		defs = WithoutMCPTools(defs, in.NameMap, in.MCPTools)
	}
	deferredFull := make(map[string]llm.ToolDefinition)
	for i := range defs {
		canonical := CanonicalName(defs[i].Name, in.NameMap)
		if !in.PreloadRules.Preloads(canonical, in.NameMap) {
			full := defs[i]
			full.Name = canonical
			deferredFull[canonical] = WireDeferredToolDef(full, in.NameMap)
			defs[i] = DeferredStub(canonical, in.NameMap)
			continue
		}
		if IsResultToolDefinition(canonical, defs[i].Name, in.PreloadRules.ResultToolName) {
			defs[i] = tool.WithoutIntentParameter(defs[i])
			if in.CanAwaitAnswer {
				defs[i] = tool.WithCommunicateAwaitAnswer(defs[i])
			}
			if in.ReportsToParent {
				defs[i] = tool.WithCommunicateDelegateUpdates(defs[i])
			}
			if in.CanMessageDelegates {
				defs[i] = tool.WithCommunicateDelegatePointer(defs[i])
			}
		} else if canonical == "start_session" {
			defs[i] = tool.WithoutIntentParameter(defs[i])
		} else {
			// Same wire contract as WireToolDef: intent is required in the
			// advertised schema, optional in the registry's validation schema.
			defs[i] = tool.WithIntentParameterRequired(defs[i])
		}
	}
	return defs, deferredFull
}
