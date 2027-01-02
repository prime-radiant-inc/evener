package agent

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/model/vision"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

// ToolDefinitions returns the model-facing tool definitions currently
// advertised by this session.
func (s *Session) ToolDefinitions() []llm.ToolDefinition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.toolAdvert.Definitions()
}

// canonicalToolsForAgent returns the canonical tool names a role's delegate
// receives when this session starts one with no delegation_allowance and no
// isolation: the ceiling the spawn applies, so the roster cannot advertise a
// capability the grant withholds.
func (s *Session) canonicalToolsForAgent(registered map[string]bool, agent plugin.Agent) []string {
	grant := newSubagentToolGrant(&agent, canGrantDelegation(s.delegationAllowance), "", registered, s.reg, s.resultToolName())
	canonical := s.removeChildUnreachableTools(grant.ceiling(nil, nil), "", s.rosterExclusion())
	return ensureRecoveryReader(canonical, s.reg)
}

// delegatableAgentNames returns the role names this session may offer through
// delegate, sorted, or nil when it may offer none.
//
// It is the ONE answer to "which roles exist for this session": the prompt
// roster, the schema enum, and the capability roster the schema's description
// carries all read it, so they cannot list different roles.
func (s *Session) delegatableAgentNames() []string {
	allowance := s.delegationAllowance // read under caller's lock or during single-threaded init
	if allowance <= 0 || !s.canPromptDelegation() {
		return nil
	}
	return slices.Sorted(maps.Keys(s.plugins.agents))
}

// availableAgentEntries is the <available_agents> input: what each role is for
// and which tasks it starts with.
//
// It deliberately carries NO tool list. That list used to be rendered here as
// "Default tools:", computed at launch and then frozen with the rest of the
// launch prompt (#6959), so a project MCP config edited mid-session left the
// prompt advertising the launch-time capabilities while the delegate schema
// advertised the current ones — two capability lists on one request, one of
// them wrong. The delegate tool's agent_type description is the single source
// for current per-role capabilities precisely because it is rebuilt per
// request; keeping tools out of this data is what makes that source single.
func (s *Session) availableAgentEntries() []agentEntry {
	names := s.delegatableAgentNames()
	entries := make([]agentEntry, 0, len(names))
	for _, name := range names {
		agent := s.plugins.agents[name]
		entries = append(entries, agentEntry{
			Name:        name,
			Description: agent.Description,
			TaskList:    agentTaskEntries(agent.Tasks),
		})
	}
	return entries
}

// delegateCapabilityRoster is the per-role capability summary the delegate
// schema's agent_type description carries, derived dynamically from the live
// tool ceiling each role receives with no delegation_allowance.
//
// This is the authoritative list. It is computed from the live registry and the
// current exclusion verdict every time the schema is built, which is every
// request, so it describes what a child spawned now can actually register while
// keeping universal shared tools out of the way of role-distinguishing signals.
func (s *Session) delegateCapabilityRoster() string {
	names := s.delegatableAgentNames()
	if len(names) == 0 {
		return ""
	}
	var registered map[string]bool
	if s.reg != nil {
		registered = s.reg.RegisteredNames()
	}
	parent := delegatebox.Parent(s.env)
	parentReadOnly := parent.Mode == sandbox.ModeReadOnly || parent.WriteBlocked
	capabilities := make([]string, 0, len(names))
	for _, name := range names {
		canonical := s.canonicalToolsForAgent(registered, s.plugins.agents[name])
		capabilities = append(capabilities, fmt.Sprintf("%s (%s)", name, s.roleCapabilitySummary(canonical, parentReadOnly)))
	}
	return strings.Join(capabilities, "; ")
}

func (s *Session) roleCapabilitySummary(canonical []string, parentReadOnly bool) string {
	if len(canonical) == 0 {
		return "none"
	}
	tags, custom := delegatebox.RoleCapabilityTags(canonical, s.coreToolNames, parentReadOnly)
	if len(custom) > 0 {
		visible := s.providerVisibleToolNames(custom)
		slices.Sort(visible)
		tags = append(tags, visible...)
	}
	return strings.Join(tags, ", ")
}

func (s *Session) delegateToolDefinition() llm.ToolDefinition {
	sandboxSchema := s.delegateSandboxSchemaForEnv(s.env)
	sandboxSchema.ModelDescription = s.delegateModelDescription
	definition := tool.DefDelegateWithSandbox(s.delegateAgentTypeNames(), sandboxSchema)
	s.applyDelegateCapabilityRoster(&definition)
	return definition
}

