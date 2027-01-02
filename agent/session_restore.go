package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// RestoreSessionConfig carries runtime-only settings needed when restoring a
// persisted session. Persisted fields still come from SessionMeta.Config; this
// struct layers non-serialized values such as StateDir and ResolveProfile.
type RestoreSessionConfig struct {
	// LifetimeContext owns this restored session tree exactly as
	// SessionConfig.LifetimeContext owns a fresh one: run and serve each supply
	// their own, and nil is the library/test shape that roots at Background.
	LifetimeContext context.Context
	MemoryStateRoot string
	DisableMemory   bool
	// parentMemoryProjectID is a delegate's binding (spawn names its parent):
	// the live parent's, replacing whatever the delegate saved.
	parentMemoryProjectID string
	// PeerMessaging is the hub's current switch; see SessionConfig.
	PeerMessaging bool
	StateDir      string
	// MCPOAuthStoreRoot is the restorer's host-local MCP OAuth credential store
	// root; runtime-only, replacing whatever the snapshot could not carry.
	MCPOAuthStoreRoot string
	// RendezvousDir is the hosting daemon's rendezvous run directory, the
	// same field SessionConfig carries — see its doc there. The host that
	// resolved it for its own registration supplies it here too.
	RendezvousDir  string
	Project        identifier.Project
	ResolveProfile func(ref string) (*provider.Profile, error)
	// StartupModelListing reuses a listing the launcher already fetched for
	// this session's model instance instead of fetching it again.
	StartupModelListing     *StartupModelListing
	AcquireSessionOwnership func(sessionID string) error
	// SelectedModel reports that this resume named a model explicitly — a
	// user pick — rather than keeping the persisted one. The web picker
	// submits its row even when it equals the saved model, so the identity
	// alone cannot tell a pick from an ordinary resume.
	SelectedModel bool
	// OwnershipAlreadyAcquired keeps a host reservation alive across restore
	// failure while still carrying AcquireSessionOwnership into the session.
	OwnershipAlreadyAcquired    bool
	ModelFallbacks              []string
	OpenAIResponsesContinuation string
	ProviderIdleTimeout         string
	// CompactAtPercent replaces the persisted trigger when non-zero.
	CompactAtPercent int
	// CommitProvenance replaces the persisted mode when non-empty. Empty keeps
	// the session's saved value, which may itself be empty (default on).
	CommitProvenance string
	// WorktreeDir replaces the persisted worktree_dir when non-empty.
	WorktreeDir string
	// PreloadTools lists extra canonical or provider-visible tool names
	// preloaded in full on resume, merged with any saved PreloadTools.
	// Empty preserves the saved list unchanged.
	PreloadTools []string
	// CodeMode, when non-nil, overrides the persisted CodeMode setting on
	// resume (for example upgrading an older session with --code-mode). Nil
	// preserves the saved setting from SessionMeta.
	CodeMode *bool
	// ToolMode, when non-empty, overrides the persisted ToolMode setting on
	// resume (validated via NormalizeToolMode; code_mode_only also enables CodeMode).
	ToolMode string
	// CodeLLMModel, when non-empty, overrides the persisted default route for
	// run_code llm.query/llm.map calls on resume.
	CodeLLMModel string
	// CodeWorkerCommand supplies the _code-worker subprocess argv for a
	// restored CodeMode session. Engine-only like SessionConfig.CodeWorkerCommand,
	// so launchers pass it on resume just like ExportATIFPath.
	CodeWorkerCommand       []string
	LLMRetryPolicy          *llm.RetryPolicy
	LLMSleep                llm.SleepFunc
	spawn                   spawnConfig
	deferRestoreSideEffects bool
	// sandboxProvisioned is set only by the stable-delegate restore path after it
	// has re-resolved and enabled the descriptor's complete sandbox policy. That
	// policy contains delegate-only axes (such as WriteBlocked) which the ordinary
	// session config projection cannot represent; provisioning it again from the
	// projection would silently weaken the boundary.
	sandboxProvisioned bool
	// clock is an intentionally package-private restore seam. NewSession already
	// accepts this boundary through SessionConfig; restore must preserve it so
	// deterministic job/watch replay never falls back to wall time mid-program.
	clock    clock.Clock
	testOnly testConfig

	// TurnEndsProcess carries through to the restored Session's SessionConfig,
	// REPLACING the persisted value rather than merging with it. Whether the
	// process outlives the turn belongs to whoever is restoring the session, not
	// to the session on disk: the same session id resumed by one-shot `evener run`
	// dies with its turn, and resumed by the daemon does not. The persisted field
	// exists so a CHILD session inherits its parent's answer (children are built
	// from the parent's own toSnapshot), which is a different question.
	TurnEndsProcess bool

	// NonInteractiveLaunch restricts HTML app authoring for this run only.
	NonInteractiveLaunch bool

	// ExportATIFPath and ExportATIFProviderHandles carry the restoring
	// invocation's --export-atif choice. They are json:"-" on SessionConfig and
	// therefore never in the persisted snapshot, so a restored session (`evener
	// run --resume`, `--resume-with`, or `evener serve --resume`) must be given
	// them by the launcher or its Close exports nothing. REPLACING rather than
	// merging matches TurnEndsProcess: the flag, not the saved session, decides
	// whether this run writes a trajectory.
	ExportATIFPath            string
	ExportATIFProviderHandles string

	// AgentsDocPath carries through to the restored Session's SessionConfig,
	// REPLACING the persisted value rather than merging with it, exactly like
	// TurnEndsProcess above. Resumed sessions keep their recorded launch system
	// prompt verbatim, so AgentsDocPath only takes effect when a restore must
	// render a missing or recovered prompt (such as after a launch render failure
	// or a legacy mismatched fork) or when that session spawns a child session
	// that renders its own prompt. In those cases, which personal AGENTS.md a
	// session reads belongs to whoever is restoring it — a hub hands over its
	// own concrete config root, the same one Settings edits — not to the session
	// on disk, whose snapshot predates the flag or names a root the hub has since
	// left. Empty is the restorer's own answer as much as a path is, and means
	// no personal doc resolves when rendering in this environment. The persisted
	// field exists so a CHILD built from its parent's snapshot inherits it.
	AgentsDocPath string

	// StartupMCPProjectEvidence is the project MCP layer the RESTORING
	// process read at its startup, replacing whatever the persisted snapshot
	// could never have carried. It is what a sandboxed delegate restored out of
	// this process may expand through the process environment, and it belongs to
	// the process hosting the tree now for the same reason AgentsDocPath does:
	// the layer is a fact about this workspace as THIS process read it. Nil is
	// the fail-safe answer (nothing is authorized) and is what a caller that
	// never called discovery leaves.
	StartupMCPProjectEvidence *mcpconfig.LayerEvidence

	// ApproveProjectMCP carries SessionConfig.ApproveProjectMCP, which a persisted
	// snapshot cannot hold.
	ApproveProjectMCP mcpconfig.ProjectApproval

	// UserMCPConfigFiles are MCP config files the user names for this launch. The
	// session keeps its saved files; one that is also here is the user's own.
	UserMCPConfigFiles []string

	// ProjectMCPConfigFiles are MCP config files that only the project's launch
	// settings name for this launch. Saved files matching one of these require
	// project MCP approval even when an older snapshot omitted them.
	ProjectMCPConfigFiles []string

	// ForceRealIO carries through to the restored Session's SessionConfig.
	// See SessionConfig.ForceRealIO's own comment (session_config.go) - the
	// same exported escape valve for a black-box/live test in another
	// package that cannot reach the unexported testOnly.forceRealIO field.
	ForceRealIO   bool
	artifactStore artifactStore
	// artifactStoreInherited marks a store handed down by the parent runtime.
	// See SessionConfig.artifactStoreInherited.
	artifactStoreInherited bool
	codeWorkerPool         *codemode.WorkerPool
	// codeWorkerPoolInherited marks a root-tree code worker pool handed down
	// by the parent runtime. See SessionConfig.codeWorkerPoolInherited.
	codeWorkerPoolInherited bool
}

func loadSessionMetaForRestore(restoreCfg RestoreSessionConfig, stateDir, id string) (schema.SessionMeta, error) {
	if stateDir == "" || id == "" {
		return schema.SessionMeta{}, os.ErrNotExist
	}
	if fs := restoreCfg.testOnly.metaFS; fs != nil {
		return schema.LoadSessionMetaWithFS(fs, stateDir, id)
	}
	return schema.LoadSessionMeta(stateDir, id)
}

