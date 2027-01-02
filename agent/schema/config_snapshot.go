package schema

import (
	"maps"
	"slices"
)

// ConfigSnapshot is the persisted, wire-serializable projection of an agent
// session's configuration. It holds exactly the json-tagged fields of the
// engine's SessionConfig — same names, same tags, same declaration order — so a
// session's meta.json and snapshot files round-trip byte-for-byte across the
// type boundary. Engine-only fields (StateDir, ResolveProfile, retry policy,
// spawn linkage, test hooks) are never serialized and so do not appear here.
// See the engine's SessionConfig for the authoritative semantics and defaults
// of each field.
type ConfigSnapshot struct {
	MemoryProjectID            string                     `json:"memory_project_id,omitempty"`
	DisableMemory              bool                       `json:"disable_memory,omitempty"`
	MaxToolRoundsPerInput      int                        `json:"max_tool_rounds_per_input,omitempty"`     // tool-call rounds per ProcessInput before TURN_LIMIT
	MaxTurns                   int                        `json:"max_turns,omitempty"`                     // lifetime cap on user inputs (0 = unlimited)
	DefaultCommandTimeoutMS    int                        `json:"default_command_timeout_ms,omitempty"`    // default shell/exec timeout
	MaxCommandTimeoutMS        int                        `json:"max_command_timeout_ms,omitempty"`        // ceiling on a requested per-command timeout
	MaxSubagentDepth           int                        `json:"max_subagent_depth"`                      // resolved nesting depth, zero when DisableSubagents is set
	DisableSubagents           bool                       `json:"disable_subagents,omitempty"`             // the launch selected max_subagent_depth=0
	MaxConcurrentDelegateTurns int                        `json:"max_concurrent_delegate_turns,omitempty"` // tree-wide cap on running delegate turns
	MaxRetainedTerminal        int                        `json:"max_retained_terminal,omitempty"`         // tree-wide cap on resident idle terminal child-runtime subtrees
	ToolOutputLimits           map[string]ToolOutputLimit `json:"tool_output_limits,omitempty"`            // per-tool output truncation overrides
	UserInstructionOverride    string                     `json:"user_instruction_override,omitempty"`     // text appended at the end of the system prompt
	AgentName                  string                     `json:"agent_name,omitempty"`                    // persona selected for prompt composition
	// Manager records this session's start-time Manager property. Resume
	// restores it from here; the hub never re-asserts it and it cannot be off.
	Manager                     bool     `json:"manager,omitempty"`
	ProjectManager              bool     `json:"project_manager,omitempty"`
	SessionSpawning             bool     `json:"session_spawning,omitempty"`
	ReasoningEffort             string   `json:"reasoning_effort,omitempty"`              // reasoning-effort passthrough (minimal|low|medium|high|xhigh|max|none)
	SkillsDirs                  []string `json:"skills_dirs,omitempty"`                   // extra directories scanned for skills
	MCPConfigFiles              []string `json:"mcp_config_files,omitempty"`              // paths to .mcp.json files
	ProjectMCPConfigFiles       []string `json:"project_mcp_config_files,omitzero"`       // the mcp_config_files that project launch settings named; need approval. Nil: not recorded
	MCPInline                   []string `json:"mcp_inline,omitempty"`                    // inline MCP server specs
	PluginDirs                  []string `json:"plugin_dirs,omitempty"`                   // directories scanned for plugins
	SystemPromptFile            string   `json:"system_prompt_file,omitempty"`            // replacement base instruction prelude
	SystemPromptAppend          []string `json:"system_prompt_append,omitempty"`          // file paths appended to the system prompt
	AgentsDocPath               string   `json:"agents_doc_path,omitempty"`               // personal AGENTS.md loaded ahead of project docs; empty resolves the process environment's config root
	NonInteractive              bool     `json:"non_interactive,omitempty"`               // no human available for questions/confirmation
	TurnEndsProcess             bool     `json:"turn_ends_process,omitempty"`             // the process exits with the turn (one-shot run), so nothing reports later
	ContextStrategy             string   `json:"context_strategy,omitempty"`              // context-management strategy
	CompactAtPercent            int      `json:"compact_at_percent,omitempty"`            // percent of the context window at which automatic compaction triggers; zero is the default
	ShareTasksWithChildren      bool     `json:"share_tasks_with_children,omitempty"`     // pass the task store to spawned children
	ResultToolName              string   `json:"result_tool_name,omitempty"`              // override for the result tool name
	EnableLoopDetection         *bool    `json:"enable_loop_detection,omitempty"`         // repeated-tool-call loop detection (nil = enabled)
	LoopDetectionWindow         int      `json:"loop_detection_window,omitempty"`         // recent tool-call signatures examined
	ModelFallbacks              []string `json:"model_fallbacks,omitempty"`               // provider/model chain tried on permanent errors
	SystemPromptAsUser          bool     `json:"system_prompt_as_user,omitempty"`         // fold the system prompt into the first user message
	OpenAIResponsesContinuation string   `json:"openai_responses_continuation,omitempty"` // OpenAI Responses continuation mode: off|auto
	ProviderIdleTimeout         string   `json:"provider_idle_timeout,omitempty"`         // positive response-byte idle duration; default 10m
	Sandbox                     string   `json:"sandbox,omitempty"`                       // sandbox mode name (off|read-only|workspace-write|restricted); empty = off
	SandboxNet                  *bool    `json:"sandbox_net,omitempty"`                   // sandbox network decision; nil = default (on when sandboxed)
	CommitProvenance            string   `json:"commit_provenance,omitempty"`             // commit message provenance: empty/coauthor = on, off = omit the instruction
	WorktreeDir                 string   `json:"worktree_dir,omitempty"`                  // where new managed worktrees go; empty = under the state root
	VisionModel                 string   `json:"vision_model,omitempty"`                  // vision side-channel routing: "" | "off" | "model" | "provider/model"
	PreloadTools                []string `json:"preload_tools,omitempty"`                 // extra canonical or provider-visible tool names preloaded in full at session start
	CodeMode                    bool     `json:"code_mode,omitempty"`                     // code-mode workspace execution enabled
	ToolMode                    string   `json:"tool_mode,omitempty"`                     // tool advertisement mode for code-mode sessions
	CodeLLMModel                string   `json:"code_llm_model,omitempty"`                // optional default route for code-mode sub-LM calls
}