// applyDelegateCapabilityRoster writes the current role capabilities into a
// delegate tool definition's agent_type description.
//
// It is the ONE writer of that description, called from both places that build a
// delegate schema: the ordinary definition, and the Manager-composed one the hub
// branch serves. Two writers is how the schema and the prompt roster came to
// disagree — Manager composition saved the description before MCP initialization,
// so serving its copy verbatim advertised the startup capability list on a
// request whose prompt listed the current one. A config edit that makes a
// CLI-only tool reachable refreshed the prompt and left the schema behind, and
// the model saw the tool in the roster and not in the schema that grants it.
//
// It REPLACES the maps it writes rather than mutating them, because the
// definition it is handed can be a copy of a published registration:
// Registry.Get returns the tool struct by value while Parameters is the
// registered map. Writing through to agent_type there would edit the schema
// every other reader sees — including argument repair, on the very request
// this call is preparing — so the write stays on the caller's own definition.
func (s *Session) applyDelegateCapabilityRoster(definition *llm.ToolDefinition) {
	if s == nil || definition == nil {
		return
	}
	roster := s.delegateCapabilityRoster()
	if roster == "" {
		return
	}
	definition.Description += " Current per-role capabilities are listed in the agent_type schema, which is authoritative."
	properties, ok := definition.Parameters["properties"].(map[string]any)
	if !ok {
		return
	}
	agentType, ok := properties["agent_type"].(map[string]any)
	if !ok {
		return
	}
	updated := maps.Clone(agentType)
	clonedProperties := maps.Clone(properties)
	clonedParameters := maps.Clone(definition.Parameters)
	if updated == nil || clonedProperties == nil || clonedParameters == nil {
		return
	}
	// The capability list is stated here, and ONLY here, because this schema is
	// built fresh on every request. The launch system prompt is immutable
	// (#6959), so a list rendered into it states what a role could call at
	// launch — not now. A session restored from such a prompt carries the older
	// list, which is why the precedence is spelled out rather than implied.
	updated["description"] = "Role for the delegate. Choose from the enum; effective capabilities by role: " + roster +
		". This capability list is authoritative. It supersedes any per-role tool list in an <available_agents> block in your system prompt, including one restored from an earlier launch. " +
		tool.DelegateRoleWriteNote
	clonedProperties["agent_type"] = updated
	clonedParameters["properties"] = clonedProperties
	definition.Parameters = clonedParameters
}

func (s *Session) delegateAgentTypeNames() []string {
	return s.delegatableAgentNames()
}

// withoutDelegateAllowance hides the delegation_allowance property when no legal
// grant lets the child delegate, so the model is not offered a parameter it
// cannot meaningfully set.
//
// It returns a definition whose property map is its OWN. The definition it is
// handed can be a copy of a published registration — Manager composition's is —
// and Registry.Get hands out the tool struct by value while Parameters is the
// registered map. A delete through that copy would edit the schema every other
// reader sees, including argument repair on the request being prepared.
func withoutDelegateAllowance(td llm.ToolDefinition) llm.ToolDefinition {
	properties, ok := td.Parameters["properties"].(map[string]any)
	if !ok {
		return td
	}
	if _, present := properties["delegation_allowance"]; !present {
		return td
	}
	clonedProperties := maps.Clone(properties)
	clonedParameters := maps.Clone(td.Parameters)
	if clonedProperties == nil || clonedParameters == nil {
		return td
	}
	delete(clonedProperties, "delegation_allowance")
	clonedParameters["properties"] = clonedProperties
	td.Parameters = clonedParameters
	return td
}

// sessionShellDefinition is the shell schema for this session's live
// environment: mode "detached" is advertised only when the environment reports
// it can disown a process (issue #4422). Both the advertised cache and the
// prompt's profile-definition comparison use it, so they cannot disagree.
// Callers run at construction time or hold s.mu, as rebuildToolDefsCache and
// the prompt render do; it reads s.env directly and must not call currentEnv.
func (s *Session) sessionShellDefinition() llm.ToolDefinition {
	return tool.DefShellWithDetach(shelltool.DetachSupported(s.env), s.canInstructTool("read_transcript"))
}

