package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/internal/reviewmcp"
)

// acpFullProgressInterval controls how often a long-running full-mode MCP tool
// call emits a streaming progress heartbeat while executing. Tests shorten it
// to exercise streaming progress without waiting 10 seconds.
var acpFullProgressInterval = 10 * time.Second

// evenerMCPToolPrefix is the wire prefix harnesses such as Claude Code and Pi
// apply to tools served by Evener's stdio MCP server ("evener").
const evenerMCPToolPrefix = "mcp__evener__"

// acpFullLaunchSpec carries ACP protocol options produced by an adapter's
// prepareLaunch hook for acpclient.OpenWithOptions.
type acpFullLaunchSpec struct {
	SystemPrompt     *acp.SystemPrompt
	SessionMeta      acp.Meta
	EnableCompaction bool
}

// acpFullAdapter customizes launch preparation, ACP tool-call unwrapping,
// compaction capability, and MCP permission auto-approval for one external
// harness running in ACP mode="full".
type acpFullAdapter interface {
	// prepareLaunch stages any harness-specific prompt/agent assets under
	// sessionDir, adjusts cmd args/env, and returns any ACP session options
	// needed to replace the vendor's built-in prompt and tools with Evener's.
	prepareLaunch(ctx context.Context, cmd *exec.Cmd, profile acpprofile.Profile, sessionDir, sessionID, systemPrompt string, tools []reviewmcp.Tool) (acpFullLaunchSpec, error)
	// unwrapToolCall translates a vendor MCP wrapper or prefixed tool call
	// into the canonical Evener tool name and argument JSON for transcript and
	// UI display.
	unwrapToolCall(name string, rawInput json.RawMessage) (string, json.RawMessage, bool)
	// supportsCompaction reports whether this harness can run Evener's
	// turn-seam compact_context protocol when /compact is advertised.
	supportsCompaction() bool
	// autoApprovePermission reports whether an ACP permission request targets
	// Evener's own MCP server and should be auto-approved with the returned
	// offered option ID so Evener remains the single approval surface.
	autoApprovePermission(req acp.RequestPermissionRequest) (acp.PermissionOptionId, bool)
}

// acpFullAdapterFor selects the full-mode adapter for profile, or returns an
// error when the harness does not yet support full-tools replacement.
func acpFullAdapterFor(profile acpprofile.Profile) (acpFullAdapter, error) {
	switch {
	case profile.ID == "antigravity" || profile.Agent == "agy":
		return antigravityFullAdapter{}, nil
	case profile.ID == "claude" || profile.Agent == "claude":
		return claudeFullAdapter{}, nil
	case profile.ID == "pi" || profile.Agent == "pi":
		return piFullAdapter{}, nil
	default:
		return nil, fmt.Errorf("ACP profile %q does not support full-tools mode", profile.ID)
	}
}

// isEvenerPrefixedToolName reports whether raw is a strictly formed
// mcp__evener__<tool> identifier with a non-empty identifier suffix.
func isEvenerPrefixedToolName(raw string) bool {
	if !strings.HasPrefix(raw, evenerMCPToolPrefix) {
		return false
	}
	suffix := raw[len(evenerMCPToolPrefix):]
	if suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !isValid {
			return false
		}
	}
	return true
}

func unwrapPrefixedEvenerToolCall(name string, rawInput json.RawMessage) (string, json.RawMessage, bool) {
	if !isEvenerPrefixedToolName(name) {
		return "", nil, false
	}
	args := rawInput
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	return name[len(evenerMCPToolPrefix):], args, true
}

func renderPrefixedEvenerSystemPrompt(systemPrompt string) string {
	return strings.TrimSpace(systemPrompt) + "\n\n## Evener MCP Tool Naming\n\nAll Evener tools described above are exposed by the `evener` MCP server under the `mcp__evener__<tool_name>` prefix (for example, `mcp__evener__read_file`, `mcp__evener__edit_file`, `mcp__evener__shell`). Call those MCP tools for all workspace, shell, task, note, memory, skill, and delegation operations.\n"
}

func lookupEnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range slices.Backward(env) {
		if strings.HasPrefix(entry, prefix) {
			return entry[len(prefix):], true
		}
	}
	return "", false
}

