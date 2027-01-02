package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/retirement"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/llm"
)

const (
	// ToolModeHybrid advertises direct tools plus run_code in full upfront
	// and partitions MCP tools into run_code.
	ToolModeHybrid = toolcatalog.ModeHybrid
	// ToolModeCodeModeOnly advertises run_code in full plus direct control/lifecycle
	// tools, keeping all other authorized tools callable via tools.* inside run_code.
	ToolModeCodeModeOnly = toolcatalog.ModeCodeModeOnly
	// ToolModeDirect advertises direct tools only and omits run_code.
	ToolModeDirect = toolcatalog.ModeDirect
)

// NormalizeToolMode validates and canonicalizes a configured tool mode.
// Empty input normalizes to ToolModeHybrid.
func NormalizeToolMode(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", ToolModeHybrid:
		return ToolModeHybrid, nil
	case ToolModeCodeModeOnly:
		return ToolModeCodeModeOnly, nil
	case ToolModeDirect:
		return ToolModeDirect, nil
	default:
		return "", fmt.Errorf("invalid tool mode %q (valid: %s, %s, %s)", raw, ToolModeHybrid, ToolModeCodeModeOnly, ToolModeDirect)
	}
}

// SessionConfig holds the configuration options for an agent session,
// covering tool-round and turn limits, command timeouts, prompt composition,
// context-management strategy, sub-agent behavior, LLM retry and fallback
// settings, and session persistence. Zero-valued fields are filled in by
// applyDefaults where defaults apply.
type SessionConfig struct {
	// SessionID, when set, is the ID a new top-level session takes. A launcher
	// picks it with PickFreshSessionID before enabling the environment's
	// sandbox, so the scratch the sandbox mints is named after the session.
	// Empty lets NewSession mint one. Not persisted.
	SessionID string `json:"-"`

	// StartupModelListing is a live listing the launcher already fetched for
	// the session's model instance. NewSession reuses it instead of asking the
	// provider again, so a transient empty second response cannot clear the
	// rows the initial resolve applied. Not persisted.
	StartupModelListing *StartupModelListing `json:"-"`

	// LifetimeContext owns this session tree: `evener run` supplies its run
	// context (SIGINT- and --timeout-derived) and `evener serve` its shutdown
	// context, so cancelling either ends the tree's own context immediately
	// rather than when Close finally runs. Nil is the library/test shape --
	// the tree roots at Background and only Close can cancel it. Not persisted.
	LifetimeContext context.Context `json:"-"`
	artifactStore   artifactStore
	// artifactStoreInherited marks a store handed down by the parent runtime,
	// which may be nil when the tree's retention is degraded. A child shares
	// its tree's retention either way: minting its own store would hand back
	// artifact refs the root cannot read and delete them on the child's close.
	artifactStoreInherited bool
	codeWorkerPool         *codemode.WorkerPool
	// codeWorkerPoolInherited marks a root-tree code worker pool handed down
	// by the parent runtime so children share CPU/worker limits without owning
	// pool-wide teardown.
	codeWorkerPoolInherited bool

	// MemoryStateRoot is the owning runtime host's binding, never persisted.
	// An empty state root leaves library sessions without memory access.
	// MemoryProjectID is bound at launch and persisted. A root session saved
	// without one adopts its own home's binding on resume, never the resume cwd's.
	// A delegate with a live parent (on spawn or restore) takes the parent's;
	// resumed on its own, it keeps the binding it saved.
	MemoryStateRoot string `json:"-"`
	MemoryProjectID string `json:"memory_project_id,omitempty"`
	DisableMemory   bool   `json:"disable_memory,omitempty"`

	// CommitProvenance controls whether the system prompt tells the model to
	// end commit messages with the Evener provenance trailer. Empty and
	// "coauthor" enable it; "off" disables it. Persisted with the session.
	CommitProvenance string `json:"commit_provenance,omitempty"`

	// WorktreeDir changes where new managed worktrees are created. Absolute:
	// <dir>/<project id>/<name>. Relative: <main checkout>/<dir>/<name>. Empty
	// keeps them under the state root. Persisted with the session.
	WorktreeDir string `json:"worktree_dir,omitempty"`

	// Project is the resolved canonical project identity for this launch. It is
	// separate from the execution environment's active working directory, which
	// may be a linked worktree.
	Project identifier.Project `json:"-"`
	// AdoptWorktreeLane, when set, tells a fresh session its environment is
	// already rooted in a lane a predecessor occupied. Init records the lane
	// metadata and restore root instead of running the launch-inside occupancy
	// rule; the caller takes the managed lane's lock after the predecessor
	// closes and the replacement is published. Used by thread/clear to keep the
	// lane (#2957). Not persisted.
	AdoptWorktreeLane *WorktreeLane `json:"-"`
	// MaxToolRoundsPerInput caps how many tool-call rounds a single
	// ProcessInput may run before the turn stops with a TURN_LIMIT event.
	// Zero defaults to unlimited; set an explicit positive value to cap it.
	// Negative means unlimited. Loop detection (enabled by default) guards
	// against runaway repeated tool calls even without a round cap.
	MaxToolRoundsPerInput int `json:"max_tool_rounds_per_input,omitempty"`

	// MaxTurns caps the number of user inputs the session will accept over its
	// lifetime; the (N+1)th input stops with a TURN_LIMIT event. Zero means
	// unlimited.
	MaxTurns int `json:"max_turns,omitempty"`

	// DefaultCommandTimeoutMS is the timeout applied to a shell/exec tool call
	// when the model does not request one. Zero defaults to 120000 (120s).
	DefaultCommandTimeoutMS int `json:"default_command_timeout_ms,omitempty"`

	// MaxCommandTimeoutMS is the ceiling on any per-command timeout the model
	// may request. Zero defaults to 600000 (10m).
	MaxCommandTimeoutMS int `json:"max_command_timeout_ms,omitempty"`

	// MaxSubagentDepth limits how deeply sub-agents may spawn further
	// sub-agents (root session is depth 0). Zero defaults to 2; a positive
	// value is the nesting depth. A launch that explicitly disables subagents
	// sets DisableSubagents, which resolves this to zero in applyDefaults.
	MaxSubagentDepth int `json:"max_subagent_depth,omitempty"`

	// CompactAtPercent is the share of the context window, in percent, at which
	// automatic compaction triggers. Zero selects the default; see
	// ValidateCompactAtPercent for the accepted range.
	CompactAtPercent int `json:"compact_at_percent,omitempty"`

	// DisableSubagents records a launch that chose no subagents at all (the
	// hub's max_subagent_depth=0 and the CLI's --max-subagent-depth 0). It is
	// separate from MaxSubagentDepth's zero value, which keeps its historical
	// "use the default" meaning for programmatic constructors.
	DisableSubagents bool `json:"disable_subagents,omitempty"`

	// MaxConcurrentDelegateTurns bounds concurrently running delegate turns
	// across the whole session tree (the tree-counter cap). Zero defaults to
	// defaultMaxConcurrentDelegateTurns (50). Idle delegates hold no slot.
	MaxConcurrentDelegateTurns int `json:"max_concurrent_delegate_turns,omitempty"`

	// MaxRetainedTerminal bounds how many resident idle terminal child-runtime
	// subtrees the tree retains. Reclamation is demand-triggered at delegate
	// create or cold restore and is residency-only: the runtime unloads while
	// durable state and resumability stay intact. Zero defaults to
	// defaultMaxRetainedTerminal (2048).
	MaxRetainedTerminal int `json:"max_retained_terminal,omitempty"`

	// ToolOutputLimits overrides default per-tool truncation behavior.
	ToolOutputLimits map[string]schema.ToolOutputLimit `json:"tool_output_limits,omitempty"`

	// UserInstructionOverride is appended to the end of the system prompt (highest priority).
	UserInstructionOverride string `json:"user_instruction_override,omitempty"`

	// AgentName selects a persona for prompt composition. When set, the persona's
	// role prompt is used instead of the default agent profile. Looked up from
	// built-in agents, then plugin agents.
	AgentName string `json:"agent_name,omitempty"`

	// ReasoningEffort is passed through to the Unified LLM request when non-empty.
	// Valid values are the canonical vocabulary (minimal|low|medium|high|xhigh|max)
	// or none; the request path clamps the level to the model's own ladder, so
	// this is the requested level, not the level any one request sends.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`

	// SkillsDirs are extra directories to scan for skills (each is treated
	// as a directory whose subdirectories contain SKILL.md files).
	SkillsDirs []string `json:"skills_dirs,omitempty"`

	// MCPConfigFiles are paths to .mcp.json files (--mcp-config flag).
	MCPConfigFiles []string `json:"mcp_config_files,omitempty"`

	// ProjectMCPConfigFiles are the MCPConfigFiles that the project's launch
	// settings named inside the project (--project-mcp-config flag). They load
	// only while ApproveProjectMCP accepts their content.
	ProjectMCPConfigFiles []string `json:"project_mcp_config_files,omitzero"`

	// MCPInline are inline MCP server specs (--mcp flag, format: name:command args...).
	MCPInline []string `json:"mcp_inline,omitempty"`

	// StartupMCPProjectEvidence is the project MCP layer (PROJECT only, not the
	// global layer) THIS session read at startup, carried so a sandboxed
	// delegate it constructs can tell a layer the launch trusted from one that
	// appeared around the session afterwards. It is engine-only and never
	// persisted: it describes one workspace at one moment in one process, and a
	// restore that inherited a stale copy from a snapshot would authorize a
	// layer the restoring session never read. Nil therefore means "this process
	// has no startup read to authorize anything", which is the fail-safe answer
	// — see mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv.
	StartupMCPProjectEvidence *mcpconfig.LayerEvidence `json:"-"`

	// ApproveProjectMCP reports whether the user approved the project's
	// .evener/mcp.json, or one of ProjectMCPConfigFiles. Nil approves nothing, so
	// its servers are not started.
	// Children and restored sessions use the live process's answer.
	ApproveProjectMCP mcpconfig.ProjectApproval `json:"-"`

	// StartupWarnings are shown when a new session starts. They report what the
	// launching process found; children and resumed sessions do not repeat them.
	StartupWarnings []events.WarningData `json:"-"`

	// PluginDirs records the selected plugin roots. Resume loads those paths again.
	PluginDirs []string `json:"plugin_dirs,omitempty"`

	// SessionStartKind controls the matcher target for plugin SessionStart hooks.
	// Empty means startup for new sessions. Restore paths force resume.
	SessionStartKind plugin.SessionStartKind `json:"-"`

	// SystemPromptFile replaces the built-in base instruction prelude for the
	// top-level session only, while keeping the dynamic sections (tools,
	// environment, role, project docs, etc.) generated by the template system.
	SystemPromptFile string `json:"system_prompt_file,omitempty"`

	// SystemPromptAppend are file paths whose contents are appended to the system prompt.
	// Always applied, even when SystemPromptFile is set (CLI --system-prompt-append flag).
	SystemPromptAppend []string `json:"system_prompt_append,omitempty"`

	// AgentsDocPath is the personal AGENTS.md loaded ahead of the project's own
	// instruction docs. Empty resolves <userdirs.DefaultConfigRoot()>/AGENTS.md
	// from the process environment; a hub passes its own concrete path so
	// Settings and the sessions it spawns agree on the file even when a launch
	// overrides XDG_CONFIG_HOME.
	AgentsDocPath string `json:"agents_doc_path,omitempty"`

	// NonInteractive indicates no human is available for questions or confirmation.
	// The task prompt is the complete specification; the agent must make all decisions
	// autonomously. Appends guidance to the system prompt adapting skill behavior.
	NonInteractive bool `json:"non_interactive,omitempty"`
	// Manager starts this session as a Manager of the sessions its hub can
	// reach. A start-time property: set once at launch, persisted with the
	// session, and never changed afterwards.
	Manager bool `json:"manager,omitempty"`
	// ProjectManager restricts Manager supervision to this session's project.
	ProjectManager bool `json:"project_manager,omitempty"`
	// SessionSpawning lets this session start independent sessions. Resume
	// restores the original launch decision, regardless of the hub default.
	SessionSpawning bool `json:"session_spawning,omitempty"`
	// PeerMessaging offers this session the tools for listing and messaging its
	// hub's other sessions. The hub decides it at each launch, so it is never
	// persisted: a resume follows the hub's current switch.
	PeerMessaging bool `json:"-"`

	// AskResponderAttached says this process answers ask_user questions for a
	// NonInteractive session (`evener run --ask-responder`), so ask_user is
	// offered even though no human is present. It belongs to the process, not
	// the session: it is never persisted, so a resumed session is exactly what
	// a plain run saves and NonInteractive keeps its own meaning for tasks and
	// the snapshot.
	AskResponderAttached bool `json:"-"`

	// TurnEndsProcess marks a one-shot run. The drain can deliver completions
	// after the first answer. Exit stops any remaining managed jobs.
	// NonInteractive controls whether the agent can ask a human. Even a
	// non-interactive serve session must leave TurnEndsProcess false.
	//
	// It is persisted so a CHILD session inherits it: children are built from the
	// parent's own toSnapshot, and a delegate of a one-shot run dies with the same
	// process. RESTORE is the other direction — see
	// RestoreSessionConfig.TurnEndsProcess, where the restoring process's answer
	// replaces the stored one, because the same session id resumed by `evener run`
	// dies with its turn and resumed by the daemon does not.
	TurnEndsProcess bool `json:"turn_ends_process,omitempty"`

	// ContextStrategy selects the context management strategy: compact|session-log|ooda.
	// The value "recall" is accepted as a compatibility alias for compact.
	ContextStrategy string `json:"context_strategy,omitempty"`

	// ShareTasksWithChildren, when true, passes the parent's task store to
	// child sessions created for delegate jobs. Both parent and children see
	// the same task list, enabling cross-session task coordination.
	ShareTasksWithChildren bool `json:"share_tasks_with_children,omitempty"`

	// ResultToolName names the session's result tool. Empty selects
	// communicate. A custom name replaces the canonical registration.
	ResultToolName string `json:"result_tool_name,omitempty"`

	// EnableLoopDetection toggles repeated-tool-call loop detection, which
	// nudges the model with an escalating warning when it repeats the same tool
	// signatures. A nil pointer defaults to enabled; set to a pointer to false
	// to disable.
	EnableLoopDetection *bool `json:"enable_loop_detection,omitempty"`

	// LoopDetectionWindow is the number of recent tool-call signatures examined
	// for a repeating pattern. Zero defaults to 10.
	LoopDetectionWindow int `json:"loop_detection_window,omitempty"`

	// LLMRetryPolicy controls retries for retryable Unified LLM errors (429, 5xx, etc).
	// Nil means use llm.DefaultRetryPolicy().
	//
	// LLMRetryPolicy and LLMSleep are not set by app callers in production; they
	// exist as test-injection points (including from the external agent_test
	// package, which constructs SessionConfig literals through NewSession and so
	// cannot reach an unexported field). They are json:"-" and carry no
	// serialization cost, so they stay on the public struct.
	LLMRetryPolicy *llm.RetryPolicy `json:"-"`
	// LLMSleep is the sleep function used between LLM retries; nil uses the
	// default time.Sleep. A test-injection point (see LLMRetryPolicy above).
	LLMSleep llm.SleepFunc `json:"-"`

	// clock is the session's sole source of time: every time.Now read, sleep,
	// timer, ticker, and watchdog in the turn / job / goal lifecycle routes
	// through it. Nil defaults to clock.Real() (the standard library). It is
	// unexported because the only injector is the package-internal fuzz harness
	// (a deterministically-advanceable fake); production always uses Real(). It
	// is never persisted.
	clock clock.Clock

	// ModelFallbacks is a literal-order chain of "provider/model" identifiers
	// to try when the primary model returns a Permanent-class provider error
	// (403/404/422/etc — see llm.Classify). Empty means no fallback. Kata cxw8.
	ModelFallbacks []string `json:"model_fallbacks,omitempty"`

	// StateDir, when non-empty, enables incremental session persistence.
	// Snapshots are written to <StateDir>/sessions/ and tasks to <StateDir>/tasks/.
	StateDir string `json:"-"`

	// MCPOAuthStoreRoot is the host-local MCP OAuth credential store root this
	// session reads and writes. Runtime-only: the launching hub carries its
	// resolved root, or the CLI resolves it from --state-dir/default, and a
	// restored session takes the restorer's value.
	MCPOAuthStoreRoot string `json:"-"`

	// RendezvousDir is the run directory the hosting daemon registered its
	// rendezvous entry in (serve's --run-dir, EVENER_RUN_DIR, or the platform
	// default, resolved by the host before it built this config). The
	// owner-liveness probe reads the same directory, so a lane's live owner
	// is found where its daemon actually registers. Engine-only like
	// StateDir: never persisted, repopulated by the host on every launch.
	RendezvousDir string `json:"-"`

	// AcquireSessionOwnership reserves a freshly generated session ID for this
	// process before any ID-specific state is persisted. Top-level hosts install
	// the API-log ownership boundary; child and cleared sessions inherit it.
	AcquireSessionOwnership func(sessionID string) error `json:"-"`

	// ExportATIFPath, when non-empty, causes Session.Close to export an ATIF v1.7
	// trajectory JSON file to this path. Only root sessions (spawn.depth==0) export.
	ExportATIFPath string `json:"-"`

	// ExportATIFProviderHandles controls whether ATIF export redacts provider
	// handles or includes raw local diagnostic handles. Empty means redacted.
	ExportATIFProviderHandles string `json:"-"`

	// SystemPromptAsUser, when true, combines the system prompt into the first
	// user message instead of sending it as a separate system/developer message.
	// Workaround for models (e.g. GPT-5.4) that ignore the instructions
	// parameter when given specific task delegations in user messages.
	SystemPromptAsUser bool `json:"system_prompt_as_user,omitempty"`

	// OpenAIResponsesContinuation controls whether OpenAI Responses continuation
	// may be considered. Empty and "off" disable it; "auto" is still gated by
	// endpoint support and continuation eligibility.
	OpenAIResponsesContinuation string `json:"openai_responses_continuation,omitempty"`
	ProviderIdleTimeout         string `json:"provider_idle_timeout,omitempty"`

	// Sandbox is the sandbox mode name (off|read-only|workspace-write|restricted)
	// requested at session start. Empty means off — today's behavior. Carried so a
	// resumed session (M4) re-applies its policy; INERT in M1 (nothing enforces).
	Sandbox string `json:"sandbox,omitempty"`

	// SandboxNet is the network decision (--sandbox-net): nil means the default
	// (on when sandboxed). Only meaningful for a non-off Sandbox. Carried inert in M1.
	SandboxNet *bool `json:"sandbox_net,omitempty"`

	// VisionModel routes the image-description vision side-channel: "" uses the
	// session's active model (the default), "off" disables the side-channel, a
	// bare model resolves on the active provider at call time, and
	// "provider/model" pins a provider instance. Runtime changes go through
	// Session.SetVisionModel, which writes this same field under s.mu.
	VisionModel string `json:"vision_model,omitempty"`

	// PreloadTools lists extra canonical or provider-visible tool names to
	// preload with full schemas at session start instead of deferring them.
	// Additive on top of the default preloaded set; never overrides denied,
	// restricted, or unavailable tool ceilings.
	PreloadTools []string `json:"preload_tools,omitempty"`

	// CodeMode, ToolMode, and CodeLLMModel configure persistent sandboxed
	// run_code workspace execution, tool advertisement, and sub-LM routing.
	CodeMode     bool   `json:"code_mode,omitempty"`
	ToolMode     string `json:"tool_mode,omitempty"`
	CodeLLMModel string `json:"code_llm_model,omitempty"`
	// CodeWorkerCommand overrides the _code-worker subprocess argv for library
	// callers and tests. Engine-only, never persisted.
	CodeWorkerCommand []string `json:"-"`

	// ResolveProfile, when non-nil, maps a "provider/model" ref to the
	// corresponding *provider.Profile. Injected by cmd/evener so that
	// Session.SetModel can perform cross-provider switches without
	// importing the provider constructors directly (which would create a
	// cycle). When nil the session falls back to profile.WithModel which
	// only handles same-provider (or strip/keep) refs.
	ResolveProfile func(ref string) (*provider.Profile, error) `json:"-"`

	// spawn holds the fields that only spawnAgent (plus the init-time
	// role-prompt derivation) populates when creating a child session. It is
	// never set by package consumers and never persisted (json:"-"), matching
	// the pre-refactor json:"-" behavior of each individual field.
	spawn spawnConfig `json:"-"`

	// testOnly holds injection points used only by package-internal tests. It is
	// never set by app callers and never persisted (json:"-").
	testOnly testConfig `json:"-"`

	// ForceRealIO opts a session construction back into the real,
	// fsync-bearing I/O paths (jobstore append fsync, transcript header
	// fsync, on-disk installation-ID persistence) that testSpeedIO
	// (session_init.go) otherwise skips by default whenever running under
	// `go test` (testing.Testing() is true for every test binary, including
	// black-box and live/E2E ones outside this package). Package-agent's own
	// tests reach that default through the unexported testOnly.forceRealIO
	// field; this exported twin is the supported escape valve for a test in
	// another package - which cannot reach an unexported field - whose own
	// contract IS that I/O cost or its on-disk durability (e.g. asserting a
	// stable installation ID across a restore, or that a transcript survives
	// an unclean process exit). False in production, where it is inert
	// because testing.Testing() is always false there.
	ForceRealIO bool `json:"-"`

	// ToolsOnly configures this Session as a headless Evener tools and prompt
	// host for an external ACP harness. A ToolsOnly session owns no LLM turn
	// loop, transcript.jsonl writer, or process livelock; callers execute tools
	// through InvokeExternalTool and drain notifications via DrainExternalNotifications.
	ToolsOnly bool `json:"-"`

	// ToolsOnlyChild marks a ToolsOnly session as a delegated child so Evener's
	// subagent tool restrictions (no memory writes, URL mutations, worktree
	// management, or lane residue sweeps) apply identically to native subagents.
	ToolsOnlyChild bool `json:"-"`

	// ToolsOnlyResume tells a ToolsOnly session that it is resuming an existing
	// persisted session ID so NewSession reconciles lost background jobs,
	// reaps orphaned job process groups, and queues unrestored watch notices.
	ToolsOnlyResume bool `json:"-"`

	// ToolsOnlyTreeRootID identifies the owning ACP root session for a
	// ToolsOnlyChild so job and watch changes invalidate the root's warm
	// subtree sessionActivityIndex cache.
	ToolsOnlyTreeRootID string `json:"-"`

	// ExternalChildSession resolves a live full-mode ACP delegated child's
	// ToolsOnly Session by its ChildSessionID so root activity reads observe
	// live watches and running job output across the entire ACP subtree.
	ExternalChildSession func(sessionID string) *Session `json:"-"`

	// ExternalUpdateMeta, when non-nil on a ToolsOnly session, persists notes
	// and URL mutations through the external store's own lock instead of
	// overwriting meta.json directly. When nil on a ToolsOnly session, meta
	// auto-saves are no-ops.
	ExternalUpdateMeta func(update func(*schema.SessionMeta)) error `json:"-"`

	// ExternalTaskStore, when non-nil on a ToolsOnly session, shares the
	// caller's TaskStore incarnation and publication cursor instead of opening
	// a second store for the same session ID.
	ExternalTaskStore *task.TaskStore `json:"-"`

	// ExternalCompaction, when non-nil on a ToolsOnly root session, wires the
	// compact_context tool to an external ACP harness's turn-seam compaction
	// coordinator. Ignored on ToolsOnlyChild sessions.
	ExternalCompaction func(ctx context.Context, req ExternalCompactionRequest) (string, error) `json:"-"`
}

