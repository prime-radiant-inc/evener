package agent

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

const coordinatorWorkflowPluginName = "coordinator-workflow"

func exposedAgentCatalogKey(lp plugin.Instance, rawKey string, agent plugin.Agent) string {
	if lp.Manifest.Name == coordinatorWorkflowPluginName {
		return agent.Name
	}
	return rawKey
}

// pluginState groups plugin artifacts, slash commands, agents, base-layer MCP
// configs, and load-time diagnostics owned by a Session.
type pluginState struct {
	loaded                []plugin.Instance
	pendingEvents         []events.PluginLoadedData
	commands              map[string]plugin.Command
	agents                map[string]plugin.Agent
	mcpConfigs            []mcpconfig.ServerConfig
	unsupportedHookEvents map[plugin.HookEvent]bool
}

// initMCP discovers and connects to configured MCP servers through s.mcp.
func (s *Session) initMCP() error {
	env := s.currentEnv()
	return s.mcp.Init(mcp.InitConfig{
		Env:                         env,
		ConfigFiles:                 s.cfg.mcpConfigFiles(env),
		Inline:                      s.cfg.MCPInline,
		PriorProjectEvidence:        s.cfg.StartupMCPProjectEvidence,
		SandboxedWithoutLaunchTrust: s.mcpProjectLayerIsSandboxedWithoutLaunchTrust(env),
		HostNetworkDisabled:         s.mcpHostNetworkDisabled(env),
		ApproveProjectMCP:           s.cfg.ApproveProjectMCP,
		StartupWarnings:             s.cfg.StartupWarnings,
		PluginMCPConfigs:            s.plugins.mcpConfigs,
		OAuthStoreRoot:              s.cfg.MCPOAuthStoreRoot,
		HTTPClient:                  s.httpClient,
		SandboxWrapper:              s.sandboxWrapper(),
		Registry:                    s.reg,
		OnReconnect: func(name string) {
			s.emitDiagnosticWarning(mcp.ReconnectRecoveryWarning(name))
		},
	})
}

func (s *Session) mcpProjectLayerIsSandboxedWithoutLaunchTrust(env execenv.ExecutionEnvironment) bool {
	if !s.isSubagentSession() {
		return false
	}
	if !sandbox.ModeIsOff(s.cfg.Sandbox) {
		return true
	}
	return delegatebox.SnapshotFromEnv(env) != nil
}

func (s *Session) mcpHostNetworkDisabled(env execenv.ExecutionEnvironment) bool {
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok && le.Sandbox != nil && le.Sandbox.Enforced() {
		return !le.Sandbox.Network
	}
	if s.cfg.SandboxNet != nil {
		return !*s.cfg.SandboxNet
	}
	return false
}

// retryFailedMCP redials MCP servers whose initial connect failed and folds
// tools that pass this session's tool policy into the live registry and caches.
func (s *Session) retryFailedMCP(ctx context.Context) {
	if s == nil || !s.mcp.HasManager() {
		return
	}
	recovered := s.mcp.RetryFailed(ctx, s.reg)
	if len(recovered) == 0 {
		return
	}
	s.mu.Lock()
	effective := effectiveChildToolCeiling(s.cfg.spawn.toolNameCeiling, s.cfg.spawn.ceilingReachabilityExcluded, s.reg)
	notices := s.mcp.ApplyRecoveredTools(s.reg, recovered, func(name string) bool {
		return s.hubToolDeniedAgainst(effective, name)
	})
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(s.env) // already holding s.mu; currentEnv() would deadlock
	s.mu.Unlock()
	s.mcp.MarkRecovered()
	s.reportPromptRenderFailure(promptWarning)
	for _, notice := range notices {
		s.emitDiagnosticWarning(notice)
	}
	if len(notices) > 0 {
		s.emit(events.ToolInventoryData{Tools: s.sessionToolInfos()})
	}
}