// setEnvValue replaces every existing entry for key in env and appends key=val
// so the child environment never carries duplicate keys. When *env is nil (the
// exec.Cmd inherit-parent sentinel), it copies os.Environ() first so setting
// one variable never wipes PATH or HOME.
func setEnvValue(env *[]string, key, val string) {
	if *env == nil {
		*env = os.Environ()
	}
	prefix := key + "="
	filtered := slices.DeleteFunc(slices.Clone(*env), func(entry string) bool {
		return strings.HasPrefix(entry, prefix)
	})
	filtered = append(filtered, prefix+val)
	*env = filtered
}

// antigravityFullAdapter drives `agy acp` with a staged custom mainAgent that
// strips all built-in Antigravity components and injects Evener's system prompt
// plus a deterministic catalog of Evener's MCP tools.
type antigravityFullAdapter struct{}

func (antigravityFullAdapter) prepareLaunch(_ context.Context, cmd *exec.Cmd, _ acpprofile.Profile, sessionDir, sessionID, systemPrompt string, tools []reviewmcp.Tool) (acpFullLaunchSpec, error) {
	if cmd == nil {
		return acpFullLaunchSpec{}, errors.New("antigravity full-mode launch requires a command")
	}
	if strings.TrimSpace(sessionDir) == "" {
		return acpFullLaunchSpec{}, errors.New("antigravity full-mode launch requires a session directory")
	}
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("antigravity full-mode launch: %w", err)
	}
	stageDir := filepath.Join(sessionDir, "agy-stage")
	// An empty .git directory inside the stage root stops Antigravity's upward
	// workspace discovery so target-repo .agents/ and AGENTS.md are never
	// double-loaded alongside Evener's own system prompt.
	if err := os.MkdirAll(filepath.Join(stageDir, ".git"), 0o700); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("create antigravity stage boundary: %w", err)
	}
	agentName := "evener-" + sessionID
	agentDir := filepath.Join(stageDir, ".agents", "agents", agentName)
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("create antigravity agent directory: %w", err)
	}
	content := renderAntigravityAgentMarkdown(agentName, systemPrompt, tools)
	if err := fsatomic.Write(filepath.Join(agentDir, "agent.md"), []byte(content), 0o600); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("write antigravity agent definition: %w", err)
	}
	cmd.Args = append(cmd.Args,
		"--agent", agentName,
		"--include-default-customizations=false",
		"--add-dir", stageDir,
		"--dangerously-skip-permissions",
	)
	return acpFullLaunchSpec{}, nil
}

func (antigravityFullAdapter) supportsCompaction() bool { return false }

func (antigravityFullAdapter) autoApprovePermission(acp.RequestPermissionRequest) (acp.PermissionOptionId, bool) {
	return "", false
}

func (antigravityFullAdapter) unwrapToolCall(name string, rawInput json.RawMessage) (string, json.RawMessage, bool) {
	if name != "call_mcp_tool" || len(rawInput) == 0 {
		return "", nil, false
	}
	var payload struct {
		ServerName string          `json:"ServerName"` //nolint:tagliatelle // Antigravity call_mcp_tool wire schema uses PascalCase keys
		ToolName   string          `json:"ToolName"`   //nolint:tagliatelle // Antigravity call_mcp_tool wire schema uses PascalCase keys
		Arguments  json.RawMessage `json:"Arguments"`  //nolint:tagliatelle // Antigravity call_mcp_tool wire schema uses PascalCase keys
	}
	if err := json.Unmarshal(rawInput, &payload); err != nil {
		return "", nil, false
	}
	if payload.ServerName != "evener" {
		return "", nil, false
	}
	toolName := strings.TrimSpace(payload.ToolName)
	if toolName == "" {
		return "", nil, false
	}
	args := payload.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	return toolName, args, true
}