// sessionReadFileDefinition returns the read_file tool definition tailored to
// this session's active vision regime (Jesse's ruling on #6190).
//
// Regime 1 — Neither images nor PDFs run the side-channel (e.g. visionOff is
// true, or AgentName == "explorer", or VisionModel == "" and the active profile
// on the client's registry sees both "image/png" and "application/pdf" inline):
// vision_prompt is omitted from advertised properties and description.
//
// Regime 2 — Images are native inline, while PDFs use the side-channel (VisionModel
// == "" and active profile sees "image/png" inline but not "application/pdf" inline):
// vision_prompt is kept and scoped to PDFs in description and parameter text.
//
// Regime 3 — Side-channel active for both images and PDFs (VisionModel != "" and
// not off, or active profile does not see "image/png" inline): base DefReadFile().
//
// Callers hold s.mu or run at single-threaded init.
func (s *Session) sessionReadFileDefinition() llm.ToolDefinition {
	if s == nil {
		return tool.DefReadFile()
	}
	if s.cfg.AgentName == "explorer" {
		return tool.DefReadFileNativeVision()
	}
	visionSetting := strings.TrimSpace(s.cfg.VisionModel)
	if vision.Disabled(visionSetting) {
		return tool.DefReadFileNativeVision()
	}
	if visionSetting != "" {
		return tool.DefReadFile()
	}
	if s.profile == nil || s.client == nil || s.profile.Registry() != s.client.Registry() {
		return tool.DefReadFile()
	}
	seesImages := s.seesToolResultMediaLocked(s.profile, "image/png")
	seesPDFs := s.seesToolResultMediaLocked(s.profile, "application/pdf")
	if seesImages && seesPDFs {
		return tool.DefReadFileNativeVision()
	}
	if seesImages && !seesPDFs {
		return tool.DefReadFilePDFVisionOnly()
	}
	return tool.DefReadFile()
}

func (s *Session) profileWireToolDefs() []llm.ToolDefinition {
	nameMap := s.profile.ToolNameMap()
	defs := s.profile.ToolDefinitions()
	for i := range defs {
		// The profile's communicate definition is this session's result tool.
		// Present it under the configured name so the prompt's comparison with
		// the advertised set does not report the canonical name as an
		// unavailable provider tool when the result tool is renamed (issue #4906).
		if defs[i].Name == tool.DefaultResultToolName {
			defs[i].Name = s.resultToolName()
		}
		switch defs[i].Name {
		case "delegate":
			sandboxSchema := s.delegateSandboxSchemaForEnv(s.env)
			sandboxSchema.ModelDescription = s.delegateModelDescription
			defs[i] = tool.DefDelegateWithSandbox(s.delegateAgentTypeNames(), sandboxSchema)
		case "shell":
			defs[i] = s.sessionShellDefinition()
		case "read_file":
			defs[i] = s.sessionReadFileDefinition()
		case "memory_read":
			defs[i] = tool.MemoryDefinition(s.sessionReadFileDefinition(), "memory_read")
		}
		defs[i] = toolcatalog.WireToolDef(defs[i], nameMap, s.resultToolName())
	}
	return defs
}

// effectiveToolMode returns the session's active normalized tool mode.
func (s *Session) effectiveToolMode() toolcatalog.Mode {
	if s == nil {
		return toolcatalog.Hybrid
	}
	return toolcatalog.ParseMode(s.cfg.ToolMode)
}

// isCodeModeOnlySurfaceLocked reports whether this session actively serves the
// code_mode_only direct surface (ToolMode == code_mode_only and run_code is registered).
func (s *Session) isCodeModeOnlySurfaceLocked() bool {
	if s == nil || s.reg == nil {
		return false
	}
	if s.effectiveToolMode() != toolcatalog.CodeModeOnly {
		return false
	}
	return s.reg.Get("run_code") != nil
}

func (s *Session) isCodeModeOnlySurface() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isCodeModeOnlySurfaceLocked()
}

func (s *Session) isCodeModeOnlyDirectToolLocked(canonicalName string) bool {
	// update_goal is offered exactly while a goal is configured, and the
	// goal store is consulted only for it.
	if canonicalName == "update_goal" {
		return s.hasGoalConfigured()
	}
	return toolcatalog.IsDirectControlTool(canonicalName, s.resultToolName())
}