func (s *Session) applyAgentRolePromptOverride() {
	if strings.TrimSpace(s.cfg.spawn.rolePromptOverride) != "" {
		return
	}
	agentName := strings.TrimSpace(s.cfg.AgentName)
	if agentName == "" {
		return
	}
	agent, ok := s.plugins.agents[agentName]
	if !ok || agent.PluginName == "builtin" {
		return
	}
	if prompt := strings.TrimSpace(agent.SystemPrompt); prompt != "" {
		s.cfg.spawn.rolePromptOverride = prompt
	}
}

// initPlugins loads configured plugin components, merging agents and hooks into
// the session. Skills are selected independently before full component loading.
// Fires SessionStart hooks after setup when requested.
func (s *Session) initPlugins(sessionStartKind plugin.SessionStartKind, runSessionStartHooks bool) error {
	if len(s.cfg.PluginDirs) == 0 {
		return nil
	}

	plugins := s.loadPluginsFailSoft(s.cfg.PluginDirs)

	s.plugins.loaded = plugins

	runner := hooks.NewRunner(s.client, s.profile.Model())
	runner.AdapterTimeout = s.providerAdapterTimeout()
	runner.SetSandboxWrapper(s.sandboxWrapper())
	allAgents := map[string]plugin.Agent{}

	for _, p := range plugins {
		for rawKey, agent := range p.Agents {
			allAgents[exposedAgentCatalogKey(p, rawKey, agent)] = agent
		}
		s.pendingHookWarnings = append(s.pendingHookWarnings, commandUnenforcedFieldWarnings(p)...)
		for _, skipped := range p.SkippedComponents {
			s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
				Source:     "plugin",
				Title:      "plugin " + skipped.Kind + " skipped",
				Message:    skipped.File + ": " + skipped.Reason,
				PluginName: p.Manifest.Name,
			})
		}
		for event, eventHooks := range p.Hooks {
			runner.Add(event, eventHooks...)
		}

		// Accumulate recognized-but-unsupported events for AppWire diagnostics and
		// queue a loud warning per event: a plugin author who declares a hook for a
		// reserved event evener does not fire yet gets a visible signal, not silence.
		unsupported := make([]string, 0, len(p.UnsupportedHooks))
		for event := range p.UnsupportedHooks {
			if s.plugins.unsupportedHookEvents == nil {
				s.plugins.unsupportedHookEvents = make(map[plugin.HookEvent]bool)
			}
			s.plugins.unsupportedHookEvents[event] = true
			unsupported = append(unsupported, string(event))
		}
		slices.Sort(unsupported)
		for _, event := range unsupported {
			s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
				Source:     "hooks",
				Title:      "unsupported hook event",
				Message:    plugin.UnsupportedHookEventWarning(p.Manifest.Name, event),
				PluginName: p.Manifest.Name,
				EventName:  event,
			})
		}

		// Queue a loud warning per UNKNOWN event name: not a recognized Claude or
		// evener event (likely a typo), so the hook will never fire. This is the
		// headline diagnostic — an unknown event must never fail silently.
		unknown := slices.Sorted(maps.Keys(p.UnknownHooks))
		for _, event := range unknown {
			s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
				Source:     "hooks",
				Title:      "unknown hook event",
				Message:    plugin.UnknownHookEventWarning(p.Manifest.Name, event),
				PluginName: p.Manifest.Name,
				EventName:  event,
			})
		}

		// Queue a loud warning per handler whose type is reserved/unsupported
		// (http/mcp_tool/agent/other — anything but command/prompt). The parser
		// keeps these handlers in p.Hooks, but runHook's dispatch skips them
		// silently; without this they would be a silent no-op. Done once at load
		// (not per dispatch) and via the diagnostic warning path, so it never
		// fires the Notification hook.
		s.pendingHookWarnings = append(s.pendingHookWarnings, unsupportedHandlerTypeWarnings(p)...)

		s.plugins.mcpConfigs = append(s.plugins.mcpConfigs, p.MCPConfigs...)
		for _, w := range p.MCPConfigWarnings {
			s.mcp.AppendPendingWarnings(events.WarningData{
				Source: "mcp", Title: "MCP server unavailable", Message: w, PluginName: p.Manifest.Name,
			})
		}

		s.plugins.pendingEvents = append(s.plugins.pendingEvents, events.PluginLoadedData{
			Name:           p.Manifest.Name,
			Dir:            p.Dir,
			SkillCount:     len(p.Skills),
			AgentCount:     len(p.Agents),
			MCPCount:       len(p.MCPConfigs),
			ManifestFlavor: p.ManifestFlavor,
			ManifestPath:   p.ManifestPath,
		})
		s.logPluginLoadDiag(p)
	}

	// Inspect every registered matcher ONCE at load time. An invalid-regex
	// matcher gets a single loud diagnostic here; MatchHooks then skips it
	// silently at dispatch (no per-tool-call storm, and no dispatch-time
	// EventWarning that would recurse through the Notification hook). A
	// tool-event matcher written in Claude's mcp__<server>__<tool> form is
	// diagnosed here too: it names a target no dispatch produces, because
	// matchers see the registered <server>__<tool> name. Either way the hook
	// still registers and loads — a diagnostic is a recovery aid, not a refusal.
	for _, d := range runner.Validate() {
		s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
			Source:     "hooks",
			Title:      d.Title,
			Message:    d.Message,
			PluginName: d.PluginName,
			EventName:  d.Event,
		})
	}

	s.installRunnerEventCallback(runner)
	s.hookRunner = runner
	// Merge plugin agents on top of built-in agents (plugin agents win on conflict).
	maps.Copy(s.plugins.agents, allAgents)

	if sessionStartKind == plugin.SessionStartKindResume {
		s.deferSessionStartHooks(sessionStartKind)
		return nil
	}
	if !runSessionStartHooks {
		return nil
	}
	s.runSessionStartHooks(sessionStartKind)
	return nil
}

