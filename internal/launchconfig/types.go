// Package launchconfig owns the layered configuration that hub-evener
// passes when launching a evener serve subprocess. Layers (global, in-repo,
// local per-project, per-launch) are merged into a single Resolved
// value which is then turned into argv + env via ToArgs/ToEnv.
package launchconfig

import (
	"time"

	"primeradiant.com/evener/identifier"
)

// Layer is one writable or in-memory layer of launch configuration. All
// scalar value fields are pointer-typed so the merge logic can
// distinguish "not set at this layer" from "explicitly zero."
type Layer struct {
	Schema                      int               `toml:"schema,omitempty"`
	Model                       string            `toml:"model,omitempty"`
	FastCheapModel              string            `toml:"fast_cheap_model,omitempty"`
	Agent                       string            `toml:"agent,omitempty"`
	ReasoningEffort             string            `toml:"reasoning_effort,omitempty"`
	ContextStrategy             string            `toml:"context_strategy,omitempty"`
	CompactAtPercent            *int              `toml:"compact_at_percent,omitempty"`
	OpenAIResponsesContinuation string            `toml:"openai_responses_continuation,omitempty"`
	ProviderIdleTimeout         string            `toml:"provider_idle_timeout,omitempty"`
	Sandbox                     string            `toml:"sandbox,omitempty"`
	CommitProvenance            string            `toml:"commit_provenance,omitempty"`
	SessionSpawning             *bool             `toml:"session_spawning,omitempty"`
	WorktreeDir                 string            `toml:"worktree_dir,omitempty"`
	SandboxNet                  *bool             `toml:"sandbox_net,omitempty"`
	MaxRounds                   *int              `toml:"max_rounds,omitempty"`
	MaxSubagentDepth            *int              `toml:"max_subagent_depth,omitempty"`
	MaxConcurrentDelegateTurns  *int              `toml:"max_concurrent_delegate_turns,omitempty"`
	MaxRetainedTerminal         *int              `toml:"max_retained_terminal,omitempty"`
	NonInteractive              *bool             `toml:"non_interactive,omitempty"`
	MemoryEnabled               *bool             `toml:"memory_enabled,omitempty"`
	AppReplaySize               *int              `toml:"app_replay_size,omitempty"`
	SkillsDirs                  []string          `toml:"skills_dirs,omitempty"`
	PluginDirs                  []string          `toml:"plugin_dirs,omitempty"`
	MCPConfigs                  []string          `toml:"mcp_configs,omitempty"`
	SystemPromptMode            string            `toml:"system_prompt_mode,omitempty"`
	SystemPromptFile            string            `toml:"system_prompt_file,omitempty"`
	SystemPromptText            string            `toml:"system_prompt_text,omitempty"`
	SystemPromptAppendMode      string            `toml:"system_prompt_append_mode,omitempty"`
	SystemPromptAppendFile      string            `toml:"system_prompt_append_file,omitempty"`
	SystemPromptAppendText      string            `toml:"system_prompt_append_text,omitempty"`
	SystemPromptAppend          []string          `toml:"system_prompt_append,omitempty"`
	ModelFallbacks              *[]string         `toml:"model_fallbacks,omitempty"`
	EnabledPlugins              *[]string         `toml:"-"`
	MCPs                        []MCPServerSpec   `toml:"mcps,omitempty"`
	Env                         map[string]string `toml:"env,omitempty"`
	Verbose                     *bool             `toml:"verbose,omitempty"`
	APILog                      *bool             `toml:"api_log,omitempty"`
	TraceFile                   string            `toml:"trace_file,omitempty"`
	CPUProfile                  string            `toml:"cpu_profile,omitempty"`
	ExportATIFPath              string            `toml:"export_atif_path,omitempty"`
	ExportATIFProviderHandles   string            `toml:"export_atif_provider_handles,omitempty"`
}

// MCPServerSpec describes one MCP server entry. Matches the shape passed
// to `evener serve --mcp name:command args...`.
type MCPServerSpec struct {
	Name    string   `toml:"name"`
	Command string   `toml:"command"`
	Args    []string `toml:"args,omitempty"`
}

// LayerName identifies which layer a value came from.
type LayerName string

const (
	LayerGlobal  LayerName = "global"
	LayerRepo    LayerName = "repo"
	LayerProject LayerName = "project"
	LayerLaunch  LayerName = "launch"
)

