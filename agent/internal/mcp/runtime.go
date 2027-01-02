package mcp

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// OAuthDiscoveryTimeout bounds MCP OAuth metadata discovery requests.
const OAuthDiscoveryTimeout = 30 * time.Second

// InitConfig carries the immutable inputs for one session's MCP discovery and
// connection pass. Callers derive the two sandbox booleans before calling Init
// so this package does not depend on Session or delegatebox.
type InitConfig struct {
	Env                         execenv.ExecutionEnvironment
	ConfigFiles                 []mcpconfig.ConfigFile
	Inline                      []string
	PriorProjectEvidence        *mcpconfig.LayerEvidence
	SandboxedWithoutLaunchTrust bool
	HostNetworkDisabled         bool
	ApproveProjectMCP           mcpconfig.ProjectApproval
	StartupWarnings             []events.WarningData
	PluginMCPConfigs            []mcpconfig.ServerConfig
	OAuthStoreRoot              string
	HTTPClient                  *http.Client
	SandboxWrapper              *sandbox.Wrapper
	Registry                    *tool.Registry
	OnReconnect                 func(name string)
}

// Runtime owns a session's MCP manager, cached tool definitions, startup
// project evidence, pending diagnostic warnings, reconnect recovery flag, and
// CLI-MCP delegate exclusion and freshness-probe state.
//
// The zero value is ready for use; maps allocate lazily on write.
//
// Lock discipline:
//   - exclusionsMu (leaf exclusion): guards tools, startupProjectEvidence,
//     cliMCPServers, cliMCPToolNames, oneShotOmittedTools, cliMCPEvidence,
//     cliMCPOtherNamespaces, rosterExcludesCLIMCP, and managerOnlyTools.
//     It never acquires Session.mu, performs I/O, emits events, or waits on
//     channels. Callers may acquire it while holding Session.mu.
//   - probesMu (leaf exclusion): guards evidenceProbes only. It never acquires
//     another lock, performs I/O, emits events, or waits on channels.
//   - pendingWarnings is written single-threaded during init (plugins then MCP)
//     and drained once when SESSION_START is emitted.
//   - envContextConnected is lock-free (atomic.Bool).
type Runtime struct {
	mgr                 *Manager
	pendingWarnings     []events.WarningData
	envContextConnected atomic.Bool

	exclusionsMu           sync.RWMutex
	tools                  []llm.ToolDefinition
	startupProjectEvidence mcpconfig.LayerEvidence
	cliMCPServers          map[string]bool
	cliMCPToolNames        map[string]bool
	oneShotOmittedTools    map[string]bool
	cliMCPEvidence         mcpconfig.ConfigEvidence
	cliMCPOtherNamespaces  []string
	rosterExcludesCLIMCP   bool
	managerOnlyTools       map[string]bool

	probesMu       sync.Mutex
	evidenceProbes map[string]struct{}
}

