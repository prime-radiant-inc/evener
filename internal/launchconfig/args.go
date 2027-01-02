package launchconfig

import (
	"strconv"
	"strings"
)

// ToArgs renders the Effective layer of Resolved into the argv slice
// `evener serve` understands. Order is deterministic and matches the order
// evener's flag parser sees them: scalars first, then list fields in the
// order they appear in the Layer struct.
func ToArgs(r Resolved) []string {
	var out []string
	add := func(flag, value string) {
		out = append(out, flag, value)
	}
	e := r.Effective
	if e.Model != "" {
		add("--model", e.Model)
	}
	if e.FastCheapModel != "" {
		add("--fast-cheap-model", e.FastCheapModel)
	}
	if e.Agent != "" {
		add("--agent", e.Agent)
	}
	if e.ReasoningEffort != "" {
		add("--reasoning-effort", e.ReasoningEffort)
	}
	if e.CommitProvenance != "" {
		add("--commit-provenance", e.CommitProvenance)
	}
	// Boolean startup capability: rendered only when enabled, so off and unset
	// both leave the daemon's own default (off) in force.
	if e.SessionSpawning != nil && *e.SessionSpawning {
		out = append(out, "--session-spawning")
	}
	if e.WorktreeDir != "" {
		add("--worktree-dir", e.WorktreeDir)
	}
	if e.ContextStrategy != "" {
		add("--context-strategy", e.ContextStrategy)
	}
	if e.CompactAtPercent != nil {
		add("--compact-at-percent", strconv.Itoa(*e.CompactAtPercent))
	}
	if e.ProviderIdleTimeout != "" {
		add("--provider-idle-timeout", e.ProviderIdleTimeout)
	}
	if e.OpenAIResponsesContinuation != "" {
		add("--openai-responses-continuation", e.OpenAIResponsesContinuation)
	}
	if e.MaxRounds != nil {
		add("--max-rounds", strconv.Itoa(*e.MaxRounds))
	}
	if e.MaxSubagentDepth != nil {
		add("--max-subagent-depth", strconv.Itoa(*e.MaxSubagentDepth))
	}
	if e.MaxConcurrentDelegateTurns != nil {
		add("--max-concurrent-delegates", strconv.Itoa(*e.MaxConcurrentDelegateTurns))
	}
	if e.MaxRetainedTerminal != nil {
		add("--max-retained-terminal", strconv.Itoa(*e.MaxRetainedTerminal))
	}
	if e.NonInteractive != nil && *e.NonInteractive {
		out = append(out, "--non-interactive")
	}
	// Emitted in both directions so the spawned argv names the resolved choice
	// and a launch layer can re-enable over a disabling default; an unset value
	// emits nothing (evener's own default, which is enabled). The flag spells
	// the negation, and as a Bool flag it takes only the single equals-form
	// token.
	if e.MemoryEnabled != nil {
		out = append(out, "--disable-memory="+strconv.FormatBool(!*e.MemoryEnabled))
	}
	if e.AppReplaySize != nil {
		add("--app-replay-size", strconv.Itoa(*e.AppReplaySize))
	}
	if e.SystemPromptMode == "file" && e.SystemPromptFile != "" {
		add("--system-prompt", e.SystemPromptFile)
	}
	if e.SystemPromptAppendMode == "file" && e.SystemPromptAppendFile != "" {
		add("--system-prompt-append", e.SystemPromptAppendFile)
	}
	if e.Verbose != nil && *e.Verbose {
		out = append(out, "--verbose")
	}
	// Emitted in both directions so a higher layer can override a global
	// default back to off; an unset value emits nothing (evener's own default,
	// which is off).
	if e.APILog != nil {
		add("--api-log", onOff(*e.APILog))
	}
	if e.TraceFile != "" {
		add("--trace", e.TraceFile)
	}
	if e.CPUProfile != "" {
		add("--cpu-profile", e.CPUProfile)
	}
	if e.ExportATIFPath != "" {
		add("--export-atif", e.ExportATIFPath)
	}
	if e.ExportATIFProviderHandles != "" {
		add("--export-atif-provider-handles", e.ExportATIFProviderHandles)
	}
	// An explicit off mode is emitted so a launch layer can override a global
	// default back to off; an unset mode emits nothing (evener's own default).
	if e.Sandbox != "" {
		add("--sandbox", e.Sandbox)
	}
	// Emit --sandbox-net only alongside a non-off mode: evener ignores the flag without
	// a sandbox, so passing it alone would be a silent no-op.
	if e.SandboxNet != nil && !SandboxIsOff(e.Sandbox) {
		add("--sandbox-net", onOff(*e.SandboxNet))
	}
	for _, d := range e.SkillsDirs {
		add("--skills-dir", d)
	}
	for _, d := range e.PluginDirs {
		add("--plugin-dir", d)
	}
	for _, d := range e.MCPConfigs {
		add("--mcp-config", d)
	}
	for _, d := range r.ProjectMCPConfigs {
		add("--project-mcp-config", d)
	}
	for _, d := range e.SystemPromptAppend {
		add("--system-prompt-append", d)
	}
	if e.ModelFallbacks != nil {
		for _, m := range *e.ModelFallbacks {
			add("--model-fallback", m)
		}
	}
	if e.EnabledPlugins != nil {
		out = append(out, "--enabled-plugins="+strings.Join(*e.EnabledPlugins, ","))
	}
	for _, m := range e.MCPs {
		add("--mcp", MCPSpecArg(m))
	}
	// Unconditional, and always last: the retirement deadline is a runtime
	// launch parameter the child must see explicitly. Zero renders "0s"
	// (disabled), so an absent Hub assignment can never look like "use the
	// child's own default" — the standalone serve default and the Hub's
	// one-hour default are different values for the same flag.
	add("--daemon-idle-timeout", r.DaemonIdleTimeout.String())
	// Boolean flag, rendered only when set: Manager is a start-time property and
	// absent is the ordinary session. Unlike the idle deadline there is no
	// "explicitly off" distinction worth carrying to every ordinary launch.
	if r.ProjectManager {
		out = append(out, "--project-manager")
	} else if r.Manager {
		out = append(out, "--manager")
	}
	if r.PeerMessaging {
		out = append(out, "--peer-messaging")
	}
	return out
}

// MCPSpecArg renders one inline MCP server as the `--mcp name:command args...`
// value a spawned session receives. ToArgs and the hub settings overview share
// this spelling so the probed set cannot drift from the launched one.
func MCPSpecArg(m MCPServerSpec) string {
	spec := m.Name + ":" + m.Command
	if len(m.Args) > 0 {
		spec += " " + strings.Join(m.Args, " ")
	}
	return spec
}

// onOff renders a boolean as the on|off token evener's --sandbox-net flag accepts.
func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}