// RestoreSessionFromMetaWithConfig creates a Session from a SessionMeta,
// recovering history exclusively from the transcript JSONL. If no transcript
// exists, the session starts with empty history (no snapshot fallback).
// restoreCfg carries the runtime-only restore configuration.
func RestoreSessionFromMetaWithConfig(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, restoreCfg RestoreSessionConfig) (*Session, error) {
	if err := validateRestoreInputs(client, profile, env, &meta); err != nil {
		return nil, err
	}
	restoreComplete := false
	meta, ownershipAcquired, err := acquireRestoredSessionOwnership(client, env, &meta, &restoreCfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete && ownershipAcquired {
			_ = client.ReleaseSessionAPILog(meta.ID)
		}
	}()

	cfg, savedModelFallbacks, err := buildRestoredSessionConfig(&meta, &restoreCfg, env)
	if err != nil {
		return nil, err
	}
	store, ownsArtifactStore, artifactStoreErr := resolveArtifactStore(cfg.artifactStore, cfg.artifactStoreInherited)
	defer func() {
		if !restoreComplete && ownsArtifactStore {
			_ = store.Close()
		}
	}()
	clientMutations, err := loadRestoredClientMutationStore(&cfg, &meta)
	if err != nil {
		return nil, err
	}

	resumeTranscript, transcriptEntries, resumeStored, failures, err := openRestoredTranscript(&cfg, &meta, clientMutations)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete && resumeTranscript != nil {
			_ = resumeTranscript.Close()
		}
	}()
	probedHostFacts, err := prepareRestoredSessionState(&cfg, env, &restoreCfg, &meta, transcriptEntries)
	if err != nil {
		return nil, err
	}

	resumeHistory, divergenceTurn, restoredNotesBlock, notesEverProjected, restoredClientMutationTurns, restoredClientMutationItems := recoverRestoredHistory(transcriptEntries, &meta, &cfg, clientMutations, store, resumeStored)
	env, err = bindRestoredSessionApps(env, &cfg, &meta, &restoreCfg)
	if err != nil {
		return nil, err
	}
	defer releaseConstructorApps(env, &restoreComplete)
	sessCtx, sessCancel, delegationAllowance := startRestoredSessionRuntime(&cfg, &meta)
	if probedHostFacts == nil && cfg.testOnly.sandboxProber == nil {
		if facts, ok := probedSandboxHostFacts(cfg.LifetimeContext); ok {
			probedHostFacts = &facts
		}
	}
	// Resolve the code worker pool after prepareRestoredSessionState has
	// provisioned any persisted sandbox so CodeMode reuses the resolved policy
	// and probed HostFacts instead of probing a second time.
	workerPool, ownsCodeWorkerPool, probedHostFacts := resolveCodeWorkerPoolWithFacts(cfg, env, probedHostFacts)
	if probedHostFacts != nil {
		cfg.LifetimeContext = WithProbedSandboxHostFacts(cfg.LifetimeContext, *probedHostFacts)
	}
	defer func() {
		if !restoreComplete && ownsCodeWorkerPool && workerPool != nil {
			workerPool.Close()
		}
	}()
	s := &Session{
		id:                       meta.ID,
		lockTracer:               &locktrace.Tracer{},
		skills:                   skillstate.NewRuntime(),
		cfg:                      cfg,
		descendantEvent:          cfg.spawn.descendantEvent,
		transcriptRecorded:       descendantRecordedHook(cfg.spawn.descendantRecorded, meta.ID),
		client:                   client,
		profile:                  profile,
		resolveProfile:           cfg.ResolveProfile,
		savedModelFallbacks:      savedModelFallbacks,
		depth:                    cfg.spawn.depth,
		delegationAllowance:      delegationAllowance,
		jobActivityClock:         cfg.spawn.jobActivityClock,
		hub:                      hubtool.NewRuntime(false),
		driveCounter:             cfg.spawn.driveCounter,
		env:                      env,
		clock:                    cfg.clock,
		stateDir:                 cfg.StateDir,
		installID:                resolveInstallationID(cfg, cfg.StateDir),
		state:                    SessionIdle,
		stream:                   newEventStream(256),
		history:                  resumeHistory,
		announcements:            conversation.NewExecutionAnnouncements(),
		turns:                    meta.AcceptedInputTurns,
		turnBudgetWarningEmitted: meta.TurnBudgetWarningEmitted || turn.TurnBudgetWarningInHistory(resumeHistory),
		modelResponses:           meta.TurnCount,
		createdAt:                meta.CreatedAt,
		workMillis:               meta.WorkMillis,
		lastTurnEndedAt:          meta.LastTurnEndedAt,
		lastMessage:              meta.LastMessage,
		workspaceRef:             meta.WorkspaceRef,
		fork: forkInfo{
			parentID:   meta.ParentSessionID,
			divergence: meta.DivergenceTurn,
			label:      meta.ForkLabel,
		},
		naming:            naming.Restore(meta.Name, meta.NameSource, meta.NameUpdatedAt),
		sessionCtx:        sessCtx,
		cancelFunc:        sessCancel,
		clientMutations:   clientMutations,
		artifactStore:     store,
		ownsArtifactStore: ownsArtifactStore,
		subscriberCountFn: cfg.spawn.subscriberCount,
	}
	s.admission.Init(s.admissionDeps())
	s.admission.SetRestoredTranscript(restoredClientMutationTurns, restoredClientMutationItems)
	s.codeMode = newCodeModeRuntime(s, workerPool, ownsCodeWorkerPool)
	if probedHostFacts != nil {
		s.seedSandboxHostFacts(*probedHostFacts)
	}
	s.bindDescendantTranscriptPublication()
	defer func() {
		if !restoreComplete {
			s.abortFrontierStartup()
			s.releaseTranscriptFrontier()
		}
	}()
	s.applyRestoredTranscriptState(transcriptEntries, artifactStoreErr)
	restoredPrompt, persistFallbackPrompt := s.restoreEnvironmentContext(&meta, &restoreCfg, resumeTranscript.Header().SystemPrompt)
	if err := s.bootstrapDelegateResources(); err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete {
			_ = s.closeOwnedDelegateStore()
		}
	}()
	// Delegate reconciliation is durable, local startup work. Complete it before
	// any provider metadata access so caller-delivery crash replay cannot depend
	// on provider availability or latency.
	// s.id is already known (meta.ID, set above), unlike a fresh NewSession
	// call: attribute this listing's canonical API-log attempt to it instead
	// of letting it fall into the shared unattributed bucket.
	//
	// An explicit model selection re-decides the startup resolution: the pick
	// faces the same live-listing membership judgment NewSession applies —
	// even when the selected model equals the saved one, because the web
	// picker submits its row either way and the instance's live listing may
	// have dropped it — and the hub's launch preflight cannot run that
	// judgment without executing a command-backed credential. An ordinary
	// resume that supplies no model keeps the fail-open restore behavior.
	profile, modelChanged, selectedModels, err := s.resolveRestoredModel(client, profile, &meta, &restoreCfg)
	if err != nil {
		return nil, err
	}
	// The saved effort is judged against the restored model's ladder as the
	// startup resolution settled it: a level the ladder does not vouch for
	// (a hand-edited file, a level a future release retired) falls back to
	// unset, while one only the live listing advertises survives. Only a
	// ladder the provider could state may rule the level out: a failed
	// lookup leaves the catalog row standing in, and the saved choice is kept
	// for the next healthy start (requests run at the model's default
	// meanwhile) instead of being cleared and persisted for good. A model
	// whose listing is unsupported has no other ladder, so its catalog row
	// decides.
	lookupFailed := selectedModels.err != nil && !errors.Is(selectedModels.err, llm.ErrModelListingUnsupported)
	if !lookupFailed && llm.ValidateReasoningEffortForLadder(s.cfg.ReasoningEffort, profile.ReasoningEffortLevels()) != nil {
		s.cfg.ReasoningEffort = ""
	}
	jm, err := s.createRestoredJobManager()
	if err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete {
			_ = jm.closeStoreOnly()
		}
	}()
	s.attachRestoredJobManager(jm)
	if err := s.reconcileRestoredJobsBeforeInit(jm, &restoreCfg); err != nil {
		return nil, err
	}
	s.restoreGoalState(&meta)
	s.restoreSessionNotes(&meta, restoredNotesBlock, notesEverProjected)
	if err := s.restoreSessionSkills(&meta, env); err != nil {
		return nil, err
	}
	s.restoreSessionMetadata(&meta, &restoreCfg)

	// Re-enter the persisted active worktree BEFORE initSessionState runs, so
	// the session is rooted in it before the environment snapshot, system
	// prompt, and tool registry are built (native worktree tools spec §7
	// "Persistence and resume": this ordering is load-bearing).
	reenteredEnv, err := s.resumeRestoredWorktree(&meta)
	if err != nil {
		return nil, err
	}
	// Re-entry REPLACES the environment with a clone rooted in the persisted
	// worktree; the clone adopts whatever scratch the caller's environment
	// already owned, and initSessionState's snapshot below mints one for a
	// clone that owns none. A caller's own failure path can only dispose the
	// environment it handed in (it has no reference to the clone, and the
	// environment it holds owns nothing any more), so a restore that fails from
	// here on disposes what it re-rooted onto itself — otherwise the directory
	// and its live lease outlive every owner. Never the caller's own env: when
	// nothing was re-rooted, that one is the caller's to dispose or to keep.
	defer func() {
		if restoreComplete || sameEnvironment(reenteredEnv, env) {
			return
		}
		// Re-entry moved the scratch (and its name) the caller's environment
		// owned onto this clone, so the clone's scratch is ended here like any
		// session end: a named scratch is kept, a disposable one removed.
		endEnvironmentScratch(reenteredEnv)
	}()

	s.prepareRestoredFallbackPrompts(&meta, modelChanged, persistFallbackPrompt)
	promptSources, err := s.initSessionState(cfg.SessionStartKind, !restoreCfg.deferRestoreSideEffects, restoredPrompt)
	if err != nil {
		return nil, err
	}
	// The restore twin of NewSession's post-init livelock release: the mint
	// happened inside initSessionState, and any restore-replay failure below
	// must not leave the restored root reading live until process exit
	// (review round 6, finding 4).
	defer func() {
		if !restoreComplete {
			s.releaseSessionLivelock()
		}
	}()

	// initSessionState (via initMCP) may have set s.mcpMgr to a manager holding
	// live server connections; every error return below this point must close
	// it rather than orphan those connections.
	defer func() {
		if !restoreComplete {
			s.mcp.Close()
		}
	}()

	s.restoreContextUsage(&meta)

	// Open or create transcript for appending. Resume defers its SessionStart
	// hooks to the first user turn, so nothing has been recorded yet — but
	// attachTranscript still runs on both branches so the readiness gate that
	// writeTranscript consults is closed exactly once, on every path.
	tw, err := s.attachRestoredTranscript(&meta, &resumeTranscript, failures, transcriptEntries)
	if err != nil {
		return nil, err
	}
	transcriptEntries, err = s.replayRestoredTranscript(tw, transcriptEntries)
	if err != nil {
		return nil, err
	}

	if err := s.runPostInitRestoreSideEffects(jm, &restoreCfg); err != nil {
		return nil, err
	}

	if err := s.installContextStrategy(); err != nil {
		return nil, err
	}

	s.restoreDerivedSessionState(&meta, divergenceTurn, transcriptEntries, &restoreCfg)
	s.emitRestoredSessionStart(profile, promptSources, transcriptEntries)
	s.finishRestoredSessionStart(&restoreCfg, modelChanged, &meta)
	restoreComplete = true
	return s, nil
}