// preloadRulesLocked captures the facts the preload rule reads as they stand
// now. Caller holds s.mu.
func (s *Session) preloadRulesLocked() toolcatalog.PreloadRules {
	var nativeMemoryTools []string
	if !memoryNamespaceUnavailable(&s.cfg) {
		nativeMemoryTools = nativeMemoryToolNames
	}
	return toolcatalog.PreloadRules{
		AllPreloaded:       s.resultToolOwnsToolSearch() || s.isCodeModeOnlySurfaceLocked(),
		ResultToolName:     s.resultToolName(),
		CoreToolNames:      s.coreToolNames,
		ConfiguredPreloads: s.cfg.PreloadTools,
		InteractiveRoot:    s.isInteractiveRoot(),
		NativeMemoryTools:  nativeMemoryTools,
		JobToolsPreloaded:  s.hub.Enabled() || s.cfg.spawn.parentWatchGranted,
		PeerToolsPreloaded: s.hub.Enabled(),
	}
}

// isPreloadedToolLocked reports whether canonicalName is sent with its full
// schema upfront rather than deferred as a minimal stub: the rule belongs to
// toolcatalog.PreloadRules and reads this session's facts as they stand now.
func (s *Session) isPreloadedToolLocked(canonicalName string, nameMap map[string]string) bool {
	if s == nil {
		return true
	}
	return s.preloadRulesLocked().Preloads(canonicalName, nameMap)
}

// isDeferredToolLocked reports whether canonicalName is deferred to a minimal
// stub in req.Tools (with full schemas discoverable via tool_search and
// reactive disclosures) rather than preloaded upfront.
func (s *Session) isDeferredToolLocked(canonicalName string) bool {
	if s == nil {
		return false
	}
	return !s.isPreloadedToolLocked(canonicalName, s.toolNameMap())
}

func (s *Session) hasDeferredToolsLocked() bool {
	if s == nil {
		return false
	}
	return s.toolAdvert.HasDeferredTools()
}

func (s *Session) rebuildToolDefsCache() {
	if s == nil {
		return
	}
	if s.reg == nil {
		s.toolAdvert = s.toolAdvert.Cleared()
		return
	}
	advertised, deferredFull := s.composeToolAdvertisementLocked()
	s.toolAdvert = s.toolAdvert.Rebuilt(advertised, deferredFull)
}