// spawnConfig holds the SessionConfig fields that only spawnAgent (plus the
// init-time role-prompt derivation in applyAgentRolePromptOverride) populates
// when creating a child session. They are never set by package consumers and
// never persisted: the parent field is json:"-", so the whole struct drops on
// marshal and is the zero spawnConfig on unmarshal. Restored sessions
// reconstruct parent linkage from the transcript header, NOT from this struct;
// do NOT add json tags or repopulate these on restore, or restored subagents
// would gain a non-zero depth and break ATIF root-export gating and the
// subagent-management-is-top-level guards.
type spawnConfig struct {
	// sessionID is the controller-reserved child session identity. Empty makes a
	// non-delegate session mint its own identity.
	sessionID string

	// delegateController is the single root-owned authority inherited by every
	// child session in the live tree.
	delegateController *delegateTreeController
	lockTracer         *locktrace.Tracer
	// retirementController is inherited before initialization can launch work.
	retirementController *retirement.Controller

	// delegateRootSessionID identifies the root session that owns the inherited
	// controller. It is stable across every child construction in the tree.
	delegateRootSessionID string

	// owningDelegateID is the immutable stable delegate identity that owns this
	// child session. It is empty on the root session.
	owningDelegateID string

	// subscriberCount preserves the root daemon's live observer probe for child
	// escalation decisions.
	subscriberCount func() int

	// parentSessionID links sub-agent sessions to their parent (set by spawnAgent).
	parentSessionID string

	// agentType is the child's agent type as its SubagentStart/SubagentStop
	// hooks report it and match on: the plugin-scoped catalog key when the
	// spawn named a plugin agent, else the resolved agent name ("subagent" for
	// an unnamed delegate). Empty on a root session.
	agentType string

	// parentToolCallID is the tool call ID that spawned this sub-agent session.
	parentToolCallID string

	// parentItemID is the provider/tool item ID that spawned this sub-agent session.
	parentItemID string

	// descendantEvent reports every event emitted by this session to the root
	// daemon. It is inherited unchanged by descendants, so one callback observes
	// the whole in-process tree without consuming any child's event channel.
	descendantEvent func(events.SessionEvent)

	// descendantRecorded reports every entry a descendant's transcript
	// records, with the descendant's session id, to the root daemon. It is
	// inherited unchanged like descendantEvent; each descendant installs it as
	// its own transcript's recorded-entry hook, so it runs under that
	// transcript's append lock.
	descendantRecorded    func(sessionID string, rec transcript.Record)
	descendantPublication func(sessionID string) TranscriptPublicationHooks

	// parentDelegateID is the durable delegate handle that owns this child
	// session in its parent. The job manager takes it at construction.
	parentDelegateID string

	// forwardJobEvent lets child job managers send nested job events to the
	// parent manager. The job manager takes it at construction; a later binding
	// reaches the job manager itself.
	forwardJobEvent func(jobstore.Event) error

	// parentSteer routes runtime alias messages from a live sub-agent to its
	// caller, carrying the message's causal watch provenance so the caller's
	// injection is attributable to the watch delivery that produced it, and the
	// events.SteeringKind* naming what was sent so the caller's transcript
	// labels it from ground truth.
	parentSteer func(string, *provenance.Causal, string) error

	// parentSystemNotification routes a child-owned restart notice up the live
	// session tree to the callback receiver.
	parentSystemNotification func(receiverSessionID, message string) bool

	// parentWatchGranted allows this child to watch its immediate parent through
	// the stable controller. It is non-transitive and does not grant delegate.
	parentWatchGranted bool

	// subagentTask is the task description passed to delegate.
	subagentTask string

	// inheritedContext seeds a delegate's transcript once, at construction.
	// NewSession consumes it; descendants start clean unless they also opt in.
	inheritedContext []transcript.Entry

	// depth is the sub-agent nesting depth (0 for root sessions).
	depth int

	// delegationAllowance is the number of additional sub-agent delegation
	// levels this session is permitted to grant. The delegate restore
	// descriptor (DelegateRestoreDescriptor.DelegationAllowance) carries it
	// across a delegate resume; never populated by json unmarshal (json:"-"
	// on the parent struct, like its siblings).
	delegationAllowance int

	// driveCounter is the tree-wide drive-down notification-turn counter,
	// minted by the root session and inherited by all child sessions via
	// spawnConfig (defaultMaxConcurrentDriveTurns), budgeted separately from
	// delegate controller job admission so drives can never starve spawns.
	driveCounter *supervision.TreeCounter

	// jobActivityClock is inherited explicitly by descendants and orders only
	// shell-job activity projections across the live tree.
	jobActivityClock *supervision.JobActivityClock

	// sharedTaskStore, when non-nil, is used instead of creating a per-session
	// task store. Set by spawnAgent when ShareTasksWithChildren is true.
	sharedTaskStore *task.TaskStore
	// sharedTaskStoreOwnerSessionID identifies the session whose durable task
	// file backs sharedTaskStore. Descendants propagate it with the exact pointer.
	sharedTaskStoreOwnerSessionID string

	// rolePromptOverride and the four fields below carry internal prompt and
	// session shaping for restricted subagents and reviewer runs.
	rolePromptOverride string
	// activatedSkillNames names each role preload, parallel to
	// activatedSkillBodies. Session construction drops a pair this session
	// cannot follow before the permanent prompt and inventory carry it; every
	// producer appends or replaces both slices together.
	activatedSkillNames  []string
	activatedSkillBodies []string
	// frozenSkillMetadata is the typed provenance of this delegate's role
	// preloads, seeded into the skill lifecycle inventory once the permanent
	// prompt is admitted. It never grants ordinary invocation authorization.
	frozenSkillMetadata []schema.FrozenSkillPreload
	allowedToolNames    []string
	deniedToolNames     []string
	// toolNameCeiling is the durable stable-delegate capability ceiling carried
	// into construction. NewSession applies it after all intrinsic tools and
	// ordinary spawn policy so the model-facing cache cannot exceed the ceiling.
	toolNameCeiling []string
	// ceilingReachabilityExcluded names the tools the ceiling dropped for
	// reachability rather than role authorization. They are re-admitted here,
	// before the ceiling is applied, when this session can register them: the
	// ceiling is a bound on what the child MAY use, and the reachability half of
	// it describes a workspace that may since have changed.
	ceilingReachabilityExcluded []string
	communicateOutputSchema     map[string]any

	// isolation is "worktree" for a delegate spawned with
	// delegate(isolation:"worktree") (native worktree tools spec §9); empty
	// otherwise. session_init.go reads it to unconditionally deny
	// manage_worktree after (and regardless of) the base tool policy,
	// including all-tools agent types — the one piece of §9 step 2's deny
	// that allowedToolNames/deniedToolNames cannot express on their own.
	isolation string

	// ownWorktree marks a delegate whose worktree was created for it. isolation
	// does not say that: a child spawned without one starts from its parent's
	// configuration and keeps the parent's tool restrictions.
	ownWorktree bool
}