// Init discovers and connects to configured MCP servers using a 30-second
// startup timeout. Server connection and registration failures are recorded as
// pending diagnostic warnings rather than aborting session construction.
func (r *Runtime) Init(cfg InitConfig) error {
	// One call supplies BOTH the servers this session connects and the evidence
	// the delegate classification is derived from, so a file edited mid-startup
	// cannot pair a fresh digest with a stale classification.
	configs, reach, configEvidence, cfgWarnings, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(
		cfg.Env, cfg.ConfigFiles, cfg.Inline,
		cfg.PriorProjectEvidence, cfg.SandboxedWithoutLaunchTrust,
		cfg.HostNetworkDisabled, cfg.ApproveProjectMCP)
	if err != nil {
		return err
	}
	// A root session's startup read IS the launch, so it records the project
	// layer unconditionally (absence included). A sandboxed delegate carries
	// forward only what its parent authorized, so a nested delegate cannot
	// promote a fallback-discovered layer into host-credential expansion.
	evidence := configEvidence.Project
	if cfg.SandboxedWithoutLaunchTrust {
		evidence = mcpconfig.LayerEvidence{}
		if cfg.PriorProjectEvidence != nil {
			evidence = *cfg.PriorProjectEvidence
		}
	}
	r.exclusionsMu.Lock()
	r.startupProjectEvidence = evidence
	r.exclusionsMu.Unlock()

	r.pendingWarnings = append(r.pendingWarnings, cfg.StartupWarnings...)
	for _, w := range cfgWarnings {
		r.pendingWarnings = append(r.pendingWarnings, events.WarningData{
			Source: string(diagnostic.SourceMCP), Title: "MCP config error", Message: w,
		})
	}
	// Merge plugin MCP configs as a base layer (global/project/CLI can shadow them).
	if len(cfg.PluginMCPConfigs) > 0 {
		configs = mcpconfig.Merge(cfg.PluginMCPConfigs, configs)
	}
	if len(configs) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mgrOptions := []Option{WithSandboxWrapper(cfg.SandboxWrapper)}
	if slices.ContainsFunc(configs, func(sc mcpconfig.ServerConfig) bool { return sc.OAuthEligible() }) {
		auth, authErr := OAuthAuthenticator(cfg.OAuthStoreRoot, cfg.HTTPClient)
		if authErr != nil {
			r.pendingWarnings = append(r.pendingWarnings, events.WarningData{
				Source:  string(diagnostic.SourceMCP),
				Title:   "MCP OAuth unavailable",
				Message: fmt.Sprintf("MCP OAuth credential store could not be opened: %v", authErr),
			})
		} else {
			mgrOptions = append(mgrOptions, WithMCPAuth(auth))
		}
	}
	mgr, connectOutcomes := NewManager(ctx, configs, nil, mgrOptions...)
	if cfg.OnReconnect != nil {
		onReconnect := cfg.OnReconnect
		mgr.OnReconnect = func(name string) {
			onReconnect(name)
		}
	}
	regOutcomes := mgr.RegisterTools(cfg.Registry)
	for _, o := range append(connectOutcomes, regOutcomes...) {
		r.pendingWarnings = append(r.pendingWarnings, events.WarningData{
			Source:  string(diagnostic.SourceMCP),
			Title:   "MCP server unavailable",
			Message: fmt.Sprintf("MCP server %q failed to %s: %v", o.Name, o.Stage, o.Err),
		})
	}
	r.mgr = mgr
	defs := mgr.ToolDefinitions()
	r.exclusionsMu.Lock()
	r.tools = defs
	r.exclusionsMu.Unlock()

	// Classification comes from discovery metadata alone; a shadowed entry must
	// never be dialed.
	r.RecordCLIMCPServers(reach.CLIServers, configEvidence)
	r.SetOtherLayerNamespaces(reach.OtherLayerNamespaces)
	r.RecordCLIMCPTools(cfg.Registry)
	return nil
}

// ReconnectRecoveryWarning builds the warning emitted when a conn's lazy
// reconnect restores a dropped connection.
func ReconnectRecoveryWarning(name string) events.WarningData {
	return events.WarningData{
		Source:  string(diagnostic.SourceMCP),
		Code:    events.WarningCodeMCPReconnected,
		Title:   "MCP server reconnected",
		Hint:    "The connection was automatically re-established.",
		Message: fmt.Sprintf("MCP server %q reconnected after a dropped connection", name),
	}
}

// FirstConnectRecoveryWarning announces a server whose retry connected after
// its first attempt failed.
func FirstConnectRecoveryWarning(name string) events.WarningData {
	return events.WarningData{
		Source:  string(diagnostic.SourceMCP),
		Code:    events.WarningCodeMCPReconnected,
		Title:   "MCP server available",
		Hint:    "Its tools are callable from the next round.",
		Message: fmt.Sprintf("MCP server %q connected on a retry after its first connection attempt failed", name),
	}
}

// Close closes the underlying MCP manager if one was initialized.
func (r *Runtime) Close() {
	if r != nil && r.mgr != nil {
		r.mgr.Close()
	}
}

// Manager returns the underlying MCP manager, or nil when not initialized.
func (r *Runtime) Manager() *Manager {
	if r == nil {
		return nil
	}
	return r.mgr
}

// HasManager reports whether an MCP manager has been attached.
func (r *Runtime) HasManager() bool {
	return r != nil && r.mgr != nil
}

// SetManager replaces the underlying manager and refreshes cached tool
// definitions from it.
func (r *Runtime) SetManager(mgr *Manager) {
	r.mgr = mgr
	var defs []llm.ToolDefinition
	if mgr != nil {
		defs = mgr.ToolDefinitions()
	}
	r.exclusionsMu.Lock()
	r.tools = defs
	r.exclusionsMu.Unlock()
}

// ServerInfos returns the current per-server status snapshots, or nil when no
// manager is attached.
func (r *Runtime) ServerInfos() []mcpconfig.ServerInfo {
	if r == nil || r.mgr == nil {
		return nil
	}
	return r.mgr.Servers()
}

