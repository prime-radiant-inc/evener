package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func detailedStatusMCPServers(s *Session) []mcpconfig.ServerInfo { return s.mcp.ServerInfos() }

// ToolInfo describes a registered tool and its source.
type ToolInfo struct {
	Name   string `json:"name"`   // e.g. "shell", "linear__search"
	Source string `json:"source"` // "core", "mcp:<server>", "provider", "custom"
}

// PluginInfo summarizes a loaded plugin.
type PluginInfo struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	SkillCount int    `json:"skill_count"`
	AgentCount int    `json:"agent_count"`
	HookCount  int    `json:"hook_count"`
	MCPCount   int    `json:"mcp_count"`
}

// JobStatusInfo describes an active or recent job.
type JobStatusInfo struct {
	JobID            string `json:"job_id"`
	JobType          string `json:"job_type"`
	Status           string `json:"status"`
	Reason           string `json:"reason,omitempty"`
	ExhaustionBudget string `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit  int    `json:"exhaustion_limit,omitempty"`
	Resumable        *bool  `json:"resumable,omitempty"`
	TranscriptRef    string `json:"transcript_ref,omitempty"`
	OutputBytes      int64  `json:"output_bytes"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	Command          string `json:"command,omitempty"`
	Intent           string `json:"intent,omitempty"`
	Task             string `json:"task,omitempty"`
}

// WatchCadenceInfo is one trigger cadence on a live watch. Kind is one of
// "after" (one-shot timer), "every" (repeating timer), "progress" (progress
// interval), "output" (output match), or "events" (session/job event watch).
// Seconds carries the interval for the timer and progress kinds and is zero
// for output and event watches. A config's trigger sources are orthogonal, so
// a single watch can carry more than one cadence.
type WatchCadenceInfo struct {
	Kind    string  `json:"kind"`
	Seconds float64 `json:"seconds,omitempty"`
	// DerivedNextFireAt is the next instant this clock-driven cadence is expected
	// to fire, derived from data the daemon already holds: the install instant
	// and the newest CLOCK fire (a repeating cadence advances from whichever of
	// the two is later; a one-shot from the install instant alone). The delivery
	// ring is display-only and is deliberately not consulted, because it mixes
	// every delivery kind and an output match would move a progress cadence's
	// date. It is an approximation: the runtime keeps a ticker the scheduler can
	// delay, so the real fire can slide later. Absent for output and event
	// cadences, which have no schedule.
	DerivedNextFireAt string `json:"derived_next_fire_at,omitempty"`
	// Every is the fire-every-Nth-matching-event throttle on an "events"
	// cadence; zero (absent) means fire on every matching event. Only the
	// events kind sets it, and only a watch with a single concrete event kind
	// can carry one (validateWatchEventArgs), so it is zero for every other
	// kind and for a wildcard event watch.
	Every int `json:"every,omitempty"`
	// Filter is the events-kind watch's event filter rendered exactly the way
	// watchConditionSummary renders it for the model (e.g. "tool_name=Bash,
	// status=error"); empty (absent) when the watch filters nothing or is a
	// non-events cadence. It is a display string, not a structured filter:
	// keeping it in the prose summary's own vocabulary means the wire and the
	// model can never disagree about what the filter names.
	Filter string `json:"filter,omitempty"`
}

// WatchStatusInfo describes one live watch with structured fields, so a
// consumer can render its note and cadence without parsing the
// watchConditionSummary prose that job_list hands the model. It is the
// structured sibling of watchListEntry; formatWatchStatuses projects it from
// live snapshots collected under the same lock and visibility predicate.
type WatchStatusInfo struct {
	ID             string             `json:"id"`
	Source         string             `json:"source"`
	Target         string             `json:"target,omitempty"`
	SendTo         string             `json:"send_to,omitempty"`
	Note           string             `json:"note,omitempty"`
	Cadence        []WatchCadenceInfo `json:"cadence,omitempty"`
	OutputMatch    string             `json:"output_match,omitempty"`
	Events         []string           `json:"events,omitempty"`
	WildcardEvents bool               `json:"wildcard_events,omitempty"`
	Deliveries     int                `json:"deliveries"`
	// DeliveryTimes is the bounded, oldest-first ring of this watch's most
	// recent delivery instants, formatted like CreatedAt. Nil (and omitted)
	// when the watch has not delivered.
	DeliveryTimes []string `json:"delivery_times,omitempty"`
	CreatedAt     string   `json:"created_at"`
	// Active is false for a one-shot that has already delivered its single
	// fire and is only awaiting durable teardown (firedPendingEnd); every
	// other live config is armed.
	Active bool `json:"active"`
	// EndReason is empty for a live config; only ended watches carry one.
	EndReason string `json:"end_reason,omitempty"`
}