// loadPluginsFailSoft loads each plugin directory independently so one broken
// or duplicate-named plugin cannot brick session initialization. This matters
// beyond the CLI's own pre-validation (internal/plugins.Manager.
// ResolveForLaunch, which dry-run validates and dedups the registry-enabled
// dirs before they ever reach here): resume replays a PluginDirs list
// persisted in the session's ConfigSnapshot, which can name a plugin that was
// edited, broken, or uninstalled since the session started, bypassing that
// CLI-side gate entirely. This calls the shared plugin.LoadAllFailSoft and turns
// each skip into a queued warning (delivered through the normal SESSION_START
// warning stream, see emitSessionStartEnvelope) instead of aborting.
func (s *Session) loadPluginsFailSoft(dirs []string) []plugin.Instance {
	plugins, skipped := plugin.LoadAllFailSoft(dirs)
	for _, sk := range skipped {
		title := "broken plugin skipped"
		if sk.Name != "" {
			title = "duplicate plugin skipped"
		}
		s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
			Source:     "plugin",
			Title:      title,
			Message:    sk.Reason,
			PluginName: sk.Name,
		})
	}
	return plugins
}

// Pending resume SessionStart hook state has two valid paths:
//
//   - ordinary resume: pending kind -> user-turn hook run/delivery -> clear;
//   - deferred restore side effects: pending kind -> in-flight restore run ->
//     captured result -> user-turn delivery -> clear.
//
// While restore execution is in flight, user turns wait for the captured result
// instead of running the same hook again. Cancellation while waiting leaves the
// pending state intact for a later accepted user turn.
func (s *Session) deferSessionStartHooks(kind plugin.SessionStartKind) {
	if s == nil || kind == "" {
		return
	}
	k := kind
	s.mu.Lock()
	s.pendingSessionStartKind = &k
	s.pendingSessionStartResult = nil
	s.pendingSessionStartInFlight = false
	s.ensurePendingSessionStartCondLocked()
	s.mu.Unlock()
}

func (s *Session) ensurePendingSessionStartCondLocked() *sync.Cond {
	if s.pendingSessionStartCond == nil {
		s.pendingSessionStartCond = sync.NewCond(&s.mu)
	}
	return s.pendingSessionStartCond
}