// composeToolAdvertisementLocked composes the next tool advertisement from the
// current profile, MCP tools, and registry state without installing it.
// Caller holds s.mu.
func (s *Session) composeToolAdvertisementLocked() ([]llm.ToolDefinition, map[string]llm.ToolDefinition) {
	s.composeHubToolsLocked()
	registered := s.reg.RegisteredNames()

	// Profile tool definitions are canonical (e.g. "shell"); the registry is also
	// keyed by canonical names. Each registered profile tool is advertised in its
	// provider-visible wire form (provider-specific rename + intent param).
	var nameMap map[string]string // canonical → provider, may be nil
	var profileDefs []llm.ToolDefinition
	if s.profile != nil {
		nameMap = s.profile.ToolNameMap()
		profileDefs = s.profile.ToolDefinitions()
	}

	var defs []llm.ToolDefinition
	included := make(map[string]bool)
	for _, td := range profileDefs {
		if registered[td.Name] {
			// Manager composition already owns both the ordinary and hub branches.
			// Keep its parameters as well as its description on provider requests.
			// Composition writes the capability roster too, on every rebuild, so
			// there is one writer of this schema and nothing left to re-decorate
			// here.
			if s.hub.Enabled() && s.hub.HasOrdinary(td.Name) {
				td = s.reg.Get(td.Name).Definition
			}
			if td.Name == "delegate" {
				if !s.hub.Enabled() {
					td = s.delegateToolDefinition()
				}
				// When no legal grant lets the child delegate, delegation_allowance has
				// a single useful value — a no-op knob. Hide it so the model is not
				// offered a parameter it cannot meaningfully set.
				//
				// The delete runs on a CLONE. In Manager mode td is composition's
				// registered definition, whose Parameters map IS the registered one:
				// a delete through it would edit the schema argument repair and every
				// other reader see, on the very request this cache serves.
				if !canGrantDelegation(s.delegationAllowance) {
					td = withoutDelegateAllowance(td)
				}
				if !s.hub.Enabled() && s.delegationAllowance > 0 && s.reg != nil && s.reg.Get("delegate") != nil {
					regTool := s.reg.Get("delegate")
					regTool.Definition = td
					// The registry executor validates calls against regTool.Schema.
					// Remove the static enum from regTool's parameters so tests and runtime plugins
					// can add agents dynamically to s.plugins.agents without failing schema validation.
					if paramsJSON, err := json.Marshal(td.Parameters); err == nil {
						var regParams map[string]any
						if err := json.Unmarshal(paramsJSON, &regParams); err == nil {
							if props, ok := regParams["properties"].(map[string]any); ok {
								if agentTypeProp, ok := props["agent_type"].(map[string]any); ok {
									delete(agentTypeProp, "enum")
								}
							}
							regTool.Definition.Parameters = regParams
						}
					}
					regTool.Schema = nil
					_ = s.reg.Register(*regTool)
				}
			}
			switch td.Name {
			case "shell":
				td = s.sessionShellDefinition()
			case "read_file":
				td = s.sessionReadFileDefinition()
			case "memory_read":
				td = tool.MemoryDefinition(s.sessionReadFileDefinition(), "memory_read")
			case "job_list", "delegate_send":
				// Registration also decides whether the schema offers peers.
				td = s.reg.Get(td.Name).Definition
			default:
				// Registration builds descriptions that name the session's result
				// tool; the profile's copy names the default.
				td.Description = s.reg.Get(td.Name).Definition.Description
			}
			wire := td
			if mapped, ok := nameMap[td.Name]; ok {
				wire.Name = mapped
			}
			defs = append(defs, wire)
			included[td.Name] = true // canonical
			// Also track the provider-mapped name so loop 3 (registry tools)
			// won't add a registry tool whose canonical name collides with
			// another tool's provider-mapped wire name.
			included[wire.Name] = true
		}
	}
	mcpTools := s.mcp.ToolDefinitions()
	for _, td := range mcpTools {
		if registered[td.Name] && !included[td.Name] {
			defs = append(defs, td)
			included[td.Name] = true
		}
	}
	// Include any tools registered directly on the registry (e.g. approve/reject
	// on reviewer sessions) that weren't already covered by profile or MCP.
	for _, td := range s.reg.Definitions() {
		if included[td.Name] {
			continue
		}
		if td.Name == "tool_search" && !s.resultToolOwnsToolSearch() {
			continue
		}
		if td.Name == "run_code" && s.effectiveToolMode() == toolcatalog.Direct {
			continue
		}
		// Never expose both apply_patch and edit_file in the same session; both
		// stay registered in s.reg for mid-session model switching.
		if (td.Name == "apply_patch" && included["edit_file"]) || (td.Name == "edit_file" && included["apply_patch"]) {
			continue
		}
		if td.Name == "update_goal" && !s.hasGoalConfigured() {
			continue
		}
		switch td.Name {
		case "shell":
			// A profile that omits shell still gets the environment-aware
			// schema here rather than the registry's fully capable copy
			// (issue #4422).
			td = s.sessionShellDefinition()
		case "read_file":
			td = s.sessionReadFileDefinition()
		case "memory_read":
			td = tool.MemoryDefinition(s.sessionReadFileDefinition(), "memory_read")
		case "run_code":
			td = codemode.DefRunCodeForMode(s.isCodeModeOnlySurfaceLocked())
		}
		if s.hub.Enabled() && (td.Name == "job_list" || td.Name == "job_status") {
			if mapped, ok := nameMap[td.Name]; ok {
				td.Name = mapped
			}
		}
		defs = append(defs, toolcatalog.NormalizeRegistryToolDefinition(td))
		included[td.Name] = true
	}
	if s.isCodeModeOnlySurfaceLocked() {
		filtered := defs[:0]
		for _, td := range defs {
			canonical := toolcatalog.CanonicalName(td.Name, nameMap)
			if s.isCodeModeOnlyDirectToolLocked(canonical) {
				filtered = append(filtered, td)
			}
		}
		defs = filtered
	} else if s.partitionsMCPIntoRunCodeForDefs(defs, nameMap) {
		// In hybrid mode, connected MCP server tools are partitioned into
		// run_code (tools.<server>__<tool>) only when run_code is actually in
		// the session's tool catalog, so a delegate whose tool ceiling excludes
		// run_code keeps its authorized MCP tools directly callable.
		defs = toolcatalog.WithoutMCPTools(defs, nameMap, mcpTools)
	}
	// The registry holds what this session can call, by canonical name.
	canMessageDelegates := s.reg.Get("delegate_send") != nil
	rules := s.preloadRulesLocked()
	deferredFull := make(map[string]llm.ToolDefinition)
	for i := range defs {
		canonical := toolcatalog.CanonicalName(defs[i].Name, nameMap)
		if !rules.Preloads(canonical, nameMap) {
			full := defs[i]
			full.Name = canonical
			deferredFull[canonical] = toolcatalog.WireDeferredToolDef(full, nameMap)
			defs[i] = toolcatalog.DeferredStub(canonical, nameMap)
			continue
		}
		if toolcatalog.IsResultToolDefinition(canonical, defs[i].Name, rules.ResultToolName) {
			defs[i] = tool.WithoutIntentParameter(defs[i])
			if s.canAwaitAnswer() {
				defs[i] = tool.WithCommunicateAwaitAnswer(defs[i])
			}
			if s.reportsToParent() {
				defs[i] = tool.WithCommunicateDelegateUpdates(defs[i])
			}
			if canMessageDelegates {
				defs[i] = tool.WithCommunicateDelegatePointer(defs[i])
			}
		} else if canonical == startSessionToolName {
			defs[i] = tool.WithoutIntentParameter(defs[i])
		} else {
			// Same wire contract as wireToolDef: intent is required in the
			// advertised schema, optional in the registry's validation schema.
			defs[i] = tool.WithIntentParameterRequired(defs[i])
		}
	}
	if !s.resultToolOwnsToolSearch() {
		if len(deferredFull) == 0 {
			s.reg.Remove("tool_search")
		} else if s.ensureToolSearchRegisteredLocked() {
			if rt := s.reg.Get("tool_search"); rt != nil {
				defs = append(defs, tool.WithIntentParameterRequired(toolcatalog.NormalizeRegistryToolDefinition(rt.Definition)))
			}
		}
	}

	return defs, deferredFull
}