// renderAntigravityAgentMarkdown formats the staged Antigravity custom agent
// file. Because excludeDefaultComponents: true disables Antigravity's eager
// per-tool registration and automatic <mcp_servers> prompt injection, the body
// embeds Evener's frozen system prompt, the call_mcp_tool invocation contract,
// and a deterministic JSON-schema catalog of every Evener MCP tool.
func renderAntigravityAgentMarkdown(agentName, systemPrompt string, tools []reviewmcp.Tool) string {
	sorted := slices.Clone(tools)
	slices.SortFunc(sorted, func(a, b reviewmcp.Tool) int {
		return strings.Compare(a.Name, b.Name)
	})
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", agentName)
	b.WriteString("description: Evener full-tools host agent\n")
	b.WriteString("mainAgent: true\n")
	b.WriteString("subagent: false\n")
	b.WriteString("excludeDefaultComponents: true\n")
	b.WriteString("tools: []\n")
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(systemPrompt))
	b.WriteString("\n\n## Evener MCP Tool Invocation Contract\n\n")
	b.WriteString("All Evener tools are served by the `evener` MCP server. Invoke every Evener tool using `call_mcp_tool` with:\n")
	b.WriteString("- `ServerName`: `\"evener\"`\n")
	b.WriteString("- `ToolName`: the exact Evener tool name from the catalog below\n")
	b.WriteString("- `Arguments`: a JSON object matching that tool's parameter schema\n\n")
	b.WriteString("Do not call built-in harness task or resource tools (`manage_task`, `list_resources`, `read_resource`); use the Evener tools below for all workspace, shell, task, note, memory, and delegation operations.\n")
	if len(sorted) > 0 {
		b.WriteString("\n## Evener Tool Catalog\n")
		for _, tool := range sorted {
			fmt.Fprintf(&b, "\n### `%s`\n", tool.Name)
			if desc := strings.TrimSpace(tool.Description); desc != "" {
				b.WriteString(desc)
				b.WriteByte('\n')
			}
			if tool.InputSchema != nil {
				if encoded, err := json.Marshal(tool.InputSchema); err == nil {
					fmt.Fprintf(&b, "Parameters: `%s`\n", string(encoded))
				}
			}
		}
	}
	return b.String()
}

// acpFullHost owns the headless ToolsOnly *agent.Session backing one full-mode
// ACP session (root or delegated child) along with its event and notification
// drain goroutines.
type acpFullHost struct {
	session       *agent.Session
	adapter       acpFullAdapter
	stopOnce      sync.Once
	notifyMu      sync.Mutex
	notifyStarted bool
	notifyClosed  bool
	eventsMu      sync.Mutex
	eventsStarted bool
	wakeCh        chan struct{}
	stopNotify    chan struct{}
	notifyDone    chan struct{}
	eventsDone    chan struct{}
}

// acpFullLaunchConfig carries native Evener launch flags that apply to the
// headless ToolsOnly host backing an ACP mode="full" session.
type acpFullLaunchConfig struct {
	pluginDirs         []string
	skillsDirs         []string
	mcpConfigs         []string
	mcpInline          []string
	trustProjectMCP    bool
	systemPromptFile   string
	systemPromptAppend []string
	agentsDocPath      string
	agentName          string
	disableMemory      bool
	nonInteractive     bool
	manager            bool
	projectManager     bool
	peerMessaging      bool
	preloadTools       []string
	codeMode           bool
	toolMode           string
	commitProvenance   string
	worktreeDir        string
	sandbox            string
	sandboxNet         string
	stateDirExplicit   bool
	runDir             string // the run directory this daemon registers in
	provisionSandbox   func(*execenv.LocalExecutionEnvironment, *agent.SessionConfig, string) error
}

// forChild derives the subset of launch configuration inherited by a full-mode
// delegated child session.
func (c acpFullLaunchConfig) forChild() acpFullLaunchConfig {
	return acpFullLaunchConfig{
		pluginDirs:       slices.Clone(c.pluginDirs),
		skillsDirs:       slices.Clone(c.skillsDirs),
		trustProjectMCP:  c.trustProjectMCP,
		agentsDocPath:    c.agentsDocPath,
		disableMemory:    c.disableMemory,
		nonInteractive:   true,
		commitProvenance: c.commitProvenance,
		worktreeDir:      c.worktreeDir,
		sandbox:          c.sandbox,
		sandboxNet:       c.sandboxNet,
		stateDirExplicit: c.stateDirExplicit,
		runDir:           c.runDir,
		provisionSandbox: c.provisionSandbox,
	}
}

type acpFullHostOptions struct {
	ctx                  context.Context
	profile              acpprofile.Profile
	cwd                  string
	stateDir             string
	sessionID            string
	memoryProjectID      string
	tasks                *taskpkg.TaskStore
	updateMeta           func(func(*schema.SessionMeta)) error
	isChild              bool
	resumed              bool
	treeRootID           string
	scratchTempDir       string
	launch               acpFullLaunchConfig
	externalChildSession func(sessionID string) *agent.Session
	externalCompaction   func(ctx context.Context, req agent.ExternalCompactionRequest) (string, error)
	emit                 func(events.SessionEvent)
	diagOut              io.Writer
}