func (s *Session) drainPendingSessionStartHooksForUserTurn(ctx context.Context) {
	result, kind, haveResult, shouldRun := s.pendingSessionStartForUserTurn(ctx)
	if !haveResult && !shouldRun {
		return
	}
	if shouldRun {
		result = s.runSessionStartHooksWithContext(ctx, kind)
	}
	s.deliverSessionStartHookResultForUserTurn(result)
}

func (s *Session) pendingSessionStartForUserTurn(ctx context.Context) (hooks.RunResult, plugin.SessionStartKind, bool, bool) {
	if s == nil {
		return hooks.RunResult{}, "", false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var stopAfterFunc func() bool
	// Cleanup runs once at return; the AfterFunc itself is registered lazily on
	// the first wait below. Hoisted out of the loop so the defer can't accumulate.
	defer func() {
		if stopAfterFunc != nil {
			stopAfterFunc()
		}
	}()
	for s.pendingSessionStartInFlight && s.pendingSessionStartKind != nil && s.pendingSessionStartResult == nil {
		if err := ctx.Err(); err != nil {
			return hooks.RunResult{}, "", false, false
		}
		if stopAfterFunc == nil {
			stopAfterFunc = context.AfterFunc(ctx, func() {
				s.mu.Lock()
				if s.pendingSessionStartCond != nil {
					s.pendingSessionStartCond.Broadcast()
				}
				s.mu.Unlock()
			})
		}
		if s.pendingSessionStartWaitEntered != nil {
			s.pendingSessionStartWaitEntered()
		}
		s.ensurePendingSessionStartCondLocked().Wait()
	}
	if ctx.Err() != nil {
		return hooks.RunResult{}, "", false, false
	}
	if s.pendingSessionStartResult != nil {
		result := *s.pendingSessionStartResult
		s.pendingSessionStartResult = nil
		s.pendingSessionStartKind = nil
		s.pendingSessionStartInFlight = false
		return result, "", true, false
	}
	if s.pendingSessionStartKind == nil {
		return hooks.RunResult{}, "", false, false
	}
	kind := *s.pendingSessionStartKind
	s.pendingSessionStartKind = nil
	s.pendingSessionStartResult = nil
	s.pendingSessionStartInFlight = false
	return hooks.RunResult{}, kind, false, true
}

func (s *Session) deliverSessionStartHookResultForUserTurn(result hooks.RunResult) {
	for _, m := range result.ModelContext {
		s.appendSteeringTurn(wrapHookContext(m), events.SteeringKindHookContext)
	}
	for _, m := range result.UserMessages {
		s.deliverHookUserMessage(m)
	}
	s.recordSessionStartStop(result)
}

func (s *Session) runPendingSessionStartHooksForRestoreSideEffects(ctx context.Context) {
	kind, ok := s.beginPendingSessionStartHooksForRestoreSideEffects()
	if !ok {
		return
	}
	result := s.runSessionStartHooksWithContext(ctx, kind)
	s.finishPendingSessionStartHooksForRestoreSideEffects(kind, result)
}

func (s *Session) beginPendingSessionStartHooksForRestoreSideEffects() (plugin.SessionStartKind, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingSessionStartKind == nil || s.pendingSessionStartResult != nil || s.pendingSessionStartInFlight {
		return "", false
	}
	s.pendingSessionStartInFlight = true
	s.ensurePendingSessionStartCondLocked()
	return *s.pendingSessionStartKind, true
}

func (s *Session) finishPendingSessionStartHooksForRestoreSideEffects(kind plugin.SessionStartKind, result hooks.RunResult) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.pendingSessionStartKind != nil && *s.pendingSessionStartKind == kind && s.pendingSessionStartResult == nil {
		stored := result
		s.pendingSessionStartResult = &stored
	}
	s.pendingSessionStartInFlight = false
	if s.pendingSessionStartCond != nil {
		s.pendingSessionStartCond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *Session) runSessionStartHooks(sessionStartKind plugin.SessionStartKind) {
	s.deliverSessionStartHookResult(s.runSessionStartHooksWithContext(context.Background(), sessionStartKind))
}

func (s *Session) deliverSessionStartHookResult(result hooks.RunResult) {
	if s.cfg.ToolsOnly {
		s.mu.Lock()
		for _, m := range result.ModelContext {
			if wrapped := wrapHookContext(m); strings.TrimSpace(wrapped) != "" {
				s.externalStartupContext = append(s.externalStartupContext, wrapped)
			}
		}
		if result.Stopped {
			s.externalStartupStop = s.hookStopText(result.StopReason, "SessionStart hook stopped this session")
		}
		s.mu.Unlock()
		for _, m := range result.UserMessages {
			s.deliverHookUserMessage(m)
		}
		s.recordSessionStartStop(result)
		return
	}
	for _, m := range result.ModelContext {
		if err := s.deliverHookContext(m); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
		}
	}
	for _, m := range result.UserMessages {
		s.deliverHookUserMessage(m)
	}
	s.recordSessionStartStop(result)
}