// Resolved is the output of merging every layer. Provenance maps each
// effective field name to the topmost contributing LayerName.
type Resolved struct {
	// Project is the identity resolved for the active launch cwd. It is kept
	// separate from the active cwd used to execute the daemon.
	Project    identifier.Project
	Effective  Layer
	Layers     map[LayerName]Layer
	Provenance map[string]LayerName
	Repo       *RepoStatus
	// Local is the trust outcome of <cwd>/.evener/launch.local.toml. Nil when the
	// resolution loads no project directory.
	Local *RepoStatus
	// MCP is the trust outcome of the project's .evener/mcp.json, and NamedMCP of
	// the ProjectMCPConfigs that exist. Resolve leaves them nil: sessions check
	// those files themselves, and only a reviewer needs them here.
	MCP      *RepoStatus
	NamedMCP []*RepoStatus
	// ProjectMCPConfigs are the Effective.MCPConfigs that only the project's
	// launch files name. A session uses one only once it is approved.
	ProjectMCPConfigs []string
	// RefusedRepoMCPConfigs are MCP config paths declared by an approved
	// .evener/launch.toml that failed checkout containment (and are not also
	// named by the user). Resume passes them alongside ProjectMCPConfigs so
	// older saved snapshots do not keep loading them without approval, while
	// new sessions and approval listings ignore them.
	RefusedRepoMCPConfigs []string
	Diagnostics           []Diagnostic
	// DaemonIdleTimeout is a runtime-only launch parameter (the Hub's
	// configured idle-retirement deadline), not a config layer: it is never
	// read from or written to launch.toml. The Hub assigns it after layer
	// resolution on both spawn and resume, and ToArgs renders it
	// unconditionally so the child always sees an explicit value — a zero
	// here means "automatic retirement disabled", never "flag absent".
	DaemonIdleTimeout time.Duration
	// Manager starts the daemon as a Manager of the sessions its hub can reach.
	// Like DaemonIdleTimeout it is a runtime-only launch parameter, never read
	// from or written to launch.toml: the Hub assigns it from the start request,
	// and the daemon persists it with the session so a resume keeps it.
	Manager        bool
	ProjectManager bool
	// DaemonNice is a runtime-only launch parameter like DaemonIdleTimeout: the
	// Hub's configured scheduling niceness for the daemon it is about to start.
	// It is never read from or written to launch.toml; the Hub assigns it on
	// both spawn and resume, and its launcher applies it to the child process.
	DaemonNice int
	// PeerMessaging is a runtime-only launch parameter like DaemonIdleTimeout:
	// the Hub's switch for sessions listing and messaging each other, assigned
	// from its current config on both spawn and resume.
	PeerMessaging bool
}

// TrustState describes the trust outcome of a configuration file kept in a
// project directory.
type TrustState string

const (
	TrustAbsent    TrustState = "absent"
	TrustUntrusted TrustState = "untrusted"
	TrustTrusted   TrustState = "trusted"
	TrustChanged   TrustState = "changed"
	TrustRejected  TrustState = "rejected"
)

// RepoStatus describes one configuration file found in a project directory, and
// whether the user approved its current content.
type RepoStatus struct {
	Path    string
	Hash    string
	Trust   TrustState
	Preview string
	// AffectsMCP reports whether the file declares anything MCP discovery reads.
	// A launch file that cannot be read might, so it counts.
	AffectsMCP bool
}

// Diagnostic is a non-fatal note from the resolver. Surfaced on the wire.
type Diagnostic struct {
	Layer   LayerName
	Field   string
	Message string
}

// Meta is the contents of ~/.evener/projects/<id>/meta.toml.
type Meta struct {
	Schema    int       `toml:"schema"`
	CWD       string    `toml:"cwd"`
	CreatedAt time.Time `toml:"created_at"`
	Trust     MetaTrust `toml:"trust,omitempty"` // .evener/launch.toml
	// LocalTrust covers .evener/launch.local.toml. A clone can ship that file, so
	// it needs the same approval as launch.toml unless the hub itself wrote it.
	LocalTrust MetaTrust `toml:"local_trust,omitempty"`
	// MCPTrust covers .evener/mcp.json and MCP config files that the project's
	// launch files name.
	MCPTrust MetaTrust `toml:"mcp_trust,omitempty"`
}

// MetaTrust records the TOFU decision for configuration files kept in or named
// by a project directory.
type MetaTrust struct {
	// Hashes is the set of content hashes that have been explicitly trusted or
	// rejected. New trust decisions append to this set so that branch-switching
	// with different .evener/launch.toml content does not require re-prompting.
	Hashes []string `toml:"hashes,omitempty"`
	// Files maps each approved MCP config file key to its last approved content
	// hash so status reporting distinguishes an edited previously approved file
	// (TrustChanged) from an unreviewed sibling file (TrustUntrusted).
	Files     map[string]string `toml:"files,omitempty"`
	Decision  string            `toml:"decision,omitempty"` // "trusted" | "rejected"
	DecidedAt time.Time         `toml:"decided_at,omitempty"`
}