// defaultMaxSubagentDepth is the nesting depth a launch gets when it does not
// set one.
const defaultMaxSubagentDepth = 2

func (c *SessionConfig) applyDefaults() {
	if strings.TrimSpace(c.ProviderIdleTimeout) == "" {
		c.ProviderIdleTimeout = "10m"
	}
	if c.CommitProvenance != "" {
		if mode, err := commitprovenance.Normalize(c.CommitProvenance); err == nil {
			c.CommitProvenance = mode
		}
	}
	// MaxToolRoundsPerInput: zero or negative means unlimited. The previous
	// default of 200 killed long-running agentic sessions doing real work from
	// a single prompt. Loop detection (enabled by default) still guards against
	// runaway repeated tool calls; an explicit --max-rounds N cap is still
	// honored when set.
	if c.MaxToolRoundsPerInput == 0 {
		c.MaxToolRoundsPerInput = -1
	}
	if c.DefaultCommandTimeoutMS <= 0 {
		c.DefaultCommandTimeoutMS = 120_000
	}
	if c.MaxCommandTimeoutMS <= 0 {
		c.MaxCommandTimeoutMS = 600_000
	}
	if c.DisableSubagents {
		c.MaxSubagentDepth = 0
	} else if c.MaxSubagentDepth <= 0 {
		c.MaxSubagentDepth = defaultMaxSubagentDepth
	}
	if c.MaxConcurrentDelegateTurns <= 0 {
		c.MaxConcurrentDelegateTurns = defaultMaxConcurrentDelegateTurns
	}
	if c.MaxRetainedTerminal <= 0 {
		c.MaxRetainedTerminal = defaultMaxRetainedTerminal
	}
	if c.EnableLoopDetection == nil {
		v := true
		c.EnableLoopDetection = &v
	}
	if c.LoopDetectionWindow <= 0 {
		c.LoopDetectionWindow = 10
	}
	if c.clock == nil {
		c.clock = clock.Real()
	}
}