// openACPFullHost builds the ToolsOnly Evener session and selects the
// harness-specific full-mode adapter. Callers must Close the returned host on
// teardown to release the execution environment, job manager, and drain loops.
func openACPFullHost(opts acpFullHostOptions) (*acpFullHost, error) {
	adapter, err := acpFullAdapterFor(opts.profile)
	if err != nil {
		return nil, err
	}
	env := execenv.NewLocalExecutionEnvironment(opts.cwd)
	env.LoginPATH, env.LoginPATHProbeError = execenv.LoginShellPATHProbe()
	memoryStateRoot := ""
	projectID := ""
	if !opts.launch.disableMemory {
		if root, rootErr := userdirs.DefaultStateRoot(); rootErr == nil {
			memoryStateRoot = root
		}
		projectID = strings.TrimSpace(opts.memoryProjectID)
		if projectID == "" && !opts.isChild {
			projectID = resolveMemoryProjectID(env, opts.diagOut)
		}
	}
	commitProv, err := commitprovenance.Normalize(opts.launch.commitProvenance)
	if err != nil {
		env.Cleanup()
		return nil, fmt.Errorf("open full-tools host for %q: %w", opts.profile.ID, err)
	}
	mcpOAuthStoreRoot, storeRootErr := resolveSessionMCPOAuthStoreRoot(opts.stateDir, opts.launch.stateDirExplicit)
	if storeRootErr != nil {
		env.Cleanup()
		return nil, fmt.Errorf("resolve MCP OAuth store root: %w", storeRootErr)
	}
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{
		HarnessID:        opts.profile.ID,
		ToolResultImages: true,
	})
	var externalCompaction func(ctx context.Context, req agent.ExternalCompactionRequest) (string, error)
	if !opts.isChild && adapter.supportsCompaction() {
		externalCompaction = opts.externalCompaction
	}
	var startupWarnings []events.WarningData
	if !opts.isChild && !opts.resumed {
		startupWarnings = skippedLaunchConfigWarnings(opts.cwd)
	}
	startKind := plugin.SessionStartKindStartup
	if opts.resumed {
		startKind = plugin.SessionStartKindResume
	}
	sessionCfg := agent.SessionConfig{
		SessionID:            opts.sessionID,
		LifetimeContext:      opts.ctx,
		ToolsOnly:            true,
		ToolsOnlyChild:       opts.isChild,
		ToolsOnlyResume:      opts.resumed,
		ToolsOnlyTreeRootID:  opts.treeRootID,
		ExternalChildSession: opts.externalChildSession,
		StateDir:             opts.stateDir,
		MCPOAuthStoreRoot:    mcpOAuthStoreRoot,
		RendezvousDir:        opts.launch.runDir,
		MemoryStateRoot:      memoryStateRoot,
		MemoryProjectID:      projectID,
		DisableMemory:        opts.launch.disableMemory,
		DisableSubagents:     true,
		NonInteractive:       opts.isChild || opts.launch.nonInteractive,
		Manager:              !opts.isChild && opts.launch.manager,
		ProjectManager:       !opts.isChild && opts.launch.projectManager,
		PeerMessaging:        !opts.isChild && opts.launch.peerMessaging,
		SystemPromptFile:     opts.launch.systemPromptFile,
		SystemPromptAppend:   slices.Clone(opts.launch.systemPromptAppend),
		AgentsDocPath:        opts.launch.agentsDocPath,
		AgentName:            opts.launch.agentName,
		SkillsDirs:           slices.Clone(opts.launch.skillsDirs),
		MCPConfigFiles:       slices.Clone(opts.launch.mcpConfigs),
		MCPInline:            slices.Clone(opts.launch.mcpInline),
		PluginDirs:           slices.Clone(opts.launch.pluginDirs),
		PreloadTools:         slices.Clone(opts.launch.preloadTools),
		CommitProvenance:     commitProv,
		WorktreeDir:          opts.launch.worktreeDir,
		SessionStartKind:     startKind,
		ExternalUpdateMeta:   opts.updateMeta,
		ExternalTaskStore:    opts.tasks,
		ExternalCompaction:   externalCompaction,
		ApproveProjectMCP:    projectMCPApproval(opts.launch.trustProjectMCP),
		StartupWarnings:      startupWarnings,
	}
	if err := applyCodeModeLaunchFlags(&sessionCfg, opts.launch.codeMode, opts.launch.toolMode, ""); err != nil {
		env.Cleanup()
		return nil, fmt.Errorf("open full-tools host for %q: %w", opts.profile.ID, err)
	}
	sandboxMode := opts.launch.sandbox
	if strings.TrimSpace(sandboxMode) == "" {
		sandboxMode = "off"
	}
	sandboxNet := opts.launch.sandboxNet
	if strings.TrimSpace(sandboxNet) == "" {
		sandboxNet = "on"
	}
	if err := cmdutil.ConfigureSandbox(&sessionCfg, sandboxMode, sandboxNet); err != nil {
		env.Cleanup()
		return nil, fmt.Errorf("open full-tools host for %q: %w", opts.profile.ID, err)
	}
	if opts.isChild && opts.treeRootID != "" {
		env.SetScratchIdentity(opts.treeRootID, opts.sessionID)
	} else if opts.resumed {
		env.SetScratchIdentity(opts.sessionID, opts.sessionID)
	}
	env.SetRecordedScratchBase(opts.scratchTempDir)
	provisionFn := opts.launch.provisionSandbox
	if provisionFn == nil {
		provisionFn = provisionSandbox
	}
	if err := provisionFn(env, &sessionCfg, env.WorkingDirectory()); err != nil {
		env.Cleanup()
		return nil, fmt.Errorf("provision sandbox for %q: %w", opts.profile.ID, err)
	}
	sess, err := agent.NewSession(nil, prof, env, sessionCfg)
	if err != nil {
		if opts.resumed {
			_ = env.EndSessionScratch()
		} else {
			_ = env.DisposeSessionScratch()
		}
		env.Cleanup()
		return nil, fmt.Errorf("open full-tools host for %q: %w", opts.profile.ID, err)
	}
	host := &acpFullHost{
		session:    sess,
		adapter:    adapter,
		wakeCh:     make(chan struct{}, 1),
		stopNotify: make(chan struct{}),
		notifyDone: make(chan struct{}),
		eventsDone: make(chan struct{}),
	}
	// Delegated child hosts attach immediately because the parent root's server
	// is already live. Root hosts defer attachEvents until after w.srv.Store(srv)
	// so startup diagnostics (EventPluginLoaded, MCP/hook warnings) buffered in
	// the session's event channel are delivered instead of dropped.
	if opts.isChild {
		host.attachEvents(opts.emit)
	}
	return host, nil
}

