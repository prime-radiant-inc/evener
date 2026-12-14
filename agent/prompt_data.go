package agent

import (
	"io/fs"
	"strings"

	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// promptData is the template context for system prompt rendering.
// Assembled from session state; not a source of truth.
type promptData struct {
	// Resolution context
	NonInteractive           bool
	BaseInstructionsOverride string
	// IsSubagent is true for a delegate session (isSubagentSession: a live
	// spawn, or a session whose persisted meta marks it a subagent, never a
	// forked root): delegates get their own delegation guidance and none of
	// the root-only sections.
	IsSubagent bool
	// InteractiveEntityLinks is true for an interactive human-partner root
	// session (isInteractiveRoot); one-shot/headless sessions (including
	// --ask-responder) and subagents never receive this guidance.
	InteractiveEntityLinks bool
	// Surface is the provider surface the session's profile speaks
	// ("openai", "anthropic", ...), for surface-specific guidance.
	Surface string
	// Role is the resolved role body: the role prompt override, or the bundled
	// agent definition's body without its frontmatter.
	Role string
	// TurnEndsProcess is true in a one-shot run (`evener run`, and every
	// delegate under it): the process exits once the turn's work drains, so a
	// background shell job still running then is stopped instead of waking the
	// session later.
	TurnEndsProcess bool
	// DetachSupported gates the Background work detach guidance, like the shell
	// schema's mode: a wrapper-backed environment refuses DetachCommand
	// (#4922), so the prompt must not send the model to detached.
	DetachSupported bool
	// MemoryRead gates the memory guidance section: memory is enabled, bound,
	// and memory_read is callable. MemorySearch additionally requires
	// memory_search.
	MemoryRead   bool
	MemorySearch bool
	// MemorySaves is true when the session may be told to save memory (the
	// memory save tools are callable).
	MemorySaves bool
	// ProjectMemory is true when memory is readable and a project id is set.
	ProjectMemory bool

	// Environment
	WorkingDir      string
	IsGitRepo       bool
	GitBranch       string
	Platform        string
	OSVersion       string
	Today           string
	Model           string // from profile, not EnvironmentInfo
	KnowledgeCutoff string
	// ResourceCapsJSON carries the shared host limits from the trusted environment
	// snapshot. The launch prompt omits this block when the limits are unknown.
	ResourceCapsJSON string
	// Sandbox is the pre-rendered workspace sandbox line for a sandboxed
	// session ("<mode> (network on|off) — fixed for this session", plus the
	// scratch directory path when one has been provisioned); empty when the
	// session is unsandboxed, so the line is omitted (byte-identical to today).
	Sandbox string
	// Capabilities are the capability-preamble lines that follow the sandbox
	// line: writable roots, masked-path count, PATH source, scratch vars, cache
	// facts, and the session-start toolchain probe. Every line states a resolved
	// policy fact or a measurement; an unrunnable probe renders "unprobed". An
	// unsandboxed session gets this same block without the sandbox-derived lines
	// (session_capabilities.go).
	Capabilities []string

	// Git
	GitModifiedFiles  int
	GitUntrackedFiles int
	// GitStatusUnknown is true when the session-start status read was truncated
	// or failed, so the two counts above are not a claim about the working tree;
	// the template omits them rather than render a clean-repo number.
	GitStatusUnknown bool
	// GitSnapshotFailed is true when a git probe could not run or was cut short,
	// so the repository fields are incomplete. The template must not turn that
	// into "Not a git repository." — that is a positive claim empty data cannot
	// support (#4517).
	GitSnapshotFailed     bool
	GitRecentCommitTitles []string
	// CommitTrailer is the exact Co-authored-by line the model is told to end
	// commit messages with. Empty when provenance is off or cannot be built.
	CommitTrailer string

	// Workspace
	WorkspaceTree string
	BuildInfo     string

	// Skills
	Skills               []skillEntry
	HasUseSkill          bool
	ActivatedSkillBodies []string

	// Tool availability for the current role/session
	CallableToolNames           []string
	UnavailableProfileToolNames []string

	// CallableTools is the set of canonical tool names this session's registry
	// actually serves. Sections ask it through HasTool so a canned instruction
	// never names a tool the session cannot call (ruled 2026-08-06) — the
	// prompt-side twin of Session.canInstructTool.
	CallableTools map[string]bool

	// DirectCallableTools is the subset of CallableTools the direct tool
	// interface admits as plain tool calls. On the code_mode_only surface
	// CallableTools deliberately keeps tools nested under run_code's tools.*
	// bridge, so a recipe worded as a direct call gates on this and routes
	// through run_code for the rest.
	DirectCallableTools map[string]bool

	// HasAskUser gates the ask-user prompt section (spec §4.5): true exactly
	// when ask_user is registered, i.e. an interactive root session (spec §7).
	HasAskUser bool

	// Delegation capability (spec §1, §5): CanDelegate is true when this session
	// has a positive allowance and the delegation tools are actually
	// callable. Drives the subagent template's conditional delegation/background-
	// jobs sections and the stated allowance.
	CanDelegate         bool
	DelegationAllowance int
	ManagerEnabled      bool
	ManagerDiscovery    bool
	ManagerStatus       bool
	WorktreeDisposeOnly bool

	// Available agents (for delegate)
	AvailableAgents []agentEntry

	// Project docs
	ProjectDocs []ProjectDoc
	// IncludeProjectDocs gates the ProjectDocs block; the explorer role alone
	// leaves it out (#2579). See includeProjectDocs for the full rule.
	IncludeProjectDocs bool

	// Result tool
	ResultToolName string // "communicate" or override

	// User instruction override (highest priority, appended last)
	UserInstructionOverride string

	// CLI appends (--system-prompt-append, applied after everything)
	CLIAppends []string

	// unreadableAppends lists SystemPromptAppend paths whose read failed, so
	// renderSystemPrompt can disclose that the requested file was left out. It is not a template input.
	unreadableAppends []string
}

// skillEntry is a skill for template rendering.
type skillEntry struct {
	Name        string
	CatalogName string // name shown in the system prompt skill catalog
	Description string
	SkillFile   string // SKILL.md path (for read_file profiles)
}

func (s skillEntry) CatalogNameOrName() string {
	if strings.TrimSpace(s.CatalogName) != "" {
		return s.CatalogName
	}
	return s.Name
}

// agentTaskEntry is a summarized default task in a spawnable agent workflow.
type agentTaskEntry struct {
	Title                 string
	Description           string
	ReplacedByParentTasks bool
}

// agentEntry is a spawnable agent for template rendering: what the role is for
// and which tasks it starts with.
//
// It carries no tool list on purpose. The launch prompt is immutable (#6959),
// so a per-role capability list rendered into it describes launch time forever;
// a config edit that makes a tool reachable would then leave the prompt and the
// delegate schema advertising different capabilities on one request. The
// delegate tool's agent_type description is rebuilt per request and is the
// single source for current per-role tools.
type agentEntry struct {
	Name        string
	Description string
	TaskList    []agentTaskEntry
}

// ConciseDescription returns the normalized first sentence of Description (up to
// 160 bytes) so the Turn-1 <available_agents> roster fits one crisp line per role.
func (a agentEntry) ConciseDescription() string {
	return boundedFirstSentence(a.Description, "", 160)
}

func boundedFirstSentence(s, empty string, maxBytes int) string {
	text := strings.Join(strings.Fields(s), " ")
	if text == "" {
		return empty
	}
	for i := 0; i < len(text); i++ {
		if (text[i] == '.' || text[i] == '!' || text[i] == '?') && (i+1 == len(text) || text[i+1] == ' ') {
			text = text[:i+1]
			break
		}
	}
	if len(text) > maxBytes {
		return strings.TrimSpace(runetrim.Cut(text, maxBytes-3)) + "..."
	}
	return text
}

func toolNamesFromDefinitions(defs []llm.ToolDefinition) []string {
	names := make([]string, 0, len(defs))
	seen := make(map[string]bool, len(defs))
	for _, td := range defs {
		if td.Name == "" || seen[td.Name] {
			continue
		}
		seen[td.Name] = true
		names = append(names, td.Name)
	}
	return names
}

func toolNameSetFromDefinitions(defs []llm.ToolDefinition) map[string]bool {
	names := make(map[string]bool, len(defs))
	for _, td := range defs {
		if td.Name == "" {
			continue
		}
		names[td.Name] = true
	}
	return names
}

func unavailableToolNames(profileDefs, actualDefs []llm.ToolDefinition) []string {
	actual := toolNameSetFromDefinitions(actualDefs)
	missing := make([]string, 0)
	for _, td := range profileDefs {
		if td.Name == "" || actual[td.Name] {
			continue
		}
		missing = append(missing, td.Name)
	}
	return missing
}

func unavailableToolNamesWithCallable(profileDefs, actualDefs []llm.ToolDefinition, callable map[string]bool, nameMap map[string]string) []string {
	actual := toolNameSetFromDefinitions(actualDefs)
	missing := make([]string, 0)
	for _, td := range profileDefs {
		if td.Name == "" || actual[td.Name] {
			continue
		}
		if callable[canonicalToolName(td.Name, nameMap)] {
			continue
		}
		missing = append(missing, td.Name)
	}
	return missing
}

func summarizeTaskPrompt(prompt string) string {
	return boundedFirstSentence(prompt, "(no description)", 120)
}

func agentTaskEntries(tasks []task.TaskTemplate) []agentTaskEntry {
	entries := make([]agentTaskEntry, 0, len(tasks))
	for _, task := range tasks {
		entries = append(entries, agentTaskEntry{
			Title:                 task.Title,
			Description:           summarizeTaskPrompt(task.Prompt),
			ReplacedByParentTasks: task.Insert == "parent_tasks",
		})
	}
	return entries
}

// HasTool reports whether the session can actually call the named tool, by its
// canonical name. Prompt sections call it — `{{ if .HasTool "read_transcript" }}`
// — so instruction text is written only for tools the session has; a typed
// agent's tools: allowlist deletes the rest, and a page of instructions for
// deleted tools is a page the model can only fail.
func (d promptData) HasTool(name string) bool {
	return d.CallableTools[name]
}

// HasDirectTool reports whether the session's direct tool interface admits
// the named tool as a plain tool call. Prompt sections word direct-call
// recipes only under this and route through run_code in the HasTool-only
// branch: on the code_mode_only surface CallableTools keeps run_code-bridge
// tools whose plain calls the interface rejects.
func (d promptData) HasDirectTool(name string) bool {
	return d.DirectCallableTools[name]
}

// resolveRolePrompt returns the role body and its PROMPT_LOADED source: the
// role prompt override when one is set, otherwise the bundled agent
// definition's body with its frontmatter stripped. A bundled definition
// reports its source even when its body is empty; an agent with no
// definition, or one that does not parse, has no role and no source.
func resolveRolePrompt(override, agentName string, agents fs.FS) (string, *promptSource) {
	if body := strings.TrimSpace(override); body != "" {
		return body, &promptSource{Label: "config:role_prompt_override", Size: len(body)}
	}
	raw, err := fs.ReadFile(agents, agentName+".md")
	if err != nil {
		return "", nil
	}
	doc, err := frontmatter.Parse(string(raw))
	if err != nil {
		return "", nil
	}
	body := strings.TrimSpace(doc.Body)
	return body, &promptSource{Label: "agent:" + agentName, Size: len(body)}
}