// ToolDefinitions returns a snapshot copy of the cached MCP tool definitions.
func (r *Runtime) ToolDefinitions() []llm.ToolDefinition {
	if r == nil {
		return nil
	}
	r.exclusionsMu.RLock()
	defs := append([]llm.ToolDefinition(nil), r.tools...)
	r.exclusionsMu.RUnlock()
	return defs
}

// SetToolDefinitions replaces the cached MCP tool definitions with a copy of defs.
func (r *Runtime) SetToolDefinitions(defs []llm.ToolDefinition) {
	copied := append([]llm.ToolDefinition(nil), defs...)
	r.exclusionsMu.Lock()
	r.tools = copied
	r.exclusionsMu.Unlock()
}

// ToolNamespaces maps each known MCP tool name to its server name.
func (r *Runtime) ToolNamespaces() map[string]string {
	out := map[string]string{}
	if r == nil {
		return out
	}
	for _, srv := range r.ServerInfos() {
		for _, toolName := range srv.Tools {
			if srv.Name != "" {
				out[toolName] = srv.Name
			}
		}
	}
	for _, td := range r.ToolDefinitions() {
		if out[td.Name] != "" {
			continue
		}
		if prefix, rest, ok := strings.Cut(td.Name, "__"); ok && prefix != "" {
			if prefix == "mcp" {
				if srv, _, ok2 := strings.Cut(rest, "__"); ok2 && srv != "" {
					out[td.Name] = srv
					continue
				}
			}
			out[td.Name] = prefix
		}
	}
	return out
}

// AppendPendingWarnings queues construction-time MCP diagnostic warnings until
// SESSION_START drains them.
func (r *Runtime) AppendPendingWarnings(warnings ...events.WarningData) {
	r.pendingWarnings = append(r.pendingWarnings, warnings...)
}

// FlushPendingWarnings returns and clears the queued construction-time warnings.
func (r *Runtime) FlushPendingWarnings() []events.WarningData {
	if len(r.pendingWarnings) == 0 {
		return nil
	}
	out := r.pendingWarnings
	r.pendingWarnings = nil
	return out
}

// RetryFailed redials every server whose first connect failed and registers
// tools for those that now answer. Call without holding Session.mu.
func (r *Runtime) RetryFailed(ctx context.Context, reg *tool.Registry) []ServerRecovery {
	if r == nil || r.mgr == nil {
		return nil
	}
	recovered, _ := r.mgr.RetryFailed(ctx, reg)
	return recovered
}

// ApplyRecoveredTools enforces the caller's tool policy against recovered
// tools, refreshes cached tool definitions and CLI-only exclusions, and returns
// notices for servers that still have at least one callable tool.
func (r *Runtime) ApplyRecoveredTools(reg *tool.Registry, recovered []ServerRecovery, denied func(name string) bool) []events.WarningData {
	var notices []events.WarningData
	for _, rec := range recovered {
		callable := 0
		for _, name := range rec.Tools {
			if denied != nil && denied(name) {
				reg.Remove(name)
				continue
			}
			callable++
		}
		if callable > 0 {
			notices = append(notices, FirstConnectRecoveryWarning(rec.Name))
		}
	}
	if r == nil || r.mgr == nil {
		return notices
	}
	defs := r.mgr.ToolDefinitions()
	infos := r.mgr.Servers()
	r.exclusionsMu.Lock()
	r.tools = defs
	if len(r.cliMCPServers) == 0 || reg == nil {
		r.cliMCPToolNames = nil
	} else {
		r.cliMCPToolNames = CLIMCPToolNames(r.cliMCPServers, r.cliMCPOtherNamespaces, infos, reg)
	}
	r.exclusionsMu.Unlock()
	return notices
}

// MarkRecovered records that a round-start MCP redial connected new tools.
func (r *Runtime) MarkRecovered() {
	r.envContextConnected.Store(true)
}

// ConsumeRecoveredFlag clears and returns whether a round-start MCP redial
// connected new tools since the previous check.
func (r *Runtime) ConsumeRecoveredFlag() bool {
	return r.envContextConnected.Swap(false)
}

// ChildExclusionSets returns the Manager-only and CLI-MCP tool name sets under
// exclusionsMu.
func (r *Runtime) ChildExclusionSets() (managerOnly, cliMCP map[string]bool) {
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	return r.managerOnlyTools, r.cliMCPToolNames
}

// SetManagerOnlyTools stores the tools Manager composition registered with no
// ordinary registration behind them.
func (r *Runtime) SetManagerOnlyTools(names map[string]bool) {
	r.exclusionsMu.Lock()
	defer r.exclusionsMu.Unlock()
	r.managerOnlyTools = names
}