// noOneToAsk reports whether nobody can answer an ask_user question in this
// session: no human, and no responder attached by this process.
// It takes the config by pointer for the reason interactiveRootSession does.
func (c *SessionConfig) noOneToAsk() bool {
	return c.NonInteractive && !c.AskResponderAttached
}

// toSnapshot projects the persisted wire fields of a SessionConfig into a
// schema.ConfigSnapshot, dropping the engine-only json:"-" fields that are never
// serialized. The field set mirrors schema.ConfigSnapshot exactly; the converter
// round-trip test guards against any field being dropped or misrouted.
func (c SessionConfig) toSnapshot() schema.ConfigSnapshot {
	projectMCPConfigFiles := c.ProjectMCPConfigFiles
	if projectMCPConfigFiles == nil && len(c.MCPConfigFiles) > 0 {
		// Recorded as none. A nil list means nobody recorded it.
		projectMCPConfigFiles = []string{}
	}
	return schema.ConfigSnapshot{
		MemoryProjectID:             c.MemoryProjectID,
		DisableMemory:               c.DisableMemory,
		MaxToolRoundsPerInput:       c.MaxToolRoundsPerInput,
		MaxTurns:                    c.MaxTurns,
		DefaultCommandTimeoutMS:     c.DefaultCommandTimeoutMS,
		MaxCommandTimeoutMS:         c.MaxCommandTimeoutMS,
		MaxSubagentDepth:            c.MaxSubagentDepth,
		DisableSubagents:            c.DisableSubagents,
		MaxConcurrentDelegateTurns:  c.MaxConcurrentDelegateTurns,
		MaxRetainedTerminal:         c.MaxRetainedTerminal,
		ToolOutputLimits:            c.ToolOutputLimits,
		UserInstructionOverride:     c.UserInstructionOverride,
		AgentName:                   c.AgentName,
		ReasoningEffort:             c.ReasoningEffort,
		SkillsDirs:                  c.SkillsDirs,
		MCPConfigFiles:              c.MCPConfigFiles,
		ProjectMCPConfigFiles:       projectMCPConfigFiles,
		MCPInline:                   c.MCPInline,
		PluginDirs:                  c.PluginDirs,
		SystemPromptFile:            c.SystemPromptFile,
		SystemPromptAppend:          c.SystemPromptAppend,
		AgentsDocPath:               c.AgentsDocPath,
		NonInteractive:              c.NonInteractive,
		Manager:                     c.Manager,
		ProjectManager:              c.ProjectManager,
		SessionSpawning:             c.SessionSpawning,
		TurnEndsProcess:             c.TurnEndsProcess,
		ContextStrategy:             c.ContextStrategy,
		CompactAtPercent:            c.CompactAtPercent,
		ShareTasksWithChildren:      c.ShareTasksWithChildren,
		ResultToolName:              c.ResultToolName,
		EnableLoopDetection:         c.EnableLoopDetection,
		LoopDetectionWindow:         c.LoopDetectionWindow,
		ModelFallbacks:              c.ModelFallbacks,
		SystemPromptAsUser:          c.SystemPromptAsUser,
		OpenAIResponsesContinuation: c.OpenAIResponsesContinuation,
		ProviderIdleTimeout:         c.ProviderIdleTimeout,
		Sandbox:                     c.Sandbox,
		SandboxNet:                  c.SandboxNet,
		CommitProvenance:            c.CommitProvenance,
		WorktreeDir:                 c.WorktreeDir,
		VisionModel:                 c.VisionModel,
		PreloadTools:                c.PreloadTools,
		CodeMode:                    c.CodeMode,
		ToolMode:                    c.ToolMode,
		CodeLLMModel:                c.CodeLLMModel,
	}
}

