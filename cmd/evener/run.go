package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/syncio"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
)

type runConfig struct {
	prompt                    string
	model                     string
	fastCheapModel            string // --fast-cheap-model override for auxiliary side calls
	visionModel               string // --vision-model override for the image-description side-channel
	workDir                   string
	reclaimScratch            func()   // production entry point's crashed-scratch sweep; nil in tests
	stateDir                  string   // --state-dir override
	disableMemory             bool     // sticky session-wide native memory opt-out
	systemPrompt              string   // --system-prompt file path
	systemPromptAppend        []string // --system-prompt-append file paths
	maxRounds                 int      // --max-rounds (-1=default, 0=unlimited, >0=limit)
	maxSubagentDepth          int      // --max-subagent-depth (-1=default, 0=disabled)
	maxConcurrentDelegates    int      // --max-concurrent-delegates (-1=default)
	maxRetainedTerminal       int      // --max-retained-terminal (-1=default)
	shareTaskStore            bool     // --share-task-store
	resultToolName            string   // --result-tool-name override
	reasoningEffort           string   // --reasoning-effort override (or EVENER_REASONING_EFFORT)
	contextStrategy           string   // --context-strategy
	compactAtPercent          int      // --compact-at-percent (0=default)
	exportATIF                string   // --export-atif path
	exportATIFProviderHandles string   // --export-atif-provider-handles
	outputSchema              string   // --output-schema: raw JSON schema applied to communicate.output
	verbose                   bool
	agentName                 string // --agent persona name (default: default)
	stdout                    io.Writer
	stderr                    io.Writer

	skillsDirs                  []string  // extra skill directories
	mcpServers                  []string  // --mcp inline specs
	mcpConfigs                  []string  // --mcp-config file paths
	trustProjectMCP             bool      // --trust-project-mcp
	pluginDirs                  []string  // --plugin-dir directories
	enabledPlugins              *[]string // --enabled-plugins selection; nil means omitted
	noDefaultMarketplaces       bool      // --no-default-marketplaces
	systemPromptAsUser          bool      // --system-prompt-as-user
	providerIdleTimeout         string
	openAIResponsesContinuation string        // --openai-responses-continuation
	runTimeout                  time.Duration // --timeout; zero disables
	sandboxMode                 string        // --sandbox mode name (default "off")
	sandboxNet                  string        // --sandbox-net on|off
	worktreeDir                 string        // --worktree-dir (empty keeps the default or a resumed value)
	commitProvenance            string        // --commit-provenance coauthor|off (empty keeps the default or a resumed value)
	apiLog                      string        // --api-log on|off (default off)
	preloadTools                []string      // --preload-tool tool names preloaded in full at session start
	askResponder                string        // --ask-responder command; non-empty makes the session interactive
	codeMode                    bool          // --code-mode
	codeModeExplicit            *bool         // non-nil when --code-mode was explicitly passed on CLI
	toolMode                    string        // --tool-mode hybrid|code_mode_only|direct
	codeLLMModel                string        // --code-llm-model

	// Resume options.
	resume       string // session ID to resume
	resumeWith   string // session ID whose context to reuse with a new prompt
	resumeLast   bool   // resume the most recent session
	listSessions bool   // print saved sessions and exit
}

// runLoadClient is the injectable hook for tests. Production code calls
// cmdutil.LoadClient; tests may replace this to drive run() with a scripted
// provider while exercising the real CLI/session/tool plumbing.
var runLoadClient = cmdutil.LoadClient

var (
	runGetwd                = os.Getwd
	runEnsureUserConfigDirs = cmdutil.EnsureUserConfigDirs
	runSeedMarketplaces     = func(ctx context.Context) error {
		_, err := plugins.NewManager("").SeedDefaultMarketplaces(ctx)
		return err
	}
	runAttachAPILogger  = cmdutil.AttachSessionAPILogger
	runNewSession       = agent.NewSession
	runRestoreSession   = agent.RestoreSessionFromMetaWithConfig
	runProvisionSandbox = provisionSandbox
	runSandboxLine      = sandboxEnforcementLine
	runProcessInput     = func(sess *agent.Session, ctx context.Context, prompt string) (string, error) {
		return sess.ProcessInput(ctx, prompt, nil)
	}
	runDrainJobTree = func(sess *agent.Session, ctx context.Context) (string, error) {
		return sess.DrainJobTree(ctx)
	}
	runResolvePlugins = func(ctx context.Context, explicit []string, enabled *[]string) (plugins.LaunchPluginResolution, error) {
		return plugins.NewManager("").ResolveForLaunch(ctx, explicit, enabled)
	}
)

// Memory resolution is independent of history storage and never guesses an ID
// after failure. Personal memory and ordinary work remain available.
func resolveMemoryProjectID(env execenv.ExecutionEnvironment, warnings io.Writer) string {
	project, err := identifier.ResolveProjectWith(env.WorkingDirectory(), execenv.NewProjectResolver(env))
	if err != nil {
		fmt.Fprintf(warnings, "warning: project memory unavailable: %v\n", err) //nolint:errcheck
		return ""
	}
	return project.ID
}

