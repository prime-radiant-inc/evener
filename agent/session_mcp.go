package agent

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
)

// mcpOAuthAuthenticator opens the host-local MCP OAuth store and builds the
// shared authenticator for OAuth-eligible configured servers.
func (s *Session) mcpOAuthAuthenticator() (*mcpauth.Authenticator, error) {
	root := mcpauth.CleanStoreRoot(s.cfg.MCPOAuthStoreRoot)
	if root == "" {
		var err error
		root, err = mcpauth.StoreRootFromEnv()
		if err != nil {
			return nil, err
		}
	}
	store, err := mcpauth.OpenStore(root)
	if err != nil {
		return nil, err
	}
	return mcpauth.NewAuthenticator(store, s.mcpOAuthHTTPClient()), nil
}

// mcpOAuthDiscoveryTimeout bounds MCP OAuth metadata discovery requests.
const mcpOAuthDiscoveryTimeout = 30 * time.Second

// mcpOAuthHTTPClient returns the HTTP client used for MCP OAuth discovery and
// requests, reusing an injected session *http.Client when one is present. The
// finite timeout applies to metadata discovery; endpoint streams get a
// Timeout-zero client from mcphttp.
func (s *Session) mcpOAuthHTTPClient() *http.Client {
	if client := s.httpClient; client != nil {
		copied := *client
		copied.Timeout = mcpOAuthDiscoveryTimeout
		return &copied
	}
	return &http.Client{Timeout: mcpOAuthDiscoveryTimeout}
}

// initMCP discovers and connects to MCP servers if configured.
// Uses a 30-second timeout since NewSession doesn't take a context.
func (s *Session) initMCP() error {
	// One call supplies BOTH the servers this session connects and the evidence
	// the delegate classification is derived from, so a file edited mid-startup
	// cannot pair a fresh digest with a stale classification.
	//
	// A SANDBOXED DELEGATE passes its parent's startup project evidence and its
	// own sandboxedness: it was constructed by a running session rather than
	// launched by a user who trusted this workspace, so the project layer keeps
	// the process environment only while it still says what the parent read at
	// its own startup (see DiscoverWithCLIOnlyAndEvidenceForProjectEnv).
	env := s.currentEnv()
	sandboxed := s.mcpProjectLayerIsSandboxedWithoutLaunchTrust(env)
	configs, reach, configEvidence, cfgWarnings, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(
		env, s.cfg.mcpConfigFiles(env), s.cfg.MCPInline,
		s.cfg.StartupMCPProjectEvidence, sandboxed,
		s.mcpHostNetworkDisabled(env), s.cfg.ApproveProjectMCP)
	if err != nil {
		return err
	}
	// Which project layer authorizes the delegates THIS session constructs is a
	// different question from what this session just discovered, and the two
	// must not be conflated.
	//
	// A ROOT session's own startup read IS the launch: the user launched into
	// this workspace, so the layer it read is the layer a sandboxed delegate may
	// expand. It records that unconditionally, absence included — an absent
	// layer recorded as a path with no digest is a fact a later check can
	// verify, while an unrecorded one authorizes nothing.
	//
	// A SANDBOXED DELEGATE is not a launch. Its discovery may have registered
	// servers this process could only reach through a `${VAR:-default}`
	// fallback, and recording THAT layer as the authorization would promote it:
	// a nested delegate (depth 2) would then be told the depth-1 process
	// launched against a config the depth-1 process never actually saw
	// authorized, and would expand real host credentials out of it. So a
	// sandboxed delegate carries forward EXACTLY what its own parent authorized
	// for it, and nothing it discovered itself.
	evidence := configEvidence.Project
	if sandboxed {
		evidence = mcpconfig.LayerEvidence{}
		if prior := s.cfg.StartupMCPProjectEvidence; prior != nil {
			evidence = *prior
		}
	}
	s.mu.Lock()
	s.startupMCPProjectEvidence = evidence
	s.mu.Unlock()
	s.pendingMCPWarnings = append(s.pendingMCPWarnings, s.cfg.StartupWarnings...)
	for _, w := range cfgWarnings {
		s.pendingMCPWarnings = append(s.pendingMCPWarnings, events.WarningData{
			Source: string(diagnostic.SourceMCP), Title: "MCP config error", Message: w,
		})
	}
	// Merge plugin MCP configs as a base layer (global/project/CLI can shadow them).
	if len(s.pluginMCPConfigs) > 0 {
		configs = mcpconfig.Merge(s.pluginMCPConfigs, configs)
	}
	if len(configs) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A server that fails to connect or register is not fatal: fold its outcome
	// into a pending warning and keep going. A session with zero healthy MCP
	// servers still constructs successfully.
	mgrOptions := []mcp.Option{mcp.WithSandboxWrapper(s.sandboxWrapper())}
	if slices.ContainsFunc(configs, func(cfg mcpconfig.ServerConfig) bool { return cfg.OAuthEligible() }) {
		auth, authErr := s.mcpOAuthAuthenticator()
		if authErr != nil {
			s.pendingMCPWarnings = append(s.pendingMCPWarnings, events.WarningData{
				Source:  string(diagnostic.SourceMCP),
				Title:   "MCP OAuth unavailable",
				Message: fmt.Sprintf("MCP OAuth credential store could not be opened: %v", authErr),
			})
		} else {
			mgrOptions = append(mgrOptions, mcp.WithMCPAuth(auth))
		}
	}
	mgr, connectOutcomes := mcp.NewManager(ctx, configs, nil, mgrOptions...)
	mgr.OnReconnect = func(name string) {
		s.emitDiagnosticWarning(reconnectRecoveryWarning(name))
	}
	regOutcomes := mgr.RegisterTools(s.reg)
	for _, o := range append(connectOutcomes, regOutcomes...) {
		s.pendingMCPWarnings = append(s.pendingMCPWarnings, events.WarningData{
			Source:  string(diagnostic.SourceMCP),
			Title:   "MCP server unavailable",
			Message: fmt.Sprintf("MCP server %q failed to %s: %v", o.Name, o.Stage, o.Err),
		})
	}
	s.mcpMgr = mgr
	s.mcpTools = mgr.ToolDefinitions()
	// The servers the CLI layers supply are recorded so the delegate ceiling can
	// tell which of this session's tool names a child might not reach. Nothing
	// is connected for this: the classification comes from discovery metadata
	// alone, because a shadowed entry must never be dialled (see
	// recordCLIMCPServers).
	s.recordCLIMCPServers(reach.CLIServers, configEvidence)
	// The namespaces the OTHER layers supply, in the form MCP registration
	// derives. cliMCPToolNames needs them to answer whether a CLI tool's full
	// registered name could also come from a non-CLI server the child loads:
	// registration sanitizes the whole "server__tool" join, so comparing server
	// names alone cannot see that a project "team" exposing "docs__lookup" and a
	// CLI "team__docs" exposing "lookup" both register "team__docs__lookup".
	s.setShadowedLayerNamespaces(reach.OtherLayerNamespaces)
	s.recordCLIMCPTools(mgr)
	return nil
}