func validateRestoreInputs(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta *schema.SessionMeta) error {
	if err := requireSessionDeps(client, profile, env); err != nil {
		return err
	}
	// meta arrives from a caller, not from a load this function performs itself,
	// so validate before meta.ID is joined into any transcript path below.
	if err := schema.ValidateSessionID(meta.ID); err != nil {
		return fmt.Errorf("invalid session id: %w", err)
	}
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return err
	}
	return nil
}

func acquireRestoredSessionOwnership(client *llm.Client, env execenv.ExecutionEnvironment, meta *schema.SessionMeta, restoreCfg *RestoreSessionConfig) (schema.SessionMeta, bool, error) {
	ownershipAcquired := false
	current := *meta
	if restoreCfg.AcquireSessionOwnership != nil {
		if !restoreCfg.OwnershipAlreadyAcquired {
			if err := restoreCfg.AcquireSessionOwnership(current.ID); err != nil {
				return current, false, fmt.Errorf("acquire session ownership: %w", err)
			}
			ownershipAcquired = true
		}
		if restoreCfg.StateDir != "" {
			reloaded, err := loadSessionMetaForRestore(*restoreCfg, restoreCfg.StateDir, current.ID)
			if err != nil {
				if ownershipAcquired {
					_ = client.ReleaseSessionAPILog(current.ID)
				}
				return current, ownershipAcquired, fmt.Errorf("reload session metadata after ownership: %w", err)
			}
			current = reloaded
		}
	}
	// A delegate's own environment was named when it was prepared, and a shared
	// delegate is handed its parent's, so only a restore with no live spawn
	// carrier names env.
	//
	// Scratch ownership is durable: it is recorded from the environment when the
	// scratch is created (SessionMeta.ScratchDirSessionID), and a resume with no
	// live spawn carrier — the only kind that reconstructs a scratch here —
	// reads it back from that same record. A restore that has only the meta to go
	// on would otherwise name the environment after the session itself and mint a
	// second, empty directory beside the one its transcript names — flipping the
	// recorded owner to unowned on the next save. Both identity halves therefore
	// come from the record: the tree the scratch lives in, and the session whose
	// directory in that tree it occupies. A restore with a live spawn parent
	// instead keeps the identity of the environment that parent handed it.
	//
	// This runs AFTER the reload above, and must: the caller's copy of meta can
	// predate the record (a daemon that recorded an owner after the caller read
	// the file), and naming from that copy would reopen the wrong directory and
	// clear the owner this very restore is supposed to honor. Naming stays ahead
	// of every mint — provisionRestoredSandbox and initSessionState both come
	// later — and nameRootScratch leaves an already-named environment alone.
	//
	// A delegate's bare resume is refused before it reaches here
	// (refuseBareDelegateResume in cmd/evener), so this branch is reached by the
	// restore constructor's own contract, not by that command.
	if restoreCfg.spawn.parentSessionID == "" {
		nameRootScratch(env, current.RestoredScratchTreeRoot(), current.RestoredScratchDirSession(), current.ScratchTempDir)
	}
	return current, ownershipAcquired, nil
}

func buildRestoredSessionConfig(meta *schema.SessionMeta, restoreCfg *RestoreSessionConfig, env execenv.ExecutionEnvironment) (SessionConfig, bool, error) {
	cfg := configFromSnapshot(meta.Config)
	cfg.MemoryStateRoot = restoreCfg.MemoryStateRoot
	cfg.DisableMemory = cfg.DisableMemory || restoreCfg.DisableMemory
	if restoreCfg.spawn.parentSessionID != "" {
		cfg.MemoryProjectID = restoreCfg.parentMemoryProjectID
	} else if cfg.MemoryProjectID == "" && cfg.MemoryStateRoot != "" && !cfg.DisableMemory && !meta.IsSubagent {
		// A delegate's binding comes from its parent, so only a root session
		// binds from its home; an unbound delegate resumed on its own stays so.
		//
		// This binds before provisionRestoredSandbox below, the order fresh
		// launch uses too (it binds before provisioning). Resolving the id is
		// host code reading .git metadata, and memory files keep their own
		// confined roots, so the workspace policy provisioned later does not
		// govern it.
		cfg.MemoryProjectID = homeMemoryProjectID(env, *meta)
	}
	// A pre-normalization meta.json may carry a mixed-case level or disable
	// alias; canonicalize so the loop detector's and request builder's
	// comparisons hold on restored sessions too. Whether the level is one the
	// restored model offers is decided after restore resolves that model.
	cfg.ReasoningEffort = llm.NormalizeReasoningEffort(cfg.ReasoningEffort)
	cfg.LifetimeContext = restoreCfg.LifetimeContext
	cfg.StateDir = schema.CanonicalStateDir(restoreCfg.StateDir)
	cfg.MCPOAuthStoreRoot = mcpauth.CleanStoreRoot(restoreCfg.MCPOAuthStoreRoot)
	cfg.RendezvousDir = restoreCfg.RendezvousDir
	cfg.PeerMessaging = restoreCfg.PeerMessaging
	cfg.Project = restoreCfg.Project
	cfg.ResolveProfile = restoreCfg.ResolveProfile
	cfg.AcquireSessionOwnership = restoreCfg.AcquireSessionOwnership
	cfg.artifactStore = restoreCfg.artifactStore
	cfg.artifactStoreInherited = restoreCfg.artifactStoreInherited
	cfg.codeWorkerPool = restoreCfg.codeWorkerPool
	cfg.codeWorkerPoolInherited = restoreCfg.codeWorkerPoolInherited
	if restoreCfg.spawn.parentSessionID != "" {
		cfg.spawn = restoreCfg.spawn
	}
	if meta.IsSubagent && meta.DivergenceTurn > 0 && cfg.spawn.subagentTask == "" {
		// A direct resume has no live parent carrier. The assignment in meta
		// belongs to this delegate; the first inherited input belongs to its parent.
		cfg.spawn.subagentTask = meta.OriginalPrompt
	}
	savedModelFallbacks := restoreCfg.ModelFallbacks == nil && len(cfg.ModelFallbacks) > 0
	if restoreCfg.ModelFallbacks != nil {
		cfg.ModelFallbacks = append([]string(nil), restoreCfg.ModelFallbacks...)
	}
	if len(restoreCfg.PreloadTools) > 0 {
		cfg.PreloadTools = toolcatalog.MergePreloadTools(cfg.PreloadTools, restoreCfg.PreloadTools)
	}
	if strings.TrimSpace(restoreCfg.ProviderIdleTimeout) != "" {
		cfg.ProviderIdleTimeout = restoreCfg.ProviderIdleTimeout
	}
	if _, err := ParseProviderIdleTimeout(cfg.ProviderIdleTimeout); err != nil {
		return SessionConfig{}, false, err
	}
	if restoreCfg.CompactAtPercent != 0 {
		cfg.CompactAtPercent = restoreCfg.CompactAtPercent
	}
	if err := ValidateCompactAtPercent(cfg.CompactAtPercent); err != nil {
		return SessionConfig{}, false, err
	}
	cfg.AgentsDocPath = strings.TrimSpace(restoreCfg.AgentsDocPath)
	cfg.StartupMCPProjectEvidence = restoreCfg.StartupMCPProjectEvidence
	cfg.ApproveProjectMCP = restoreCfg.ApproveProjectMCP
	cfg.ProjectMCPConfigFiles = restoredProjectMCPConfigFiles(cfg, env.WorkingDirectory(), restoreCfg.UserMCPConfigFiles, restoreCfg.ProjectMCPConfigFiles)
	if strings.TrimSpace(restoreCfg.OpenAIResponsesContinuation) != "" {
		cfg.OpenAIResponsesContinuation = strings.TrimSpace(restoreCfg.OpenAIResponsesContinuation)
	}
	if strings.TrimSpace(restoreCfg.CommitProvenance) != "" {
		cfg.CommitProvenance = strings.TrimSpace(restoreCfg.CommitProvenance)
	}
	if restoreCfg.WorktreeDir != "" {
		cfg.WorktreeDir = restoreCfg.WorktreeDir
	}
	cfg.LLMRetryPolicy = restoreCfg.LLMRetryPolicy
	cfg.LLMSleep = restoreCfg.LLMSleep
	if restoreCfg.clock != nil {
		cfg.clock = restoreCfg.clock
	}
	cfg.testOnly = restoreCfg.testOnly
	cfg.TurnEndsProcess = restoreCfg.TurnEndsProcess
	cfg.ExportATIFPath = restoreCfg.ExportATIFPath
	cfg.ExportATIFProviderHandles = restoreCfg.ExportATIFProviderHandles
	if restoreCfg.CodeMode != nil {
		cfg.CodeMode = *restoreCfg.CodeMode
	}
	if strings.TrimSpace(restoreCfg.ToolMode) != "" {
		normalized, err := NormalizeToolMode(restoreCfg.ToolMode)
		if err != nil {
			return SessionConfig{}, false, err
		}
		cfg.ToolMode = normalized
		if normalized == ToolModeCodeModeOnly && (restoreCfg.CodeMode == nil || *restoreCfg.CodeMode) {
			cfg.CodeMode = true
		}
	}
	if strings.TrimSpace(restoreCfg.CodeLLMModel) != "" {
		cfg.CodeLLMModel = strings.TrimSpace(restoreCfg.CodeLLMModel)
	}
	if len(restoreCfg.CodeWorkerCommand) > 0 {
		cfg.CodeWorkerCommand = append([]string(nil), restoreCfg.CodeWorkerCommand...)
	}
	cfg.ForceRealIO = restoreCfg.ForceRealIO
	cfg.SessionStartKind = plugin.SessionStartKindResume
	cfg.applyDefaults()
	return cfg, savedModelFallbacks, nil
}