// mcpConfigFiles is MCPConfigFiles for discovery by a session working in env.
func (c SessionConfig) mcpConfigFiles(env execenv.ExecutionEnvironment) []mcpconfig.ConfigFile {
	dir := ""
	if env != nil {
		dir = env.WorkingDirectory()
	}
	return mcpconfig.ConfigFiles(c.MCPConfigFiles, c.ProjectMCPConfigFiles, dir)
}

// restoredProjectMCPConfigFiles is the ProjectMCPConfigFiles of a session restored
// in dir with cfg from its snapshot. A snapshot that does not record who named its
// files gets every one that lies in the project, and any saved file that projectFiles
// currently classifies as project-named requires approval too. userFiles are the
// ones the user names now, which are theirs.
func restoredProjectMCPConfigFiles(cfg SessionConfig, dir string, userFiles, projectFiles []string) []string {
	project, projectErr := identifier.ResolveProject(dir)
	files := slices.Clone(cfg.ProjectMCPConfigFiles)
	wasRecorded := files != nil
	if !wasRecorded && len(cfg.MCPConfigFiles) > 0 {
		files = slices.Clone(cfg.MCPConfigFiles)
		if projectErr == nil {
			files = identifier.PathsInProject(project, files)
		}
	}
	for _, path := range cfg.MCPConfigFiles {
		if wasRecorded && projectErr == nil && len(identifier.PathsInProject(project, []string{path})) > 0 {
			continue
		}
		if slices.Contains(projectFiles, path) && !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	return slices.DeleteFunc(files, func(path string) bool { return slices.Contains(userFiles, path) })
}

// configFromSnapshot rebuilds a SessionConfig from its persisted wire fields.
// Engine-only fields (StateDir, ResolveProfile, retry policy, spawn linkage,
// test hooks) are not persisted and are left zero for the caller to repopulate —
// matching the pre-carve behavior, where those json:"-" fields were always zero
// after loading a meta.json or snapshot from disk.
func configFromSnapshot(s schema.ConfigSnapshot) SessionConfig {
	return SessionConfig{
		MemoryProjectID:             s.MemoryProjectID,
		DisableMemory:               s.DisableMemory,
		MaxToolRoundsPerInput:       s.MaxToolRoundsPerInput,
		MaxTurns:                    s.MaxTurns,
		DefaultCommandTimeoutMS:     s.DefaultCommandTimeoutMS,
		MaxCommandTimeoutMS:         s.MaxCommandTimeoutMS,
		MaxSubagentDepth:            s.MaxSubagentDepth,
		DisableSubagents:            s.DisableSubagents,
		MaxConcurrentDelegateTurns:  s.MaxConcurrentDelegateTurns,
		MaxRetainedTerminal:         s.MaxRetainedTerminal,
		ToolOutputLimits:            s.ToolOutputLimits,
		UserInstructionOverride:     s.UserInstructionOverride,
		AgentName:                   s.AgentName,
		Manager:                     s.Manager,
		ProjectManager:              s.ProjectManager,
		SessionSpawning:             s.SessionSpawning,
		ReasoningEffort:             s.ReasoningEffort,
		SkillsDirs:                  s.SkillsDirs,
		MCPConfigFiles:              s.MCPConfigFiles,
		ProjectMCPConfigFiles:       s.ProjectMCPConfigFiles,
		MCPInline:                   s.MCPInline,
		PluginDirs:                  s.PluginDirs,
		SystemPromptFile:            s.SystemPromptFile,
		SystemPromptAppend:          s.SystemPromptAppend,
		AgentsDocPath:               s.AgentsDocPath,
		NonInteractive:              s.NonInteractive,
		TurnEndsProcess:             s.TurnEndsProcess,
		ContextStrategy:             s.ContextStrategy,
		CompactAtPercent:            s.CompactAtPercent,
		ShareTasksWithChildren:      s.ShareTasksWithChildren,
		ResultToolName:              s.ResultToolName,
		EnableLoopDetection:         s.EnableLoopDetection,
		LoopDetectionWindow:         s.LoopDetectionWindow,
		ModelFallbacks:              s.ModelFallbacks,
		SystemPromptAsUser:          s.SystemPromptAsUser,
		OpenAIResponsesContinuation: s.OpenAIResponsesContinuation,
		ProviderIdleTimeout:         s.ProviderIdleTimeout,
		Sandbox:                     s.Sandbox,
		SandboxNet:                  s.SandboxNet,
		CommitProvenance:            s.CommitProvenance,
		WorktreeDir:                 s.WorktreeDir,
		VisionModel:                 s.VisionModel,
		PreloadTools:                s.PreloadTools,
		CodeMode:                    s.CodeMode,
		ToolMode:                    s.ToolMode,
		CodeLLMModel:                s.CodeLLMModel,
	}
}

// ParseProviderIdleTimeout parses a positive Go duration. Empty selects ten minutes.
func ParseProviderIdleTimeout(value string) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return 10 * time.Minute, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("provider_idle_timeout must be a positive duration (for example 10m): %q", value)
	}
	return d, nil
}