// partitionsMCPIntoRunCodeForDefs reports whether this session's hybrid mode
// partitions connected MCP server tools out of direct req.Tools into run_code,
// supplying the session's own facts to the rule. Caller holds s.mu or runs at
// single-threaded init.
func (s *Session) partitionsMCPIntoRunCodeForDefs(defs []llm.ToolDefinition, nameMap map[string]string) bool {
	return toolcatalog.PartitionsMCPIntoRunCode(defs, nameMap, s.codeMode.CanRunCode(), s.effectiveToolMode(), s.mcp.ToolDefinitions())
}

func (s *Session) hasGoalConfigured() bool {
	if s == nil {
		return false
	}
	return s.goal.HasConfigured()
}

const deferredSchemaNoticeHeading = toolcatalog.DeferredSchemaNoticeHeading

var skillDeferredToolGroups = toolcatalog.SkillDeferredToolGroups

type searchToolHost struct{ session *Session }

func (h searchToolHost) SearchSnapshot() toolcatalog.SearchSnapshot {
	return h.session.toolSearchSnapshot()
}

func (s *Session) toolSearchSnapshot() toolcatalog.SearchSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	nameMap := s.toolNameMap()
	maxChars, maxLines := s.toolSearchOutputLimitsLocked()
	return toolcatalog.SearchSnapshot{
		Advert:       s.toolAdvert,
		NameMap:      nameMap,
		MCPInRunCode: s.partitionsMCPIntoRunCodeForDefs(s.toolAdvert.Advertised, nameMap),
		MaxChars:     maxChars,
		MaxLines:     maxLines,
	}
}

func (s *Session) resultToolOwnsToolSearch() bool {
	return s != nil && s.resultToolName() == "tool_search"
}

func (s *Session) ensureToolSearchRegisteredLocked() bool {
	if s == nil || s.reg == nil || s.resultToolOwnsToolSearch() {
		return false
	}
	if slices.Contains(s.cfg.spawn.deniedToolNames, "tool_search") {
		s.reg.Remove("tool_search")
		return false
	}
	if s.reg.Get("tool_search") != nil {
		return true
	}
	register := func(reg *tool.Registry, rt tool.RegisteredTool) error {
		return reg.Register(rt)
	}
	if s.cfg.testOnly.registerTool != nil {
		register = s.cfg.testOnly.registerTool
	}
	if err := toolcatalog.RegisterSearch(s.reg, register, searchToolHost{session: s}); err != nil {
		return false
	}
	if lim, ok := s.cfg.ToolOutputLimits["tool_search"]; ok {
		s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"tool_search": lim})
	}
	return s.reg.Get("tool_search") != nil
}

func (s *Session) isDeferredTool(canonicalName string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isDeferredToolLocked(canonicalName)
}