func loadRestoredClientMutationStore(cfg *SessionConfig, meta *schema.SessionMeta) (*mutationstore.Store, error) {
	clientMutations, err := newClientMutationStore(cfg.StateDir, meta.ID)
	if err != nil {
		return nil, fmt.Errorf("load client mutation state: %w", err)
	}
	return clientMutations, nil
}

func openRestoredTranscript(cfg *SessionConfig, meta *schema.SessionMeta, clientMutations *mutationstore.Store) (*transcript.Writer, *transcript.Entries, []schema.TurnStored, *transcript.FailureCounter, error) {
	// Validate and reserve the existing transcript before initialization can
	// mutate any session artifacts. Missing transcripts are created later;
	// every other open or parse error fails the resume closed.
	var resumeTranscript *transcript.Writer
	var transcriptEntries *transcript.Entries
	// failures counts the failed tool calls of the entries a compaction replaced,
	// which the scan drops once it has counted them.
	failures := transcript.NewFailureCounter(meta.DivergenceTurn)
	var resumeStored []schema.TurnStored
	if cfg.StateDir != "" {
		tpath := schema.SessionTranscriptPath(cfg.StateDir, meta.ID)
		var openErr error
		resumeTranscript, transcriptEntries, resumeStored, openErr = transcript.OpenWriterForRestore(tpath, meta.ID, conversation.ReleaseSupersededEntry(cfg.ResultToolName, failures))
		if openErr != nil && !errors.Is(openErr, os.ErrNotExist) {
			return nil, nil, nil, nil, fmt.Errorf("open transcript for resume: %w", openErr)
		}
	}
	// A fork's copied prefix names turns this session's store never reserved;
	// its own turns are named above them.
	clientMutations.RaiseTurnSequence(highestClientMutationTurnSequence(transcriptEntries.All()))
	return resumeTranscript, transcriptEntries, resumeStored, failures, nil
}

func prepareRestoredSessionState(cfg *SessionConfig, env execenv.ExecutionEnvironment, restoreCfg *RestoreSessionConfig, meta *schema.SessionMeta, transcriptEntries *transcript.Entries) (*sandbox.HostFacts, error) {
	// After the transcript is accepted, so a resume refused for a damaged
	// transcript leaves the state dir exactly as it found it.
	prepareSessionStateDirs(*cfg)

	// Engage enforcement for the RESUMED session from its PERSISTED mode. The flag
	// layer governs only a fresh session; on resume the persisted request is
	// authoritative (immutable across restart) and is RE-RESOLVED against
	// freshly-probed host facts against the restored cwd — so a host that can no
	// longer enforce the mode fails closed here (a *sandbox.RefusalError) rather
	// than resuming unconfined, and config drift can never widen an old session's
	// box. An off/empty mode skips the probe and restores byte-identically.
	var probedHostFacts *sandbox.HostFacts
	if !restoreCfg.sandboxProvisioned {
		var err error
		probedHostFacts, err = provisionRestoredSandbox(*cfg, env)
		if err != nil {
			return nil, err
		}
	}
	if err := env.Initialize(); err != nil {
		return nil, fmt.Errorf("env initialize: %w", err)
	}

	// Reconcile the typed compaction handoff receipts from ALL decoded
	// transcript entries into the persisted lifecycle snapshot BEFORE
	// ResumeHistory seeds the session's history: the receipts live on
	// pre-marker entries the resume anchor would discard, and the snapshot
	// may be staler than the transcript (a crash or failed save between a
	// winning publication and its metadata write). A stale snapshot cannot
	// repeat a delivered operation or attach a retired selection to another
	// fold; nothing is inferred from old text or tool calls.
	skillstate.Reconcile(transcriptEntries.All(), meta.Skills, meta.ID)
	return probedHostFacts, nil
}

func recoverRestoredHistory(transcriptEntries *transcript.Entries, meta *schema.SessionMeta, cfg *SessionConfig, clientMutations *mutationstore.Store, store artifactStore, resumeStored []schema.TurnStored) ([]schema.Turn, int, string, bool, map[string]string, map[string]admission.TranscriptItems) {
	// Recover history from transcript JSONL. No snapshot fallback.
	var recovered conversation.Recovery
	if transcriptEntries.Len() > 0 {
		attention := verifiedAttention(transcriptEntries)
		// The scan's ranges are indexed by entry position in the full
		// transcript. Attach them to the retained suffix so the existing
		// conversion copies each range onto the turn it builds; a compacted
		// prefix's ranges stay out of resident history instead of pinning the
		// scan's whole range table for the session.
		start := conversation.RetainedFrom(transcriptEntries)
		retainedRanges := make([]schema.TurnStored, transcriptEntries.Len()-start)
		if len(resumeStored) == transcriptEntries.Len() {
			copy(retainedRanges, resumeStored[start:])
			for i := range retainedRanges {
				if retainedRanges[i].Length == 0 {
					continue
				}
				transcriptEntries.SetStored(start+i, &retainedRanges[i])
			}
		}
		recovered = conversation.Resume(transcriptEntries, attention)
	} else {
		recovered.Turns = []schema.Turn{}
	}
	// The durable transcript keeps the raw notes block for display, so model
	// context must receive the escaped copy: rewrite those turns before the
	// history becomes model context. The projection record is read first, because
	// it is compared against raw renders (see notes.LastProjection).
	restoredNotesBlock, notesEverProjected := notes.LastProjection(recovered.Turns)
	// A fork's inherited prefix belongs to the parent's session, so only the
	// session's own turns consult its journal (see
	// escapeHistoryWithSessionProvenance). DivergenceTurn indexes the full
	// transcript, and a compacted transcript resumes partway through it, so the
	// bound shifts by where the retained history begins.
	divergenceTurn := meta.DivergenceTurn
	if transcriptEntries.Len() > 0 {
		divergenceTurn = recovered.Divergence(divergenceTurn)
	}
	recovered.Turns = escapeHistoryWithSessionProvenance(recovered.Turns, divergenceTurn, conversation.ClientMutationSteeringOrigins(clientMutations))
	if transcriptEntries.Len() > 0 {
		recovered.Turns = foldTranscriptGrepResults(recovered, false, cfg.ToolOutputLimits, store)
	}
	restoredClientMutationTurns := make(map[string]string)
	restoredClientMutationItems := make(map[string]admission.TranscriptItems)
	for _, entry := range transcriptEntries.All() {
		if entry.Turn.ClientMutationID != "" {
			restoredClientMutationTurns[entry.Turn.ClientMutationID] = entry.Turn.StableTurnID
			admission.NoteTranscriptItem(restoredClientMutationItems, entry.Turn)
		}
	}
	return recovered.Turns, divergenceTurn, restoredNotesBlock, notesEverProjected, restoredClientMutationTurns, restoredClientMutationItems
}

