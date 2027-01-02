package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/server"
)

// Native provider and LLM-loop flags configure the Evener agent only; tool-host
// flags (sandbox, plugins, skills, MCP, prompt, code-mode, memory) apply when
// the ACP harness runs in mode="full" and are rejected in traditional mode.
func validateACPLaunch(fs *flag.FlagSet, fullMode bool) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "acp-harness", "acp-config-option", "addr", "dir", "state-dir", "run-dir", "app-replay-size", "resume", "resume-last", "peer-messaging", "daemon-idle-timeout":
			return
		case "sandbox", "sandbox-net", "disable-memory",
			"skills-dir", "plugin-dir", "enabled-plugins", "plugin-root",
			"mcp", "mcp-config", "trust-project-mcp",
			"system-prompt", "system-prompt-append", "agents-doc", "agent",
			"non-interactive", "manager", "project-manager",
			"preload-tool", "code-mode", "tool-mode",
			"commit-provenance", "worktree-dir":
			if fullMode {
				return
			}
			if f.Value.String() != f.DefValue && err == nil {
				err = fmt.Errorf("--%s is only supported by ACP harnesses in full mode", f.Name)
			}
		default:
			if f.Value.String() != f.DefValue && err == nil {
				err = fmt.Errorf("--%s is not supported by ACP harnesses", f.Name)
			}
		}
	})
	return err
}

// evenerMCPServers returns the single stdio MCP descriptor that lets an
// opted-in ACP harness launch this Evener executable. The helper receives the
// address of the worker's private service and the grant for this one live
// binding; the grant is minted fresh for the binding and is not derived from
// any persisted secret.
func evenerMCPServers(service *acpMCPService) ([]acp.McpServer, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return nil, err
	}
	return []acp.McpServer{{Stdio: &acp.McpServerStdio{
		Name:    "evener",
		Command: exe,
		Args:    []string{"acp-mcp-helper"},
		Env: []acp.EnvVariable{
			{Name: reviewmcp.AddrEnv, Value: service.addr},
			{Name: reviewmcp.GrantEnv, Value: service.grant},
		},
	}}}, nil
}

// initialConfigOptions parses repeated <option id>=<value> flag entries into
// the session setup shape. The harness ignores option ids it does not know.
func initialConfigOptions(entries []string) ([]acp.InitialSessionConfigOption, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]acp.InitialSessionConfigOption, 0, len(entries))
	for _, entry := range entries {
		id, value, ok := strings.Cut(entry, "=")
		id, value = strings.TrimSpace(id), strings.TrimSpace(value)
		if !ok || id == "" || value == "" {
			return nil, fmt.Errorf("--acp-config-option needs <option id>=<value> (got %q)", entry)
		}
		out = append(out, acp.InitialSessionConfigOption{ValueId: &acp.InitialSessionConfigOptionValueId{
			ConfigId: acp.SessionConfigId(id), Value: acp.SessionConfigValueId(value),
		}})
	}
	return out, nil
}

