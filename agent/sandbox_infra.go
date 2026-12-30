package agent

import (
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/sandboxinfra"
)

// SessionInfraRoots returns the session's hook and MCP-server paths: the read/
// exec roots a sandboxed session needs so its SessionStart (and every other) hook
// script and its stdio MCP-server programs can actually run. Ruled 2026-08-06:
// hooks and MCP servers are session INFRASTRUCTURE and must work in every sandbox
// mode. Before that, a hook script installed in the plugin cache — outside
// restricted mode's worktree-only read/exec surface — died with exit 126,
// "Operation not permitted".
//
// Every root is derived from the session's ACTUAL configuration, never from a
// home-directory glob such as ~/.claude/plugins/*:
//
//   - Each selected plugin root in cfg.PluginDirs. A fresh native launch
//     resolves these paths before sandbox setup. Resume reuses saved paths.
//     A plugin directory holds hook scripts and bundled MCP servers, and
//     a hook's command is an arbitrary shell string that cannot be parsed for the
//     script path it will exec.
//   - For each configured stdio MCP server, the directory holding its program,
//     plus the directory of any absolute REGULAR-FILE argument — a script-
//     interpreter server (`node /srv/mcp/server.js`) needs its script and that
//     script's neighbours, not just the interpreter.
//
// A glob would be wrong twice over: it would grant plugin caches this session does
// not load, and it would miss a --plugin-dir or MCP server configured anywhere
// else.
//
// # Only inputs the model cannot write may feed this
//
// MCP servers come from mcpconfig.DiscoverTrusted, NOT Discover: the per-project
// layer (<git root>/.evener/mcp.json) sits inside the model's own write surface, and
// a sandbox grant derived from a model-writable file would break SandboxPolicy's
// core promise that nothing the model does mid-session can widen its own box. The
// concrete escalation: plant .evener/mcp.json naming a path, spawn a delegate with
// sandbox="restricted" (which re-derives these roots live), and read whatever you
// named. A project-declared MCP server still CONNECTS normally — it just cannot
// hand itself filesystem roots. Its program must already be reachable (inside the
// worktree, or under a system root). A file in the project that its launch settings
// name (cfg.ProjectMCPConfigFiles) counts only while the user's approval matches its
// content, so editing it withdraws its roots instead of moving them.
//
// Every candidate is then filtered by infraGuard, which refuses shared,
// multi-tenant locations — see sandbox.RootGuard for the exact rule.
//
// The result is a read/exec grant only — SandboxPolicy.InfraReadRoots reaches the
// spawned layer and never a write root — and the credential denylist still wins
// over it (sandbox.Resolve drops any root at or under a masked path, and both
// backends deny masked paths after every allow).
//
// It is fail-soft: a config layer that cannot be read contributes no roots rather
// than failing session start, because the same config is loaded again (with proper
// diagnostics) by initMCP and initPlugins.
//
// Callers invoke it only for a sandboxed session, so an unsandboxed run never
// pays for the config reads.
func SessionInfraRoots(cfg SessionConfig, env execenv.ExecutionEnvironment) []string {
	return sandboxinfra.Roots(env, cfg.PluginDirs, cfg.mcpConfigFiles, cfg.MCPInline, cfg.ApproveProjectMCP)
}