func bindRestoredSessionApps(env execenv.ExecutionEnvironment, cfg *SessionConfig, meta *schema.SessionMeta, restoreCfg *RestoreSessionConfig) (execenv.ExecutionEnvironment, error) {
	env, err := bindSessionApps(env, *cfg, meta.ID, meta.IsSubagent, restoreCfg.NonInteractiveLaunch)
	if err != nil {
		return nil, err
	}
	return env, nil
}

func startRestoredSessionRuntime(cfg *SessionConfig, meta *schema.SessionMeta) (context.Context, context.CancelFunc, int) {
	owner := cfg.LifetimeContext
	if owner == nil {
		owner = context.Background()
	}
	sessCtx, sessCancel := context.WithCancel(owner)
	delegationAllowance, _ := cfg.bindSpawnCounters()
	// A restore without the parent's live tree carrier is a new root runtime.
	// Persisted ancestor identity remains useful to durable history traversal,
	// but must not route new lifecycle notifications to that old tree.
	jobClock := cfg.bindJobActivityClock(meta.ID)
	if jobClock != nil {
		jobClock.EnsureAtLeast(meta.JobTreeRevision)
	}
	return sessCtx, sessCancel, delegationAllowance
}

func (s *Session) applyRestoredTranscriptState(transcriptEntries *transcript.Entries, artifactStoreErr error) {
	s.restoreConversation(transcriptEntries.All())
	s.reconcileCodeWorkspaceFromTranscript(transcriptEntries.All())
	s.bufferArtifactStoreWarning(artifactStoreErr)
	s.retirementController.Store(s.cfg.spawn.retirementController)
}

func (s *Session) restoreEnvironmentContext(meta *schema.SessionMeta, restoreCfg *RestoreSessionConfig, restoredTranscriptSystemPrompt string) (string, bool) {
	s.initEnvContext(meta.EnvContext)
	// The environment turn is durable before meta.EnvContext is checkpointed.
	// Replay only the effective resumed history, not folded transcript prefix
	// entries. Starting from zero also honors a compaction boundary: a retained
	// post-compaction environment block is a full snapshot, while an absent one
	// means the next turn must emit a fresh full block even if meta is stale.
	restoredPrompt, ignoreLaunchBaseline := branch.ResolveEffectiveSavedSystemPrompt(
		func(id string) (schema.SessionMeta, error) {
			return loadSessionMetaForRestore(*restoreCfg, s.stateDir, id)
		},
		*meta, restoredTranscriptSystemPrompt,
	)
	persistFallbackPrompt := schema.ValidSavedSystemPrompt(restoredTranscriptSystemPrompt) == "" || schema.ValidSavedSystemPrompt(meta.LaunchSystemPrompt) != "" || ignoreLaunchBaseline
	s.envTracker = envctx.NewTracker(envctx.State{})
	s.envContextState = nil
	scrubbed := conversation.PromptWithoutAppsDisclosure(restoredPrompt, sandboxPromptLine(s.env))
	scrubbedAppsDisclosure := scrubbed != restoredPrompt
	restoredPrompt = scrubbed
	if !ignoreLaunchBaseline {
		s.launchEnvBaseline = meta.LaunchEnvBaseline // seed before replaying retained deltas
		if restoredPrompt != "" {
			s.launchEnvBaseline.GitBranch = cmp.Or(s.launchEnvBaseline.GitBranch, meta.EnvInfo.GitBranch)
			if s.launchEnvBaseline.GitBranch == "" {
				if _, afterGit, ok := strings.Cut(restoredPrompt, "\n<git>\n"); ok {
					gitBlock, _, _ := strings.Cut(afterGit, "\n</git>")
					if _, after, ok := strings.Cut(gitBlock, "\nBranch: "); ok {
						s.launchEnvBaseline.GitBranch, _, _ = strings.Cut(after, "\n")
					}
				}
			}
		}
		s.envTracker.SeedRuntime(s.launchEnvBaseline)
	}
	if restoredPrompt != "" && s.needsFullInventoryBaseline() {
		s.envTracker.RequireFullInventory()
	}
	// Replay the projected text so the tracker never ingests stale surface rows.
	scrubbedAppsDisclosure = projectRetainedAppsHistory(s.env, s.history) || scrubbedAppsDisclosure
	for _, turn := range s.history {
		if turn.Kind == schema.TurnEnvironment && s.envTracker.ReplayBlock(turn.Message.Text()) {
			state := s.envTracker.State()
			s.envContextState = &state
		}
	}
	if scrubbedAppsDisclosure { // after ReplayBlock: a replayed baseline still lists the removed surface
		s.envTracker.RequireFullInventory()
	}
	if !s.envTracker.State().HasSent && len(s.history) > 0 { // resumed into a moved worktree
		s.armEnvContext()
	}
	return restoredPrompt, persistFallbackPrompt
}

func (s *Session) resolveRestoredModel(client *llm.Client, profile *provider.Profile, meta *schema.SessionMeta, restoreCfg *RestoreSessionConfig) (*provider.Profile, bool, liveModelEnumeration, error) {
	modelChanged := meta.ProfileID != profile.ID() || meta.Model != profile.Model()
	var selectedModels liveModelEnumeration
	if restoreCfg.SelectedModel || modelChanged {
		var resolveErr error
		profile, selectedModels, resolveErr = resolveStartupModelProfile(client, profile, s.id, *s.providerAdapterTimeout(), restoreCfg.StartupModelListing)
		if resolveErr != nil {
			return nil, false, selectedModels, resolveErr
		}
	} else {
		profile, selectedModels = resolveStartupModelProfileWithReuse(client, profile, s.id, *s.providerAdapterTimeout(), restoreCfg.StartupModelListing)
	}
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return nil, false, selectedModels, err
	}
	s.profile = profile
	// Restore the cheap/fast model routing from the persisted meta, pruning any
	// retired provider (e.g. google-vertex-express) or unsupported Vertex model.
	if meta.CheapModel != "" {
		candidate := provider.WithCheapModel(s.profile, meta.CheapModel)
		if err := s.googleMigrationCheapModelError(candidate); err != nil {
			s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
				Message: fmt.Sprintf("restore: ignored saved cheap_model %q: %v", meta.CheapModel, err),
			})
		} else {
			s.profile = candidate
		}
	}
	if s.savedModelFallbacks {
		kept := make([]string, 0, len(s.cfg.ModelFallbacks))
		for _, fbModel := range s.cfg.ModelFallbacks {
			if err := s.googleMigrationFallbackError(fbModel); err != nil {
				s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
					Message: fmt.Sprintf("restore: pruned saved model_fallbacks entry %q: %v", fbModel, err),
				})
				continue
			}
			kept = append(kept, fbModel)
		}
		s.cfg.ModelFallbacks = kept
	}
	s.captureModelAvailability(selectedModels)
	return profile, modelChanged, selectedModels, nil
}

func (s *Session) createRestoredJobManager() (*jobManager, error) {
	s.subagents = newSubagentManager(s.lockTracer)
	s.nameLocks()
	newJM := newJobManager
	if s.cfg.testOnly.noSyncJobStore || testSpeedIO(s.cfg) {
		newJM = newJobManagerNoSync
	}
	jm, err := newJM(s.stateDir, s.id, nil)
	if err != nil {
		return nil, fmt.Errorf("job manager: %w", err)
	}
	jm.nameLocks(s.lockTracer)
	return jm, nil
}

func (s *Session) attachRestoredJobManager(jm *jobManager) {
	s.wireJobManager(jm)
	// Restore daemon steering before restore side effects can enqueue a
	// restart-owned notification. Loading it later would overwrite that new
	// notification with the pre-restart snapshot.
	if steering, err := loadQueues(s.stateDir, s.id); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("restore: queue reload failed: %v", err)})
	} else {
		s.inbox.ReplaceSteering(admission.DaemonSourced[ImageAttachment](steering))
	}
}

func (s *Session) reconcileRestoredJobsBeforeInit(jm *jobManager, restoreCfg *RestoreSessionConfig) error {
	if !restoreCfg.deferRestoreSideEffects {
		if err := s.restoreSideEffect("reconcile_lost_jobs", jm.reconcileLostJobs); err != nil {
			return fmt.Errorf("job reconcile: %w", err)
		}
		if err := s.restoreSideEffect("recover_terminal", jm.recoverForwardedTerminalEvents); err != nil {
			return fmt.Errorf("nested job recovery: %w", err)
		}
		// After the reconcile, so a target lost with the runtime is already
		// terminal when its watch's end notice names the outcome.
		if err := s.restoreSideEffect("watch_end_notices", jm.noticeUnrestoredWatchEnds); err != nil {
			return fmt.Errorf("watch end notices: %w", err)
		}
	}
	return nil
}