// mcpProjectLayerIsSandboxedWithoutLaunchTrust reports whether this session is a
// delegate running under a sandbox that withholds host credentials from it, so
// the project MCP layer must not be expanded through the host environment it
// cannot itself read.
//
// Two conditions decide it, and both must hold:
//
//   - The session is a delegate. A root session's project layer belongs to the
//     launch the user made into this workspace, which is the trust decision
//     Discover documents; only a session CONSTRUCTED by another session can
//     discover a layer that appeared around the tree afterwards.
//   - A sandbox is in force. Nothing is withheld from an unsandboxed delegate in
//     a shared workspace, so restricting its project layer would turn off a
//     feature without protecting anything. The sandbox is read from the
//     environment's resolved policy as well as the configured mode name, because
//     a read-only delegate scope derives its box from the tool policy and the
//     name alone would miss it.
func (s *Session) mcpProjectLayerIsSandboxedWithoutLaunchTrust(env execenv.ExecutionEnvironment) bool {
	if !s.isSubagentSession() {
		return false
	}
	if !sandbox.ModeIsOff(s.cfg.Sandbox) {
		return true
	}
	return delegatebox.SnapshotFromEnv(env) != nil
}

// mcpHostNetworkDisabled reports whether this session's sandbox has network
// disabled, which is the condition under which an MCP server can reach the host
// network that the sandbox denies the session itself.
//
// Both places the resolved policy can live are consulted, because they answer
// for different construction paths: a session restored from a snapshot carries
// its mode on the config and has it re-resolved onto the env, while a delegate
// built by a running parent carries an already-provisioned policy on the env.
// A configured `+nonet` that produced no resolved policy at all still counts —
// the intent to deny egress is what the MCP layer must honor, and reading only
// the resolved policy would let the gap authorize a server.
func (s *Session) mcpHostNetworkDisabled(env execenv.ExecutionEnvironment) bool {
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok && le.Sandbox != nil && le.Sandbox.Enforced() {
		return !le.Sandbox.Network
	}
	if s.cfg.SandboxNet != nil {
		return !*s.cfg.SandboxNet
	}
	return false
}