// Accepted compact_at_percent range. The floor keeps a typo from compacting
// on nearly every request.
const (
	MinCompactAtPercent = 20
	MaxCompactAtPercent = 100
)

// ValidateCompactAtPercent checks a compact_at_percent setting: zero selects
// the default, otherwise the percent must lie in [20, 100].
func ValidateCompactAtPercent(percent int) error {
	if percent == 0 || (percent >= MinCompactAtPercent && percent <= MaxCompactAtPercent) {
		return nil
	}
	return fmt.Errorf("compact_at_percent must be between %d and %d: %d", MinCompactAtPercent, MaxCompactAtPercent, percent)
}

// defaultMaxConcurrentDelegateTurns is the default tree-wide cap on
// concurrently running delegate turns (spec §4). Configurable per root session
// via SessionConfig.MaxConcurrentDelegateTurns.
const defaultMaxConcurrentDelegateTurns = 50

// defaultMaxConcurrentDriveTurns caps concurrently running drive-down
// notification turns tree-wide. Drives budget separately from spawns so
// notification maintenance can never starve user fan-out (and vice versa).
const defaultMaxConcurrentDriveTurns = 8

// errTreeAtCapacity is the sentinel matched by errors.Is when a spawn or
// resume cannot claim a tree-counter slot. The model-facing text is formatted
// by treeCapacityError with the live cap; the "tree_at_capacity" prefix token
// is preserved for matchers, including the trailing period, so ST1005's
// no-trailing-punctuation rule is suppressed here.
//
//nolint:staticcheck // ST1005: model-facing text is spec-pinned, period included.
var errTreeAtCapacity = errors.New("tree_at_capacity")