// memoryStateRootForLaunch is the host state root native memory lives under.
// With no state home the session runs without memory (an empty root means
// unavailable) and the reason goes to warnings, unless the user opted out of
// memory anyway.
func memoryStateRootForLaunch(disabled bool, warnings io.Writer) string {
	root, err := userdirs.DefaultStateRoot()
	if err != nil && !disabled {
		fmt.Fprintf(warnings, "warning: memory unavailable: %v\n", err) //nolint:errcheck
	}
	return root
}

func run(ctx context.Context, cfg runConfig) error {
	if err := rejectPluginSelectionWithResume(cfg.enabledPlugins, cfg.resume, cfg.resumeLast); err != nil {
		return err
	}
	if err := rejectAskResponderWithResume(cfg.askResponder, cfg.resume, cfg.resumeWith, cfg.resumeLast); err != nil {
		return err
	}
	if cfg.runTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.runTimeout)
		defer cancel()
	}
	ctx = llm.WithRunBudget(ctx)
	if cfg.stdout == nil {
		cfg.stdout = os.Stdout
	}
	if cfg.stderr == nil {
		cfg.stderr = os.Stderr
	}
	// Wrapped once here, before anything can write to it: the event-drain
	// goroutine (drainEventsHuman/drainEventsVerbose, started below) and the
	// --ask-responder loop's own stderr logging (runAskResponderLoop) both
	// write to cfg.stderr from different goroutines. Every read of
	// cfg.stderr after this point — including the closures captured
	// below — sees the synchronized writer.
	cfg.stderr = syncio.NewWriter(cfg.stderr)
	explicitWorkDir := cfg.workDir
	if cfg.workDir == "" {
		wd, err := runGetwd()
		if err != nil {
			return fmt.Errorf("cannot determine working directory: %w", err)
		}
		cfg.workDir = wd
	} else if !filepath.IsAbs(cfg.workDir) {
		// The environment's directory is snapshotted as the session's home, so a
		// relative --dir would be saved verbatim and no later resume could adopt
		// it. Anchor it to the directory the command was launched from.
		launchDir, err := runGetwd()
		if err != nil {
			return fmt.Errorf("cannot determine working directory: %w", err)
		}
		cfg.workDir = filepath.Join(launchDir, cfg.workDir)
	}
	// Before anything that can create the user config root: the legacy-data
	// guard inside EnsureUserConfigDirs reads an existing root as already
	// migrated, and resolving a requested bundled plugin materializes it under
	// exactly that root. Running the guard second would strand a user's legacy
	// configuration and credentials silently.
	if err := runEnsureUserConfigDirs(); err != nil {
		return err
	}
	resolvedPlugins, err := runResolvePlugins(ctx, cfg.pluginDirs, cfg.enabledPlugins)
	if fatal := fatalLaunchPluginError(err, cfg.enabledPlugins); fatal != nil {
		return fatal
	}
	if err != nil {
		fmt.Fprintf(cfg.stderr, "warning: listing installed plugins: %v\n", err) //nolint:errcheck
	}
	renderLaunchPluginDiagnostics(cfg.stderr, resolvedPlugins.Diagnostics)
	if err := resolvedPlugins.ValidateSelection(); err != nil {
		return err
	}
	// --no-default-marketplaces opts out of seeding on this bare-evener path only;
	// serve and plugin subcommands always seed (best-effort, first-run-only).
	if !cfg.noDefaultMarketplaces {
		if err := runSeedMarketplaces(ctx); err != nil {
			fmt.Fprintf(cfg.stderr, "warning: seeding default marketplaces: %v\n", err) //nolint:errcheck
		}
	}
	// Seeding waits on the plugin store lock, and reports what it could not do
	// as a warning — right for a marketplace it failed to fetch, wrong for a
	// caller that has left. Everything after this builds a client and a
	// session, so the interrupt is read here rather than carried into them.
	if err := startupInterrupted(ctx, stepSeedingMarketplaces); err != nil {
		return err
	}
	settings, err := resolveLaunchSettings(cfg.providerIdleTimeout, cfg.apiLog, cfg.openAIResponsesContinuation, cfg.compactAtPercent)
	if err != nil {
		return err
	}

	// Compute runtime state directory.
	// Priority: --state-dir flag > EVENER_STATE_DIR env > XDG-computed default.
	var project identifier.Project
	stateDirOverride := cfg.stateDir != ""
	stateDir := cfg.stateDir
	if stateDir == "" {
		stateDir = envvars.EVENERStateDir.Getenv()
	}
	stateDirExplicit := stateDir != ""
	if stateDir == "" {
		var err error
		project, stateDir, err = cmdutil.DefaultProjectStateDir(cfg.workDir)
		if err != nil {
			return fmt.Errorf("resolve project state: %w", err)
		}
	}
	if cfg.reclaimScratch != nil {
		cfg.reclaimScratch()
	}
	// --list-sessions: print and exit.
	if cfg.listSessions {
		return listSessions(cfg, stateDir)
	}

	// Resolve resume target.
	var meta *schema.SessionMeta
	if cfg.resume != "" || cfg.resumeWith != "" || cfg.resumeLast {
		// --resume-with forks a new aside session in the caller's bucket, so it
		// never expands to a sibling project bucket.
		if cfg.resumeWith != "" {
			// Resolve symlink/.. before any path join so parent lookup,
			// ownership and aside publication all use the same store.
			stateDir = schema.CanonicalStateDir(stateDir)
			m, err := resolveSessionMeta(cfg, stateDir)
			if err != nil {
				return err
			}
			meta = &m
		} else {
			resolution, err := resolveResumeBucketAndMeta(cmdutil.ResolveSessionMeta, stateDir, cfg.resume, cfg.resumeLast,
				cfg.resume != "" && !cfg.resumeLast && !stateDirExplicit)
			if err != nil {
				return err
			}
			meta = &resolution.meta
			stateDir = resolution.stateDir
			cfg.workDir, project, err = adoptResumedWorkingDir(resolution, explicitWorkDir, cfg.workDir, project)
			if err != nil {
				return err
			}
		}
	}
	mcpOAuthStoreRoot, storeRootErr := resolveSessionMCPOAuthStoreRoot(stateDir, stateDirOverride)
	if storeRootErr != nil {
		return fmt.Errorf("resolve MCP OAuth store root: %w", storeRootErr)
	}
	// An implicit --resume-last that lands on a record this process cannot
	// own — a delegate, or a foreign harness's thread — resolves to the newest
	// root a native resume can own, so a recently-touched delegate or ACP
	// thread does not make it useless; an explicit id is still refused below.
	if meta != nil && cfg.resume == "" && cfg.resumeWith == "" && cfg.resumeLast {
		if root, ok := latestNativeResumableRootMeta(stateDir); ok {
			meta = &root
		}
	}
	// Refuse a bare delegate resume before anything is loaded or reserved
	// (#4442); refuseBareDelegateResume carries the rationale. --resume-with
	// forks the source into a new session, so its meta is not the resumed
	// delegate and is not refused.
	if meta != nil && cfg.resumeWith == "" {
		if err := refuseBareDelegateResume(*meta, stateDir); err != nil {
			return err
		}
	}
	if meta != nil {
		profile, err := acpbridge.ProfileForSession(stateDir, *meta)
		if err != nil {
			return fmt.Errorf("check owner of session %s: %w", meta.ID, err)
		}
		if profile != "" {
			return fmt.Errorf("session %s belongs to ACP harness %q; use Resume harness in the hub to continue it", meta.ID, profile)
		}
	}

	// Determine prompt.
	prompt := strings.TrimSpace(cfg.prompt)
	if meta != nil && cfg.resumeWith == "" && prompt == "" {
		// --resume without a prompt: continue with a generic prompt.
		prompt = "Continue where you left off."
	}
	if prompt == "" && meta == nil {
		return errors.New("no prompt provided")
	}

	effort, err := cmdutil.ResolveReasoningEffort(cfg.reasoningEffort, envvars.EVENERReasoningEffort.Getenv())
	if err != nil {
		return err
	}

	resumeProvider := ""
	resumeModel := ""
	if meta != nil {
		resumeProvider = meta.ProfileID
		resumeModel = meta.Model
	}
	var modelRef cmdutil.ModelRef
	if meta != nil {
		modelRef, err = cmdutil.ResolveResumeModelRef(cfg.model, envvars.EVENERModel.Getenv(), resumeProvider, resumeModel)
	} else {
		modelRef, err = cmdutil.ResolveModelRef(cfg.model, envvars.EVENERModel.Getenv(), "", "")
	}
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	client, err := runLoadClient(stateDir)
	if err != nil {
		return fmt.Errorf("LLM client setup: %w", err)
	}
	printRegistryNotices(cfg.stderr, client.Registry())
	if err := ctx.Err(); err != nil {
		return err
	}

	reserveSession, closeAPILog, err := runAttachAPILogger(ctx, client, stateDir, cfg.stderr, settings.apiLogEnabled)
	if err != nil {
		return err
	}
	defer closeAPILog() //nolint:errcheck
	var resumeWithChildID string
	resumeWithCommitted := false
	if meta != nil && cfg.resumeWith != "" {
		childConfig := meta.Config.Clone()
		childConfig.PluginDirs = append([]string(nil), resolvedPlugins.SelectedDirs...)
		childID, err := identifier.NewSessionID()
		if err != nil {
			return fmt.Errorf("create resume-with session: %w", err)
		}
		if err := requireFreshResumeWithChildID(stateDir, childID, false); err != nil {
			return fmt.Errorf("create resume-with session: %w", err)
		}
		if err := reserveSession(childID); err != nil {
			return err
		}
		if err := requireFreshResumeWithChildID(stateDir, childID, true); err != nil {
			return fmt.Errorf("create resume-with session: %w", err)
		}
		rollback, err := agent.PrepareAsideLaunch(stateDir, meta.ID, childID, childConfig)
		if err != nil {
			if removeErr := removeUnusedResumeWithReservation(stateDir, childID); removeErr != nil && !os.IsNotExist(removeErr) {
				fmt.Fprintf(cfg.stderr, "warning: could not clean up resume-with reservation %s: %v\n", childID, removeErr) //nolint:errcheck
			}
			return fmt.Errorf("create resume-with session: %w", err)
		}
		resumeWithChildID = childID
		defer func() {
			if resumeWithCommitted {
				return
			}
			if err := rollback(); err != nil {
				fmt.Fprintf(cfg.stderr, "warning: could not roll back resume-with session %s: %v\n", resumeWithChildID, err) //nolint:errcheck
			}
		}()
		childMeta, err := schema.LoadSessionMeta(stateDir, childID)
		if err != nil {
			return fmt.Errorf("load resume-with session: %w", err)
		}
		meta = &childMeta
	}
	if meta != nil && resumeWithChildID == "" {
		if err := reserveSession(meta.ID); err != nil {
			return err
		}
	}

	profileCtx := ctx
	if meta != nil {
		profileCtx = llm.WithAPILogContext(ctx, meta.ID)
	}
	profile, startupListing, err := buildInitialProfile(profileCtx, client, modelRef, cfg.outputSchema, profileLaunch{
		resuming:        meta != nil,
		selectedModel:   strings.TrimSpace(cfg.model) != "",
		resumeProvider:  resumeProvider,
		resumeModel:     resumeModel,
		reasoningEffort: effort.Value,
	})
	if err != nil {
		return err
	}
	// The model's ladder is known only once its profile exists; an effort it
	// does not offer is refused here, before anything is built for the session.
	if err := llm.ValidateReasoningEffortForLadder(effort.Value, profile.ReasoningEffortLevels()); err != nil {
		return err
	}
	profile, err = cmdutil.ApplyFastCheapModel(profile, cfg.fastCheapModel, client)
	if err != nil {
		return err
	}
	visionModel, err := applyVisionModel(profile, cfg.visionModel, client)
	if err != nil {
		return err
	}
	env := execenv.NewLocalExecutionEnvironment(cfg.workDir)
	// A daemon/session launched outside the developer's shell rc chain (macOS
	// launchd, a GUI app, systemd) inherits a PATH lacking tool directories like
	// /opt/homebrew/bin; the login shell's own PATH wins for spawned commands
	// (kata 31gh). The probe has a short timeout and never blocks launch; a
	// probe failure is reported as the inherited-PATH fallback rather than
	// cached, so the next launch retries it (#4495).
	env.LoginPATH, env.LoginPATHProbeError = execenv.LoginShellPATHProbe()
	if err := startupInterrupted(ctx, stepProbingLoginShellPath); err != nil {
		return err
	}
	memoryProjectID := ""
	if meta == nil {
		memoryProjectID = resolveMemoryProjectID(env, cfg.stderr)
	}

	memoryStateRoot := memoryStateRootForLaunch(cfg.disableMemory || (meta != nil && meta.Config.DisableMemory), cfg.stderr)
	commitProvenance, err := commitprovenance.Normalize(cfg.commitProvenance)
	if err != nil {
		return err
	}
	var sess *agent.Session
	baseSessionCfg := agent.SessionConfig{
		MemoryStateRoot:             memoryStateRoot,
		MemoryProjectID:             memoryProjectID,
		DisableMemory:               cfg.disableMemory,
		LifetimeContext:             ctx,
		MaxToolRoundsPerInput:       cmdutil.MaxRoundsToConfig(cfg.maxRounds),
		ShareTasksWithChildren:      cfg.shareTaskStore,
		ResultToolName:              cfg.resultToolName,
		StateDir:                    stateDir,
		MCPOAuthStoreRoot:           mcpOAuthStoreRoot,
		AcquireSessionOwnership:     reserveSession,
		Project:                     project,
		SystemPromptFile:            cfg.systemPrompt,
		SystemPromptAppend:          cfg.systemPromptAppend,
		AgentName:                   cfg.agentName,
		SkillsDirs:                  cfg.skillsDirs,
		MCPConfigFiles:              cfg.mcpConfigs,
		MCPInline:                   cfg.mcpServers,
		ApproveProjectMCP:           projectMCPApproval(cfg.trustProjectMCP),
		PluginDirs:                  resolvedPlugins.SelectedDirs,
		ContextStrategy:             cfg.contextStrategy,
		CompactAtPercent:            cfg.compactAtPercent,
		ExportATIFPath:              cfg.exportATIF,
		ExportATIFProviderHandles:   cfg.exportATIFProviderHandles,
		VisionModel:                 visionModel,
		PreloadTools:                cfg.preloadTools,
		NonInteractive:              true,
		TurnEndsProcess:             true,
		SystemPromptAsUser:          cfg.systemPromptAsUser,
		OpenAIResponsesContinuation: settings.openAIResponsesContinuation,
		ProviderIdleTimeout:         cfg.providerIdleTimeout,
		CommitProvenance:            commitProvenance,
		WorktreeDir:                 cfg.worktreeDir,
		ResolveProfile:              cmdutil.BuildResolveProfile(client),
		StartupModelListing:         startupListing,
	}
	// --ask-responder attaches a responder for this process only: ask_user is
	// offered, while the session stays NonInteractive in everything it saves
	// and in what it does without asking (default tasks, no sandbox
	// escalation). With no responder there is nobody to answer, so ask_user
	// stays unregistered.
	if cfg.askResponder != "" {
		baseSessionCfg.AskResponderAttached = true
	}
	applyMaxSubagentDepth(&baseSessionCfg, cfg.maxSubagentDepth)
	if cfg.maxConcurrentDelegates >= 0 {
		baseSessionCfg.MaxConcurrentDelegateTurns = cfg.maxConcurrentDelegates
	}
	if cfg.maxRetainedTerminal >= 0 {
		baseSessionCfg.MaxRetainedTerminal = cfg.maxRetainedTerminal
	}
	if err := applyCodeModeLaunchFlags(&baseSessionCfg, cfg.codeMode, cfg.toolMode, cfg.codeLLMModel); err != nil {
		return err
	}
	if effort.Set {
		baseSessionCfg.ReasoningEffort = effort.Value
	}
	if err := cmdutil.ConfigureSandbox(&baseSessionCfg, cfg.sandboxMode, cfg.sandboxNet); err != nil {
		return err
	}
	// Engage enforcement for a FRESH session from the flag-set mode. A resume
	// re-provisions the env from the PERSISTED mode inside
	// RestoreSessionFromMetaWithConfig (the immutable-across-restart guarantee), so
	// the flag governs only new sessions here.
	if meta == nil {
		if err := runProvisionSandbox(env, &baseSessionCfg, env.WorkingDirectory()); err != nil {
			return err
		}
		// Provisioning allocates the session scratch and the lease under it,
		// which nothing releases until a session owns this environment.
		if err := startupInterrupted(ctx, stepProvisioningSandbox); err != nil {
			_ = env.DisposeSessionScratch()
			return err
		}
	}
	if meta != nil {
		var projectMCPFiles []string
		if launchRoot := delegateLaunchConfigRoot(); launchRoot != "" && filepath.IsAbs(launchRoot) {
			if resolved, resolveErr := launchconfig.ResolveForMCPListing(launchRoot, env.WorkingDirectory()); resolveErr == nil {
				projectMCPFiles = slices.Concat(resolved.ProjectMCPConfigs, resolved.RefusedRepoMCPConfigs)
			}
		}
		sess, err = runRestoreSession(client, profile, env, *meta, agent.RestoreSessionConfig{
			MemoryStateRoot:             baseSessionCfg.MemoryStateRoot,
			DisableMemory:               cfg.disableMemory,
			LifetimeContext:             ctx,
			StateDir:                    stateDir,
			MCPOAuthStoreRoot:           mcpOAuthStoreRoot,
			ApproveProjectMCP:           baseSessionCfg.ApproveProjectMCP,
			UserMCPConfigFiles:          baseSessionCfg.MCPConfigFiles,
			ProjectMCPConfigFiles:       projectMCPFiles,
			Project:                     project,
			ResolveProfile:              baseSessionCfg.ResolveProfile,
			StartupModelListing:         startupListing,
			AcquireSessionOwnership:     reserveSession,
			OwnershipAlreadyAcquired:    true,
			SelectedModel:               strings.TrimSpace(cfg.model) != "",
			OpenAIResponsesContinuation: settings.openAIResponsesContinuation,
			ProviderIdleTimeout:         cfg.providerIdleTimeout,
			CompactAtPercent:            cfg.compactAtPercent,
			CommitProvenance:            cfg.commitProvenance,
			WorktreeDir:                 cfg.worktreeDir,
			PreloadTools:                baseSessionCfg.PreloadTools,
			CodeMode:                    cfg.codeModeExplicit,
			ToolMode:                    baseSessionCfg.ToolMode,
			CodeLLMModel:                baseSessionCfg.CodeLLMModel,
			CodeWorkerCommand:           defaultCodeWorkerCommand(),
			TurnEndsProcess:             baseSessionCfg.TurnEndsProcess,
			// See RestoreSessionConfig.ExportATIFPath: the flag is json:"-" on
			// SessionConfig, so restore cannot recover it from the saved meta.
			ExportATIFPath:            baseSessionCfg.ExportATIFPath,
			ExportATIFProviderHandles: baseSessionCfg.ExportATIFProviderHandles,
		})
		if err != nil {
			// The restore reopens the session's kept scratch and can fail
			// after that with no session built to own it. The scratch still
			// belongs to the session, so only its lease is released.
			_ = env.EndSessionScratch()
			return withSavedModelHint(client, fmt.Errorf("restore session: %w", err),
				strings.TrimSpace(cfg.model) != "",
				cmdutil.ModelRef{Provider: resumeProvider, Model: resumeModel})
		}
		if resumeWithChildID != "" {
			resumeWithCommitted = true
		}
		if effort.Set {
			if err := sess.SetReasoningEffort(effort.Value); err != nil {
				sess.Close()
				return fmt.Errorf("set reasoning effort: %w", err)
			}
		}
		if strings.TrimSpace(cfg.model) != "" {
			fmt.Fprintf(cfg.stderr, "[resumed] session %s with model override %s (was %s/%s)\n", meta.ID, modelRef.Qualified(), resumeProvider, resumeModel) //nolint:errcheck
		} else {
			fmt.Fprintf(cfg.stderr, "[resumed] session %s (%d turns)\n", meta.ID, meta.TurnCount) //nolint:errcheck
		}
	} else {
		sess, err = runNewSession(client, profile, env, baseSessionCfg)
		if err != nil {
			// The session that would have owned whatever this environment
			// provisioned was never built, so its scratch goes here.
			_ = env.DisposeSessionScratch()
			return fmt.Errorf("session creation: %w", err)
		}
	}
	defer sess.Close()
	// The session is live, and everything past here is the turn itself. An
	// interrupt that arrived while it was being built ends the run instead,
	// and the deferred Close takes the session down on the way out.
	if err := startupInterrupted(ctx, stepCreatingSession); err != nil {
		return err
	}
	bootGeneration, err := schema.NextBootGeneration(stateDir, sess.ID(), 0)
	if err != nil {
		return fmt.Errorf("boot generation: %w", err)
	}
	sess.SetBootGeneration(appwire.BootGeneration(bootGeneration))

	// One startup line, loudly, states exactly what this host enforces (read from
	// the env's resolved policy so it never overstates). Empty for an unsandboxed
	// session — nothing to announce.
	if line := runSandboxLine(env); line != "" {
		fmt.Fprintln(cfg.stderr, line) //nolint:errcheck
	}
	if base := env.TransientScratchBase(); base != "" {
		message := fmt.Sprintf("this session's scratch is in %s, which belongs to the session that started it and is deleted when that session ends", base)
		if cfg.verbose {
			sess.EmitWarning(events.WarningData{Message: message})
		} else {
			fmt.Fprintf(cfg.stderr, "warning: %s\n", message) //nolint:errcheck
		}
	}

	var done <-chan struct{}
	if cfg.verbose {
		done = drainEventsVerbose(sess.Events(), cfg.stderr)
	} else {
		done = drainEventsHuman(sess.Events(), cfg.stderr)
	}

	// ProcessInput returns the accepted reply, including tool-free root prose.
	// Do not print streamed assistant drafts to stdout.
	result, err := runProcessInput(sess, ctx, prompt)
	if err == nil && cfg.askResponder != "" {
		result, err = runAskResponderLoop(ctx, sess, cfg, result)
	}
	if err == nil {
		// Drain every session-owned managed job before Close() SIGKILLs it: keep
		// re-driving the coordinator on job completions until the job tree is
		// terminal. The coordinator's real final answer is produced on the
		// post-completion notification turn, so prefer it over the "waiting on
		// delegate" turn that ended ProcessInput (PRI-2441).
		if drained, derr := runDrainJobTree(sess, ctx); derr != nil {
			err = derr
		} else if drained != "" {
			result = drained
		}
	}
	sess.Close()
	<-done

	if err != nil {
		return err
	}

	fmt.Fprintln(cfg.stdout, result) //nolint:errcheck
	return nil
}