func (s *Session) restoreGoalState(meta *schema.SessionMeta) {
	// Restore persisted goal state before initSessionState so the goal store is
	// populated before any turn runs. No kick is wired yet ("loaded but idle"):
	// the goal resumes on the user's next turn via the normal gate path.
	//
	// Only an ACTIVE goal is reloaded. A goal that already finished is dropped:
	// terminal transitions are now persisted (/par A4), and re-restoring a
	// complete/blocked goal would re-emit its terminal report on the first gate call
	// (the once-gate resets on load) and leave a stale terminal status chip (/par #2).
	if meta.Goal != nil && meta.Goal.Status == string(goal.StatusActive) {
		g := meta.Goal
		var intervention *goal.StallIntervention
		if g.StallIntervention != nil {
			intervention = &goal.StallIntervention{
				Evidence:      g.StallIntervention.Evidence,
				NextStep:      g.StallIntervention.NextStep,
				ImpedimentKey: g.StallIntervention.ImpedimentKey,
				IterationAt:   g.StallIntervention.IterationAt,
				Count:         g.StallIntervention.Count,
			}
		}
		s.getOrCreateGoalStore().RestoreState(goal.PersistedState{
			Objective:         g.Objective,
			Status:            g.Status,
			StopReason:        g.StopReason,
			Iterations:        g.Iterations,
			NoProgressStreak:  g.NoProgressStreak,
			TurnsSinceEval:    g.TurnsSinceEval,
			EvalDue:           g.EvalDue,
			EvalLoopDetected:  g.EvalLoopDetected,
			StallIntervention: intervention,
			CreatedAt:         g.CreatedAt,
			UpdatedAt:         g.UpdatedAt,
		})
	}
}

func (s *Session) restoreSessionNotes(meta *schema.SessionMeta, restoredNotesBlock string, notesEverProjected bool) {
	s.pinnedNoteText = meta.PinnedNote
	// Legacy values predate the write-path control strip: a note or URL label
	// persisted then can still drive a terminal through the details drawer, the
	// model copy or the tool output. Normalizing at the load boundary closes
	// that for resumed sessions, and the next metadata save persists the cleaned
	// values.
	// Strip rather than normalize: the persisted value already carries the write
	// path's collapse and clamp, and re-normalizing could reshape it (a clamped
	// note can end in a space that a second collapse would drop).
	// Seed the notes-projection record from the raw form captured above, so the
	// change-gated projection (maybeAppendNotesContext) does not re-emit a
	// snapshot the model already saw: the last NOTES_CONTEXT turn in the resumed
	// history is the model's latest truth. Any NOTES_CONTEXT turn at all marks
	// the store as having been projected (the transition-to-empty rule), even
	// when the current store is empty — in that case the next projection after
	// new content still emits, and a still-empty store stays silent.
	s.notes.Restore(meta.AgentNote, meta.SessionURLs, restoredNotesBlock, notesEverProjected)
	s.restoreMemoryProjection(s.history)
}

func (s *Session) restoreSessionSkills(meta *schema.SessionMeta, env execenv.ExecutionEnvironment) error {
	if meta.Skills != nil {
		var drop func(schema.SkillDeliveryObligation) bool
		if le, ok := env.(*execenv.LocalExecutionEnvironment); !ok || le.AppsDir() == "" {
			// Retrying a pending delivery would announce the unavailable guide.
			drop = func(obligation schema.SkillDeliveryObligation) bool {
				return obligation.Identity.Name == conversation.AppsSkillName
			}
		}
		s.skills.RestoreLifecycle(meta.Skills, drop)
		s.pinnedNoteGen = meta.Skills.PinnedNoteGen
	}
	// Resume a persisted compaction operation: an unpublished forced operation
	// re-arms its round-tail trigger; automatic state restores its elicitation
	// latch through the persisted record itself; a published operation is
	// delivery-only. Restart is not cancellation, and a legacy session without
	// lifecycle metadata resumes with fresh state (no history backfill).
	if err := s.resumeSkillCompaction(context.Background()); err != nil {
		return fmt.Errorf("resume skill compaction: %w", err)
	}
	return nil
}

func (s *Session) restoreSessionMetadata(meta *schema.SessionMeta, restoreCfg *RestoreSessionConfig) {
	// Preserve the saved launch origin across resume; new sessions leave it empty.
	s.origin = meta.Origin

	s.restoreDurableClientMutationQueues()
	// Seed the published committed cut from the restored store: readers must
	// see the restored notes (and the mutation store's canonical human note)
	// without waiting for the next mutation to publish.
	s.seedCommittedNotes()

	// ask_user root-only gating (spec §7.1): a bare `serve --resume
	// <delegate-id>` restores with an empty spawn carrier (spawn is json:"-",
	// never persisted), so cfg.spawn.parentSessionID alone would miss it.
	// Derive subagent-ness from the persisted meta flag before
	// initSessionState builds the tool registry.
	s.restoredMetaIsSubagent = meta.IsSubagent
	// The spawn parent travels with the flag: Meta() rewrites both on every
	// autosave, and the hub reads them as a pair.
	s.restoredMetaParentSessionID = meta.ParentSessionID
	// A delegate resumed on its own keeps its scratch in its root's tree, and
	// Meta() keeps recording that root for the next resume.
	if restoreCfg.spawn.parentSessionID == "" {
		if root := meta.RestoredScratchTreeRoot(); root != meta.ID {
			s.restoredScratchTreeRoot = root
		}
	}
}

func (s *Session) resumeRestoredWorktree(meta *schema.SessionMeta) (execenv.ExecutionEnvironment, error) {
	if err := s.resumeWorktreeReentry(*meta); err != nil {
		return nil, err
	}
	if st := s.envTracker.State(); st.HasSent && s.currentEnv().WorkingDirectory() != st.Last.Cwd {
		s.armEnvContext()
	}
	return s.env, nil
}

func (s *Session) prepareRestoredFallbackPrompts(meta *schema.SessionMeta, modelChanged, persistFallbackPrompt bool) {
	// meta is the only place a header that carries no prompt can record the one
	// this session renders, so a later restore does not re-render from live inputs.
	s.persistFallbackPrompt = persistFallbackPrompt
	s.savedFallbackPrompt = schema.ValidSavedSystemPrompt(meta.LaunchSystemPrompt)
	// A resume that starts the session on a different model than it persisted
	// re-decides the saved fallback list the way a mid-session switch does:
	// entries that no longer validate against the picked profile drop per
	// entry, before initSessionState's all-or-nothing check can strand a valid
	// pick. An ordinary resume revalidates nothing and keeps the strict check.
	if modelChanged && s.savedModelFallbacks {
		s.mu.Lock()
		dropped := s.revalidateModelFallbacksLocked()
		s.lastDroppedModelFallbacks = dropped
		s.mu.Unlock()
		if len(dropped) > 0 {
			// The live switch warns the same names in its marker turn; a
			// restore writes no marker, so the warning is the user-visible
			// line naming what the pick removed.
			s.emit(events.WarningData{Message: fmt.Sprintf("the resumed model dropped %s from the saved model fallbacks", strings.Join(dropped, ", "))})
		}
	}
}

func (s *Session) restoreContextUsage(meta *schema.SessionMeta) {
	// Seed the persisted measurement only when this resume restored the target
	// that produced it and the history still holds the measured prefix. A meta
	// written before the measured length existed has no prefix to check, and its
	// count is not trusted rather than charged to the restored history's length.
	if s.contextMgr != nil && meta.LastInputMeasuredLen != nil {
		s.contextMgr.RestoreInputMeasurement(meta.LastInputTokens, *meta.LastInputMeasuredLen, meta.LastInputAnchor, meta.LastInputTarget, s.history)
	}

	// Seed persisted cumulative token totals before the first autosave can
	// overwrite them (WS2 K2 regression).
	if s.contextMgr != nil {
		s.contextMgr.SetCumulativeUsage(usageFromCumulative(&meta.CumulativeUsage))
	}
}

func (s *Session) attachRestoredTranscript(meta *schema.SessionMeta, resumeTranscript **transcript.Writer, failures *transcript.FailureCounter, transcriptEntries *transcript.Entries) (*transcript.Writer, error) {
	var tw *transcript.Writer
	if s.stateDir != "" {
		tw = *resumeTranscript
		if tw == nil {
			var twErr error
			tw, twErr = s.createTranscript("restore_new_transcript", s.transcriptHeader(meta.CreatedAt))
			if twErr != nil {
				return nil, fmt.Errorf("create transcript for resume: %w", twErr)
			}
			*resumeTranscript = tw
		}
		if tw != nil {
			tw.SyncInterval = 1 * time.Second
			// Seed the running failure count from the transcript this resume
			// just read, bounded to the session's OWN span (a fork child's
			// inherited prefix carries the parent's failures). Without the seed
			// the live figure would restart at zero every daemon restart and
			// report a session-scale "clean" for a run that was not.
			tw.ContinueFailures(failures, transcriptEntries.Retained())
		}
	}
	s.attachTranscript(tw, transcriptEntries)
	if observe := s.cfg.testOnly.restoredTranscriptAttached; observe != nil {
		observe(s)
	}
	return tw, nil
}