// treeCapacityError is the formatted spawn/resume failure at tree capacity.
// It carries the live cap and the job/drive occupancy split so the error names
// the configured limit and what is holding it, rather than a hardcoded one.
// jobs counts holders of spawn-budget slots; drives counts drive turns in
// flight on the separate drive budget (sourced from driveCounter, since drive
// turns no longer hold spawn-budget slots).
type treeCapacityError struct {
	cap    int64
	jobs   int64
	drives int64
}

func (e *treeCapacityError) Error() string {
	return fmt.Sprintf("tree_at_capacity: %d delegate turn slots in use across this session tree (%d delegate jobs, %d drive turns). "+
		"Wait for completions to free slots, job_stop work you no longer need, or narrow your fan-out and retry.", e.cap, e.jobs, e.drives)
}

// Is lets errors.Is(err, errTreeAtCapacity) match the formatted error.
func (e *treeCapacityError) Is(target error) bool { return target == errTreeAtCapacity }

// reserveDriveSlot claims a drive-budget slot for a drive-down notification
// turn against the session's driveCounter. A session with no drive counter
// (never minted) is unbounded and always succeeds with a nil reservation that
// releases to a no-op.
func (s *Session) reserveDriveSlot() (*supervision.TreeReservation, bool) {
	if s == nil || s.driveCounter == nil {
		return nil, true
	}
	reservation := s.driveCounter.Reserve()
	return reservation, reservation != nil
}