// recordCLIMCPServers records, from discovery metadata alone, the servers the
// CLI layers supply.
//
// It connects nothing. A name another layer also declares is not an exclusion at
// all, and it needs no separate bookkeeping here: cliMCPToolNames keeps a name
// eligible whenever another layer's namespace could produce it, which covers a
// server this session's CLI entry shadows. What remains is the honest exclusion —
// a server only the CLI layers declare, which a child, having cleared those
// layers, cannot register.
func (s *Session) recordCLIMCPServers(cliServers []string, evidence mcpconfig.ConfigEvidence) {
	if len(cliServers) == 0 {
		s.setCLIMCPServers(nil, evidence)
		return
	}
	servers := make(map[string]bool, len(cliServers))
	for _, name := range cliServers {
		servers[name] = true
	}
	s.setCLIMCPServers(servers, evidence)
}

// recordCLIMCPTools re-derives the CLI-only MCP tool names from the manager's
// live per-server tool lists, so a first connect and a later retry that heals a
// server both describe the same set. It is the single authority for the TOOL
// names, and every path that changes either input calls it.
func (s *Session) recordCLIMCPTools(mgr *mcp.Manager) {
	servers := s.cliMCPServersSnapshot()
	if len(servers) == 0 || mgr == nil || s.reg == nil {
		s.setCLIMCPToolNames(nil)
		return
	}
	s.setCLIMCPToolNames(cliMCPToolNames(servers, s.cliMCPOtherNamespacesSnapshot(), mgr.Servers(), s.reg))
}

// cliMCPToolNames is the one place that says which of a parent's tool names a
// child cannot reach, given the servers the CLI layers supply. Both the startup
// registration and a retry that heals a server call it, so the two cannot
// describe different sets.
//
// The rule: the exclusion follows a registration that actually happened, on a
// server the child cannot rediscover, and never a name that merely appears in a
// list.
//
//   - Only a name the registry actually holds counts. "failed" contributes
//     nothing: failRegister rolls back every name that conn added, yet
//     Servers() still reports the names it DISCOVERED, so a name another
//     server registered first would otherwise be attributed to the failed CLI
//     server. "degraded" keeps contributing, because a dropped transport leaves
//     the tools it registered in place.
//   - A name whose FULL registered form another layer's server could also
//     produce is not excluded, even when no server name matches. Registration
//     sanitizes the complete "<server>__<tool>" join, so a project server
//     "team" exposing "docs__lookup" and a CLI server "team__docs" exposing
//     "lookup" both register "team__docs__lookup". The CLI server really
//     registered it here, so a name-level comparison calls it CLI-only and
//     strips it from the child's ceiling — while the child discovers the same
//     name from the project server. The check is which NAMESPACES another layer
//     supplies, from configuration evidence only: nothing is connected.
//
// A name another layer declares in the SAME namespace — a CLI entry shadowing a
// project or plugin server — is covered by that same prefix check: the other
// layer's sanitized server name is a prefix of the tool's registered name, so it
// stays eligible. That is why no separate shadowed-server set is needed.
func cliMCPToolNames(servers map[string]bool, otherPrefixes []string, infos []mcpconfig.ServerInfo, reg *tool.Registry) map[string]bool {
	if len(servers) == 0 || reg == nil {
		return nil
	}
	names := make(map[string]bool)
	for _, info := range infos {
		if !servers[info.Name] || info.Status == "failed" {
			continue
		}
		for _, name := range info.Tools {
			if reg.Get(name) == nil {
				continue
			}
			// The full registered name may come from a server the child keeps:
			// a non-CLI layer whose sanitized prefix is a prefix of this name.
			if suppliedByAnotherLayer(name, otherPrefixes) {
				continue
			}
			names[name] = true
		}
	}
	return names
}