func (s *Session) replayRestoredTranscript(tw *transcript.Writer, transcriptEntries *transcript.Entries) (*transcript.Entries, error) {
	// readAppended reads what a restore-time replay appended to the transcript,
	// so later restore steps (crash closure, skill reconciliation, delegate
	// attention rearm, and SessionStart TranscriptEntries) see the full file.
	readAppended := func(reason string) error {
		if transcriptEntries == nil {
			transcriptEntries = transcript.EntriesOf(nil)
		}
		appended, err := transcriptview.OpenTranscriptFileAt(transcriptPath(s.stateDir, s.id), s.stateDir, transcriptEntries.End())
		if err == nil {
			err = transcriptEntries.ReadAppended(appended)
			_ = appended.Close()
		}
		if err != nil {
			return fmt.Errorf("refresh transcript after %s: %w", reason, err)
		}
		return nil
	}
	// An execution the crashed process left open ended when it died: record
	// it interrupted, unless recovery is about to run it again.
	warnUnclosed := func(err error) {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: err.Error()})
	}
	if tw != nil && s.closeCrashedExecutions(transcriptEntries.All(), warnUnclosed) {
		if err := readAppended("closing crashed executions"); err != nil {
			return nil, err
		}
	}
	s.delegateDeliveryMu.Lock()
	hadPendingDelegateDeliveries := len(s.pendingDelegateDeliveries) != 0
	s.delegateDeliveryMu.Unlock()
	if err := s.flushPendingDelegateDeliveries(); err != nil {
		return nil, fmt.Errorf("replay delegate deliveries: %w", err)
	}
	if tw != nil && hadPendingDelegateDeliveries {
		if err := readAppended("delegate delivery replay"); err != nil {
			return nil, err
		}
	}
	// Client-mutation failure recovery appends the turns the crashed process
	// never got to write (recordClientMutationFailure's user and failure
	// turns, plus the environment-context turn that can precede the user
	// one inside the same !items.User block). The interrupt recovery writes
	// nothing — it only terminalizes the journal fence — so only the failure
	// path can append. Restored history and the durable identity index stay
	// on the pre-recovery list on purpose: the recovered turns enter
	// s.history directly (recordClientMutationFailure appends them itself).
	if err := s.recoverClientMutationFailures(false); err != nil {
		return nil, fmt.Errorf("recover client mutation failures: %w", err)
	}
	if err := s.recoverClientMutationInterrupt(); err != nil {
		return nil, fmt.Errorf("recover client mutation interrupt: %w", err)
	}
	// An execution left open for work the recovery just retired unrun is over.
	closedAbandoned := s.closeAbandonedExecutions(warnUnclosed)
	clientMutationRecoveryAppended := s.admission.RecoveryAppendedTurn() || closedAbandoned
	if tw != nil && clientMutationRecoveryAppended {
		if err := readAppended("client mutation recovery"); err != nil {
			return nil, err
		}
	}
	// Re-drive user skill selections whose durable typed input record
	// survived but whose admission did not (a metadata save failure or a
	// crash between the input turn and the obligation persist). It runs over
	// ALL decoded entries — after the catalog is discovered and the
	// transcript is attached, before the delegate attention rearm folds the
	// final entry list — and never repeats a covered invocation.
	if s.reconcilePendingSkillSelections(context.Background(), transcriptEntries.All()) && tw != nil {
		if err := readAppended("skill selection reconciliation"); err != nil {
			return nil, err
		}
	}
	// Run the attention rearm after every restore-time transcript append so
	// the fold sees the same final entry list the file holds.
	if err := s.rearmRootDelegateAttentionFromTranscript(transcriptEntries); err != nil {
		return nil, fmt.Errorf("rearm root delegate attention: %w", err)
	}
	return transcriptEntries, nil
}

func (s *Session) runPostInitRestoreSideEffects(jm *jobManager, restoreCfg *RestoreSessionConfig) error {
	if !restoreCfg.deferRestoreSideEffects {
		if err := s.restoreSideEffect("retry_watch_sends", jm.retryRestoredPendingWatchSends); err != nil {
			return fmt.Errorf("watch send retry: %w", err)
		}
		if err := s.restoreSideEffect("arm_notifications", jm.armPendingTerminalNotifications); err != nil {
			return fmt.Errorf("job notifications: %w", err)
		}
		if err := s.restoreSideEffect("recover_notifications", jm.recoverForwardedPendingNotifications); err != nil {
			return fmt.Errorf("nested job notifications: %w", err)
		}
	}
	return nil
}

func (s *Session) restoreDerivedSessionState(meta *schema.SessionMeta, divergenceTurn int, transcriptEntries *transcript.Entries, restoreCfg *RestoreSessionConfig) {
	// Only an unanswered ask can restore awaiting. The divergence scopes
	// steering provenance to this session's own turns, never its inherited prefix.
	steeringProvenance := conversation.ClientMutationSteeringOrigins(s.clientMutations)
	restoredState, restoredAskPending, isAskRound := admission.DeriveRestoredState(s.history, divergenceTurn, steeringProvenance)
	// Only a turn that accepted send_and_await_answer (and no later reply)
	// restores the answer pause; it shares SessionAwaiting with an ask round.
	// Read from the full durable transcript so compaction can reclaim later
	// quiet wakes without losing the paused turn identity.
	awaitingAnswer, awaitingAnswerTurnID := admission.DeriveRestoredAwaitingAnswer(transcriptEntries, conversation.CommunicateToolMatcher(s.resultToolName()), meta.DivergenceTurn, steeringProvenance)
	if awaitingAnswer {
		restoredState = SessionAwaiting
	}
	if isAskRound && len(restoredAskPending) == 0 {
		s.emit(events.WarningData{Message: "restore: found a pending ask_user round but could not parse any of its questions; the pending-ask holds will not apply this session"})
	}
	s.mu.Lock()
	s.state = restoredState
	// replace also clears live call arguments: a freshly
	// constructed session already has none, but this keeps every
	// replacement of pending questions routed through the one owner that
	// maintains the invariant, restore included.
	s.questions.Replace(restoredAskPending)
	s.questions.SetAwaitingAnswer(awaitingAnswer, awaitingAnswerTurnID)
	s.syncIdleBlockedLocked()
	s.hookStoppedInput = restoreCfg.spawn.parentSessionID == "" && endsWithStoppedPrompt(transcriptEntries)
	// The wake for news that the stopped prompt holds back was turned away. It goes
	// out again behind the next input, also when the turn of that input fails.
	s.notifyWakeRefused = s.hookStoppedInput
	s.mu.Unlock()
}

func (s *Session) emitRestoredSessionStart(profile *provider.Profile, promptSources []promptSource, transcriptEntries *transcript.Entries) {
	s.emitSessionStartEnvelope(events.SessionStartData{
		Profile:           profile.ID(),
		Model:             profile.Model(),
		Restored:          true,
		Turns:             s.modelResponses,
		LastInputTokens:   s.contextMgr.LastInputTokens(),
		ContextWindowSize: profile.ContextWindowSize(),
		State:             s.WireState(),
		// TranscriptEntries is the exact count OpenWriterForRestore validated
		// above, from the same transcript file and the same entry-by-entry scan
		// internal/apptranscript's reload path counts by (kata eptj) — not
		// s.modelResponses, which undercounts whenever a non-model-response
		// entry (e.g. a durable steering reminder) was ever appended.
		TranscriptEntries: transcriptEntries.Len(),
	}, promptSources)
}

func (s *Session) finishRestoredSessionStart(restoreCfg *RestoreSessionConfig, modelChanged bool, meta *schema.SessionMeta) {
	if !restoreCfg.deferRestoreSideEffects {
		// Re-lock this session's own undisposed isolation lanes (spec §P3 resume
		// re-lock). A clean close unlocked its KEPT lanes; leaving them unlocked
		// would expose them to another session's P3 residue sweep. This is a
		// post-init step because it enumerates owned lanes from the jobstore (which
		// exists only now); resumeWorktreeReentry runs pre-init and cannot host it.
		// Any re-lock failure is queued for one retry — via the P3 open timer armed
		// just below (top-level) or a dedicated one-shot (subagent coordinator).
		s.resumeReLockOwnLanes()
		// Arm the P3 residue-collection open pass for a restored top-level session
		// (spec §P3). Deferred reconstructions (nested delegate restore) are never
		// top-level, so they never run P3; arming only on the real-side-effects
		// path keeps that guarantee explicit.
		s.armLaneResidueSweepTimer()
		if modelChanged {
			// The fold acknowledges the pick when this restore reports ready,
			// so the picked model must already be on disk: a daemon that dies
			// before the next periodic save would otherwise silently revert an
			// acknowledged choice on the next resume. The live setter's switch
			// already flushes meta on commit; the restore earns the same
			// durability.
			s.maybeAutoSave()
		}
		// The transcript header of a role- or plugin-changing fork records no
		// prompt, so the session meta is the only place a reader can find the one this
		// session launched with. Persist a freshly rendered one now, before the
		// restored session is exposed: a history index opened on the first read
		// computes its prelude once, at open, so a periodic or first-turn save
		// would arrive too late for that handle.
		if s.persistFallbackPrompt && s.systemPromptFrozen && s.cachedSystemPrompt != meta.LaunchSystemPrompt {
			s.maybeAutoSave()
		}
	}
}