// deferredToolDefinitionLocked returns the live provider-facing schema for an
// advertised deferred tool stub. Caller holds s.mu.
func (s *Session) deferredToolDefinitionLocked(name string) (llm.ToolDefinition, bool) {
	if s == nil {
		return llm.ToolDefinition{}, false
	}
	return s.toolAdvert.DeferredDefinition(name)
}

func (s *Session) toolSearchOutputLimitsLocked() (maxChars, maxLines int) {
	if rt := s.reg.Get("tool_search"); rt != nil {
		return rt.Limit.MaxChars, rt.Limit.MaxLines
	}
	lim := s.cfg.ToolOutputLimits["tool_search"]
	return lim.MaxChars, lim.MaxLines
}

func schemaKeysForPart(keys []string) *[]string {
	if len(keys) == 0 {
		return nil
	}
	return &keys
}

// missingDeferredSchemaLocked returns the exact rendered item and key if the
// current deferred definition needs delivery. Caller holds s.mu.
func (s *Session) missingDeferredSchemaLocked(canonical string) (string, string) {
	def, ok := s.deferredToolDefinitionLocked(canonical)
	if !ok {
		return "", ""
	}
	return toolcatalog.MissingSchema(canonical, def, s.inbox.PendingSchemaKeys(), s.history)
}

// automaticDeferredSchemaDisclosures selects the named tools whose current
// full definition is missing or stale in retained model context and not
// already queued. claimed deduplicates one combined notice across triggers.
func (s *Session) automaticDeferredSchemaDisclosures(names []string, claimed map[string]bool) ([]string, []string) {
	if s == nil || len(names) == 0 {
		return nil, nil
	}
	if claimed == nil {
		claimed = make(map[string]bool)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var items, keys []string
	for _, name := range names {
		if name == "" || claimed[name] {
			continue
		}
		claimed[name] = true
		if item, key := s.missingDeferredSchemaLocked(name); item != "" {
			items = append(items, item)
			keys = append(keys, key)
		}
	}
	return items, keys
}

func (s *Session) discloseAutomaticDeferredTools(leadNote string, names []string, claimed map[string]bool) (string, []string) {
	items, keys := s.automaticDeferredSchemaDisclosures(names, claimed)
	return toolcatalog.FormatDeferredToolItemsWithLead(leadNote, items), keys
}

// appendDelegateStarterKitDisclosure appends a machinery turn BEFORE the
// caller appends the delegate's first input, so the schemas of the deferred
// tools the input names, plus the starter kit, are already retained when the
// first model turn runs — and the assignment remains the newest user message
// a fresh delegate sees.
func (s *Session) appendDelegateStarterKitDisclosure(input string) {
	names := append([]string(nil), toolcatalog.DelegateStarterKitTools...)
	names = append(names, s.deferredToolNamesMentionedIn(input)...)
	items, keys := s.automaticDeferredSchemaDisclosures(names, nil)
	if len(items) == 0 {
		return
	}
	lead := toolcatalog.DelegateRevivalLead
	joined := strings.Join(items, ",")
	for _, name := range toolcatalog.DelegateStarterKitTools {
		if strings.Contains(joined, `"name":"`+name+`"`) {
			lead = toolcatalog.DelegateStarterKitLead
			break
		}
	}
	note := toolcatalog.FormatDeferredToolItemsWithLead(lead, items)
	s.appendKeyedNotificationTurn(note, keys, "delegate starter kit disclosure failed")
}

func (s *Session) deferredToolNamesMentionedIn(text string) []string {
	if s == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	s.mu.Lock()
	advert := s.toolAdvert
	s.mu.Unlock()
	return toolcatalog.MentionedDeferredTools(advert, text)
}

// A fold can remove turns carrying schema disclosures, so capture the tools
// before it runs. Caller holds s.mu.
func (s *Session) deferredToolsCalledOrDisclosedInLocked(history *[]schema.Turn) []string {
	if s == nil || history == nil {
		return nil
	}
	if !s.toolAdvert.HasDeferredTools() {
		return nil
	}
	return s.toolAdvert.DeferredToolsInHistory(*history, s.toolNameMap())
}

// appendFoldedSchemaRedisclosure appends the full schemas of deferred tools
// a fold may have made invisible as a machinery turn in resident history.
func (s *Session) appendFoldedSchemaRedisclosure(names []string) {
	if s == nil || len(names) == 0 {
		return
	}
	note, keys := s.discloseAutomaticDeferredTools(toolcatalog.FoldedSchemaRedisclosureLead, names, nil)
	if note == "" {
		return
	}
	s.appendKeyedNotificationTurn(note, keys, "post-compaction tool schema re-disclosure failed")
}

// appendKeyedNotificationTurn appends a machinery notification turn carrying
// keyed deferred-tool schema items directly to resident history, so the next
// request snapshot carries it — even one being prepared when the append lands.
func (s *Session) appendKeyedNotificationTurn(note string, keys []string, failLabel string) {
	msg := s.steeringMessageToLLM(steeringMessage{
		Text:                 note,
		Kind:                 events.SteeringKindNotification,
		SchemaDisclosureKeys: keys,
	})
	turn := schema.NewTurn(schema.TurnSteering, msg)
	turn.SteeringKind = events.SteeringKindNotification
	if err := s.appendTurnAfterTranscriptWrite(turn,
		func() error { return s.writeTranscriptSyncedLocked(turn) },
		func() { s.history = append(s.history, turn) },
	); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("%s: %v", failLabel, err)})
	}
}