// suppliedByAnotherLayer reports whether a registered tool name could have been
// produced by a server in a layer the child keeps.
//
// MCP registration names a tool by sanitizing "<server>__<tool>" as one string,
// so a name's origin cannot be recovered by splitting it — the server name
// itself may contain underscores. Asking instead whether any non-CLI namespace
// is a PREFIX of the name is the answer that does not need to split: if
// "<prefix>__" begins the name, a server with that namespace exposing the
// remainder registers exactly this name.
//
// The separator is registration's own DOUBLE underscore, and both characters
// matter. A single "_" lets "github" claim "github_enterprise__search", a
// different server the child may not reach at all — the permissive direction,
// where the roster advertises a tool that does not exist. Requiring an exact
// match instead would stop matching legitimate compound names like
// "team__docs__lookup". Only the true separator gets both directions right.
func suppliedByAnotherLayer(name string, otherPrefixes []string) bool {
	for _, prefix := range otherPrefixes {
		if prefix == "" {
			continue
		}
		if strings.HasPrefix(name, prefix+"__") {
			return true
		}
	}
	return false
}

// reconnectRecoveryWarning records a restored connection before the tool retry
// returns. Its own hint avoids the source-derived MCP failure guidance without
// claiming that the pending tool call succeeded.
func reconnectRecoveryWarning(name string) events.WarningData {
	return events.WarningData{
		Source:  string(diagnostic.SourceMCP),
		Code:    events.WarningCodeMCPReconnected,
		Title:   "MCP server reconnected",
		Hint:    "The connection was automatically re-established.",
		Message: fmt.Sprintf("MCP server %q reconnected after a dropped connection", name),
	}
}

// retryFailedMCP redials every MCP server whose first connect failed and folds
// the tools of each one that answers into this session's registry. A server that
// fails its first connect registers nothing, so the lazy reconnect inside a
// registered tool's closure can never run for it; this is the only path that
// makes its tools available without a new session.
//
// Recovered tools land in the same registry and the same tool-name policy as a
// server that connected at startup. Rebuilding the definition cache is what
// makes them visible: prepareModelRequestWithError reads the cached definitions
// under s.mu, so a rebuild before a round is prepared reaches that round's
// request.
//
// ctx is the turn's: it bounds each attempt, and its ending abandons the rest of
// the batch, so a Stop or a turn deadline is not held behind a stalled
// handshake.
func (s *Session) retryFailedMCP(ctx context.Context) {
	if s == nil || s.mcpMgr == nil {
		return
	}
	recovered, _ := s.mcpMgr.RetryFailed(ctx, s.reg)
	if len(recovered) == 0 {
		return
	}
	var notices []events.WarningData
	s.mu.Lock()
	// The same ceiling the session is actually running with. A cold-resumed
	// delegate may have re-admitted a name the frozen list excluded only for
	// reachability; judging a late registration against the bare frozen list
	// would delete the tool a retry just recovered, and no later retry would
	// bring it back because the server is connected now.
	effective := effectiveChildToolCeiling(s.cfg.spawn.toolNameCeiling, s.cfg.spawn.ceilingReachabilityExcluded, s.reg)
	for _, r := range recovered {
		// A retry must not widen the session's tool policy: the startup
		// registration is filtered by the allowed/denied/ceiling rules after
		// initMCP returns, so a late registration applies the same predicate.
		callable := 0
		for _, name := range r.Tools {
			if s.hubToolDeniedAgainst(effective, name) {
				s.reg.Remove(name)
				continue
			}
			callable++
		}
		// A server whose every tool the policy refuses is connected but offers
		// this session nothing, and a notice saying its tools are callable would
		// be false.
		if callable > 0 {
			notices = append(notices, firstConnectRecoveryWarning(r.Name))
		}
	}
	s.mcpTools = s.mcpMgr.ToolDefinitions()
	s.recordCLIMCPTools(s.mcpMgr)
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(s.env) // already holding s.mu; currentEnv() would deadlock
	s.mu.Unlock()
	s.envContextMCPConnected.Store(true)
	s.reportPromptRenderFailure(promptWarning)
	for _, notice := range notices {
		s.emitDiagnosticWarning(notice)
	}
	if len(notices) > 0 {
		s.emit(events.ToolInventoryData{Tools: s.sessionToolInfos()})
	}
}

// firstConnectRecoveryWarning announces a server whose retry connected after its
// first attempt failed. It carries the reconnected code because the connection
// was restored, not dropped: clients keep restored connections out of the
// actionable-failure set.
func firstConnectRecoveryWarning(name string) events.WarningData {
	return events.WarningData{
		Source:  string(diagnostic.SourceMCP),
		Code:    events.WarningCodeMCPReconnected,
		Title:   "MCP server available",
		Hint:    "Its tools are callable from the next round.",
		Message: fmt.Sprintf("MCP server %q connected on a retry after its first connection attempt failed", name),
	}
}