// RosterExcludesCLIMCP returns the roster decision both cached surfaces render from.
func (r *Runtime) RosterExcludesCLIMCP() bool {
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	return r.rosterExcludesCLIMCP
}

// SetRosterExcludesCLIMCP updates the roster decision. Callers that follow it
// with a cache rebuild hold Session.mu so renders cannot observe a mismatch.
func (r *Runtime) SetRosterExcludesCLIMCP(exclude bool) {
	r.exclusionsMu.Lock()
	defer r.exclusionsMu.Unlock()
	r.rosterExcludesCLIMCP = exclude
}

// ResetRosterExclusion drops the workspace-scoped roster decision while keeping
// the CLI classification and evidence intact for recovery on return.
func (r *Runtime) ResetRosterExclusion() {
	r.SetRosterExcludesCLIMCP(false)
}

// SetOneShotOmittedTools records ceremony tools omitted solely because
// TurnEndsProcess was true.
func (r *Runtime) SetOneShotOmittedTools(names map[string]bool) {
	r.exclusionsMu.Lock()
	defer r.exclusionsMu.Unlock()
	r.oneShotOmittedTools = names
}

// MergeOneShotOmitted returns a clone of registered augmented with any
// one-shot omitted ceremony tools.
func (r *Runtime) MergeOneShotOmitted(registered map[string]bool) map[string]bool {
	if registered == nil {
		return nil
	}
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	if len(r.oneShotOmittedTools) == 0 {
		return registered
	}
	merged := maps.Clone(registered)
	for name := range r.oneShotOmittedTools {
		merged[name] = true
	}
	return merged
}

// SetCLIMCPToolNames replaces the excluded CLI-only tool name set under exclusionsMu.
func (r *Runtime) SetCLIMCPToolNames(names map[string]bool) {
	r.exclusionsMu.Lock()
	defer r.exclusionsMu.Unlock()
	r.cliMCPToolNames = names
}

// RecordCLIMCPServers installs the CLI-supplied server names together with the
// discovery evidence they were derived from, resetting rosterExcludesCLIMCP.
func (r *Runtime) RecordCLIMCPServers(cliServers []string, evidence mcpconfig.ConfigEvidence) {
	var servers map[string]bool
	if len(cliServers) > 0 {
		servers = make(map[string]bool, len(cliServers))
		for _, name := range cliServers {
			servers[name] = true
		}
	}
	r.exclusionsMu.Lock()
	defer r.exclusionsMu.Unlock()
	r.cliMCPServers = servers
	r.cliMCPEvidence = evidence
	// New evidence: keep CLI names eligible until a probe against it succeeds.
	r.rosterExcludesCLIMCP = false
}

// RecordCLIMCPTools re-derives the CLI-only MCP tool names from the manager's
// live per-server tool lists.
func (r *Runtime) RecordCLIMCPTools(reg *tool.Registry) {
	r.exclusionsMu.RLock()
	servers := r.cliMCPServers
	otherPrefixes := r.cliMCPOtherNamespaces
	r.exclusionsMu.RUnlock()
	if len(servers) == 0 || r.mgr == nil || reg == nil {
		r.exclusionsMu.Lock()
		r.cliMCPToolNames = nil
		r.exclusionsMu.Unlock()
		return
	}
	names := CLIMCPToolNames(servers, otherPrefixes, r.mgr.Servers(), reg)
	r.exclusionsMu.Lock()
	r.cliMCPToolNames = names
	r.exclusionsMu.Unlock()
}

// SetOtherLayerNamespaces records the registered-name prefixes supplied by
// non-CLI config layers.
func (r *Runtime) SetOtherLayerNamespaces(prefixes []string) {
	r.exclusionsMu.Lock()
	defer r.exclusionsMu.Unlock()
	r.cliMCPOtherNamespaces = prefixes
}

// CLIMCPServersSnapshot returns the recorded CLI-supplied server names.
func (r *Runtime) CLIMCPServersSnapshot() map[string]bool {
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	return r.cliMCPServers
}

// CLIMCPToolNamesSnapshot returns the excluded CLI-only tool names.
func (r *Runtime) CLIMCPToolNamesSnapshot() map[string]bool {
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	return r.cliMCPToolNames
}

// CLIMCPOtherNamespacesSnapshot returns the recorded non-CLI layer prefixes.
func (r *Runtime) CLIMCPOtherNamespacesSnapshot() []string {
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	return r.cliMCPOtherNamespaces
}