// resolveToolRoundSchemas records explicit lookups before deciding whether
// sibling argument recoveries need to deliver another copy.
func (s *Session) resolveToolRoundSchemas(calls []llm.ToolCallData, results []tool.ExecResult) {
	if len(calls) == 0 || len(results) == 0 {
		return
	}
	batch := make(map[string]bool)
	s.mu.Lock()
	nameMap := s.toolNameMap()
	for i := range results {
		if i < len(calls) && !s.resultToolOwnsToolSearch() && !results[i].IsError && toolcatalog.CanonicalName(calls[i].Name, nameMap) == "tool_search" {
			results[i].SchemaDisclosureKeys = s.toolAdvert.SearchDisclosureKeys(results[i].Output, nameMap)
		}
		for _, key := range results[i].SchemaDisclosureKeys {
			batch[key] = true
		}
	}
	var steerItems, steerKeys []string
	for i := range min(len(calls), len(results)) {
		if !results[i].DeferredSchemaRecovery || results[i].CallID == "" {
			continue
		}
		steer := results[i].DeferredSchemaRecoverySteer
		results[i].DeferredSchemaRecovery = false
		item, key := s.missingDeferredSchemaLocked(toolcatalog.CanonicalName(calls[i].Name, nameMap))
		if item == "" || batch[key] {
			continue
		}
		batch[key] = true
		if steer {
			steerItems = append(steerItems, item)
			steerKeys = append(steerKeys, key)
			continue
		}
		notice := toolcatalog.FormatDeferredToolItemsWithLead("", []string{item})
		results[i].Output += "\n" + notice
		results[i].FullOutput += "\n" + notice
		results[i].SchemaDisclosureKeys = append(results[i].SchemaDisclosureKeys, key)
	}
	s.mu.Unlock()
	if len(steerItems) > 0 {
		notice := toolcatalog.FormatDeferredToolItemsWithLead("", steerItems)
		if err := s.steerKindWithSchemaKeys(notice, events.SteeringKindNotification, steerKeys); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("deferred tool schema disclosure failed: %v", err)})
		}
	}
}

func (s *Session) steerToolRoundSchemaDisclosures(d toolRoundDisclosures) {
	if s == nil || s.reg == nil {
		return
	}
	claimed := make(map[string]bool)
	var keys, blocks []string
	add := func(lead string, names []string) {
		if note, got := s.discloseAutomaticDeferredTools(lead, names, claimed); note != "" {
			keys = append(keys, got...)
			blocks = append(blocks, note)
		}
	}
	for _, skillName := range d.skillNames {
		add("", skillDeferredToolGroups[skillName])
	}
	var jobTools []string
	if d.needDelegateSend {
		jobTools = append(jobTools, "delegate_send")
	}
	if d.guideWants[0] {
		jobTools = append(jobTools, skillDeferredToolGroups[skill.RunningJobsSkillName]...)
	}
	if len(jobTools) > 0 {
		add(d.jobLeadNote, jobTools)
	}
	if d.needReadTranscript {
		add("", []string{"read_transcript"})
	}
	if len(blocks) == 0 {
		return
	}
	kind := events.SteeringKindTranscriptPointer
	if d.guideWants[0] || d.needDelegateSend || len(d.skillNames) > 0 {
		kind = events.SteeringKindNotification
	}
	if err := s.steerKindWithSchemaKeys(strings.Join(blocks, "\n"), kind, keys); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("deferred tool schema disclosure failed: %v", err)})
	}
}