// recordSessionStartStop carries a SessionStart hook's continue:false to the
// first turn, which ends before its model request. Sessions still exist without
// one: the startup dispatch runs during init, before any turn, so the reason is
// delivered here and the flag is read by the next turn to start.
func (s *Session) recordSessionStartStop(result hooks.RunResult) {
	if !result.Stopped {
		return
	}
	reason := s.hookStopText(result.StopReason, "SessionStart hook stopped this session")
	s.deliverHookUserMessage(reason)
	s.mu.Lock()
	s.sessionStartHookStop = reason
	s.mu.Unlock()
}

func (s *Session) runSessionStartHooksWithContext(ctx context.Context, sessionStartKind plugin.SessionStartKind) hooks.RunResult {
	if s == nil || s.hookRunner == nil {
		return hooks.RunResult{}
	}
	result := s.hookRunner.RunSessionStartFor(s.apiLogContext(ctx), s.hookInput(plugin.HookSessionStart), sessionStartKind)
	s.logSessionStartHookDispatch(sessionStartKind, len(result.ModelContext)+len(result.UserMessages))
	return result
}

// logPluginLoadDiag records, per loaded plugin, which manifest flavor was
// selected (.claude-plugin vs .codex-plugin) and the exact manifest path. A
// plugin loading from the codex flavor on evener is the signal behind the
// resume-reinjection bug, so it is surfaced at load time, not inferred later.
func (s *Session) logPluginLoadDiag(p plugin.Instance) {
	if s == nil || s.stateDir == "" {
		return
	}
	entry := sessionlog.SessionLogEntry{
		Kind:    "advisory",
		Action:  "plugin_loaded",
		Summary: fmt.Sprintf("plugin loaded: name=%s flavor=%s manifest=%s", p.Manifest.Name, p.ManifestFlavor, p.ManifestPath),
		Outcome: "success",
	}
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	_ = sessionlog.AppendEntry(logPath, entry)
}

// logSessionStartHookDispatch records every SessionStart hook dispatch to the
// session log so the suspected re-injection — SessionStart hooks firing again
// when an existing session is resumed/restarted — can be caught from live data.
// A dispatch that delivers any context to a session that already carries history
// is the anomaly: on a true resume the kind is "resume", which startup-only
// matchers (startup|clear|compact) must not match, so delivered should be 0.
// The entry is tagged outcome=failure in that case so it greps out of the noise.
//
// The history it weighs is conversation, counted by conversationSignals,
// never the raw length of s.history. A dispatch seeds a HOOK_COMPLETED turn per
// hook it runs (the runner's HookEnd callback records them before
// RunSessionStartFor returns), so a detector reading raw history would count its
// own dispatch as prior history and flag every fresh session that runs a
// SessionStart hook — the dilution kata 6p54 was filed for.
func (s *Session) logSessionStartHookDispatch(kind plugin.SessionStartKind, delivered int) {
	if s == nil || s.stateDir == "" {
		return
	}
	k := strings.TrimSpace(string(kind))
	if k == "" {
		k = string(plugin.SessionStartKindStartup)
	}
	historyTurns, modelResponses := s.conversationSignals()
	outcome := "success"
	var failures []string
	if delivered > 0 && (historyTurns > 0 || modelResponses > 0) {
		outcome = "failure"
		failures = append(failures, fmt.Sprintf(
			"SessionStart hooks re-injected: kind=%s delivered=%d on a session with prior history (historyTurns=%d modelResponses=%d) — a resume/restart should pass kind=resume and deliver 0",
			k, delivered, historyTurns, modelResponses))
	}
	entry := sessionlog.SessionLogEntry{
		Kind:     "advisory",
		Action:   "session_start_hooks",
		Summary:  fmt.Sprintf("SessionStart hooks dispatched: kind=%s delivered=%d historyTurns=%d modelResponses=%d", k, delivered, historyTurns, modelResponses),
		Outcome:  outcome,
		Failures: failures,
	}
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	_ = sessionlog.AppendEntry(logPath, entry)
}