// attachEvents connects the ToolsOnly session's lossless event stream to emit.
// Idempotent; safe to call once the owning server is installed.
func (h *acpFullHost) attachEvents(emit func(events.SessionEvent)) {
	if h == nil {
		return
	}
	h.eventsMu.Lock()
	if h.eventsStarted {
		h.eventsMu.Unlock()
		return
	}
	h.eventsStarted = true
	h.eventsMu.Unlock()
	h.session.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if emit != nil && shouldBridgeFullHostEvent(ev.Kind) {
			emit(ev)
		}
	}, func() {
		close(h.eventsDone)
	})
}

// startNotifications attaches the notification drain loop once the ACP harness
// binding has committed and the worker's store is open, preventing failed
// history-only resumes or pre-bind starts from mutating the input journal or
// prematurely settling durable job/watch notifications.
func (h *acpFullHost) startNotifications(steer func(text, kind string) error, diagOut io.Writer, sessionID string) {
	if h == nil || steer == nil {
		return
	}
	h.notifyMu.Lock()
	if h.notifyStarted || h.notifyClosed {
		h.notifyMu.Unlock()
		return
	}
	h.notifyStarted = true
	h.notifyMu.Unlock()
	h.session.SetNotifyFunc(func() {
		select {
		case h.wakeCh <- struct{}{}:
		default:
		}
	})
	// Prime once so any notifications enqueued during resume recovery
	// (lost background jobs, unrestored watches, pending steering) drain now.
	select {
	case h.wakeCh <- struct{}{}:
	default:
	}
	go h.drainNotificationsLoop(steer, diagOut, sessionID)
}