func serveACP(ctx context.Context, cancel context.CancelFunc, deps serveDeps, profileID, resume, cwd, stateDir, runDir, addr string, replaySize int, configOptions []string, diagnosticFile string, fullCfg acpFullLaunchConfig, idleTimeout time.Duration) (result error) {
	if err := validateLaunchConfigRoot(); err != nil {
		return err
	}
	userdirs.PrepareStateDir(stateDir)
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	id := resume
	if id == "" {
		id, err = identifier.NewSessionID()
		if err != nil {
			return err
		}
	}
	w := &acpWorker{ctx: ctx, id: id, stateDir: stateDir, profile: profileID, serveDiag: deps.serveDiag}
	// One TaskStore per serve root: the resume seed reads this incarnation's
	// cursor and every surface mutation publishes from the same one.
	tasks := taskpkg.NewTaskStore(stateDir, id)
	var removeOwnerEntry func()
	defer func() {
		if w.store != nil {
			result = errors.Join(result, w.store.Close())
		}
		// The store's close releases the session livelock a resumed worker
		// mints to prove this owner is gone, and the hub launches that resume
		// the moment the rendezvous entry disappears. Spending the entry first
		// would let that resume die minting a lock the retirement signal
		// claimed was free, so the entry is removed last.
		if removeOwnerEntry != nil {
			removeOwnerEntry()
		}
	}()
	// Registered after the store/rendezvous defer so LIFO teardown closes
	// surfaces (draining in-flight MCP calls) and fullHost (tearing down jobs
	// and execenv) BEFORE releasing the session livelock on every exit path.
	var fullHost *acpFullHost
	defer func() { fullHost.Close() }()
	var surfaces *acpMCPService
	defer func() { surfaces.Close() }()
	var surfaceEver, fullEver, fullRevoked, delegationEver bool
	// Never start a different vendor session when an old session ID is missing.
	if resume != "" {
		w.store, err = acpbridge.Open(stateDir, id, profileID, cwd, acpbridge.WithAdmissionContext(ctx))
		if err != nil {
			return err
		}
		w.openInputStore()
		// The store's livelock proves the previous worker is gone: end the
		// vendor it left running before this worker spawns its own.
		acpbridge.ReapVendorGroup(stateDir, id)
		// Seed delegationEver before open() so an early profile-lookup failure
		// on history-only resume still reconciles saved children and serves
		// persisted child job lookups.
		if meta, metaErr := schema.LoadSessionMeta(stateDir, id); metaErr == nil {
			delegationEver = len(meta.MCPChildrenEnabled) > 0
		}
	}
	var admittedChildren []string
	var delegateAllowlist []string
	var launch acpLaunchProgress
	open := func() (*acpclient.Session, error) {
		root, err := userdirs.DefaultStateRoot()
		if err != nil {
			return nil, err
		}
		launch.root = root
		profile, err := acpprofile.Lookup(root, profileID)
		if err != nil {
			return nil, err
		}
		launch.profile, launch.resolved = profile, true
		w.turnObservation = profile.TurnObservation(root)
		var servers []acp.McpServer
		var resumedMeta schema.SessionMeta
		var hasResumedMeta bool
		if resume != "" {
			// A restored root keeps the surface binding it was started with;
			// the current overlay never grants tools to a previously started
			// thread. When the overlay has since revoked its opt-in, the
			// binding still stands but refuses every surface tool.
			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				return nil, err
			}
			resumedMeta, hasResumedMeta = meta, true
			surfaceEver = meta.MCPToolsEnabled
			fullEver = meta.MCPMode == acpprofile.MCPModeFull
			fullRevoked = fullEver && !profile.FullToolsMode()
			delegationEver = len(meta.MCPChildrenEnabled) > 0
			delegateAllowlist = acpMCPChildrenIntersection(meta.MCPChildrenEnabled, profile.MCPChildren())
			if surfaceEver || fullEver || delegationEver {
				surfaces, err = startACPMCPService(ctx, deps.listen, acpMCPPolicy{
					surfaceEver:       surfaceEver,
					surfaceRevoked:    surfaceEver && !profile.MCPToolsEnabled(),
					fullEver:          fullEver,
					fullRevoked:       fullRevoked,
					delegationEver:    delegationEver,
					delegationRevoked: delegationEver && len(delegateAllowlist) == 0,
				}, w.promptLive, w.activeTurnID, cwd, stateDir, id, tasks, w.emit, w.daemonSteer)
				if err != nil {
					return nil, err
				}
				surfaces.bindStore(w.store)
				servers, err = evenerMCPServers(surfaces)
				if err != nil {
					return nil, err
				}
			}
		} else if profile.FullToolsMode() || profile.MCPToolsEnabled() || len(profile.MCPChildren()) > 0 {
			fullEver = profile.FullToolsMode()
			surfaceEver = profile.MCPToolsEnabled()
			delegationEver = len(profile.MCPChildren()) > 0
			admittedChildren = profile.MCPChildren()
			delegateAllowlist = admittedChildren
			surfaces, err = startACPMCPService(ctx, deps.listen, acpMCPPolicy{
				surfaceEver:    surfaceEver,
				fullEver:       fullEver,
				delegationEver: delegationEver,
			}, w.promptLive, w.activeTurnID, cwd, stateDir, id, tasks, w.emit, w.daemonSteer)
			if err != nil {
				return nil, err
			}
			servers, err = evenerMCPServers(surfaces)
			if err != nil {
				return nil, err
			}
		}
		if fullEver {
			effectiveLaunch := fullCfg
			if effectiveLaunch.provisionSandbox == nil {
				effectiveLaunch.provisionSandbox = deps.provisionSandbox
			}
			if hasResumedMeta {
				// Persisted start-time sandbox, memory, plugin, manager, and
				// interactive choices remain immutable across restart (even when
				// off/false/empty), matching native evener serve.
				effectiveLaunch.sandbox = resumedMeta.Config.Sandbox
				if resumedMeta.Config.SandboxNet != nil && !*resumedMeta.Config.SandboxNet {
					effectiveLaunch.sandboxNet = "off"
				} else {
					effectiveLaunch.sandboxNet = "on"
				}
				effectiveLaunch.disableMemory = effectiveLaunch.disableMemory || resumedMeta.Config.DisableMemory
				effectiveLaunch.pluginDirs = slices.Clone(resumedMeta.Config.PluginDirs)
				effectiveLaunch.manager = resumedMeta.Config.Manager || resumedMeta.Manager
				effectiveLaunch.projectManager = resumedMeta.Config.ProjectManager || resumedMeta.ProjectManager
				effectiveLaunch.nonInteractive = resumedMeta.Config.NonInteractive
				if len(resumedMeta.Config.SkillsDirs) > 0 && len(effectiveLaunch.skillsDirs) == 0 {
					effectiveLaunch.skillsDirs = slices.Clone(resumedMeta.Config.SkillsDirs)
				}
				if len(resumedMeta.Config.MCPConfigFiles) > 0 && len(effectiveLaunch.mcpConfigs) == 0 {
					effectiveLaunch.mcpConfigs = slices.Clone(resumedMeta.Config.MCPConfigFiles)
				}
				if len(resumedMeta.Config.MCPInline) > 0 && len(effectiveLaunch.mcpInline) == 0 {
					effectiveLaunch.mcpInline = slices.Clone(resumedMeta.Config.MCPInline)
				}
				if resumedMeta.Config.SystemPromptFile != "" && effectiveLaunch.systemPromptFile == "" {
					effectiveLaunch.systemPromptFile = resumedMeta.Config.SystemPromptFile
				}
				if len(resumedMeta.Config.SystemPromptAppend) > 0 && len(effectiveLaunch.systemPromptAppend) == 0 {
					effectiveLaunch.systemPromptAppend = slices.Clone(resumedMeta.Config.SystemPromptAppend)
				}
				if resumedMeta.Config.AgentsDocPath != "" && effectiveLaunch.agentsDocPath == "" {
					effectiveLaunch.agentsDocPath = resumedMeta.Config.AgentsDocPath
				}
				if resumedMeta.Config.AgentName != "" && effectiveLaunch.agentName == "" {
					effectiveLaunch.agentName = resumedMeta.Config.AgentName
				}
				if resumedMeta.Config.CommitProvenance != "" && effectiveLaunch.commitProvenance == "" {
					effectiveLaunch.commitProvenance = resumedMeta.Config.CommitProvenance
				}
				if resumedMeta.Config.WorktreeDir != "" && effectiveLaunch.worktreeDir == "" {
					effectiveLaunch.worktreeDir = resumedMeta.Config.WorktreeDir
				}
				if resumedMeta.Config.CodeMode && !effectiveLaunch.codeMode {
					effectiveLaunch.codeMode = true
				}
				if resumedMeta.Config.ToolMode != "" && effectiveLaunch.toolMode == "" {
					effectiveLaunch.toolMode = resumedMeta.Config.ToolMode
				}
				if len(resumedMeta.Config.PreloadTools) > 0 && len(effectiveLaunch.preloadTools) == 0 {
					effectiveLaunch.preloadTools = slices.Clone(resumedMeta.Config.PreloadTools)
				}
			}
			fullCfg = effectiveLaunch
			var externalCompaction func(ctx context.Context, req agent.ExternalCompactionRequest) (string, error)
			if !fullRevoked {
				externalCompaction = w.handleExternalCompaction
			}
			fullHost, err = openACPFullHost(acpFullHostOptions{
				ctx:                  ctx,
				profile:              profile,
				cwd:                  cwd,
				stateDir:             stateDir,
				sessionID:            id,
				memoryProjectID:      resumedMeta.Config.MemoryProjectID,
				tasks:                tasks,
				updateMeta:           surfaces.updateMetaThroughStore,
				resumed:              resume != "",
				scratchTempDir:       resumedMeta.ScratchTempDir,
				launch:               effectiveLaunch,
				externalChildSession: w.liveChildFullHostSession,
				externalCompaction:   externalCompaction,
				emit:                 w.emit,
				diagOut:              deps.diagnosticOut(),
			})
			if err != nil {
				return nil, err
			}
			if hasResumedMeta {
				humanNote := resumedMeta.HumanNote
				if canonical, err := acpHumanNote(stateDir, id, resumedMeta.HumanNote); err == nil {
					humanNote = canonical
				}
				fullHost.session.SyncExternalNotes(humanNote, resumedMeta.AgentNote, resumedMeta.SessionURLs)
				fullHost.session.SyncExternalSkills(resumedMeta.Skills)
			}
			w.toolStates = newACPToolStateCache()
			surfaces.bindFullHost(fullHost.session)
			surfaces.bindToolStates(w.toolStates)
			w.unwrapTool = fullHost.adapter.unwrapToolCall
			if !fullRevoked {
				w.autoApprovePermission = fullHost.adapter.autoApprovePermission
			}
		}
		vendorID := ""
		if resume != "" {
			vendorID = w.store.VendorID()
			if vendorID == "" {
				return nil, errors.New("no recorded vendor session ID")
			}
		}
		cmd := profile.NewCommand(ctx, cwd)
		var launchSpec acpFullLaunchSpec
		if fullEver && fullHost != nil {
			sessionDir, dirErr := schema.SessionDir(stateDir, id)
			if dirErr != nil {
				return nil, dirErr
			}
			tools := fullHostMCPTools(fullHost.session)
			if delegationEver {
				tools = appendACPMCPDelegationTools(tools)
			}
			var prepErr error
			launchSpec, prepErr = fullHost.adapter.prepareLaunch(ctx, cmd, profile, sessionDir, id, fullHost.session.SystemPrompt(), tools)
			if prepErr != nil {
				return nil, prepErr
			}
		}
		launch.env = cmd.Env
		initial, err := initialConfigOptions(configOptions)
		if err != nil {
			return nil, err
		}
		startup, stop := context.WithTimeout(ctx, 45*time.Second)
		defer stop()
		launch.opened = true
		child, err := acpclient.OpenWithOptions(startup, cmd, cwd, vendorID, servers, w, profile.Secrets(cmd), acpclient.OpenOptions{
			InitialConfig:    initial,
			SystemPrompt:     launchSpec.SystemPrompt,
			SessionMeta:      launchSpec.SessionMeta,
			EnableCompaction: launchSpec.EnableCompaction && !fullRevoked,
		})
		if err != nil {
			if child != nil {
				// Open kept the handle because its close could not confirm exit.
				_ = child.Close()
			}
			return nil, err
		}
		// An unconfigured fresh launch learns the default options this
		// installation advertises; a launch carrying explicit overrides skips
		// the cache refresh so overridden currentValues never replace defaults
		// shown on the next New Session draft.
		if resume == "" && len(initial) == 0 {
			advertised := acplaunch.AdvertisedOptions(child.ConfigOptions())
			if saveErr := acpprofile.SaveAdvertisedOptions(root, profile.ID, profile.Fingerprint(), advertised); saveErr != nil {
				_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve: could not record harness config options")
			}
		}
		return child, nil
	}
	child, openErr := open()
	resumeFailure, resumeFailed := launch.reportOutcome(ctx, deps.diagnosticOut(), profileID, resume, cwd, diagnosticFile, openErr)
	if openErr != nil && resume == "" {
		// Fresh full-mode launches create <stateDir>/sessions/<id> (jobs/ and
		// agy-stage/) before acpclient.Open; remove that uncommitted directory
		// after closing fullHost so failed/refused starts leave no orphans.
		surfaces.Close()
		surfaces = nil
		fullHost.Close()
		fullHost = nil
		if fullEver && w.store == nil {
			if sessionDir, dirErr := schema.SessionDir(stateDir, id); dirErr == nil {
				_ = os.RemoveAll(sessionDir)
			}
		}
		startErr := fmt.Errorf("start ACP profile %q: %w", profileID, openErr)
		if errors.Is(openErr, acpclient.ErrStartAuthRequired) {
			_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve:", startErr)
			return subcommandExitError(cmdutil.ExitACPStartAuthRequired)
		}
		// A start that ran no harness, or whose harness is confirmed exited
		// with no session created, is refused: the draft stays retryable after
		// repair. Any other failure may have created a session and stays
		// uncertain.
		if launchErr, ok := errors.AsType[*acpclient.LaunchError](openErr); !launch.opened || ok && launchErr.Refused() {
			_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve:", startErr)
			return subcommandExitError(cmdutil.ExitACPStartRefused)
		}
		return startErr
	}
	harnessBound := child != nil && openErr == nil
	if !harnessBound {
		// History-only resume serves saved state read-only; close the unused
		// private MCP socket and ToolsOnly host immediately so no listener,
		// user MCP subprocess, or background goroutine leaks for the lifetime
		// of the read-only thread. If open() failed before openACPFullHost
		// could run ToolsOnlyResume, still reap any orphaned background jobs.
		reconciledRootJobs := fullHost != nil
		surfaces.Close()
		surfaces = nil
		fullHost.Close()
		fullHost = nil
		if resume != "" && !reconciledRootJobs {
			_ = agent.ReconcileLostJobs(stateDir, id)
		}
	}
	if child != nil {
		defer func() {
			closeErr := child.Close()
			// The harness exited and its group was killed: the claim is spent.
			// On a close that could not confirm exit the claim stays, so the
			// hub's reap ends the group this worker is leaving behind anyway.
			if closeErr == nil {
				acpbridge.RetireVendorGroup(stateDir, id)
			}
			result = errors.Join(result, closeErr)
		}()
		// The worker durably claims the harness process group so the hub, or
		// this thread's next worker, can end it if this worker dies without
		// teardown.
		if pgid, started, ok := child.ProcessIdentity(); ok {
			if err := acpbridge.SaveVendorGroup(stateDir, id, pgid, started); err != nil {
				return err
			}
		}
	}
	if resume == "" {
		w.store, err = acpbridge.Open(stateDir, id, profileID, cwd, acpbridge.WithAdmissionContext(ctx))
		if err != nil {
			return err
		}
		w.openInputStore()
		surfaces.bindStore(w.store)
		if err := w.store.SetVendorID(child.ID()); err != nil {
			return err
		}
		// Persist the surfaces this binding started with, so a resume keeps
		// them and a plain ACP start records neither.
		if surfaceEver || fullEver || delegationEver {
			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				return err
			}
			meta.MCPToolsEnabled = surfaceEver || fullEver
			if fullEver {
				meta.MCPMode = acpprofile.MCPModeFull
				meta.Config.DisableMemory = fullCfg.disableMemory
				meta.Config.PluginDirs = slices.Clone(fullCfg.pluginDirs)
				meta.Config.SkillsDirs = slices.Clone(fullCfg.skillsDirs)
				meta.Config.MCPConfigFiles = slices.Clone(fullCfg.mcpConfigs)
				meta.Config.MCPInline = slices.Clone(fullCfg.mcpInline)
				meta.Config.SystemPromptFile = fullCfg.systemPromptFile
				meta.Config.SystemPromptAppend = slices.Clone(fullCfg.systemPromptAppend)
				meta.Config.AgentsDocPath = fullCfg.agentsDocPath
				meta.Config.AgentName = fullCfg.agentName
				meta.Config.NonInteractive = fullCfg.nonInteractive
				meta.Config.Manager = fullCfg.manager
				meta.Manager = fullCfg.manager
				meta.Config.ProjectManager = fullCfg.projectManager
				meta.ProjectManager = fullCfg.projectManager
				meta.Config.CommitProvenance = fullCfg.commitProvenance
				meta.Config.WorktreeDir = fullCfg.worktreeDir
				meta.Config.PreloadTools = slices.Clone(fullCfg.preloadTools)
				meta.Config.CodeMode = fullCfg.codeMode
				meta.Config.ToolMode = fullCfg.toolMode
				var normSandbox agent.SessionConfig
				sandboxMode := fullCfg.sandbox
				if strings.TrimSpace(sandboxMode) == "" {
					sandboxMode = "off"
				}
				sandboxNet := fullCfg.sandboxNet
				if strings.TrimSpace(sandboxNet) == "" {
					sandboxNet = "on"
				}
				if err := cmdutil.ConfigureSandbox(&normSandbox, sandboxMode, sandboxNet); err == nil && normSandbox.Sandbox != "" && normSandbox.Sandbox != "off" {
					meta.Config.Sandbox = normSandbox.Sandbox
					if normSandbox.SandboxNet != nil {
						netVal := *normSandbox.SandboxNet
						meta.Config.SandboxNet = &netVal
					}
				}
			}
			if delegationEver {
				meta.MCPChildrenEnabled = admittedChildren
			}
			if (surfaceEver || fullEver) && !fullCfg.disableMemory {
				meta.Config.MemoryProjectID = resolveMemoryProjectID(execenv.NewLocalExecutionEnvironment(cwd), deps.diagnosticOut())
			}
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				return err
			}
		}
	}
	if delegationEver {
		// The controller is bound before the surface commits, beside the store
		// the surface reads: a committed delegation call never finds it nil.
		driver := deps.newDelegateDriver(stateDir, cwd).bindWorker(w)
		driver.diagnosticOut = deps.diagnosticOut()
		driver.fullMode = fullEver
		driver.fullRevoked = fullRevoked
		driver.fullLaunchCfg = fullCfg
		driver.listen = deps.listen
		controller, controllerErr := acpdelegate.New(acpdelegate.Options{
			StateDir:       stateDir,
			OwnerSessionID: id,
			WorkingDir:     cwd,
			Allowlist:      delegateAllowlist,
			Driver:         driver,
			OnTransition:   w.publishDelegateTransition,
			OnError: func(err error) {
				serveLogf(deps.serveDiag, id, "acp delegate: %v", err)
			},
		})
		if controllerErr != nil {
			return controllerErr
		}
		surfaces.bindDelegates(controller)
		w.driver = driver
		w.delegates.Store(controller)
		// A restarted worker re-opens every child this journal holds, so a crash
		// that lost a child's archive or left its run open repairs before the
		// first call reaches it.
		reconcileCtx, reconcileStop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		controller.Reconcile(reconcileCtx)
		reconcileStop()
		defer func() {
			_ = controller.Close()
			driver.closeAll()
		}()
	}
	clock := deps.retirementClock
	if clock == nil {
		clock = agent.RealRetirementClock()
	}
	retirement, err := agent.NewRetirementController(idleTimeout, clock)
	if err != nil {
		return err
	}
	w.retirement.Store(retirement)
	if child != nil && surfaces != nil {
		surfaces.retirement = retirement
		// The binding exists only once the vendor accepted session/new (or its
		// supported resume) and the store the surface reads is bound; until
		// then every tool call is a binding refusal. A history-only resume has
		// no child and never commits.
		surfaces.markCommitted()
	}
	listener, err := listenServe(ctx, deps.listen, addr, runDir)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }() // Serve closes the listener; setup errors must close it too.
	token := resolveServeHubToken(envvars.EVENERHubToken.Getenv())
	listenerLifetime, err := daemonprocess.PrepareListenerLifetime(stateDir, id)
	if err != nil {
		return fmt.Errorf("prepare listener lifetime: %w", err)
	}
	mcpToolsEnabled := surfaceEver
	mcpDelegationEnabled := delegationEver
	mcpFullMode := fullEver
	mcpManager := fullEver && fullCfg.manager
	mcpProjectManager := fullEver && fullCfg.projectManager
	if (!mcpToolsEnabled || !mcpDelegationEnabled || !mcpFullMode || !mcpManager) && resume != "" {
		// A resumed root that opted in keeps its human-verb, task, and activity
		// surfaces even when the harness could not be restored: the persisted
		// opt-in outlives the profile that recorded it, and the verbs below
		// serve the saved state through the headless journal and file-backed
		// stores, not through the harness.
		if meta, err := schema.LoadSessionMeta(stateDir, id); err == nil {
			mcpToolsEnabled = mcpToolsEnabled || meta.MCPToolsEnabled
			mcpDelegationEnabled = mcpDelegationEnabled || len(meta.MCPChildrenEnabled) > 0
			mcpFullMode = mcpFullMode || meta.MCPMode == acpprofile.MCPModeFull
			mcpManager = mcpManager || (mcpFullMode && (meta.Manager || meta.Config.Manager))
			mcpProjectManager = mcpProjectManager || (mcpFullMode && (meta.ProjectManager || meta.Config.ProjectManager))
		}
	}
	srv := server.NewServer(server.ServerConfig{ACPHarness: profileID, MCPToolsEnabled: mcpToolsEnabled, MCPDelegationEnabled: mcpDelegationEnabled, AppReplaySize: replaySize, HubToken: token, AllowedHost: serveAllowedHost(listener), StateDir: stateDir})
	defer srv.Close()
	if mcpToolsEnabled {
		// The worker has no native Session, so the shared-notes and task
		// verbs a native session serves run over the same headless
		// client-mutation journal the input engine owns and the file-backed
		// task store the MCP surface uses.
		loadHeadless := w.headlessStore
		srv.SetNotesHumanSetFunc(func(clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
			store, err := loadHeadless(clientMutationID)
			if err != nil {
				return appwire.NotesHumanSetResponse{}, err
			}
			response, err := store.SetHumanNote(clientMutationID, note)
			if err != nil {
				return response, err
			}
			var agentNote string
			if meta, err := schema.LoadSessionMeta(stateDir, id); err != nil {
				serveLogf(deps.serveDiag, id, "ACP notes/human/set: read saved whiteboard: %v", err)
			} else {
				agentNote = meta.AgentNote
			}
			if fullHost != nil {
				fullHost.session.SyncExternalHumanNote(response.Note)
			}
			w.emit(events.New(events.NotesUpdatedData{HumanNote: response.Note, AgentNote: agentNote}))
			w.kickInput()
			return response, nil
		})
		srv.SetSessionMessageFunc(w.acceptPeerMessage)
		srv.SetUrlsRemoveFunc(func(clientMutationID, urlID string) (bool, error) {
			store, err := loadHeadless(clientMutationID)
			if err != nil {
				return false, err
			}
			remove := func() (bool, error) {
				return store.RemoveSessionURL(clientMutationID, urlID)
			}
			var removed bool
			if fullHost != nil {
				removed, err = fullHost.session.RunExternalURLRemove(urlID, remove)
			} else {
				removed, err = remove()
			}
			if err != nil || !removed {
				return removed, err
			}
			if updated, err := schema.LoadSessionMeta(stateDir, id); err != nil {
				serveLogf(deps.serveDiag, id, "ACP urls/remove: read saved URL list: %v", err)
			} else {
				w.emit(events.New(events.UrlsUpdatedData{URLs: sessionURLEventData(updated.SessionURLs)}))
			}
			return true, nil
		})
		srv.SetTasksFunc(func() ([]appwire.Task, error) {
			if err := tasks.Load(); err != nil {
				return nil, err
			}
			view := tasks.View()
			if view == nil {
				return []appwire.Task{}, nil
			}
			return view, nil
		})
	}
	ref := appwire.Ref{SourceID: "local", ThreadID: id}.String()
	prepared, err := deps.prepareAppIdentity("local", id, ref, w.store.TranscriptPath())
	if err != nil {
		return err
	}
	hooks := srv.TranscriptHistoryHooks(id)
	w.store.SetHistoryHooks(hooks.Recorded, hooks.Published)
	// A delegated child's transcript lives beside the root's, under the same
	// state-dir convention every session/transcript lookup in this codebase
	// uses; the child's history is projected from it from its first record on.
	srv.SetDescendantTranscriptPathFunc(func(threadID string) string {
		return schema.SessionTranscriptPath(stateDir, threadID)
	})
	srv.ReplaceAppIdentity(prepared.WithRecordedLength(w.store.RecordedLength()).WithBootGeneration(w.store.BootGeneration()), nil)
	if resume != "" {
		// ACP has no native session to sample, so seed the envelope from the
		// persisted whiteboard and task list. A resumed root keeps serving its
		// saved state even when the harness could not restore the session;
		// without this seed its thread/read would report none. The task seed
		// also installs the shared store's publication cursor, so later task
		// updates pass the event stream's fence.
		seed := server.AppResumeSeed{TaskStoreOwnerSessionID: id}
		if meta, err := schema.LoadSessionMeta(stateDir, id); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read saved whiteboard: %v", err)
		} else {
			seed.HumanNote = meta.HumanNote
			seed.AgentNote = meta.AgentNote
			for _, entry := range meta.SessionURLs {
				seed.URLs = append(seed.URLs, appwire.SessionURL{ID: entry.ID, URL: entry.URL, Label: entry.Label, AddedBy: entry.AddedBy, AddedAt: entry.AddedAt})
			}
		}
		if canonical, err := acpHumanNote(stateDir, id, seed.HumanNote); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read canonical human note: %v", err)
		} else {
			seed.HumanNote = canonical
		}
		if err := tasks.Load(); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read saved task list: %v", err)
		} else {
			summary := taskpkg.Summarize(tasks.View())
			seed.Tasks = &appwire.TaskAggregate{
				Total:     summary.Total,
				Done:      summary.Done,
				Cancelled: summary.Cancelled,
				Remaining: summary.Remaining,
			}
			if summary.Current != nil {
				seed.Tasks.Current = &appwire.TaskSummary{ID: summary.Current.ID, Description: summary.Current.Description}
			}
			seed.TaskPublicationEpoch, seed.TaskPublicationRevision = tasks.PublicationCursor()
		}
		srv.SeedAppResumeState(seed)
	} else {
		// A fresh ACP root has no session-start event either, so the event
		// fence would drop every task update the surface publishes. Seed the
		// shared store's publication cursor, with the empty list a new thread
		// starts from.
		seed := server.AppResumeSeed{TaskStoreOwnerSessionID: id, Tasks: &appwire.TaskAggregate{}}
		seed.TaskPublicationEpoch, seed.TaskPublicationRevision = tasks.PublicationCursor()
		srv.SeedAppResumeState(seed)
	}
	w.srv.Store(srv)
	w.mu.Lock()
	w.child = child
	w.mu.Unlock()
	w.surfaces = surfaces
	w.fullHost = fullHost
	w.fullRevoked = fullRevoked
	if fullHost != nil {
		fullHost.attachEvents(w.emit)
		fullHost.session.SetBootGeneration(w.store.BootGeneration())
		if resume != "" {
			fullHost.session.RestoreExternalPendingAskFromTranscript(w.store.TranscriptPath())
		}
	}
	// A resumed worker re-admits every child its journal holds; project each
	// one's descendant row now so an idle child stays readable by its own ref
	// and subscribable before a follow-up binds its vendor session.
	if controller := w.delegates.Load(); controller != nil {
		for _, child := range controller.Children() {
			ref, err := appwire.ParseRef(child.ThreadRef)
			if err != nil {
				continue
			}
			w.publishChild(ref.ThreadID, events.New(events.SessionStartData{
				WorkingDir: cwd,
				ACPHarness: child.Harness,
				Restored:   true,
				State:      appwire.ThreadStatusIdle,
			}))
		}
	}
	srv.UpdateSessionInfo(id, "", "")
	srv.SetWorkingDir(cwd)
	srv.SetManager(mcpManager, mcpProjectManager)
	srv.SetState(appwire.ThreadStatusIdle)
	srv.SetShutdownFunc(cancel)
	srv.SetPreShutdownFunc(func() {
		// The fence lands before the reply, so every caller that observes the
		// shutdown answer also observes refused admissions and closed children.
		w.shuttingDown.Store(true)
		w.intentional.Store(true)
		if controller := w.delegates.Load(); controller != nil {
			controller.BeginShutdown()
			w.drainDelegates()
		}
	})
	if mcpDelegationEnabled || mcpFullMode {
		// The root's full-mode jobs/watches and any hosted children's reads
		// are addressed through this root: activity, delegate, job and watch
		// collections all resolve here (including retained reads on history-only
		// resumed full-mode sessions).
		w.installActivityHooks(srv)
		srv.SetJobOutputFunc(w.jobOutputPage)
		srv.SetJobGetFunc(w.jobGet)
	}
	if w.delegates.Load() != nil || fullHost != nil {
		w.installPermanentDelegateStop(srv)
	}
	if mcpDelegationEnabled && w.delegates.Load() != nil && harnessBound {
		w.installDelegateStops(srv)
	}
	srv.SetClientMutationStatusFunc(w.clientMutationStatus)
	srv.SetClientMutationProjectionFunc(w.queueProjection)
	srv.SetClientConversationProvenanceFunc(w.conversationProvenance)
	if fullHost != nil {
		srv.SetPendingAskSnapshotFunc(fullHost.session.PendingAskSnapshot)
		srv.SetSessionTools(func() *agent.Session { return fullHost.session })
	}
	srv.RefreshThreadEnvelope()
	srv.SetRetrySafeTurnFunctions(server.RetrySafeTurnFunctions{
		Start:     w.start,
		StartAs:   w.startAs,
		Steer:     w.steer,
		SteerAs:   w.steerAs,
		Queue:     w.queue,
		QueueAs:   w.queueAs,
		Drain:     w.drain,
		DrainAs:   w.drainAs,
		Promote:   w.promote,
		PromoteAs: w.promoteAs,
		Cancel:    w.cancelQueued,
		Interrupt: w.interrupt,
	})
	srv.SetACPPermissionResolver(w.resolvePermission)
	if fullHost != nil {
		srv.SetSandboxEscalationResolveFunc(fullHost.session.ResolveSandboxEscalation)
	}
	if resume != "" && !resumeFailed {
		// A restored session supersedes the failure an earlier binding left,
		// and a failed resume that built no diagnostic must not leave that
		// failure beside its own. The clear precedes every failure the worker
		// publishes: a restored session shows no failure, and a failed resume
		// shows its own title with only the diagnostic it built, if any.
		if err := acpbridge.ClearHarnessFailure(stateDir, id); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: could not clear the thread's harness failure: %v", err)
		}
	}
	if !harnessBound {
		if resumeFailed {
			// The diagnostic is in place before the failure status announces
			// the thread read-only, so a client that re-reads finds both.
			w.keepHarnessFailure(resumeFailure, "ACP resume")
		}
		srv.SetACPHarnessFailure("Saved conversation. This harness could not restore its session. Start a new thread to continue.")
		serveLogf(deps.serveDiag, id, "ACP history only: %v", openErr)
	}
	entry := serveOwnerEntry(listener, id, ref, cwd, stateDir, token)
	entry.Agent = profileID
	registration := &rvreg.Registration{}
	runRetirement, err := w.installRetirement(srv, registration, cancel, deps.confirmArchive)
	if err != nil {
		return err
	}
	if err = deps.register(registration, runDir, entry); err != nil {
		return fmt.Errorf("register ACP owner: %w", err)
	}
	removeOwnerEntry = func() {
		removeRendezvousAtShutdown(registration.Remove, deps.rendezvousRetryPause, func(err error) { serveLogf(deps.serveDiag, id, "remove ACP rendezvous: %v", err) })
	}
	if child != nil {
		w.launch = acplaunch.Input{
			Root: launch.root, ID: profileID, Profile: launch.profile, Resolved: true,
			Env: launch.env, Launcher: acpdiag.LauncherSession, WorkingDir: cwd,
		}
		if resume != "" {
			w.launch.Launcher = acpdiag.LauncherResume
		}
		w.observeExit(child)
	}
	if child != nil && fullHost != nil && !fullRevoked && resume != "" && w.input != nil {
		queue, pending := w.input.QueueProjection()
		if queue.Depth > 0 || len(pending) > 0 {
			fullHost.session.PrepareExternalSessionStart(ctx)
		}
	}
	w.mu.Lock()
	w.startNextLocked()
	w.publishQueueLocked()
	w.mu.Unlock()
	// Start background job/watch/steering notification draining only after
	// w.child, srv, permission/escalation resolvers, rendezvous registration,
	// and exit observation are all installed.
	if child != nil && fullHost != nil && !fullRevoked {
		fullHost.startNotifications(w.daemonSteer, deps.diagnosticOut(), id)
	}
	w.wg.Go(runRetirement)
	return serveOwnerHTTP(ctx, cancel, deps, srv, listener, listenerLifetime, w.closeAndReleaseStore)
}