// supportedHookHandlerTypes is the set of handler "type" values evener actually
// executes. Everything else (http, mcp_tool, agent, …) is reserved and skipped.
// Must stay in sync with the dispatch-side hooks.supportedHandlerTypes / runHook
// type switch; both list exactly "command" and "prompt".
var supportedHookHandlerTypes = map[string]bool{
	"command": true,
	"prompt":  true,
}

// unsupportedHandlerTypeWarnings builds one diagnostic per registered hook whose
// handler type is reserved/unsupported (not command or prompt), in deterministic
// event/group/handler order. These handlers parse and survive in p.Hooks but are
// skipped silently at dispatch; the warning names the plugin, event, and type so
// the no-op is visible. It carries names/reasons only — no hook payload.
func unsupportedHandlerTypeWarnings(p plugin.Instance) []events.WarningData {
	eventNames := make([]string, 0, len(p.Hooks))
	for event := range p.Hooks {
		eventNames = append(eventNames, string(event))
	}
	slices.Sort(eventNames)

	var out []events.WarningData
	for _, event := range eventNames {
		for _, h := range p.Hooks[plugin.HookEvent(event)] {
			if supportedHookHandlerTypes[h.Type] {
				continue
			}
			out = append(out, events.WarningData{
				Source:     "hooks",
				Title:      "unsupported hook handler type",
				Message:    unsupportedHandlerTypeWarning(p.Manifest.Name, event, h.Type),
				PluginName: p.Manifest.Name,
				EventName:  event,
			})
		}
	}
	return out
}

// unsupportedHandlerTypeWarning builds the load-time warning text for a hook
// handler whose type evener does not execute (http/mcp_tool/agent/other). It names
// the plugin, event, and the reserved type only; no hook payload or secret.
func unsupportedHandlerTypeWarning(pluginName, event, handlerType string) string {
	shown := handlerType
	if shown == "" {
		shown = "(empty)"
	}
	return fmt.Sprintf(
		"plugin %q declares a %q-type handler for %s, which is a reserved/unsupported handler type (evener runs only \"command\" and \"prompt\"); this handler will not run",
		pluginName, shown, event)
}

// commandUnenforcedFieldWarnings warns at load time about each plugin
// command that requests a model or tool restriction. These fields leave
// the session's model and tool permissions unchanged.
func commandUnenforcedFieldWarnings(p plugin.Instance) []events.WarningData {
	names := slices.Sorted(maps.Keys(p.Commands))

	var out []events.WarningData
	for _, name := range names {
		cmd := p.Commands[name]
		var fields []string
		if cmd.Model != "" {
			fields = append(fields, "a model override")
		}
		if len(cmd.AllowedTools) > 0 {
			fields = append(fields, "an allowed-tools restriction")
		}
		if len(fields) == 0 {
			continue
		}
		out = append(out, events.WarningData{
			Source:     "plugin",
			Code:       events.WarningCodePluginCompatibility,
			Title:      "unenforced command override",
			Message:    fmt.Sprintf("plugin %q command %q declares %s, which evener does not yet enforce per-turn; it runs with the session's default model and tools", p.Manifest.Name, cmd.Name, strings.Join(fields, " and ")),
			PluginName: p.Manifest.Name,
		})
	}
	return out
}