func (h *acpFullHost) drainNotificationsLoop(steer func(text, kind string) error, diagOut io.Writer, sessionID string) {
	defer close(h.notifyDone)
	const retryDelay = 250 * time.Millisecond
	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	stopRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
			retryCh = nil
		}
	}
	defer stopRetry()
	for {
		select {
		case <-h.stopNotify:
			return
		case <-h.wakeCh:
			stopRetry()
		case <-retryCh:
			retryTimer = nil
			retryCh = nil
		}
		hadErr := false
		h.session.DrainExternalNotifications(func(note agent.ExternalNotification) error {
			if strings.TrimSpace(note.Text) == "" {
				return nil
			}
			err := steer(note.Text, note.Kind)
			if err != nil {
				hadErr = true
				if diagOut != nil {
					serveLogf(diagOut, sessionID, "ACP full-mode steering delivery (%s): %v", note.Kind, err)
				}
			}
			return err
		})
		if hadErr {
			retryTimer = time.NewTimer(retryDelay)
			retryCh = retryTimer.C
		}
	}
}

// Close tears down the notification drain (if started), closes the underlying
// ToolsOnly session, and waits for its lossless event consumer to drain.
func (h *acpFullHost) Close() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		h.notifyMu.Lock()
		h.notifyClosed = true
		started := h.notifyStarted
		h.notifyMu.Unlock()
		close(h.stopNotify)
		if started {
			<-h.notifyDone
		}
		h.session.Close()
		h.eventsMu.Lock()
		attached := h.eventsStarted
		if !attached {
			h.eventsStarted = true
		}
		h.eventsMu.Unlock()
		if !attached {
			h.session.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {
				close(h.eventsDone)
			})
		}
		<-h.eventsDone
	})
}

// shouldBridgeFullHostEvent selects tool-originated session events that the
// ACP worker does not emit from the ACP wire stream itself.
func shouldBridgeFullHostEvent(kind events.EventKind) bool {
	switch kind {
	case events.EventTaskUpdated,
		events.EventNotesUpdated,
		events.EventUrlsUpdated,
		events.EventGoalUpdated,
		events.EventGoalContinuation,
		events.EventGoalEnded,
		events.EventJobStarted,
		events.EventJobFinished,
		events.EventSessionActivityChanged,
		events.EventSandboxEscalationRequested,
		events.EventSandboxEscalationResolved,
		events.EventHookStart,
		events.EventHookEnd,
		events.EventPluginLoaded,
		events.EventSkillActivated,
		events.EventCodeCallActivity,
		events.EventWarning:
		return true
	default:
		return false
	}
}

const maxCachedACPToolStates = 256

type acpCachedToolState struct {
	callID         string
	internalCallID string
	toolName       string
	state          json.RawMessage
	consumed       bool
}

// acpToolStateCache correlates structured Evener ToolState produced by
// InvokeExternalTool during an MCP call with the corresponding terminal ACP
// tool_call_update so Web and mobile clients render rich native tool cards
// (diffs, shell exit codes, background job links, structured ask_user cards).
// Entries carrying an explicit callID (claudecode/toolUseId) match strictly by
// exact callID and never enter the anonymous per-tool FIFO queue, preventing a
// failed call without ToolState from stealing a concurrent sibling's state.
type acpToolStateCache struct {
	mu     sync.Mutex
	order  []*acpCachedToolState
	byID   map[string]*acpCachedToolState
	byTool map[string][]*acpCachedToolState
}

func newACPToolStateCache() *acpToolStateCache {
	return &acpToolStateCache{
		byID:   make(map[string]*acpCachedToolState),
		byTool: make(map[string][]*acpCachedToolState),
	}
}

func (c *acpToolStateCache) Record(callID, internalCallID, toolName string, state json.RawMessage) {
	if c == nil || len(state) == 0 || len(state) > acpItemBytes {
		return
	}
	trimmed := strings.TrimSpace(string(state))
	if !strings.HasPrefix(trimmed, "{") {
		return
	}
	entry := &acpCachedToolState{
		callID:         strings.TrimSpace(callID),
		internalCallID: strings.TrimSpace(internalCallID),
		toolName:       strings.TrimSpace(toolName),
		state:          append(json.RawMessage(nil), state...),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.order) >= maxCachedACPToolStates {
		oldest := c.order[0]
		c.order = c.order[1:]
		oldest.consumed = true
		if oldest.callID != "" {
			if c.byID[oldest.callID] == oldest {
				delete(c.byID, oldest.callID)
			}
		} else {
			c.compactToolLocked(oldest.toolName)
		}
	}
	c.order = append(c.order, entry)
	if entry.callID != "" {
		c.byID[entry.callID] = entry
	} else if entry.toolName != "" {
		c.byTool[entry.toolName] = append(c.byTool[entry.toolName], entry)
	}
}