// cacheReadPtr converts a persisted CumulativeUsage cache-read count back to
// the llm.Usage optional-pointer form: zero means "the provider didn't report
// a cache read" (nil), matching llm.Usage's own nil-means-unreported convention.
func cacheReadPtr(n int64) *int {
	if n == 0 {
		return nil
	}
	v := int(n)
	return &v
}

// reconcileCodeWorkspaceFromTranscript scans ALL raw decoded transcript entries
// (including pre-compaction entries) to promote code_workspace/head.json to the
// latest committed Turn.CodeCalls workspace_gen_id on startup.
func (s *Session) reconcileCodeWorkspaceFromTranscript(entries iter.Seq2[int, transcript.Entry]) {
	lastGenID, lastManifest := conversation.LatestCommittedWorkspace(entries)
	if lastGenID == "" {
		return
	}
	if err := s.codeMode.ReconcileWorkspace(lastGenID, lastManifest); err != nil {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
			Source:  "evener",
			Code:    "code_workspace_restore_failed",
			Message: fmt.Sprintf("restore: code workspace generation %s could not be promoted: %v", lastGenID, err),
		})
	}
}

func (s *Session) runDeferredRestoreSideEffects() error {
	if s == nil || s.jobManager == nil {
		return nil
	}
	// Restoring the job manager ended the watches the released runtime left
	// registered. Every caller has installed this runtime by now, so a read made
	// on the invalidation shows them ended. Publish before reconcile can fail.
	s.jobManager.publishRestoredWatchActivity()
	if err := s.restoreSideEffect("reconcile_lost_jobs", s.jobManager.reconcileLostJobs); err != nil {
		return fmt.Errorf("job reconcile: %w", err)
	}
	if err := s.restoreSideEffect("recover_terminal", s.jobManager.recoverForwardedTerminalEvents); err != nil {
		return fmt.Errorf("nested job recovery: %w", err)
	}
	// After the reconcile, so a target lost with the runtime is already terminal
	// when its watch's end notice names the outcome.
	if err := s.restoreSideEffect("watch_end_notices", s.jobManager.noticeUnrestoredWatchEnds); err != nil {
		return fmt.Errorf("watch end notices: %w", err)
	}
	if err := s.restoreSideEffect("retry_watch_sends", s.jobManager.retryRestoredPendingWatchSends); err != nil {
		return fmt.Errorf("watch send retry: %w", err)
	}
	if err := s.restoreSideEffect("arm_notifications", s.jobManager.armPendingTerminalNotifications); err != nil {
		return fmt.Errorf("job notifications: %w", err)
	}
	if err := s.restoreSideEffect("recover_notifications", s.jobManager.recoverForwardedPendingNotifications); err != nil {
		return fmt.Errorf("nested job notifications: %w", err)
	}
	s.runPendingSessionStartHooksForRestoreSideEffects(context.Background())
	return nil
}

// AsideSession creates a new session branched from a parent session at its
// tip: the child's transcript is a complete copy of the parent's, with no
// divergent edit. The child inherits the parent's profile, model, and config
// (sandbox mode, tool allowances — everything persisted in the session meta),
// records the parent in its lineage, and gets its own fresh session ID, so it
// runs as a side thread of the main session. The parent's transcript and meta
// are left untouched.
//
// Use case: asking a distracting question about the main session without
// derailing it — the user asks in the aside thread while the parent continues.
func AsideSession(stateDir, parentID string, opts ...ForkOption) (string, error) {
	return branch.Aside(afero.NewOsFs(), stateDir, parentID, nil, forkOptionsFrom(opts))
}

// AsideSessionWithConfig creates a full-tip child with config already selected
// for that child. The final snapshot is supplied to the child writer before its
// transcript and metadata are published, so a restart cannot observe a stale
// source selection. Options configure the child ID and model like other forks.
func AsideSessionWithConfig(stateDir, parentID string, config schema.ConfigSnapshot, opts ...ForkOption) (string, error) {
	// Snapshot inheritance requires an absolute state root, so a relative --state-dir resolves here.
	stateDir = schema.CanonicalStateDir(stateDir)
	return branch.Aside(afero.NewOsFs(), stateDir, parentID, &config, forkOptionsFrom(opts))
}

// PrepareAsideLaunch publishes an aside under the caller's reserved child ID.
// Keep the reservation through launch or rollback. The returned rollback only
// removes this fork's unchanged output.
func PrepareAsideLaunch(stateDir, parentID, childID string, config schema.ConfigSnapshot) (func() error, error) {
	return branch.PrepareAsideLaunch(stateDir, parentID, childID, config)
}

// ForkOption configures optional overrides when branching a session via
// ForkSession, ForkSessionAtUserTurn, AsideSession, or AsideSessionWithConfig.
type ForkOption func(*forkOptions)

type forkOptions branch.Options

// WithForkChildID creates the child under an ID the caller chose, so that a
// caller interrupted here can tell afterwards whether this child was finished:
// it is once its session meta exists. A retry can finish a verified partial
// copy. It never overwrites a finished child or another owner's output.
func WithForkChildID(id string) ForkOption {
	return func(o *forkOptions) {
		o.ChildID = id
	}
}

// WithForkModel overrides the child session's persisted provider profile and
// model instead of inheriting the parent's.
func WithForkModel(profileID, model string) ForkOption {
	return func(o *forkOptions) {
		o.ModelOverride = &branch.ModelOverride{ProfileID: profileID, Model: model}
	}
}

// The branch owner validates the resolved overrides.
func forkOptionsFrom(opts []ForkOption) branch.Options {
	var resolved forkOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&resolved)
		}
	}
	return branch.Options(resolved)
}

// ErrDivergencePositionOutOfRange indicates a divergenceTurn that names no
// entry in the parent transcript: less than 1, or beyond the entry count.
// The hub maps it to appwire.InvalidParams rather than an internal error, so
// a client can tell "you named a bad item" apart from a hub failure.
var ErrDivergencePositionOutOfRange = branch.ErrDivergencePositionOutOfRange

// ErrDivergencePositionNotUserInput indicates the entry at divergenceTurn is
// not a USER_INPUT entry, so no fork can diverge there. Mapped to
// appwire.InvalidParams for the same reason as ErrDivergencePositionOutOfRange.
var ErrDivergencePositionNotUserInput = branch.ErrDivergencePositionNotUserInput

// ForkSession creates a new session branched from a parent session at a given divergence turn.
//
// divergenceTurn is a 1-based index into the parent's full entry list (all turns, not
// just USER_INPUT). It copies the first (divergenceTurn-1) entries into a new child
// transcript, then appends the edited message as a new USER_INPUT turn at position
// divergenceTurn; the entry it replaces must itself be a USER_INPUT turn. The child gets
// its own fresh session ID and metadata pointing back to the parent.
//
// If parentForkLabel is non-empty, the parent's meta is updated with that label so the
// parent branch can be identified in session listings.
func ForkSession(stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, opts ...ForkOption) (string, error) {
	return branch.Fork(afero.NewOsFs(), stateDir, parentID, divergenceTurn, editedMessage, parentForkLabel, forkOptionsFrom(opts))
}

// ForkSessionAtUserTurn creates a new session branched from a parent session at a
// given divergence turn WITHOUT appending a replacement message (issue #42).
//
// divergenceTurn is a 1-based index into the parent's full entry list (all turns,
// not just USER_INPUT) and must point at a USER_INPUT turn. The child transcript
// contains only the entries BEFORE that turn, so opening the fork never auto-runs
// anything: the original text of the diverging user message is returned to the
// caller, which hands it back to the user for editing and explicit submission.
//
// If parentForkLabel is non-empty, the parent's meta is updated with that label so
// the parent branch can be identified in session listings.
func ForkSessionAtUserTurn(stateDir, parentID string, divergenceTurn int, parentForkLabel string, opts ...ForkOption) (childID, originalInput string, err error) {
	return branch.ForkAtUserTurn(afero.NewOsFs(), stateDir, parentID, divergenceTurn, parentForkLabel, forkOptionsFrom(opts))
}

// ForkOriginalInput returns the user text at a parent session's divergence
// turn, as ForkSessionAtUserTurn returned it when it made the fork.
func ForkOriginalInput(stateDir, parentID string, divergenceTurn int) (string, error) {
	return branch.OriginalInput(stateDir, parentID, divergenceTurn)
}