// validateLaunchConfigRoot refuses a relative EVENER_LAUNCH_CONFIG_ROOT before
// the harness process starts. Unset means the default user config root and an
// explicitly empty value means no user layer; a relative root would resolve
// against this worker's working directory, letting a checkout choose the user
// launch configuration.
func validateLaunchConfigRoot() error {
	root, ok := envvars.EVENERLaunchConfigRoot.LookupEnv()
	if !ok || root == "" {
		return nil
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("EVENER_LAUNCH_CONFIG_ROOT must be an absolute path, got %q", root)
	}
	return nil
}

// sessionURLEventData converts a persisted URL list into the event payload's
// entries, shared by the resume seed and the human remove verb.
func sessionURLEventData(urls []schema.SessionURL) []events.SessionURLData {
	entries := make([]events.SessionURLData, 0, len(urls))
	for _, entry := range urls {
		entries = append(entries, events.SessionURLData{
			ID:      entry.ID,
			URL:     entry.URL,
			Label:   entry.Label,
			AddedBy: entry.AddedBy,
			AddedAt: entry.AddedAt,
		})
	}
	return entries
}

// acpMCPChildrenIntersection returns the ids both allowlists name, preserving
// the first list's order. It is the effective delegation allowlist.
func acpMCPChildrenIntersection(a, b []string) []string {
	out := []string{}
	for _, id := range a {
		if slices.Contains(b, id) {
			out = append(out, id)
		}
	}
	return out
}