func (c *acpToolStateCache) Take(callID, toolName string) (json.RawMessage, string) {
	if c == nil {
		return nil, ""
	}
	callID = strings.TrimSpace(callID)
	toolName = strings.TrimSpace(toolName)
	c.mu.Lock()
	defer c.mu.Unlock()
	if callID != "" {
		if entry, ok := c.byID[callID]; ok {
			delete(c.byID, callID)
			if !entry.consumed {
				entry.consumed = true
				return append(json.RawMessage(nil), entry.state...), entry.internalCallID
			}
		}
	}
	if toolName != "" {
		queue := c.byTool[toolName]
		for len(queue) > 0 {
			entry := queue[0]
			queue = queue[1:]
			if entry.consumed {
				continue
			}
			entry.consumed = true
			if len(queue) == 0 {
				delete(c.byTool, toolName)
			} else {
				c.byTool[toolName] = queue
			}
			return append(json.RawMessage(nil), entry.state...), entry.internalCallID
		}
		delete(c.byTool, toolName)
	}
	return nil, ""
}

func (c *acpToolStateCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.byID)
	clear(c.byTool)
	c.order = c.order[:0]
}

func (c *acpToolStateCache) compactToolLocked(toolName string) {
	if toolName == "" {
		return
	}
	queue := c.byTool[toolName]
	for len(queue) > 0 && queue[0].consumed {
		queue = queue[1:]
	}
	if len(queue) == 0 {
		delete(c.byTool, toolName)
	} else {
		c.byTool[toolName] = queue
	}
}

// fullHostMCPTools converts every wired Evener tool in host into the MCP tool
// descriptor list served over /tools and embedded in staged harness prompts.
func fullHostMCPTools(host *agent.Session) []reviewmcp.Tool {
	if host == nil {
		return nil
	}
	defs := host.ExternalToolDefinitions()
	tools := make([]reviewmcp.Tool, 0, len(defs))
	for _, def := range defs {
		schemaMap := def.Parameters
		if schemaMap == nil {
			schemaMap = acpMCPObject(map[string]any{})
		}
		tools = append(tools, reviewmcp.Tool{
			Name:        def.Name,
			Description: def.Description,
			InputSchema: schemaMap,
		})
	}
	return tools
}

// acpFullReadOnlyTools names full-mode Evener tools that do not mutate durable
// workspace or session state. Unlisted tools default to mutating so the
// live-prompt gate fails closed for new tools.
var acpFullReadOnlyTools = map[string]struct{}{
	"read_file":                {},
	"grep":                     {},
	"glob":                     {},
	"list_dir":                 {},
	"notes_read":               {},
	"memory_read":              {},
	"memory_search":            {},
	"job_list":                 {},
	"job_status":               {},
	"read_transcript":          {},
	"find_session_transcripts": {},
	"tool_search":              {},
	"doctor_evener":            {},
	"web_fetch":                {},
	"use_skill":                {},
}

func acpFullToolMutates(toolName string, arguments json.RawMessage) bool {
	if toolName == "task_list" {
		return taskListArgumentsMutate(arguments)
	}
	_, readOnly := acpFullReadOnlyTools[toolName]
	return !readOnly
}

func acpFullMemoryMutationOp(toolName string) (string, bool) {
	switch toolName {
	case "memory_write":
		return "write", true
	case "memory_edit":
		return "edit", true
	case "memory_delete":
		return "delete", true
	default:
		return "", false
	}
}

// acpFullMemoryFilePathArg resolves the memory page path with the exact key
// presence and sorted alias precedence of repair.applyAliases (file_path if
// present, else filename, filepath, path in sorted order), so the pre-write
// audit record matches the page InvokeExternalTool actually mutates.
func acpFullMemoryFilePathArg(args map[string]any) string {
	if _, hasCanonical := args["file_path"]; hasCanonical {
		return strings.TrimSpace(memoryStringArg(args, "file_path"))
	}
	for _, key := range []string{"filename", "filepath", "path"} {
		if _, present := args[key]; present {
			return strings.TrimSpace(memoryStringArg(args, key))
		}
	}
	return ""
}