func removeUnusedResumeWithReservation(stateDir, childID string) error {
	// Preparation can fail after publishing the child. Unlinking its locked
	// API log would let another opener lock a different inode for the same ID.
	occupied, err := resumeWithChildOccupied(stateDir, childID, true)
	if err != nil || occupied {
		return err
	}
	return os.Remove(schema.SessionAPILogPath(stateDir, childID))
}

func requireFreshResumeWithChildID(stateDir, childID string, reservedAPILog bool) error {
	occupied, err := resumeWithChildOccupied(stateDir, childID, reservedAPILog)
	if occupied {
		return fmt.Errorf("resume-with child session %s is already occupied", childID)
	}
	return err
}

// reservedAPILog excludes this launch's own reservation.
func resumeWithChildOccupied(stateDir, childID string, reservedAPILog bool) (bool, error) {
	sessionsDir := schema.SessionsDir(stateDir)
	for _, suffix := range schema.SessionArtifactSuffixes {
		if reservedAPILog && suffix == schema.SessionAPILogSuffix {
			continue
		}
		if _, err := os.Lstat(filepath.Join(sessionsDir, childID+suffix)); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("inspect resume-with child artifact %s%s: %w", childID, suffix, err)
		}
	}
	for _, path := range []string{
		filepath.Join(sessionsDir, childID+schema.SessionMetaTombstoneSuffix),
		filepath.Join(sessionsDir, childID),
	} {
		if _, err := os.Lstat(path); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("inspect resume-with child path %s: %w", path, err)
		}
	}
	return false, nil
}