// RuntimeDir computes the XDG-compliant state directory for a canonical
// project ID.
// If overrideDir is non-empty, it is returned directly without resolving the
// project. Otherwise the project is resolved and its canonical ID is used.
func RuntimeDir(workDir, overrideDir string) (identifier.Project, string, error) {
	return RuntimeDirWithStateHome(workDir, overrideDir, "")
}

// RuntimeDirWithStateHome computes the project state directory like RuntimeDir,
// but uses stateHome as the base when it is non-empty instead of the XDG state
// home (userdirs.StateHome). It fails with userdirs.ErrNoStateHome when neither
// is available.
// If overrideDir is non-empty, it is returned directly without resolving the
// project. Otherwise the result is <base>/evener/projects/<Project.ID>.
func RuntimeDirWithStateHome(workDir, overrideDir, stateHome string) (identifier.Project, string, error) {
	if overrideDir != "" {
		return identifier.Project{}, overrideDir, nil
	}
	project, err := identifier.ResolveProject(workDir)
	if err != nil {
		return identifier.Project{}, "", err
	}
	dir, err := RuntimeDirForProjectWithStateHome(project, stateHome)
	if err != nil {
		return identifier.Project{}, "", err
	}
	return project, dir, nil
}

// RuntimeDirForProjectWithStateHome returns the state directory for an
// already-resolved project without performing filesystem or Git resolution.
// Callers that have a Project from an earlier launch-resolution boundary use
// this to carry identity forward without resolving the active cwd again.
func RuntimeDirForProjectWithStateHome(project identifier.Project, stateHome string) (string, error) {
	if stateHome == "" {
		stateHome = envvars.XDGStateHome.Getenv()
	}
	root, err := userdirs.StateRoot(stateHome, userdirs.HomeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", project.ID), nil
}

// CacheDir returns the global cache directory: $XDG_CACHE_HOME/evener/
func CacheDir() string {
	return filepath.Join(xdgCacheHome(), "evener")
}

// xdgCacheHome returns $XDG_CACHE_HOME or ~/.cache per the XDG spec.
func xdgCacheHome() string {
	if v := envvars.XDGCacheHome.Getenv(); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return filepath.Join(home, ".cache")
}