// CLIMCPEvidenceSnapshot returns the config evidence backing the current
// CLI-only MCP classification.
func (r *Runtime) CLIMCPEvidenceSnapshot() mcpconfig.ConfigEvidence {
	r.exclusionsMu.RLock()
	defer r.exclusionsMu.RUnlock()
	return r.cliMCPEvidence
}

// StartupProjectLayer returns the project MCP layer read at startup as a value
// a child config can carry.
func (r *Runtime) StartupProjectLayer() *mcpconfig.LayerEvidence {
	if r == nil {
		return nil
	}
	r.exclusionsMu.RLock()
	recorded := r.startupProjectEvidence
	r.exclusionsMu.RUnlock()
	return &recorded
}

// ProbeCLIEvidenceFresh reports whether the recorded CLI-only MCP evidence
// still describes env. It returns false when there are no classified CLI names,
// when plugin sources cannot be fingerprinted, when another probe for the same
// workspace is already in flight, or when ctx ends first. Must be called
// without Session.mu.
func (r *Runtime) ProbeCLIEvidenceFresh(ctx context.Context, env execenv.ExecutionEnvironment, pluginSourcesUnverified bool, onChecked func()) bool {
	r.exclusionsMu.RLock()
	evidence := r.cliMCPEvidence
	names := len(r.cliMCPToolNames)
	r.exclusionsMu.RUnlock()
	if names == 0 || pluginSourcesUnverified {
		return false
	}
	return r.BoundedEvidenceCurrent(ctx, evidence, env, onChecked)
}

// BoundedEvidenceCurrent runs evidence.EvidenceCurrent(env) with at most one
// in-flight check per workspace key, abandoning the wait if ctx ends first.
func (r *Runtime) BoundedEvidenceCurrent(ctx context.Context, evidence mcpconfig.ConfigEvidence, env execenv.ExecutionEnvironment, onChecked func()) bool {
	if ctx.Err() != nil {
		return false
	}
	key := evidenceProbeKey(env)
	if !r.claimEvidenceProbe(key) {
		return false
	}
	result := make(chan bool, 1)
	go func() {
		current := evidence.EvidenceCurrent(env)
		// Release when the check answers, not when the caller collects, so an
		// abandoned waiter keeps the one-at-a-time rule without stalling later
		// probes once the read returns.
		r.releaseEvidenceProbe(key)
		if onChecked != nil {
			onChecked()
		}
		result <- current
	}()
	select {
	case current := <-result:
		return current
	case <-ctx.Done():
		return false
	}
}

func evidenceProbeKey(env execenv.ExecutionEnvironment) string {
	if env == nil {
		return ""
	}
	return env.WorkingDirectory()
}

func (r *Runtime) claimEvidenceProbe(key string) bool {
	r.probesMu.Lock()
	defer r.probesMu.Unlock()
	if _, inFlight := r.evidenceProbes[key]; inFlight {
		return false
	}
	if r.evidenceProbes == nil {
		r.evidenceProbes = make(map[string]struct{})
	}
	r.evidenceProbes[key] = struct{}{}
	return true
}

func (r *Runtime) releaseEvidenceProbe(key string) {
	r.probesMu.Lock()
	defer r.probesMu.Unlock()
	delete(r.evidenceProbes, key)
}

// OAuthAuthenticator opens the host-local MCP OAuth store and builds the
// shared authenticator for OAuth-eligible configured servers.
func OAuthAuthenticator(storeRoot string, injected *http.Client) (*mcpauth.Authenticator, error) {
	root := mcpauth.CleanStoreRoot(storeRoot)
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
	return mcpauth.NewAuthenticator(store, OAuthHTTPClient(injected)), nil
}

// OAuthHTTPClient returns a copy of client (or a new client) with Timeout set
// to OAuthDiscoveryTimeout.
func OAuthHTTPClient(client *http.Client) *http.Client {
	if client != nil {
		copied := *client
		copied.Timeout = OAuthDiscoveryTimeout
		return &copied
	}
	return &http.Client{Timeout: OAuthDiscoveryTimeout}
}

// CLIMCPToolNames returns the registered tool names attributable only to CLI
// servers and not producible from any non-CLI layer namespace.
func CLIMCPToolNames(servers map[string]bool, otherPrefixes []string, infos []mcpconfig.ServerInfo, reg *tool.Registry) map[string]bool {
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
			if SuppliedByAnotherLayer(name, otherPrefixes) {
				continue
			}
			names[name] = true
		}
	}
	return names
}

// SuppliedByAnotherLayer reports whether a registered tool name starts with
// "<prefix>__" for any non-CLI namespace prefix.
func SuppliedByAnotherLayer(name string, otherPrefixes []string) bool {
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