// resolveMCPOAuthStoreRoot resolves the host-local MCP OAuth credential store
// root for session daemons. A hub-spawned daemon always uses the hub-carried
// root, even when the hub also passes --state-dir for the session state
// directory. Outside hub-spawned processes, an explicit --state-dir is the
// operator's chosen credential store and wins over an inherited carrier;
// otherwise the carried root or host default applies.
func resolveMCPOAuthStoreRoot(stateDir string, stateDirOverride bool) (string, error) {
	return resolveMCPOAuthStoreRootWithCarriedAuthority(stateDir, stateDirOverride, true)
}

// resolveSessionMCPOAuthStoreRoot resolves the store root for a session
// daemon. When the host has no default state home, the session continues
// without an MCP OAuth store instead of aborting startup; explicit and
// hub-carried roots still take precedence and resolve normally.
func resolveSessionMCPOAuthStoreRoot(stateDir string, stateDirOverride bool) (string, error) {
	root, err := resolveMCPOAuthStoreRoot(stateDir, stateDirOverride)
	if err != nil && errors.Is(err, userdirs.ErrNoStateHome) {
		return "", nil
	}
	return root, err
}

// resolveMCPCLIStoreRoot resolves the store root for evener mcp commands. An
// explicit --state-dir always selects the credential store, even inside a
// hub-spawned shell; without one, the hub-carried root or host default applies.
func resolveMCPCLIStoreRoot(stateDir string, stateDirOverride bool) (string, error) {
	return resolveMCPOAuthStoreRootWithCarriedAuthority(stateDir, stateDirOverride, false)
}