// DelegateStatusInfo is the stable delegate read model exposed by
// DetailedStatus. AppWire maps these values into EvenerDelegateInfo without
// deriving them from Jobs.
type DelegateStatusInfo struct {
	RunGeneration       uint64                       `json:"run_generation"`
	DelegateID          string                       `json:"delegate_id"`
	OwnerSessionID      string                       `json:"owner_session_id"`
	RootSessionID       string                       `json:"root_session_id"`
	ChildSessionID      string                       `json:"child_session_id"`
	TranscriptRef       string                       `json:"transcript_ref"`
	ParentDelegateID    string                       `json:"parent_delegate_id,omitempty"`
	Type                string                       `json:"type"`
	Lifecycle           string                       `json:"lifecycle"`
	Phase               string                       `json:"phase"`
	Status              string                       `json:"status"`
	Outcome             string                       `json:"outcome,omitempty"`
	Reason              string                       `json:"reason,omitempty"`
	Error               string                       `json:"error,omitempty"`
	Terminal            bool                         `json:"terminal,omitempty"`
	Resumable           bool                         `json:"resumable"`
	NeedsAttention      bool                         `json:"needs_attention"`
	NotResumableReason  string                       `json:"not_resumable_reason,omitempty"`
	ProjectionRevision  uint64                       `json:"projection_revision"`
	Task                string                       `json:"task,omitempty"`
	Description         string                       `json:"description,omitempty"`
	AgentType           string                       `json:"agent_type,omitempty"`
	RequestedModel      string                       `json:"requested_model,omitempty"`
	ResolvedProfileID   string                       `json:"resolved_profile_id,omitempty"`
	ResolvedModel       string                       `json:"resolved_model,omitempty"`
	Model               string                       `json:"model,omitempty"`
	ReasoningEffort     string                       `json:"reasoning_effort,omitempty"`
	OriginTurnID        string                       `json:"origin_turn_id,omitempty"`
	OriginToolCallID    string                       `json:"origin_tool_call_id,omitempty"`
	OriginItemID        string                       `json:"origin_item_id,omitempty"`
	RunStartedAt        string                       `json:"run_started_at,omitempty"`
	RunEndedAt          string                       `json:"run_ended_at,omitempty"`
	LatestActivityAt    string                       `json:"latest_activity_at,omitempty"`
	LatestIntent        string                       `json:"latest_intent,omitempty"`
	RunningForMS        *int64                       `json:"running_for_ms,omitempty"`
	QuietForMS          *int64                       `json:"quiet_for_ms,omitempty"`
	DurationMS          *int64                       `json:"duration_ms,omitempty"`
	PacketKind          string                       `json:"packet_kind,omitempty"`
	Message             json.RawMessage              `json:"message,omitempty"`
	StructuredResult    json.RawMessage              `json:"structured_result,omitempty"`
	StructuredValid     *bool                        `json:"structured_result_valid,omitempty"`
	StructuredReason    string                       `json:"structured_result_reason,omitempty"`
	Warnings            []string                     `json:"warnings,omitempty"`
	Diagnostics         []string                     `json:"diagnostics,omitempty"`
	ExhaustionBudget    string                       `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit     int                          `json:"exhaustion_limit,omitempty"`
	ExhaustionResumable *bool                        `json:"exhaustion_resumable,omitempty"`
	DelegationAllowance int                          `json:"delegation_allowance,omitempty"`
	ParentWatchGranted  bool                         `json:"parent_watch_granted,omitempty"`
	Usage               *appwire.EvenerUsage         `json:"usage,omitempty"`
	Worktree            *appwire.JobActivityWorktree `json:"worktree,omitempty"`
}

// AppwireInfo maps the delegate read model onto the AppWire row. The row owns
// its pointers and slices, so callers may keep or mutate it independently of
// the status it came from.
func (d DelegateStatusInfo) AppwireInfo() appwire.EvenerDelegateInfo {
	return appwire.EvenerDelegateInfo{
		DelegateID: d.DelegateID, RunGeneration: d.RunGeneration, OwnerSessionID: d.OwnerSessionID, RootSessionID: d.RootSessionID,
		ChildSessionID: d.ChildSessionID, ChildRef: bucketref.RefFor("", d.ChildSessionID), TranscriptRef: d.TranscriptRef, ParentDelegateID: d.ParentDelegateID,
		Type: d.Type, Lifecycle: d.Lifecycle, Phase: d.Phase, Status: d.Status,
		Outcome: d.Outcome, Reason: d.Reason, Error: d.Error, Terminal: d.Terminal, Resumable: d.Resumable, NeedsAttention: d.NeedsAttention,
		NotResumableReason: d.NotResumableReason, ProjectionRevision: d.ProjectionRevision,
		Task: d.Task, Description: d.Description, AgentType: d.AgentType, RequestedModel: d.RequestedModel,
		ResolvedProfileID: d.ResolvedProfileID, ResolvedModel: d.ResolvedModel, Model: d.Model,
		ReasoningEffort: d.ReasoningEffort, OriginTurnID: d.OriginTurnID, OriginToolCallID: d.OriginToolCallID,
		OriginItemID: d.OriginItemID, RunStartedAt: d.RunStartedAt, RunEndedAt: d.RunEndedAt,
		LatestActivityAt: d.LatestActivityAt, LatestIntent: d.LatestIntent, RunningForMS: appwire.ClonePointer(d.RunningForMS),
		QuietForMS: appwire.ClonePointer(d.QuietForMS), DurationMS: appwire.ClonePointer(d.DurationMS), PacketKind: d.PacketKind,
		Message: append(json.RawMessage(nil), d.Message...), StructuredResult: append(json.RawMessage(nil), d.StructuredResult...),
		StructuredValid: appwire.ClonePointer(d.StructuredValid), StructuredReason: d.StructuredReason,
		Warnings: append([]string(nil), d.Warnings...), Diagnostics: append([]string(nil), d.Diagnostics...),
		ExhaustionBudget: d.ExhaustionBudget, ExhaustionLimit: d.ExhaustionLimit,
		ExhaustionResumable: appwire.ClonePointer(d.ExhaustionResumable), DelegationAllowance: d.DelegationAllowance,
		ParentWatchGranted: d.ParentWatchGranted,
		Usage:              appwire.ClonePointer(d.Usage), Worktree: appwire.ClonePointer(d.Worktree),
	}
}

// HookEventStatus describes a single hook event's registration state and
// compatibility tier for typed diagnostics.
// Tier: Supported=true events are "claude-compatible-subset";
// Supported=false events are "reserved-placeholder" (recognized by evener but
// not yet fired). The Tier field carries the exact label from plugin.EventTier.
type HookEventStatus struct {
	Event     plugin.HookEvent `json:"event"`
	Count     int              `json:"count"`
	Tier      string           `json:"tier,omitempty"`
	Supported bool             `json:"supported"`
}

// DetailedStatus captures the full session configuration for typed diagnostics.
type DetailedStatus struct {
	Commands         []appwire.CommandDescriptor `json:"commands,omitzero"`
	SkillCatalog     []skill.Descriptor          `json:"skill_catalog,omitempty"`
	SkillDiagnostics []skill.Diagnostic          `json:"skill_diagnostics,omitempty"`
	Tools            []ToolInfo                  `json:"tools,omitempty"`   // every callable tool and its source
	MCP              []mcpconfig.ServerInfo      `json:"mcp,omitempty"`     // connected MCP servers
	Skills           []skill.SkillMeta           `json:"skills,omitempty"`  // discovered skills, sorted by name
	Plugins          []PluginInfo                `json:"plugins,omitempty"` // loaded plugins
	// HookEvents lists all registered hook events (supported) plus any
	// recognized-but-unsupported events declared by loaded plugins.
	HookEvents []HookEventStatus    `json:"hook_events,omitempty"`
	Jobs       []JobStatusInfo      `json:"jobs,omitempty"` // active and recent jobs
	Delegates  []DelegateStatusInfo `json:"delegates,omitempty"`
	Watches    []WatchStatusInfo    `json:"watches,omitempty"` // live watches visible to this session
	Agents     []string             `json:"agents,omitempty"`  // public agent names
	// TurnSlots reports live delegate turn-slot occupancy while any
	// delegate-turn or drive slot is held; nil when idle.
	TurnSlots *turnSlotOccupancy `json:"turn_slots,omitempty"`
}

func (s *Session) mcpServerInfos() []mcpconfig.ServerInfo {
	if !s.mcp.HasManager() {
		return nil
	}
	return detailedStatusMCPServers(s)
}

// availableToolNamesLocked returns the canonical names of tools this session
// can call: tools advertised directly (including deferred tools offered through
// tool_search) and, when run_code is advertised, registered tools its nested
// bridge can invoke. Caller holds s.mu.
func (s *Session) availableToolNamesLocked() map[string]bool {
	if s == nil || s.reg == nil {
		return map[string]bool{}
	}
	if len(s.toolAdvert.Advertised) == 0 {
		return s.reg.RegisteredNames()
	}
	nameMap := s.toolNameMap()
	available := make(map[string]bool, len(s.toolAdvert.Advertised))
	runCodeAdvertised := false
	for _, def := range s.toolAdvert.Advertised {
		canonical := toolcatalog.CanonicalName(def.Name, nameMap)
		if canonical == "" {
			continue
		}
		available[canonical] = true
		if canonical == "run_code" {
			runCodeAdvertised = true
		}
	}
	if !runCodeAdvertised {
		return available
	}
	resultTool := s.resultToolName()
	for name := range s.reg.RegisteredNames() {
		if !codemode.IsForbiddenTool(name, resultTool) {
			available[name] = true
		}
	}
	return available
}

// registeredToolInfos returns every callable tool and its source: core for the
// session's built-in set, mcp:<server> for an MCP-provided tool, and custom for
// anything else. Both DetailedStatus and a subagent's session-start event read
// the same inventory.
func (s *Session) registeredToolInfos(servers []mcpconfig.ServerInfo) []ToolInfo {
	mcpToolServer := map[string]string{}
	for _, srv := range servers {
		for _, toolName := range srv.Tools {
			mcpToolServer[toolName] = srv.Name
		}
	}
	s.mu.Lock()
	available := s.availableToolNamesLocked()
	s.mu.Unlock()
	nativeWebSearch := s.providerNativeWebSearchEnabled(s.currentProfile())
	var out []ToolInfo
	for _, name := range s.reg.Names() {
		if !available[name] || (nativeWebSearch && name == "web_search") {
			continue
		}
		source := "custom"
		if s.coreToolNames[name] {
			source = "core"
		} else if srv, ok := mcpToolServer[name]; ok {
			source = "mcp:" + srv
		}
		out = append(out, ToolInfo{Name: name, Source: source})
	}
	if nativeWebSearch {
		out = append(out, ToolInfo{Name: "web_search", Source: "provider"})
	}
	slices.SortFunc(out, func(a, b ToolInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// DetailedStatus builds a snapshot of the session's loaded tools, MCP servers,
// skills, plugins, hooks, jobs, and public agent names.
func (s *Session) DetailedStatus() DetailedStatus {
	ds := DetailedStatus{Plugins: make([]PluginInfo, 0), Commands: make([]appwire.CommandDescriptor, 0, len(s.plugins.commands))}
	now := s.sclock().Now().UTC()
	// Loaded winners, not a fresh filesystem scan: completion advertises exactly
	// the inventory this session resolves when it consumes a selected name.
	names := slices.Sorted(maps.Keys(s.plugins.commands))
	for _, name := range names {
		cmd := s.plugins.commands[name]
		ds.Commands = append(ds.Commands, appwire.CommandDescriptor{
			Name: cmd.Name, PluginName: cmd.PluginName, Description: cmd.Description,
			ArgumentHint: cmd.ArgumentHint, Source: cmd.Source,
		})
	}

	ds.MCP = s.mcpServerInfos()
	ds.Tools = s.registeredToolInfos(ds.MCP)

	// Inspection retains every winner; completion uses only the user view, and
	// only for skills this session can actually load (a session without the
	// memory save tools does not offer the gardening-memory completion).
	ds.SkillCatalog = s.skills.Catalog().InspectionEntries()
	for _, descriptor := range ds.SkillCatalog {
		if descriptor.Unavailable || !descriptor.Controls.UserInvocable || !s.skillAvailableToSession(descriptor.CatalogName) {
			continue
		}
		meta := descriptor.Meta
		meta.Name, meta.Dir, meta.SkillFile = descriptor.CatalogName, "", ""
		ds.Skills = append(ds.Skills, meta)
	}
	ds.SkillDiagnostics = append([]skill.Diagnostic(nil), s.skills.Catalog().Diagnostics...)

	// Plugins.
	for _, p := range s.plugins.loaded {
		hookCount := 0
		for _, hooks := range p.Hooks {
			hookCount += len(hooks)
		}
		ds.Plugins = append(ds.Plugins, PluginInfo{
			Name:       p.Manifest.Name,
			Version:    p.Manifest.Version,
			SkillCount: len(p.Skills),
			AgentCount: len(p.Agents),
			HookCount:  hookCount,
			MCPCount:   len(p.MCPConfigs),
		})
	}

	// HookEvents supported entries count only hooks that can ACTUALLY run:
	// hooks with an unsupported handler type or an invalid matcher are
	// dispatch-time dead and surface as load warnings, not as active hooks.
	if s.hookRunner != nil {
		for event, count := range s.hookRunner.SupportedSummary() {
			ds.HookEvents = append(ds.HookEvents, HookEventStatus{
				Event:     event,
				Count:     count,
				Tier:      plugin.EventTier(event),
				Supported: true,
			})
		}
	}
	// Append recognized-but-unsupported events (declared by plugins but not
	// fired by evener). These have Count=0 and Tier="reserved-placeholder".
	for event := range s.plugins.unsupportedHookEvents {
		ds.HookEvents = append(ds.HookEvents, HookEventStatus{
			Event:     event,
			Count:     0,
			Tier:      plugin.EventTier(event),
			Supported: false,
		})
	}
	// Sort HookEvents by event name for deterministic output.
	slices.SortFunc(ds.HookEvents, func(a, b HookEventStatus) int { return cmp.Compare(a.Event, b.Event) })

	// Jobs.
	if s.jobManager != nil {
		ds.Jobs = projectJobStatusInfos(s.jobManager.listing().StatusJobs())
		// This manager's own rows only. Aggregating descendants here would reach
		// into other sessions' job-manager locks from inside the envelope-sampling
		// surface, which the sampling contract forbids (status.go:
		// a sampled method may take this session's mu and nothing else -- the event
		// bridge calls it, and a manager lock held across an emit would then block
		// event consumption). The receiver rollup -- a watch armed on a descendant's
		// job, held in that descendant's manager -- is sampled by the thread LIST
		// path instead (Session.LiveWatchRowsForSessions), which runs off the bridge
		// and merges onto each row; this envelope facet carries what the session
		// itself owns.
		ds.Watches = formatWatchStatuses(s.jobManager.visibleWatchConfigSnapshots(s.ID()))
	}
	if s.delegateController != nil {
		ds.Delegates = s.delegateController.sessionSubtreeStatuses(now, s.ID())
	}

	// Plugin agent names (sorted).
	for name := range s.plugins.agents {
		ds.Agents = append(ds.Agents, name)
	}
	slices.Sort(ds.Agents)

	ds.TurnSlots = turnSlotOccupancyOf(s)

	return ds
}

// SessionOwnsDelegate verifies a direct parent-child edge in the root-owned
// delegate journal without projecting transcript attention.
func SessionOwnsDelegate(ctx context.Context, stateDir, parentSessionID, childSessionID string) (bool, error) {
	if err := schema.ValidateSessionID(parentSessionID); err != nil {
		return false, err
	}
	if err := schema.ValidateSessionID(childSessionID); err != nil {
		return false, err
	}
	meta, err := schema.LoadSessionMeta(stateDir, parentSessionID)
	if err != nil {
		return false, err
	}
	rootID := activityRootIDFromMeta(parentSessionID, meta)
	if err := schema.ValidateSessionID(rootID); err != nil {
		return false, err
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	result, err := historicalDelegateFoldCache.Load(ctx, path, scanDelegateJournal)
	if err != nil {
		return false, err
	}
	parentDelegateID := ""
	parentFound := parentSessionID == rootID
	if !parentFound {
		for delegateID, aggregate := range result.State {
			if aggregate != nil && aggregate.Descriptor.OwnerSessionID == rootID && aggregate.Descriptor.ChildSessionID == parentSessionID {
				parentDelegateID, parentFound = delegateID, true
				break
			}
		}
	}
	for _, aggregate := range result.State {
		if parentFound && aggregate != nil && aggregate.Descriptor.OwnerSessionID == rootID &&
			aggregate.Descriptor.ChildSessionID == childSessionID && aggregate.Descriptor.ParentDelegateID == parentDelegateID {
			return true, nil
		}
	}
	if result.TornTail {
		return false, fmt.Errorf("delegate ownership journal has an incomplete trailing batch: %s", path)
	}
	return false, nil
}

// SessionOwnedDelegateIDs reads the session's subtree in the root-owned
// delegate journal without loading transcripts. Fork provenance is not ownership.
// ctx is checked before the journal fold and again after the in-memory subtree
// walk, so a cancellation during either is returned instead of a result.
func SessionOwnedDelegateIDs(ctx context.Context, stateDir, sessionID string) ([]string, error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	rootID := sessionID
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err == nil {
		rootID = activityRootIDFromMeta(sessionID, meta)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := schema.ValidateSessionID(rootID); err != nil {
		return nil, err
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	result, err := historicalDelegateFoldCache.Load(ctx, path, scanDelegateJournal)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Committed descriptors remain ownership evidence after interrupted writes.
	// A killed daemon may leave an incomplete trailing batch; it is not replayed.
	// Only rows the root owns count, so a row outside that ownership, and any
	// row whose parentage runs through one, is in no session's subtree here.
	rootOwned := make(delegatestore.State, len(result.State))
	for delegateID, aggregate := range result.State {
		if aggregate != nil && aggregate.Descriptor.OwnerSessionID == rootID {
			rootOwned[delegateID] = aggregate
		}
	}
	owners := activityquery.SubtreeOwners(rootOwned, sessionID)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// activityquery.SubtreeOwners seeds the walk with sessionID; the caller asks only
	// for the sessions below it.
	delete(owners, sessionID)
	out := make([]string, 0, len(owners))
	for id := range owners {
		if err := schema.ValidateSessionID(id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// LoadSessionDelegateStatus projects a cold session's stable delegate rows
// from the root journal without constructing a Session or opening an
// append-capable store. meta is the metadata the caller already decoded for
// sessionID; it carries the activity root, so the projection never reopens
// meta.json. ctx is checked between decoded delegate-journal records the same
// way the job-activity tree loader's scans are; pass context.Background() when
// no request-scoped context is available.
func LoadSessionDelegateStatus(ctx context.Context, stateDir, sessionID string, meta schema.SessionMeta) ([]DelegateStatusInfo, []string, error) {
	rootID := activityRootIDFromMeta(sessionID, meta)
	rows, diagnostics, err := loadHistoricalStableActivityWithAttention(ctx, stateDir, rootID, sessionID)
	if err != nil {
		return nil, nil, err
	}
	ids := slices.Sorted(maps.Keys(rows))
	out := make([]DelegateStatusInfo, 0, len(ids))
	now := time.Now().UTC()
	for _, id := range ids {
		out = append(out, delegateStatusInfoFromSnapshot(now, rootID, rows[id]))
	}
	return out, diagnostics, nil
}

func delegateStatusInfoFromSnapshot(now time.Time, rootID string, row delegateSnapshot) DelegateStatusInfo {
	return delegateStatusInfo(now, rootID, row, false)
}

// delegateFrameStatusInfo is the status a pushed `evener/delegate/updated`
// frame carries. Like the activity read, it omits the usage and worktree of a
// terminal packet whose metadata runs past the payload cap and never parses such
// a document; a diagnostics status is not that frame, so it keeps them.
func delegateFrameStatusInfo(now time.Time, rootID string, row delegateSnapshot) DelegateStatusInfo {
	out := delegateStatusInfo(now, rootID, row, true)
	if !delegateRunTerminal(row.lastOutcome, row.currentRunOpen) {
		out.Outcome = ""
		out.Reason = ""
		out.Error = ""
		out.RunEndedAt = ""
		out.Terminal = false
	}
	return out
}

// delegateStatusInfo shares the terminal packet's report with row, so both are
// read-only.
func delegateStatusInfo(now time.Time, rootID string, row delegateSnapshot, boundedMetadata bool) DelegateStatusInfo {
	descriptor := row.descriptor
	timing := projectDelegateStatus(now, row)
	out := DelegateStatusInfo{
		DelegateID:          row.id,
		RunGeneration:       row.generation,
		OwnerSessionID:      descriptor.OwnerSessionID,
		RootSessionID:       rootID,
		ChildSessionID:      descriptor.ChildSessionID,
		TranscriptRef:       descriptor.TranscriptRef,
		ParentDelegateID:    descriptor.ParentDelegateID,
		Type:                "delegate",
		Lifecycle:           string(row.lifecycle),
		Phase:               string(row.phase),
		Status:              string(row.lifecycle),
		Resumable:           row.resumable,
		NeedsAttention:      row.needsAttention,
		NotResumableReason:  row.notResumableReason,
		ProjectionRevision:  row.revision,
		Task:                descriptor.Task,
		Description:         descriptor.Description,
		AgentType:           descriptor.AgentType,
		RequestedModel:      descriptor.RequestedModel,
		ResolvedProfileID:   descriptor.ResolvedProfileID,
		ResolvedModel:       descriptor.ResolvedModel,
		Model:               descriptor.ResolvedModel,
		ReasoningEffort:     descriptor.Config.ReasoningEffort,
		OriginTurnID:        descriptor.OriginTurnID,
		OriginToolCallID:    descriptor.OriginToolCallID,
		OriginItemID:        descriptor.OriginItemID,
		RunStartedAt:        timing.RunStartedAt,
		LatestActivityAt:    timing.LatestActivityAt,
		LatestIntent:        row.latestIntent,
		RunningForMS:        appwire.ClonePointer(timing.RunningForMS),
		QuietForMS:          appwire.ClonePointer(timing.QuietForMS),
		DurationMS:          appwire.ClonePointer(timing.DurationMS),
		DelegationAllowance: descriptor.DelegationAllowance,
		ParentWatchGranted:  descriptor.ParentWatchGranted,
		Diagnostics:         row.diagnostics,
	}
	if row.lastOutcome != nil {
		out.Outcome = string(row.lastOutcome.Status)
		out.Reason = row.lastOutcome.Reason
		out.Error = row.lastOutcome.Error
		out.Terminal = delegateRunTerminal(row.lastOutcome, row.currentRunOpen)
		if !row.lastOutcome.EndedAt.IsZero() {
			out.RunEndedAt = row.lastOutcome.EndedAt.UTC().Format(time.RFC3339Nano)
		}
		out.ExhaustionBudget = string(row.lastOutcome.ExhaustionBudget)
		out.ExhaustionLimit = row.lastOutcome.ExhaustionLimit
		out.ExhaustionResumable = appwire.ClonePointer(row.lastOutcome.Resumable)
	}
	if packet := row.latestPacket; packet != nil {
		out.PacketKind = string(packet.Kind)
		out.Message = packet.Message
		out.StructuredResult = packet.StructuredResult
		out.StructuredValid = appwire.ClonePointer(packet.StructuredResultValid)
		out.StructuredReason = packet.StructuredResultReason
		out.Warnings = packet.Warnings
		// The activity read bounds the payload with the same helper, so a pushed
		// frame omits the same usage and worktree -- and, like the read, never
		// parses an oversized document at all. Detailed status asks for a
		// diagnostics projection and keeps the whole payload.
		payload := packet.Metadata
		if boundedMetadata {
			payload = boundActivityDelegatePayload(payload)
		}
		if len(payload) != 0 {
			var metadata delegateTerminalPacketMetadata
			if err := json.Unmarshal(payload, &metadata); err != nil {
				out.Diagnostics = append(out.Diagnostics, "delegate terminal metadata is invalid")
			} else {
				out.Usage = activityUsageFromCumulative(metadata.CumulativeUsage)
				if metadata.Worktree != nil {
					out.Worktree = &appwire.JobActivityWorktree{
						Path: metadata.Worktree.Path, Branch: metadata.Worktree.Branch,
						HeadSHA: metadata.Worktree.HeadSHA, Ahead: metadata.Worktree.Ahead, Dirty: metadata.Worktree.Dirty,
					}
				}
			}
		}
	}
	return out
}

func delegateUpdatedDataFromStatus(info DelegateStatusInfo) events.DelegateUpdatedData {
	out := events.DelegateUpdatedData{
		DelegateID: info.DelegateID, OwnerSessionID: info.OwnerSessionID, RootSessionID: info.RootSessionID,
		ChildSessionID: info.ChildSessionID, ChildRef: bucketref.RefFor("", info.ChildSessionID), TranscriptRef: info.TranscriptRef, ParentDelegateID: info.ParentDelegateID,
		Type: info.Type, Lifecycle: info.Lifecycle, Phase: info.Phase, Status: info.Status, Outcome: info.Outcome,
		Reason: info.Reason, Error: info.Error, Terminal: info.Terminal, Resumable: info.Resumable, NeedsAttention: info.NeedsAttention, NotResumableReason: info.NotResumableReason,
		RunGeneration: info.RunGeneration, ProjectionRevision: info.ProjectionRevision, Task: info.Task, Description: info.Description, AgentType: info.AgentType,
		RequestedModel: info.RequestedModel, ResolvedProfileID: info.ResolvedProfileID, ResolvedModel: info.ResolvedModel,
		Model: info.Model, ReasoningEffort: info.ReasoningEffort, OriginTurnID: info.OriginTurnID,
		OriginToolCallID: info.OriginToolCallID, OriginItemID: info.OriginItemID, RunStartedAt: info.RunStartedAt,
		RunEndedAt: info.RunEndedAt, LatestActivityAt: info.LatestActivityAt, RunningForMS: appwire.ClonePointer(info.RunningForMS),
		LatestIntent: info.LatestIntent,
		QuietForMS:   appwire.ClonePointer(info.QuietForMS), DurationMS: appwire.ClonePointer(info.DurationMS), PacketKind: info.PacketKind,
		Message: append(json.RawMessage(nil), info.Message...), StructuredResult: append(json.RawMessage(nil), info.StructuredResult...),
		StructuredValid: appwire.ClonePointer(info.StructuredValid), StructuredReason: info.StructuredReason,
		Warnings: append([]string(nil), info.Warnings...), Diagnostics: append([]string(nil), info.Diagnostics...),
		ExhaustionBudget: info.ExhaustionBudget, ExhaustionLimit: info.ExhaustionLimit,
		ExhaustionResumable: appwire.ClonePointer(info.ExhaustionResumable), DelegationAllowance: info.DelegationAllowance,
		ParentWatchGranted: info.ParentWatchGranted,
	}
	if info.Usage != nil {
		out.Usage = &events.DelegateUsageData{
			InputTokens: info.Usage.InputTokens, OutputTokens: info.Usage.OutputTokens,
			CacheReadTokens: info.Usage.CacheReadTokens, TotalTokens: info.Usage.TotalTokens,
		}
	}
	if info.Worktree != nil {
		out.Worktree = &events.DelegateWorktreeData{
			Path: info.Worktree.Path, Branch: info.Worktree.Branch, HeadSHA: info.Worktree.HeadSHA,
			Ahead: info.Worktree.Ahead, Dirty: info.Worktree.Dirty,
		}
	}
	return out
}

// observeRunningJob reads the activity fields and output length together.
// A run before its durable start is not observable.
func (jm *jobManager) observeRunningJob(jobID, ownerRef string) (appwire.JobActivityJob, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil || !run.DurableStarted {
		return appwire.JobActivityJob{}, false
	}
	row := jobview.ActivityJob(run.Rec, ownerRef)
	if run.Output != nil {
		row.OutputBytes = run.Output.Len()
		row.HasOutput = row.OutputBytes > 0 || row.HasOutput
	}
	return row, true
}

func projectJobStatusInfos(records []*jobstore.JobRecord) []JobStatusInfo {
	jobs := make([]JobStatusInfo, 0, len(records))
	for _, rec := range records {
		jobs = append(jobs, JobStatusInfo{
			JobID:            rec.JobID,
			JobType:          string(rec.Type),
			Status:           string(rec.Status),
			Reason:           rec.Reason,
			ExhaustionBudget: rec.ExhaustionBudget,
			ExhaustionLimit:  rec.ExhaustionLimit,
			TranscriptRef:    jobstore.JobTranscriptRef(rec),
			OutputBytes:      rec.OutputBytes,
			ExitCode:         rec.ExitCode,
			Command:          rec.Command,
			Intent:           rec.Intent,
			Task:             rec.Task,
		})
	}
	return jobs
}

// WorkMillisSnapshot returns the session's accumulated wall-clock work time
// across all completed turns (and any dying turn accumulated by Close()
// mid-turn), in milliseconds. It does not include the in-flight turn's
// elapsed time — that is only added at the next processing boundary
// (finishProcessingAtBoundary) or on Close() mid-turn. Pull-callback-fed
// counterpart to Meta().WorkMillis, for callers that want the live metric
// without paying for a full Meta() snapshot (WS2 A7).
func (s *Session) WorkMillisSnapshot() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workMillis
}

// ActiveTurnStartedAtMillis returns the Unix timestamp in milliseconds the
// in-flight turn began, or 0 when no turn is running. Milliseconds is the wire
// contract for appwire.EvenerThread.ActiveTurnStartedAt (the web reducer reads it
// as epoch-ms; the sibling WorkMillis is likewise ms) — emitting seconds here
// mixes units with the frontend's ms `now` and clocks a ~500000h phantom span.
// Mirrors the same state-plus-turnStartedAt guard as accumulateWorkLocked (WS2 A7).
func (s *Session) ActiveTurnStartedAtMillis() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == SessionProcessing && !s.turnStartedAt.IsZero() {
		return s.turnStartedAt.UnixMilli()
	}
	return 0
}

// FailedToolCallsSnapshot returns how many of this session's tool calls have
// failed so far, and whether anyone counted — the live counterpart to the
// hub's transcript scan of a finished session (kata 12rq).
//
// The count comes from the transcript WRITER, which sees every entry as it is
// recorded and is seeded on resume from the entries already on the file. That
// makes it complete by construction for a running session, which neither
// available alternative is: re-reading the file on demand returns a floor,
// because the session is still appending to it, and counting the session's
// in-memory history sheds everything compaction summarized away. A count that
// is low but nonzero is the worst answer available here — it wears
// session-level authority while under-reporting, which is exactly the
// misreading the figure exists to prevent — so the honest fallback is silence.
//
// ok is false when there is no transcript to count (no state directory, or a
// writer that failed to open). Nil on the wire, and the client renders nothing
// rather than a fabricated "0 failed". A measured zero is a different claim and
// reports ok.
//
// Pull-callback-fed, like WorkMillisSnapshot: read on demand by the daemon's
// status projection rather than pushed on every event.
// The session lock snapshots the current writer because attention recovery may
// replace a resumed handle after re-establishing transcript durability. The
// writer's own mutex guards the count.
func (s *Session) FailedToolCallsSnapshot() (int, bool) {
	return s.attachedTranscript().FailedToolCalls()
}

// CumulativeUsageSnapshot returns the session's running self-only token
// totals from the context manager. Returns the zero llm.Usage when the
// context manager is not initialized, mirroring contextPressure's nil-guard.
// Pull-callback-fed counterpart to Meta().CumulativeUsage (WS2 A7).
func (s *Session) CumulativeUsageSnapshot() llm.Usage {
	if s.contextMgr == nil {
		return llm.Usage{}
	}
	return s.contextMgr.CumulativeUsage()
}

// EnvelopeSampling is every Session read the daemon's AUTHORITATIVE event
// consumer performs, and the only ones it may perform.
//
// The daemon uses this interface for the root envelope's pre-bridge seed and for
// checkpoint/legacy sampling (server/thread_envelope.go's facetsByEvent,
// implemented by cmd/evener's liveThreadEnvelopeSource). Typed task and goal
// carriers do not sample through it: they patch root/descendant cached state
// inside CommitProjection. Sampling still runs ON THE DRAIN GOROUTINE, inside
// the same call that is consuming the session's event stream.
// Explicit pending-ask pages also use PendingAskSnapshot, outside projection
// locks, without widening the authoritative consumer's permitted lock set.
//
// THE RULE, and it is a deadlock rule rather than a style one:
//
//	A method on this interface may take Session.mu, then executionAnnouncements.mu.
//	It may take no other lock that lives in package agent.
//
// Since the feed became lossless, an emitter whose buffer is full WAITS
// (session_events.go's sendEvent). Four locks are held across live emits today
// on purpose — responseSideEffectsMu around a tool call's side-effect bundle,
// queueEventsMu around a queue mutation and its announcement, queuePersistMu
// around the snapshot-then-write, and subagent.mu around a delegate handoff. If
// a sample taken here blocks on one of them, the consumer stops draining, the
// buffer fills, and the emitter blocks holding that same lock. Neither side can
// move, and because the blocked send holds eventStream.mu.RLock the session can no
// longer even be CLOSED (Close needs eventStream.mu.Lock).
//
// Session.mu's WRITE lock is safe by construction rather than
// by convention: the emit path re-acquires it (emit -> activeCausalProvenance),
// so agent code cannot hold it across an emit without self-deadlocking on the
// first execution. session_emit_lock_guard_test.go pins that. Its READ lock
// carries no such guarantee — a read-lock holder reaches emit's read lock as a
// second reader, which parks only while a writer is pending — so read-lock
// holders must not emit: a read lock is a leaf that touches only guarded fields,
// takes nothing else, and never emits. TestSessionReadLockIsALeaf pins it. No
// other lock in
// this package has anything equivalent. The execution announcement leaf is the
// other allowed lock: its recorded listener never takes Session.mu and releases
// the leaf before emitting. A sampler taking mu then the leaf cannot cycle with
// it.
// LatestExecutionTurnID projects the atomic pair read by LatestExecutionFrontier;
// the descendant route uses that pair accessor outside all server/projection locks
// and is covered by the same forbidden-lock proof without widening this interface.
//
// WHY THIS IS A NAMED INTERFACE and not just *Session. The rule constrains a
// call graph inside agent, but the person who breaks it is adding an envelope
// seed/checkpoint facet in server/ and cmd/evener/, where none of the above is
// visible. Typing the daemon's window as this interface means a new sampled
// value cannot be added without adding a method HERE — in the file that states
// the rule, next to
// session_envelope_sampling_test.go, which proves it for every method the
// interface declares. A type assertion back to *Session still escapes it; what
// that costs is that escaping becomes a written decision instead of an omission.
//
// The cb1k audit established the other half of the picture: the locks the
// consumer reaches OUTSIDE agent (jobstore's, the transcript writer's, the task
// and goal stores') cannot be held across an emit at all, because those packages
// invoke no caller-supplied callback under them. So constraining this surface
// closes the direction that was left open.
type EnvelopeSampling interface {
	LatestExecutionTurnID() string
	// ContextStatus returns the context pair from one shared history snapshot
	// and one profile/measurement snapshot, not a globally atomic session
	// instant.
	ContextStatus() (ContextMetrics, float64)
	DetailedStatus() DetailedStatus
	// ClientMutationProjectionSnapshot returns the queue and pending-input view
	// with the mutation-store revision it was read at, from one committed snapshot.
	ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64)
	ConversationProvenance() *appwire.ConversationProvenanceState
	PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState)
	// AwaitingAnswerState reports a pause on a free-form human answer and the
	// execution turn ID that paused it, sampled atomically under Session.mu only.
	AwaitingAnswerState() (bool, string)
	TasksWithError() ([]task.Task, error)
	GoalStatus() (status string, iterations int, ok bool)
	WorkMillisSnapshot() int64
	CumulativeUsageSnapshot() llm.Usage
	ActiveTurnStartedAtMillis() int64
	FailedToolCallsSnapshot() (count int, measured bool)
	RestingFailure() *appwire.ThreadFailure
	PendingEscalations() []events.SandboxEscalationRequestedData
	ReasoningEffort() string
	VisionModel() string
	Profile() *provider.Profile
	Meta() schema.SessionMeta
}

var _ EnvelopeSampling = (*Session)(nil)