// Clone returns an independently mutable copy of the persisted configuration.
func (s ConfigSnapshot) Clone() ConfigSnapshot {
	clone := s
	if s.ToolOutputLimits != nil {
		clone.ToolOutputLimits = make(map[string]ToolOutputLimit, len(s.ToolOutputLimits))
		maps.Copy(clone.ToolOutputLimits, s.ToolOutputLimits)
	}
	clone.SkillsDirs = append([]string(nil), s.SkillsDirs...)
	clone.MCPConfigFiles = append([]string(nil), s.MCPConfigFiles...)
	clone.ProjectMCPConfigFiles = slices.Clone(s.ProjectMCPConfigFiles) // keeps empty distinct from nil
	clone.MCPInline = append([]string(nil), s.MCPInline...)
	clone.PluginDirs = append([]string(nil), s.PluginDirs...)
	clone.SystemPromptAppend = append([]string(nil), s.SystemPromptAppend...)
	if s.EnableLoopDetection != nil {
		enabled := *s.EnableLoopDetection
		clone.EnableLoopDetection = &enabled
	}
	clone.ModelFallbacks = append([]string(nil), s.ModelFallbacks...)
	if s.SandboxNet != nil {
		network := *s.SandboxNet
		clone.SandboxNet = &network
	}
	clone.PreloadTools = append([]string(nil), s.PreloadTools...)
	return clone
}