func resolveMCPOAuthStoreRootWithCarriedAuthority(stateDir string, stateDirOverride, hubCarriedAuthoritative bool) (string, error) {
	carried := ""
	if raw, ok := envvars.EVENERMCPOAuthStoreRoot.LookupEnv(); ok {
		carried = mcpauth.CleanStoreRoot(raw)
	}
	if hubCarriedAuthoritative && envvars.EVENERHubSpawned.Getenv() == "1" && carried != "" {
		return carried, nil
	}
	if stateDirOverride && stateDir != "" {
		absoluteStateDir, err := filepath.Abs(stateDir)
		if err != nil {
			return "", err
		}
		return mcpauth.StoreRootForStateDir(absoluteStateDir), nil
	}
	if carried != "" {
		return carried, nil
	}
	return mcpauth.StoreRootFromEnv()
}

// drainEventsVerbose writes every event as a JSON line (NDJSON) to w.
func drainEventsVerbose(eventCh <-chan events.SessionEvent, w io.Writer) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		for ev := range eventCh {
			enc.Encode(ev) //nolint:errcheck
		}
	}()
	return done
}

// drainEventsHuman writes human-readable status lines to w.
func drainEventsHuman(eventCh <-chan events.SessionEvent, w io.Writer) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The most recent answer written to w, so a communicate that merely
		// echoes it is not printed a second time. Events carry no turn ID here,
		// so "most recent" is the closest this surface gets to the projector's
		// turn scoping -- and for the stream this dedupes (assistant text
		// immediately followed by its communicate echo) it is the same contract.
		lastAssistantText := ""
		for ev := range eventCh {
			switch ev.Kind {
			case events.EventSessionStart:
				if d, ok := ev.Data.(events.SessionStartData); ok && d.Model != "" {
					fmt.Fprintf(w, "[model] %s (%s)\n", d.Model, d.Profile) //nolint:errcheck
				}
			case events.EventPromptLoaded:
				if d, ok := ev.Data.(events.PromptLoadedData); ok {
					fmt.Fprintf(w, "[prompt] %s (%dB)\n", d.Label, d.Size) //nolint:errcheck
				}
			case events.EventAssistantTextEnd:
				if d, ok := ev.Data.(events.AssistantTextEndData); ok {
					if strings.TrimSpace(d.Text) != "" {
						fmt.Fprintf(w, "[assistant] %s\n", d.Text) //nolint:errcheck
						lastAssistantText = d.Text
					}
					if d.Reasoning != "" {
						fmt.Fprintf(w, "[thinking] (%d chars)\n", len(d.Reasoning)) //nolint:errcheck
					}
					usage := d.Usage
					line := fmt.Sprintf("[usage] in=%d out=%d total=%d", usage.InputTokens, usage.OutputTokens, usage.TotalTokens)
					if usage.CacheReadTokens != nil {
						line += fmt.Sprintf(" cache_read=%d", *usage.CacheReadTokens)
					}
					if usage.CacheWriteTokens != nil {
						line += fmt.Sprintf(" cache_write=%d", *usage.CacheWriteTokens)
					}
					fmt.Fprintln(w, line) //nolint:errcheck
				}
			case events.EventToolCallStart:
				if d, ok := ev.Data.(events.ToolCallStartData); ok {
					args := d.ArgumentsJSON
					if len(args) > 100 {
						args = strings.ToValidUTF8(args[:97], "") + "..."
					}
					fmt.Fprintf(w, "[tool] %s %s\n", d.ToolName, args) //nolint:errcheck
				}
			case events.EventToolCallEnd:
				if d, ok := ev.Data.(events.ToolCallEndData); ok {
					if d.Error != "" {
						fmt.Fprintf(w, "[tool] %s: error\n", d.ToolName) //nolint:errcheck
					} else {
						fmt.Fprintf(w, "[tool] %s: done\n", d.ToolName) //nolint:errcheck
					}
				}
			case events.EventToolCallRepaired:
				if d, ok := ev.Data.(events.ToolCallRepairedData); ok {
					fmt.Fprintf(w, "[tool] ↻ repaired %s: %s\n", d.ToolName, strings.Join(d.Changes, ", ")) //nolint:errcheck
				}
			case events.EventCommunicate:
				if d, ok := ev.Data.(events.CommunicateData); ok {
					if apptranscript.EchoesAssistantText(lastAssistantText, d.Message) {
						continue
					}
					// A blank communicate says nothing, so it must not make the
					// printer forget the answer an echo would follow.
					if strings.TrimSpace(d.Message) != "" {
						lastAssistantText = d.Message
					}
					if d.EndTurn {
						fmt.Fprintf(w, "[communicate:end_turn] %s\n", d.Message) //nolint:errcheck
					} else {
						fmt.Fprintf(w, "[communicate] %s\n", d.Message) //nolint:errcheck
					}
				}
			case events.EventPluginLoaded:
				if d, ok := ev.Data.(events.PluginLoadedData); ok {
					fmt.Fprintf(w, "[plugin] loaded %s (%d skills, %d agents, %d mcp)\n", //nolint:errcheck
						d.Name, d.SkillCount, d.AgentCount, d.MCPCount)
				}
			case events.EventHookStart:
				if d, ok := ev.Data.(events.HookStartData); ok {
					fmt.Fprintf(w, "[hook] %s %s (%s)\n", d.Event, d.Matcher, d.HookType) //nolint:errcheck
				}
			case events.EventHookEnd:
				if d, ok := ev.Data.(events.HookEndData); ok {
					fmt.Fprintf(w, "[hook] %s %s done (%dms)\n", d.Event, d.Matcher, d.DurationMS) //nolint:errcheck
				}
			case events.EventSkillActivated:
				if d, ok := ev.Data.(events.SkillActivatedData); ok {
					fmt.Fprintf(w, "[skill] activated %s\n", d.Name) //nolint:errcheck
				}
			case events.EventWarning:
				if d, ok := ev.Data.(events.WarningData); ok {
					if d.Code != "" {
						fmt.Fprintf(w, "[warning:%s] %s\n", d.Code, d.Message) //nolint:errcheck
						if d.Code == events.WarningCodeSessionCloseBudget && strings.TrimSpace(d.Hint) != "" {
							fmt.Fprintf(w, "[warning:%s] hint: %s\n", d.Code, d.Hint) //nolint:errcheck
						}
					} else {
						fmt.Fprintf(w, "[warning] %s\n", d.Message) //nolint:errcheck
					}
				}
			case events.EventError:
				if d, ok := ev.Data.(events.ErrorData); ok {
					fmt.Fprintf(w, "[error] %s\n", d.Error) //nolint:errcheck
				}
			}
		}
	}()
	return done
}

// resolveSessionMeta loads the session meta for the given resume configuration.
func resolveSessionMeta(cfg runConfig, stateDir string) (schema.SessionMeta, error) {
	id := cfg.resume
	if id == "" {
		id = cfg.resumeWith
	}
	return cmdutil.ResolveSessionMeta(stateDir, id, cfg.resumeLast)
}

// listSessions prints all saved sessions and returns.
func listSessions(cfg runConfig, stateDir string) error {
	list, err := schema.ListSessionMetas(stateDir)
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	if len(list) == 0 {
		fmt.Fprintln(cfg.stdout, "No saved sessions.") //nolint:errcheck
		return nil
	}
	for _, m := range list {
		if identifier.ValidateSessionID(m.ID) != nil {
			continue
		}
		branch := m.EnvInfo.GitBranch
		if branch == "" {
			branch = "-"
		}
		fmt.Fprintf(cfg.stdout, "%s  %-16s  %-20s  %-20s  turns=%d\n", //nolint:errcheck
			m.ID, cmdutil.ModelRef{Provider: m.ProfileID, Model: m.Model}.Qualified(), branch, m.UpdatedAt.Format("2006-01-02 15:04:05"), m.TurnCount)
	}
	return nil
}