// acpLaunchProgress is what the diagnostic of a failed open needs to know: how
// far the open got before it failed.
type acpLaunchProgress struct {
	root     string
	profile  acpprofile.Profile
	resolved bool
	env      []string
	// opened is set once acpclient.Open is about to run: a failure before
	// that point ran no harness process.
	opened bool
}

// reportOutcome clears the profile's recorded failure after a successful open
// and otherwise saves the failure's diagnostic. Nothing is saved when the open
// failed before the state root was known. ok is true only for a failed resume
// whose diagnostic was built: the thread keeps that diagnostic.
func (l acpLaunchProgress) reportOutcome(ctx context.Context, out io.Writer, profileID, resume, cwd, diagnosticFile string, openErr error) (acpdiag.Diagnostic, bool) {
	if l.root == "" {
		return acpdiag.Diagnostic{}, false
	}
	if openErr == nil {
		reportDiagnosticFailure(out, profileID, acpdiag.Clear(l.root, profileID))
		return acpdiag.Diagnostic{}, false
	}
	launcher := acpdiag.LauncherSession
	if resume != "" {
		launcher = acpdiag.LauncherResume
	}
	env := l.env
	if env == nil {
		env = l.profile.Environment(os.Environ())
	}
	in := acplaunch.Input{
		Root: l.root, ID: profileID, Profile: l.profile, Resolved: l.resolved,
		Env: env, Launcher: launcher, WorkingDir: cwd, Err: openErr,
	}
	// The hub that spawned a fresh start takes the diagnostic from the file it
	// named; every other failure goes to the history. The hub also stops a
	// worker that outlasts its startup deadline, so a cancelled start still
	// leaves its diagnostic for the hub to classify.
	if resume != "" {
		return recordLaunchDiagnostic(ctx, out, in)
	}
	if diagnosticFile == "" {
		recordLaunchDiagnostic(ctx, out, in)
		return acpdiag.Diagnostic{}, false
	}
	in.Now = time.Now()
	in.KeepCancelled = true
	if d, ok := acplaunch.Diagnose(ctx, in); ok {
		reportDiagnosticFailure(out, profileID, acpdiag.WriteLaunchFile(diagnosticFile, d))
	}
	return acpdiag.Diagnostic{}, false
}

// recordLaunchDiagnostic files why a harness failed to launch in its profile's
// history. A failure to file it never changes the launch's outcome.
func recordLaunchDiagnostic(ctx context.Context, out io.Writer, in acplaunch.Input) (acpdiag.Diagnostic, bool) {
	in.Now = time.Now()
	d, ok := acplaunch.Diagnose(ctx, in)
	if ok {
		reportDiagnosticFailure(out, in.ID, acpdiag.Record(in.Root, d))
	}
	return d, ok
}

// reportDiagnosticFailure notes that a launch diagnostic could not be saved.
// Saving never changes a launch's outcome, and the line names no harness text.
func reportDiagnosticFailure(out io.Writer, profileID string, err error) {
	if err != nil {
		_, _ = fmt.Fprintf(out, "evener serve: could not save the launch diagnostic for ACP profile %q: %v\n", profileID, err)
	}
}
