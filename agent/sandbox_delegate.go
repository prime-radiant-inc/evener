package agent

import (
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/sandboxinfra"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

type delegatePreparedEnvironment struct {
	env       execenv.ExecutionEnvironment
	ownsFresh bool
}

type delegatePreparedEnvironmentContextKey struct{}

// delegateSandboxSchemaForEnv is the lock-safe form used while tool/prompt
// caches are rebuilt under s.mu. Callers must pass the environment snapshot
// they already own instead of calling currentEnv again.
func (s *Session) delegateSandboxSchemaForEnv(env execenv.ExecutionEnvironment) tool.DelegateSandboxSchema {
	host := s.sandboxHostFactsForEnv(env)
	if !delegatebox.BackendAvailable(host) {
		return tool.DelegateSandboxSchema{Available: false}
	}
	parent := delegatebox.Parent(env)
	modes := make([]string, 0, len(sandbox.AllModes()))
	for _, mode := range sandbox.AllModes() {
		if parent.ModeAllowed(mode) {
			modes = append(modes, mode.String())
		}
	}
	result := tool.DelegateSandboxSchema{
		Available:   true,
		Modes:       modes,
		SandboxEnum: tool.DelegateSandboxEnumFromModes(modes, parent.Network, parent.Mode == sandbox.ModeOff),
	}
	return result
}

func (s *Session) prepareSubagentEnvironment(workingDir string, requested *sandbox.SandboxPolicy) (execenv.ExecutionEnvironment, bool, error) {
	return s.prepareSubagentEnvironmentFor(workingDir, requested, "", "")
}

// prepareSubagentEnvironmentFor is prepareSubagentEnvironment for the child
// session childSessionID: an environment built for the child names its scratch
// after the child, in this session's root's tree, before any sandbox mints it,
// so the child's scratch is kept until the root is archived and reopened when
// the child is restored. recordedScratchBase is a restored child's
// SessionMeta.ScratchTempDir. An empty childSessionID leaves the scratch disposable.
// The parent's own environment, handed over when the child needs neither a
// working dir nor a box, is never renamed.
func (s *Session) prepareSubagentEnvironmentFor(workingDir string, requested *sandbox.SandboxPolicy, childSessionID, recordedScratchBase string) (execenv.ExecutionEnvironment, bool, error) {
	subEnv := s.currentEnv()
	name := func(local *execenv.LocalExecutionEnvironment) {
		if childSessionID != "" {
			local.SetScratchIdentity(s.scratchTreeRootID(), childSessionID)
			local.SetRecordedScratchBase(recordedScratchBase)
		}
	}
	workingDir = strings.TrimSpace(workingDir)
	if local, ok := subEnv.(*execenv.LocalExecutionEnvironment); ok && local.AppsDir() != "" && workingDir == "" && requested == nil {
		workingDir = local.WorkingDirectory()
	}
	if workingDir != "" {
		local, ok := subEnv.(*execenv.LocalExecutionEnvironment)
		if s.subagentPrepareFault("working_dir_env") != nil || !ok {
			return nil, false, errors.New("execution environment does not support working_dir override")
		}
		rerooted := local.WithWorkingDirectory(workingDir)
		name(rerooted)
		rerootErr := rerooted.SandboxReRootError()
		if fault := s.subagentPrepareFault("sandbox_reroot"); fault != nil {
			rerootErr = fault
		}
		if rerootErr != nil {
			return nil, false, fmt.Errorf("sandbox cannot confine the subagent to %s: %w", workingDir, rerootErr)
		}
		subEnv = rerooted
	}
	if requested != nil {
		local, ok := subEnv.(*execenv.LocalExecutionEnvironment)
		if s.subagentPrepareFault("sandbox_env") != nil || !ok {
			return nil, false, errors.New("execution environment does not support a per-delegate sandbox")
		}
		if workingDir == "" {
			local = local.WithWorkingDirectory(local.WorkingDirectory())
			name(local)
		}
		var resolved sandbox.ResolvedPolicy
		var err error
		if fault := s.subagentPrepareFault("sandbox_resolve"); fault != nil {
			err = fault
		} else {
			policy := *requested
			policy.InfraReadRoots = SessionInfraRoots(s.configSnapshot(), local)
			resolved, err = delegatebox.ResolveForLaunch(local, policy, s.sandboxHostFactsForEnv(local))
		}
		if err != nil {
			local.DisposeSandboxScratch()
			return nil, false, fmt.Errorf("per-delegate sandbox: %w", err)
		}
		if fault := s.subagentPrepareFault("sandbox_enable"); fault != nil {
			err = fault
		} else {
			err = local.EnableSandbox(&resolved)
		}
		if err != nil {
			local.DisposeSandboxScratch()
			return nil, false, fmt.Errorf("per-delegate sandbox: %w", err)
		}
		subEnv = local
	} else if workingDir != "" {
		// A fresh isolated clone normally inherits its parent's already-provisioned
		// wrapper scratch. The degraded read-only policy has no wrapper, so the clone
		// inherits the policy but not the parent's owned scratch. Provision its own
		// before any file tool can cache an enforcement layer with no writable root.
		if local, ok := subEnv.(*execenv.LocalExecutionEnvironment); ok &&
			local.Sandbox != nil && local.Sandbox.FileToolConfined() && local.Wrapper == nil {
			if err := local.EnableSandbox(local.Sandbox); err != nil {
				local.DisposeSandboxScratch()
				return nil, false, fmt.Errorf("inherited delegate sandbox: %w", err)
			}
			subEnv = local
		}
	}
	return subEnv, workingDir != "" || requested != nil, nil
}

// scratchTreeRootID is the top-level session whose scratch tree this session's
// and its descendants' scratch live in.
func (s *Session) scratchTreeRootID() string {
	// A delegate resumed on its own is a root for its delegate resources
	// (delegateRootSessionID is its own ID), but its scratch tree is still the
	// root it was spawned under.
	if s.restoredScratchTreeRoot != "" {
		return s.restoredScratchTreeRoot
	}
	if s.delegateRootSessionID != "" {
		return s.delegateRootSessionID
	}
	return s.id
}

// CloseDiscardingScratch closes a throwaway top-level session and removes its
// scratch tree. A session's scratch normally outlives its close until the hub
// archives it; a session no hub will ever index (a tool catalog, a probe) uses
// this so it leaves nothing behind. On a delegate it only closes: the tree is
// its root's.
func (s *Session) CloseDiscardingScratch() {
	s.Close()
	if s.cfg.spawn.parentSessionID == "" {
		_ = sandbox.RemoveSessionScratchTree(s.scratchTreeRootID())
	}
}

// disposeOwnedChildScratch removes a permanently disposed child session's own
// named scratch directory (leaving any shared parent scratch untouched). It
// inspects both runtime metadata (when resident) and persisted SessionMeta so
// a wrapperless child whose EndSessionScratch already cleared its live base
// still locates its recorded scratch base and tree root. Returns a warning
// message when removal fails so callers surface leftover disk usage; absent
// scratch returns "".
func (s *Session) disposeOwnedChildScratch(childSessionID string, runtime *Session) string {
	if s == nil || childSessionID == "" || childSessionID == s.id {
		return ""
	}
	var metas []schema.SessionMeta
	if runtime != nil {
		metas = append(metas, runtime.Meta())
	}
	if stateDir := s.currentStateDir(); stateDir != "" {
		if loaded, err := schema.LoadSessionMeta(stateDir, childSessionID); err == nil {
			metas = append(metas, loaded)
		}
	}
	treeRoot := s.scratchTreeRootID()
	var extraBases []string
	for _, meta := range metas {
		if meta.ScratchDirSessionID != "" && meta.ScratchDirSessionID != childSessionID {
			return ""
		}
		if treeRoot == s.scratchTreeRootID() && meta.ScratchTreeRootID != "" {
			treeRoot = meta.ScratchTreeRootID
		}
		if meta.ScratchTempDir != "" {
			extraBases = append(extraBases, meta.ScratchTempDir)
		}
	}
	if err := sandbox.RemoveSessionScratch(treeRoot, childSessionID, extraBases...); err != nil {
		return fmt.Sprintf("child scratch cleanup failed for %s (tree %s): %v", childSessionID, treeRoot, err)
	}
	return ""
}

func (s *Session) readOnlyDelegateSandbox() (*sandbox.SandboxPolicy, error) {
	return delegatebox.Parent(s.currentEnv()).ReadOnly(s.delegateSandboxHost, s.delegateFileToolEnforceable)
}

func (s *Session) delegateSandboxHost() sandbox.HostFacts {
	return s.sandboxHostFactsForEnv(s.currentEnv())
}

func (s *Session) delegateFileToolEnforceable() bool {
	if s != nil && s.cfg.testOnly.fileToolEnforceable != nil {
		return s.cfg.testOnly.fileToolEnforceable()
	}
	return execenv.FileToolEnforceable()
}

type degradedReadOnlyBoundary struct {
	ShellSandboxed           bool
	ShellMayReadHostFiles    bool
	ShellMayWriteHostFiles   bool
	ShellNetworkUnrestricted bool
}

func degradedReadOnlyBoundaryFor(mode sandbox.Mode, writeBlocked bool) (degradedReadOnlyBoundary, bool) {
	if mode != sandbox.ModeOff || !writeBlocked {
		return degradedReadOnlyBoundary{}, false
	}
	return degradedReadOnlyBoundary{
		ShellMayReadHostFiles:    true,
		ShellMayWriteHostFiles:   true,
		ShellNetworkUnrestricted: true,
	}, true
}

func degradedReadOnlyBoundaryFromEnv(env execenv.ExecutionEnvironment) (degradedReadOnlyBoundary, bool) {
	parent := delegatebox.Parent(env)
	return degradedReadOnlyBoundaryFor(parent.Mode, parent.WriteBlocked)
}

func (b degradedReadOnlyBoundary) shellDisclosure(subject string) string {
	parts := make([]string, 0, 3)
	if !b.ShellSandboxed {
		parts = append(parts, subject+" is unsandboxed")
	}
	if b.ShellMayReadHostFiles && b.ShellMayWriteHostFiles {
		parts = append(parts, "may read or write anything the host user can")
	}
	if b.ShellNetworkUnrestricted {
		parts = append(parts, "uses unrestricted network access")
	}
	return strings.Join(parts, ", ")
}

// degradedReadOnlyDelegateAdvisory is the spawn-result disclosure the PARENT
// reads: the delegate it just launched is read-only for its file tools and only
// advisory for its shell, because this host cannot enforce the box. It rides the
// create result's warnings, the same non-blocking channel the shared-workspace
// advisory uses — metadata for the caller's next decision, not delegate output.
// Empty for every other policy — only the degraded box is write-blocked with no
// OS sandbox behind it — so an enforced delegate's result is unchanged.
// The remediation it offers claims only what this host can deliver. A worktree
// lane is NOT a boundary here — an isolated delegate takes the same unwrapped
// path, so its shell can still write any absolute path — but it does put the
// delegate's own directory somewhere an ACCIDENTAL write lands harmlessly, which
// is the same collision-avoidance claim the shared-workspace advisory makes.
func degradedReadOnlyDelegateAdvisory(env execenv.ExecutionEnvironment) string {
	boundary, ok := degradedReadOnlyBoundaryFromEnv(env)
	if !ok {
		return ""
	}
	return "this delegate's read-only boundary is enforced for its file tools (every file-tool write outside its own scratch dir and $TMPDIR is denied) but ADVISORY for its shell: no sandbox backend is available on this host, so " + boundary.shellDisclosure("its shell") + ". Its prompt says so too. No sandbox mode can harden this here; isolation=\"worktree\" only gives it a separate checkout, so a stray write lands off your tree rather than being blocked."
}

// provisionRestoredSandbox engages enforcement on a RESUMED root session's env from
// its PERSISTED mode, the resume-path counterpart to cmd/evener.provisionSandbox for a
// fresh session. Off/empty skips the host probe and restores byte-identically. A
// non-off mode re-resolves the persisted request against freshly-probed host facts
// and the restored cwd (never replaying stored roots), then builds the enforced env
// via EnableSandbox; a host that can no longer enforce the mode surfaces the
// resolver's *sandbox.RefusalError so the resume fails closed rather than running
// unconfined. On successful enforcement it returns the raw host facts (before
// session-specific directory overlays) so callers can reuse them without probing
// twice. A non-local env carrying a non-off mode is a misconfiguration — only
// the local env can sandbox. Tests inject a sandboxtest.FakeProber via
// cfg.testOnly so the resume path stays hermetic.
func provisionRestoredSandbox(cfg SessionConfig, env execenv.ExecutionEnvironment) (*sandbox.HostFacts, error) {
	if sandbox.ModeIsOff(cfg.Sandbox) {
		return nil, nil
	}
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil, fmt.Errorf("restore session sandbox: execution environment does not support sandboxing (mode %q)", cfg.Sandbox)
	}
	// The test prober and pre-probed context facts are checked before building
	// a real prober, because building the real one resolves the login shell's
	// PATH. The environment's LoginPATH is that PATH, the one its spawned
	// commands get.
	var host sandbox.HostFacts
	switch {
	case cfg.testOnly.sandboxProber != nil:
		host = cfg.testOnly.sandboxProber.Probe()
	default:
		if preProbed, ok := probedSandboxHostFacts(cfg.LifetimeContext); ok {
			host = preProbed
		} else {
			host = sandbox.RealProber{CommandPATH: le.LoginPATH}.Probe()
		}
	}
	rawHost := host
	host.SessionStateDir = cfg.StateDir
	host.AddSessionCredentialDirs(cfg.MCPOAuthStoreRoot, cfg.RendezvousDir)
	rp, err := sandbox.ResolveNamed(cfg.Sandbox, cfg.SandboxNet, host, env.WorkingDirectory(), SessionInfraRoots(cfg, env))
	if err != nil {
		return nil, fmt.Errorf("restore session sandbox: %w", err)
	}
	if err := le.EnableSandbox(rp); err != nil {
		return nil, fmt.Errorf("restore session sandbox: %w", err)
	}
	return &rawHost, nil
}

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
