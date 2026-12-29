package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/installid"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// BuildVersion is recorded in each session's metadata (SessionMeta.BuildVersion).
// It defaults to "dev"; an embedding application sets it to its build version at
// startup (the evener binaries set it from the linker-stamped build info). Kept as
// a package-level setting because it is a per-process constant — the same value
// for every session in a run — mirroring openai.ClientVersion in the llm module.
var BuildVersion = "dev"

// testSpeedIO reports whether NewSession/RestoreSession should skip the
// fsync-bearing I/O paths (jobstore append fsync, transcript header fsync,
// on-disk installation-ID persistence) that every construction pays for but
// that only crash-durability tests actually exercise. testing.Testing()
// reports true only inside a binary built by `go test`, so production
// callers (never built that way) are unaffected; cfg.ForceRealIO (exported,
// for a black-box/live test in another package) or its package-internal
// twin cfg.testOnly.forceRealIO lets a test whose own subject IS that I/O
// cost (BenchmarkNewSession) opt back into the production path.
func testSpeedIO(cfg SessionConfig) bool {
	return testing.Testing() && !cfg.ForceRealIO && !cfg.testOnly.forceRealIO
}

// resolveInstallationID loads or creates the installation ID for stateDir.
// Under testSpeedIO it uses an in-memory afero.Fs, whose Sync() is a no-op —
// eliminating the two fsyncs LoadOrCreateInstallationID pays on first touch
// of a fresh stateDir — at the cost of generating a fresh ID per Session
// construction rather than persisting one on disk. No agent-package test
// asserts installation-ID stability across restore (only that the client
// metadata key is present and non-empty), so this is safe under testSpeedIO.
func resolveInstallationID(cfg SessionConfig, stateDir string) string {
	if testSpeedIO(cfg) {
		return installid.LoadOrCreateInstallationIDWithFS(afero.NewMemMapFs(), stateDir)
	}
	return installid.LoadOrCreateInstallationID(stateDir)
}

// canonicalStateDir anchors a relative --state-dir to the process working
// directory at session construction and resolves it to its physical path: a
// state dir reached through a symlink keeps that component in an Abs-only
// resolution, and the sandbox's file tools refuse symlinked ancestors on some
// hosts (macOS's /tmp, /var), which would turn a path the session records —
// attachment paths named to the model, transcript locations — into a
// deterministic refusal for a later reader whose working directory differs.
// Empty means "no state directory" and stays empty. A path that does not
// resolve — most commonly a state dir that has not been created yet —
// resolves its deepest existing ancestor instead, with the missing tail
// joined back unchanged, so a fresh state dir behind a symlinked parent
// records the physical path it will occupy rather than the symlinked form.
func canonicalStateDir(dir string) string {
	if dir == "" {
		return dir
	}
	// Anchor relative paths BEFORE resolving anything —
	// anchorRelativeStateDir carries the platform-aware anchoring
	// rationale — then walk the components top-down, resolving
	// symlinks as they accumulate so ".." pops the resolved parent. The
	// walk ends at the first component that does not exist, joining the
	// missing tail back unchanged, and always terminates: the root
	// resolves.
	if filepath.IsAbs(dir) {
		return resolveStatePathComponents(dir)
	}
	anchored, ok := anchorRelativeStateDir(dir)
	if !ok {
		// No faithful anchor is available; the cleaning Abs is the
		// best remaining answer.
		abs, aerr := filepath.Abs(dir)
		if aerr != nil {
			return dir
		}
		return resolveStatePathComponents(abs)
	}
	return resolveStatePathComponents(anchored)
}

// anchorRelativeStateDir anchors a relative --state-dir for the
// component walk. The platform split is a runtime check, not
// per-platform files: this package's top-level production files must
// stay loadable on every GOOS, because the dormancy inventory requires
// packages.Load to admit them all
// (TestDelegateControllerProductionIntegrationMatchesInventory).
//
// Windows routes only its volume-bearing input classes through
// filepath.Abs, which delegates to syscall.FullPath (GetFullPathName):
// drive-relative (C:state) belongs to the current directory of its own
// drive and volume-root (\state) to the current drive's root, so
// concatenating the process cwd corrupts C:state into D:\cwd\C:state.
// GetFullPathName folds ".." lexically, an unavoidable trade for those
// classes, whose per-drive anchoring nothing else provides. Plain
// relative Windows inputs must NOT go through it: they fall through to
// the raw cwd anchoring below, which keeps ".." raw for the component
// walk to pop against a symlink or junction's physical parent.
//
// Every other input anchors through the RAW process cwd without
// cleaning: anchoring through filepath.Abs can preserve a lexical
// symlinked working directory, because os.Getwd prefers PWD whenever
// it matches ".", so a shell that cd'd through a symlink hands us the
// lexical form — the walk physicalizes it either way. Abs would also
// Clean ".." lexically, which is wrong across a symlink: the kernel
// resolves `link/../state` against the physical parent of link's
// target, while Clean folds it to link's lexical parent. Concatenation
// keeps every component raw so the walk can pop ".." against the
// resolved parent. On Getwd failure no faithful anchor is available;
// the caller falls back to the cleaning Abs.
func anchorRelativeStateDir(dir string) (string, bool) {
	if runtime.GOOS == "windows" && (filepath.VolumeName(dir) != "" || (len(dir) > 0 && os.IsPathSeparator(dir[0]))) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return dir, false
		}
		return abs, true
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	return cwd + string(filepath.Separator) + dir, true
}

// resolveStatePathComponents walks an absolute path component by component,
// resolving each existing component's symlinks before the next is applied,
// so ".." pops the physical parent the kernel would choose. The first
// component that does not exist ends the walk with the remaining tail joined
// back unchanged; a component that exists but will not resolve (e.g. a
// permission failure mid-walk) stays lexical and the walk continues.
func resolveStatePathComponents(abs string) string {
	sep := string(filepath.Separator)
	vol := filepath.VolumeName(abs)
	root := filepath.Join(vol, sep)
	rest := strings.TrimPrefix(strings.TrimPrefix(abs, vol), sep)
	if rest == "" {
		return root
	}
	resolved := root
	parts := strings.Split(rest, sep)
	for i, comp := range parts {
		switch comp {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		candidate := filepath.Join(resolved, comp)
		if target, lerr := filepath.EvalSymlinks(candidate); lerr == nil {
			resolved = target
			continue
		}
		if _, serr := os.Lstat(candidate); serr != nil {
			return filepath.Join(append([]string{resolved}, parts[i:]...)...)
		}
		resolved = candidate
	}
	return resolved
}

// escapeHistoryWithSessionProvenance escapes a restored history for the model
// copy. Turns before the session's divergence point came from a parent, whose
// journal this session does not hold -- and a child mutation may reuse a parent's
// client mutation id -- so they are decided by their own kinds and the write-path
// text shape alone; only the turns the session itself created consult the
// provenance its journal persists. divergenceTurn is expressed in the units of
// the history being escaped, not the transcript's (see the caller's shift), so a
// compacted fork keeps its own turns' provenance.
func escapeHistoryWithSessionProvenance(history []schema.Turn, divergenceTurn int, origins map[string]steeringOrigin) []schema.Turn {
	inherited := steeringOriginBoundary(divergenceTurn, len(history))
	out := escapeNotesHistoryTurns(history[:inherited], nil)
	return append(out, escapeNotesHistoryTurns(history[inherited:], origins)...)
}

// escapeInheritedHistory escapes a forked session's inherited prefix for the
// model copy. No journal is in reach, and that is deliberate: the prefix belongs
// to the parent's session, whose records the child's journal does not hold -- and
// a child mutation may reuse a parent's client mutation id -- so a child record
// must never decide what an inherited turn was. The prefix is decided by its own
// kinds and the write-path text shape alone.
func escapeInheritedHistory(inherited []transcript.Entry) []schema.Turn {
	return escapeInheritedHistoryWithLimits(inherited, nil, nil)
}

func escapeInheritedHistoryWithLimits(inherited []transcript.Entry, limits map[string]schema.ToolOutputLimit, store artifactStore) []schema.Turn {
	entries := transcript.EntriesOf(inherited)
	superseded := supersededDelegateAttentionIDs(entries)
	turns, insertions := resumeHistoryIndexedWithSuperseded(entries, superseded)
	turns = escapeNotesHistoryTurns(turns, nil)
	return foldTranscriptGrepResults(turns, entries, superseded, insertions, true, limits, store)
}

// initEnvContext constructs the session's environment-context collector and
// tracker (agent/envctx), seeding the tracker from persisted (nil on
// a fresh session; meta.EnvContext on resume, itself possibly nil for a
// session that predates this feature or never emitted a block). Requires s.cfg
// and s.env to already be set. Called once, before any turn is processed:
// NewSession right after its struct literal, RestoreSessionFromMetaWithConfig
// the same.
func (s *Session) initEnvContext(persisted *envctx.State) {
	probes := envctx.DefaultProbes()
	if s.cfg.testOnly.envProbes != nil {
		probes = *s.cfg.testOnly.envProbes
	} else {
		probes.GitBranch = func(cwd string) string {
			// Mirrors initSessionState's own skipGitSnapshot gate around
			// snapshotGit: tests below the git-snapshot layer must not shell
			// out here either, and this probe runs on every user turn (unlike
			// snapshotGit, which runs once at session launch), so honoring the
			// same knob matters more, not less.
			if s.cfg.testOnly.skipGitSnapshot {
				return ""
			}
			return snapshotGitBranch(s.currentEnv(), cwd)
		}
	}
	s.envCollector = envctx.NewCollector(probes)
	st := envctx.State{}
	if persisted != nil {
		st = *persisted
		seeded := st
		s.envContextState = &seeded
	}
	s.envTracker = envctx.NewTracker(st)
}

// selectStrategy creates the appropriate contextmgr.Strategy from config.
func selectStrategy(cfg SessionConfig, cm *contextmgr.Manager, sess *Session) (contextmgr.Strategy, error) {
	if cfg.testOnly.contextStrategyOverride != nil {
		return cfg.testOnly.contextStrategyOverride, nil
	}
	host := &ctxHost{sess}
	switch cfg.ContextStrategy {
	case "", "compact":
		return contextmgr.NewCompactStrategy(cm), nil
	case "recall":
		// "recall" is retained as an alias for "compact" so existing configs
		// keep working; the recall tool itself was superseded by the
		// read_transcript / find_session_transcripts tools.
		return contextmgr.NewCompactStrategy(cm), nil
	case "session-log":
		return contextmgr.NewSessionLogStrategy(cm, host)
	case "ooda":
		return contextmgr.NewOODAStrategy(cm, host)
	default:
		return nil, fmt.Errorf("unknown context strategy: %q", cfg.ContextStrategy)
	}
}

// requireSessionDeps rejects the nil collaborators every session constructor
// needs before it touches any of them.
func requireSessionDeps(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment) error {
	if client == nil {
		return errors.New("llm client is nil")
	}
	if profile == nil {
		return errors.New("profile is nil")
	}
	if env == nil {
		return errors.New("execution environment is nil")
	}
	return nil
}

// bindSpawnCounters returns the delegation allowance and tree-wide counters a
// session starts with and mirrors the counters onto cfg.spawn, so
// s.cfg.spawn.treeCounter always reflects the live counter. Root sessions
// derive their allowance from the resolved MaxSubagentDepth and mint the
// counters; children inherit the spawn carrier's.
// prepareSubagentRun threads the pointers to children via subCfg := s.cfg, so
// the mirror is what carries the root's minted counters down the tree.
func (cfg *SessionConfig) bindSpawnCounters() (delegationAllowance int, tc, dc *treeCounter) {
	delegationAllowance = cfg.spawn.delegationAllowance
	tc = cfg.spawn.treeCounter
	dc = cfg.spawn.driveCounter
	if cfg.spawn.parentSessionID == "" {
		delegationAllowance = cfg.MaxSubagentDepth
		tc = newTreeCounter(int64(cfg.MaxConcurrentDelegateTurns))
		dc = newTreeCounter(defaultMaxConcurrentDriveTurns)
	}
	cfg.spawn.treeCounter = tc
	cfg.spawn.driveCounter = dc
	return delegationAllowance, tc, dc
}

// bindJobActivityClock returns the clock ordering this session's job
// activity and mirrors it onto cfg.spawn. A root session without a carried
// clock starts a new tree, so it mints one for sessionID; a child keeps the
// carrier's.
func (cfg *SessionConfig) bindJobActivityClock(sessionID string) *jobActivityClock {
	clock := cfg.spawn.jobActivityClock
	if cfg.spawn.parentSessionID == "" && clock == nil {
		clock = newJobActivityClock(sessionID)
	}
	cfg.spawn.jobActivityClock = clock
	return clock
}

// wireJobManager connects a job manager to this session. It leaves jm.enqueue
// to the caller: NewSession hands the hook to the constructor, while restore
// installs it only after the session's queues are reloaded.
func (s *Session) wireJobManager(jm *jobManager) {
	jm.forward = s.cfg.spawn.forwardJobEvent
	jm.parentDelegateID = s.cfg.spawn.parentDelegateID
	jm.consume = s.consumeJobNotification
	jm.holdWake = s.holdJobNotificationWake
	jm.notifySystem = s.routeSystemNotification
	jm.watchAttention = s.routeStableWatchAttention
	jm.wake = s.notify
	jm.emit = s.emitWithJobTreeRevision
	jm.currentProvenance = s.activeCausalProvenance
	jm.clock = s.clock
	jm.now = s.clock.Now
	jm.delegateController = s.delegateController
	jm.retirementOwner = s
	s.jobManager = jm
}

// transcriptHeader is the header of a transcript this session creates.
func (s *Session) transcriptHeader(createdAt time.Time) transcript.Header {
	var prompt string // a failed render leaves prose in the cache, not a prompt
	if s.systemPromptFrozen {
		prompt = s.cachedSystemPrompt
	}
	return transcript.Header{
		SessionID:        s.id,
		ParentSessionID:  s.cfg.spawn.parentSessionID,
		ParentToolCallID: s.cfg.spawn.parentToolCallID,
		Task:             s.cfg.spawn.subagentTask,
		CreatedAt:        createdAt,
		ProfileID:        s.profile.ID(),
		Model:            s.profile.Model(),
		WorkingDir:       s.envInfo.WorkingDir,
		Depth:            s.cfg.spawn.depth,
		BuildVersion:     BuildVersion,
		SystemPrompt:     prompt,
	}
}

// createTranscript creates this session's transcript file, failing at the
// named init fault point when a test injects one.
func (s *Session) createTranscript(faultPoint string, hdr transcript.Header) (*transcript.Writer, error) {
	if fault := s.sessionInitFault(faultPoint); fault != nil {
		return nil, fault
	}
	tpath := schema.SessionTranscriptPath(s.stateDir, s.id)
	if testSpeedIO(s.cfg) {
		return transcript.NewWriterNoSync(tpath, hdr)
	}
	return transcript.NewWriter(tpath, hdr)
}

// createNewTranscript creates the transcript of a session that begins with hdr.
func (s *Session) createNewTranscript(hdr transcript.Header) (*transcript.Writer, error) {
	w, err := s.createTranscript("new_transcript", hdr)
	if err != nil {
		return nil, err
	}
	w.SyncInterval = 1 * time.Second
	// Only this session's own turns count as failures; a forked delegate's
	// inherited prefix belongs to its parent.
	w.TrackFailures(nil, s.fork.divergence)
	return w, nil
}

// installContextStrategy selects the configured context strategy and registers
// the tools it provides.
func (s *Session) installContextStrategy() error {
	if percent := s.cfg.CompactAtPercent; percent > 0 {
		s.contextMgr.SetExplicitCompactAt(float64(percent) / 100)
		// Both the session percent and the model row are set and differ: the
		// lower one wins, and the session says so once at startup instead of
		// dropping the loser silently (issue #9362). It buffers until
		// SESSION_START like every other construction-time diagnostic.
		if override, ok := s.contextMgr.CompactionOverrideFor(s.profile); ok {
			s.pendingCompactionWarnings = append(s.pendingCompactionWarnings, override.Warning())
		}
	}
	contextmgr.ApplyThresholdScale(s.contextMgr, s.cfg.testOnly.compactionThresholdScale)
	s.contextMgr.OnCompactionTurn = s.handleCompactionTurn
	strategy, err := selectStrategy(s.cfg, s.contextMgr, s)
	if err != nil {
		return err
	}
	s.strategy = strategy
	if s.strategy != nil {
		for _, tool := range s.strategy.Tools() {
			if err := s.reg.Register(tool); err != nil {
				return fmt.Errorf("register strategy tool: %w", err)
			}
		}
	}
	return nil
}

func releaseConstructorApps(env execenv.ExecutionEnvironment, complete *bool) {
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok && !*complete {
		local.CloseAppsDir()
	}
}

// NewSession creates a new Session from the given client, provider profile,
// execution environment, and config. It validates the inputs, initializes the
// environment, applies config defaults, performs the shared session-state setup
// (system prompt, skills, tools, MCP), populates default agent tasks for
// non-interactive root sessions, creates the transcript writer when state
// persistence is enabled, installs the configured context strategy, and emits
// the initial SessionStart envelope. It returns an error if any input is nil or
// if initialization fails.
func NewSession(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg SessionConfig) (*Session, error) {
	idleTimeout, err := ParseProviderIdleTimeout(cfg.ProviderIdleTimeout)
	if err != nil {
		return nil, err
	}
	if err := ValidateCompactAtPercent(cfg.CompactAtPercent); err != nil {
		return nil, err
	}
	if cfg.ToolsOnly && client == nil {
		client = llm.NewClient()
	}
	if err := requireSessionDeps(client, profile, env); err != nil {
		return nil, err
	}
	if err := env.Initialize(); err != nil {
		return nil, fmt.Errorf("env initialize: %w", err)
	}
	// Normalize before validating so a mixed-case level or disable alias is
	// stored canonically rather than reaching a provider verbatim.
	cfg.ReasoningEffort = llm.NormalizeReasoningEffort(cfg.ReasoningEffort)
	if err := llm.ValidateReasoningEffort(cfg.ReasoningEffort); err != nil {
		return nil, err
	}
	// A durable delegate's child session id is controller-reserved before
	// NewSession is ever called (cfg.spawn.sessionID carries it in); a fresh
	// root session or a legacy in-process spawn has no id yet, leaving this
	// trimmed empty. Hoisted here (instead of at its prior mint site below)
	// so the live-model listing below can attribute to it when it already
	// exists — the same identifier the rest of this function later mints or
	// validates into s.id.
	sessionID := strings.TrimSpace(cfg.spawn.sessionID)
	if sessionID == "" && cfg.spawn.parentSessionID == "" {
		sessionID = strings.TrimSpace(cfg.SessionID)
	}
	// The listing below may attribute a canonical API-log attempt to
	// sessionID (when non-empty), which opens and locks
	// sessions/<sessionID>.api.jsonl in the shared *APILogger. That happens
	// before this function acquires ownership of sessionID (below) or
	// registers its ordinary construction-failure cleanup (also below), so
	// guard the route's release from here: initComplete only flips true at
	// the very end of a successful NewSession, and sessionID is read live at
	// defer time, so this covers every failure path between here and then —
	// membership validation (immediately below), a later pre-ownership step,
	// or ownership acquisition itself — not just the ones after ownership is
	// acquired. ReleaseSessionAPILog no-ops for "" and for a route nothing
	// ever opened, so this is always safe to run.
	initComplete := false
	defer func() {
		if !initComplete && sessionID != "" {
			_ = client.ReleaseSessionAPILog(sessionID)
		}
	}()
	var selectedModels liveModelEnumeration
	if !cfg.ToolsOnly {
		resolvedProfile, listed, err := resolveStartupModelProfile(client, profile, sessionID, llm.AdapterTimeout{Connect: 10 * time.Second, StreamRead: idleTimeout}, cfg.StartupModelListing)
		if err != nil {
			return nil, err
		}
		profile = resolvedProfile
		selectedModels = listed
	}
	cfg.applyDefaults()
	if cfg.ToolsOnly && strings.TrimSpace(cfg.VisionModel) == "" {
		// External ACP harnesses receive images natively over MCP and carry no
		// Evener vision-provider credentials; disable the LLM side-channel.
		cfg.VisionModel = "off"
	}
	store, ownsArtifactStore, artifactStoreErr := resolveArtifactStore(cfg.artifactStore, cfg.artifactStoreInherited)
	workerPool, ownsCodeWorkerPool := resolveCodeWorkerPool(cfg, env)

	owner := cfg.LifetimeContext
	if owner == nil {
		owner = context.Background()
	}
	sessCtx, sessCancel := context.WithCancel(owner)
	defer func() {
		if !initComplete {
			sessCancel()
			if ownsArtifactStore {
				_ = store.Close()
			}
			if ownsCodeWorkerPool && workerPool != nil {
				workerPool.Close()
			}
		}
	}()
	delegationAllowance, tc, dc := cfg.bindSpawnCounters()
	if sessionID == "" {
		sessionID, err = identifier.NewSessionID()
		if err != nil {
			return nil, fmt.Errorf("generate session ID: %w", err)
		}
	} else if err := identifier.ValidateSessionID(sessionID); err != nil {
		return nil, fmt.Errorf("reserved child session ID: %w", err)
	}
	if cfg.spawn.parentSessionID == "" {
		nameRootScratch(env, sessionID, sessionID, "")
	}
	env, err = bindSessionApps(env, cfg, sessionID, false, false)
	if err != nil {
		return nil, err
	}
	defer releaseConstructorApps(env, &initComplete)
	jobClock := cfg.bindJobActivityClock(sessionID)
	cfg.StateDir = canonicalStateDir(cfg.StateDir)
	prepareSessionStateDirs(cfg)
	clientMutations, err := newClientMutationStore(cfg.StateDir, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load client mutation state: %w", err)
	}
	if cfg.AcquireSessionOwnership != nil {
		if err := cfg.AcquireSessionOwnership(sessionID); err != nil {
			return nil, fmt.Errorf("acquire session ownership: %w", err)
		}
	}
	inheritedContext := cfg.spawn.inheritedContext
	cfg.spawn.inheritedContext = nil
	s := &Session{
		id:                            sessionID,
		lockTracer:                    &lockTracer{},
		skillLifecycle:                schema.SkillLifecycleSnapshot{Inventory: make(map[string]schema.SkillInventoryEntry)},
		cfg:                           cfg,
		descendantEvent:               cfg.spawn.descendantEvent,
		transcriptRecorded:            descendantRecordedHook(cfg.spawn.descendantRecorded, sessionID),
		client:                        client,
		profile:                       profile,
		resolveProfile:                cfg.ResolveProfile,
		depth:                         cfg.spawn.depth,
		delegationAllowance:           delegationAllowance,
		treeCounter:                   tc,
		driveCounter:                  dc,
		env:                           env,
		clock:                         cfg.clock,
		stateDir:                      cfg.StateDir,
		installID:                     resolveInstallationID(cfg, cfg.StateDir),
		state:                         SessionIdle,
		jobActivityClock:              jobClock,
		hubWatchSignal:                make(chan struct{}),
		stream:                        newEventStream(256),
		history:                       []schema.Turn{},
		frontierStartupPending:        true,
		responsesContinuationDisabled: map[responsesContinuationDisabledKey]bool{},
		sessionCtx:                    sessCtx,
		cancelFunc:                    sessCancel,
		clientMutations:               clientMutations,
		artifactStore:                 store,
		ownsArtifactStore:             ownsArtifactStore,
		codeWorkerPool:                workerPool,
		ownsCodeWorkerPool:            ownsCodeWorkerPool,
		subscriberCountFn:             cfg.spawn.subscriberCount,
	}
	s.codeAgents = newSessionCodeAgentHost(s)
	s.bindDescendantTranscriptPublication()
	defer func() {
		if !initComplete {
			s.abortFrontierStartup()
			s.releaseTranscriptFrontier()
		}
	}()
	s.bufferArtifactStoreWarning(artifactStoreErr)
	// Publish the first committed notes cut before anything can read one: a
	// fresh session's live store is empty, and its mutation store may already
	// carry a canonical human note for a reserved session id.
	s.seedCommittedNotes()
	s.retirementController.Store(cfg.spawn.retirementController)
	var inheritedBoundary schema.Turn
	if inheritedContext != nil {
		s.fork = forkInfo{parentID: cfg.spawn.parentSessionID, divergence: len(inheritedContext) + 1}
		// Copied history is background text only: a new or forked delegate
		// imports no parent skill lifecycle. Typed activation records belong to
		// the originating session, so they are stripped rather than imported;
		// the child seeds exactly its own role preloads (seedFrozenSkillPreloads)
		// and tracks its own future activations.
		for i := range inheritedContext {
			inheritedContext[i].Turn.SkillState = nil
		}
		// The child's transcript is seeded from inheritedContext below, so it
		// keeps the raw text for display. The model-facing conversion runs
		// after those writes, when each retained turn can name the seed line
		// that carries its bytes; the synthetic boundary follows the prefix
		// and carries no range.
		inheritedBoundary = schema.NewTurn(schema.TurnSteering, llm.User("The conversation above is inherited context from your parent. You are a separate delegate. Use that history as background for the assignment that follows; your own role, tools, permissions, and working directory govern this session."))
		s.recorder.held = append(s.recorder.held, inheritedBoundary)
	}
	if !s.cfg.ToolsOnly {
		s.captureModelAvailability(selectedModels)
	}
	s.createdAt = s.sclock().Now().UTC()
	s.initEnvContext(nil)
	if !s.cfg.ToolsOnly {
		if err := s.bootstrapDelegateResources(); err != nil {
			return nil, err
		}
		defer func() {
			if !initComplete {
				_ = s.closeOwnedDelegateStore()
			}
		}()
	}
	s.subagents = newSubagentManager(cfg.MaxRetainedTerminal, s.lockTracer)
	s.nameLocks()
	newJM := newJobManager
	if cfg.testOnly.noSyncJobStore || testSpeedIO(cfg) {
		newJM = newJobManagerNoSync
	}
	var jm *jobManager
	if fault := s.sessionInitFault("new_job_manager"); fault != nil {
		err = fault
	} else {
		jm, err = newJM(s.stateDir, s.id, s.enqueueJobNotificationAndNotify)
	}
	if err != nil {
		return nil, fmt.Errorf("job manager: %w", err)
	}
	jm.nameLocks(s.lockTracer)
	defer func() {
		if !initComplete {
			_ = jm.closeStoreOnly()
		}
	}()
	s.wireJobManager(jm)
	if s.cfg.ToolsOnly && s.cfg.ToolsOnlyResume {
		if steering, err := loadQueues(s.stateDir, s.id); err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("restore: queue reload failed: %v", err)})
		} else {
			s.inbox.steeringQueue = daemonSourcedSteering(steering)
		}
		if err := jm.reconcileLostJobs(); err != nil {
			return nil, fmt.Errorf("job reconcile: %w", err)
		}
		if err := jm.recoverForwardedTerminalEvents(); err != nil {
			return nil, fmt.Errorf("nested job recovery: %w", err)
		}
		if err := jm.noticeUnrestoredWatchEnds(); err != nil {
			return nil, fmt.Errorf("watch end notices: %w", err)
		}
		if err := s.retryRestoredPendingWatchSends(context.Background()); err != nil {
			return nil, fmt.Errorf("watch send retry: %w", err)
		}
		if err := jm.armPendingTerminalNotifications(); err != nil {
			return nil, fmt.Errorf("job notifications: %w", err)
		}
	}

	promptSources, err := s.initSessionState(cfg.SessionStartKind, true, "")
	if err != nil {
		return nil, err
	}
	// initSessionState minted this root's process livelock as its last step,
	// so every failure below this point — a fallible constructor step after
	// init — must give it back: a construction that never came to life must
	// not hold false-live evidence until process exit (review round 6,
	// finding 4). On success the normal close path releases it.
	defer func() {
		if !initComplete {
			s.releaseSessionLivelock()
		}
	}()

	// initSessionState (via initMCP) may have set s.mcpMgr to a manager holding
	// live server connections; every error return below this point must close
	// it rather than orphan those connections.
	defer func() {
		if !initComplete && s.mcpMgr != nil {
			s.mcpMgr.Close()
		}
	}()

	// Populate default tasks from agent definition (non-interactive/eval mode only).
	agentName := cfg.AgentName
	if agentName == "" {
		agentName = defaultAgentName
	}
	if cfg.NonInteractive && !s.isSubagentSession() && !s.cfg.ToolsOnlyResume {
		// Root sessions only. Subagent tasks are populated in spawnAgent
		// where parentTasks from the coordinator's task_list parameter are
		// available. Populating here with nil parentTasks would leave the
		// insert:parent_tasks placeholder unexpanded, and the later
		// PopulateFromTemplates call in spawnAgent would be a no-op
		// (tasks already exist).
		if agent, ok := s.pluginAgents[agentName]; ok && len(agent.Tasks) > 0 {
			store := s.getOrCreateTaskStore()
			if err := store.PopulateFromTemplates(agent.Tasks, nil); err == nil {
				// Announce the workflow the same way a delegate receives its plan:
				// an agent's own workflow has the same property, that a later step's
				// instructions decide what the first must build. Each task's
				// reasoning_effort still applies per-round via
				// prepareModelRequestWithError; this only affects the prompt.
				if err := steerDelegatePlan(s, store); err != nil {
					s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
				}
			}
		}
	}

	// Create the transcript writer if state persistence is enabled. Its header
	// carries s.cachedSystemPrompt and the starting task list, so it cannot be
	// opened any earlier than this — the SessionStart hooks that initSessionState
	// just ran had nowhere to write (kata d4es). attachTranscript below is what
	// releases what they recorded, and it runs on every path, writer or not.
	var tw *transcript.Writer
	if s.stateDir != "" && !s.cfg.ToolsOnly {
		var agentTasks []task.Task
		if s.taskStore != nil {
			agentTasks = s.taskStore.View()
		}
		hdr := s.transcriptHeader(s.sclock().Now().UTC())
		hdr.AgentTasks = agentTasks
		var twErr error
		tw, twErr = s.createNewTranscript(hdr)
		if twErr != nil {
			// Buffered, not emitted directly (kata et0x): SESSION_START has not
			// fired yet at this point in construction, and every other
			// construction-time diagnostic already waits for it.
			s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: fmt.Sprintf("transcript create failed: %v", twErr)})
			// A served session creates it before its first turn
			// (createMissingTranscript); an unserved one runs without a
			// transcript, as it always has.
			s.recorder.missing = &hdr
		}
	}
	if inheritedContext != nil {
		if tw == nil {
			return nil, errors.New("fork delegate context requires a writable child transcript")
		}
		for i, entry := range inheritedContext {
			// The inherited context is conversation only, stripped of the
			// parent's identity (delegateConversationEntries): the fresh child
			// records it as its prelude.
			rec, err := tw.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceSession})
			if err != nil {
				_ = tw.Close()
				return nil, fmt.Errorf("persist inherited delegate context: %w", err)
			}
			if rec.Recorded {
				// Stored is not serialized, so the seed line carries no
				// provenance; attach the write's range to the entry itself
				// and the conversion below copies it onto the turn.
				inheritedContext[i].Turn.Stored = &schema.TurnStored{Offset: rec.Offset, Length: rec.Length}
			}
		}
		// The recorded displays must stay readable as this child's: pin them
		// without seeding drafts, which only eligible authoring roots get.
		if err := inheritHTMLDisplays(s.stateDir, s.fork.parentID, s.id, inheritedContext, false); err != nil {
			_ = tw.Close()
			return nil, fmt.Errorf("pin inherited HTML displays: %w", err)
		}
		// Build the model-facing inherited prefix once, from the entries the
		// seed writes recorded, then append the synthetic boundary. The
		// boundary carries no range, so the sweep leaves it resident.
		s.history = escapeInheritedHistoryWithLimits(inheritedContext, s.cfg.ToolOutputLimits, s.artifactStore)
		projectRetainedAppsHistory(s.env, s.history) // an inherited prefix must not disclose the parent's surface
		s.history = append(s.history, inheritedBoundary)
		s.restoreMemoryProjection(s.history)
	}
	s.attachTranscript(tw, nil)
	if !s.cfg.ToolsOnly {
		if err := s.flushPendingDelegateDeliveries(); err != nil {
			return nil, fmt.Errorf("replay delegate deliveries: %w", err)
		}
		if err := s.rearmRootDelegateAttentionFromTranscript(nil); err != nil {
			return nil, fmt.Errorf("rearm root delegate attention: %w", err)
		}
	}

	if err := s.installContextStrategy(); err != nil {
		return nil, err
	}

	s.emitSessionStartEnvelope(events.SessionStartData{
		Profile:           profile.ID(),
		Model:             profile.Model(),
		ContextWindowSize: profile.ContextWindowSize(),
	}, promptSources)
	// Write the initial meta.json so the hub's past index can discover this
	// session immediately (without waiting for the first completed turn).
	// ToolsOnly sessions defer metadata ownership to their external ACP store
	// and only persist explicit notes/URL tool mutations.
	if !s.cfg.ToolsOnly {
		s.maybeAutoSave()
	}
	// Arm the P3 residue-collection open pass (spec §P3): a top-level session on
	// a local exec env sweeps foreign lane residue laneSweepDelay after it opens.
	// The method itself no-ops for subagent sessions and non-local envs.
	s.armLaneResidueSweepTimer()
	initComplete = true
	return s, nil
}

func inlineModelSnapshot(snapshot modelavailability.Snapshot) (string, bool) {
	return snapshot.Inline(
		modelavailability.DefaultInlineMaxCount,
		tool.DelegateModelDescriptionAdditionBudget(modelavailability.DefaultInlineMaxBytes),
	)
}

// captureModelAvailability records the startup-bound catalog used by delegate
// model selection before tool schemas are projected. Leaf sessions cannot
// delegate, so they do not enumerate providers or register the browsing tool.
func (s *Session) captureModelAvailability(selectedModels liveModelEnumeration) {
	if !s.hasConfiguredDelegateCapability() {
		return
	}
	names := s.client.ProviderNames()
	if len(names) == 0 {
		return
	}
	// s.id is always valid here (called after session construction and, for a
	// fresh/delegate session, after ownership acquisition): attribute every
	// other-provider listing this triggers to it, same as any other
	// session-attributed call, instead of leaving it unattributed.
	snapshot := modelavailability.Capture(s.apiLogContext(s.sessionCtx), names, s.profile.ID(), func(ctx context.Context, name string) ([]string, error) {
		// The session's own instance was listed during startup; reuse that
		// result rather than asking the provider a second time.
		listing, err := selectedModels.listing, selectedModels.err
		if name != s.profile.ID() {
			listing, err = s.client.Models(llm.WithModelListingTimeout(ctx, *s.providerAdapterTimeout()), name)
		}
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(listing.Models))
		for _, m := range listing.Models {
			ids = append(ids, m.ModelID)
		}
		return ids, nil
	}, liveModelMetadataTimeout)
	s.modelSnapshot = &snapshot
	if text, ok := inlineModelSnapshot(snapshot); ok {
		s.delegateModelDescription = text
	} else if len(snapshot.Choices) > 0 {
		s.delegateModelDescription = fmt.Sprintf("Startup model snapshot %s is incomplete or too large; use the model-list read tool to browse verified choices.", snapshot.Version)
	} else {
		s.delegateModelDescription = fmt.Sprintf("Startup model snapshot %s has no verified choices; provider availability is unverified.", snapshot.Version)
	}
}

// hasConfiguredDelegateCapability applies the construction-time policy axes
// that can remove delegate after core-tool registration. Capture runs before
// that registration so its snapshot can shape the delegate schema, but a
// session whose final policy excludes delegate must not enumerate providers.
func (s *Session) hasConfiguredDelegateCapability() bool {
	if s.delegationAllowance <= 0 || s.cfg.testOnly.minimalWorktreeToolRegistry {
		return false
	}
	if len(s.cfg.spawn.allowedToolNames) > 0 && !hasString(s.cfg.spawn.allowedToolNames, "delegate") {
		return false
	}
	if hasString(s.cfg.spawn.deniedToolNames, "delegate") {
		return false
	}
	return len(s.cfg.spawn.toolNameCeiling) == 0 || hasString(s.cfg.spawn.toolNameCeiling, "delegate")
}

// initSessionState performs the shared initialization steps for both
// NewSession and RestoreSession: environment snapshot, system prompt
// resolution, skills discovery, tool registry setup, and MCP connection.
// The Session struct fields (client, profile, env, cfg) must already be set.
// Returns the prompt sources so the caller can emit events after SessionStart.
func (s *Session) initSessionState(sessionStartKind plugin.SessionStartKind, runSessionStartHooks bool, restoredPrompt string) ([]promptSource, error) {
	// A failed render leaves prose in the cache, not a prompt, so the caller's
	// resolution over two saved fields can land on either one. Clearing it here
	// keeps the render below the only way such a session gets a prompt, and keeps
	// the --system-prompt read asked for below.
	restoredPrompt = schema.ValidSavedSystemPrompt(restoredPrompt)
	s.auxLLM = singlecall.New(singlecall.Config{
		Client:         s.client,
		Profile:        s.currentProfile,
		DefaultModel:   s.cfg.CodeLLMModel,
		ResolveRoute:   s.resolveSingleCallRoute,
		AdapterTimeout: s.providerAdapterTimeout,
		ApplyMetadata:  s.applyModelRequestMetadata,
		Now:            s.sclock().Now,
	})
	env := s.currentEnv()
	ei := s.snapshotEnvironmentInfo(env)
	ei.KnowledgeCutoff = s.profile.KnowledgeCutoff()
	if !s.cfg.testOnly.skipGitSnapshot {
		inRepo, branch, mod, untracked, commits, statusKnown, probeFailed := snapshotGit(s.sessionContext(), env, ei.WorkingDir)
		ei.GitSnapshotFailed = probeFailed
		if inRepo {
			ei.IsGitRepo = true
			ei.GitBranch = branch
			ei.GitModifiedFiles = mod
			ei.GitUntrackedFiles = untracked
			ei.GitStatusUnknown = !statusKnown
			ei.GitRecentCommitTitles = commits
			ei.GitOriginURL = gitOriginURL(s.sessionContext(), env, ei.WorkingDir)
		}
	}
	s.envInfo = ei

	// The capability preamble's measured half, taken once here (see
	// Session.capabilities). It rides the same testOnly gate as the git
	// snapshot: both are the launch-time environment snapshot, and a test whose
	// contract sits below that layer must not fork for either.
	if !s.cfg.testOnly.skipGitSnapshot {
		// The fork is refused when a test moved the config home the `go env`
		// probe would write its telemetry sidecar into (session_capabilities.go).
		if err := snapshotConfigHomeForkError(); err != nil {
			return nil, err
		}
		s.capabilities = probeCapabilities(env, ei.WorkingDir)
	}

	// Session init whose launch cwd is already inside a managed worktree
	// (native worktree tools spec §5 occupancy locks / §5 table row "session
	// init, launch cwd inside a managed worktree"): apply the idempotent
	// occupancy-lock rule. A no-op when resumeWorktreeReentry already
	// established occupancy tracking above. The function decides repo-ness
	// structurally, not from ei.IsGitRepo (#4132).
	if lane := s.cfg.AdoptWorktreeLane; lane != nil {
		if err := s.adoptWorktreeLane(env, *lane); err != nil {
			return nil, fmt.Errorf("adopt worktree lane: %w", err)
		}
	} else {
		s.applyInitInsideWorktreeLock()
	}

	// Load the core built-in agents first. Configured plugin agents are merged in
	// during plugin initialization below.
	var builtins map[string]plugin.Agent
	var err error
	if fault := s.sessionInitFault("builtin_agents"); fault != nil {
		err = fault
	} else {
		builtins, err = builtinAgents()
	}
	if err != nil {
		return nil, fmt.Errorf("loading built-in agents: %w", err)
	}
	s.pluginAgents = builtins

	if s.cfg.SystemPromptFile != "" && !s.isSubagentSession() && restoredPrompt == "" {
		b, err := os.ReadFile(s.cfg.SystemPromptFile)
		if err != nil {
			return nil, fmt.Errorf("reading system prompt override %s: %w", s.cfg.SystemPromptFile, err)
		}
		s.systemPromptOverride = string(b)
	}

	// Select skills from manifests independently of full plugin component loading.
	home, userSkillsDir := "", ""
	var sources []skill.PluginSource
	var diagnostics []skill.Diagnostic
	// The tool-fluency harness sets this so an eval round sees only bundled,
	// project, and explicitly added skills, not the operator's own (#3227).
	if envvars.EVENERNoUserSkills.Getenv() != "1" {
		home, _ = userdirs.HomeDir()
		userSkillsDir = userdirs.UserSkills(userdirs.DefaultConfigRoot())
		sources, diagnostics = plugin.SkillSources(s.cfg.PluginDirs)
	}
	s.skills = skill.Discover(s.currentEnv(), skill.DiscoverOptions{
		HomeDir:       home,
		UserSkillsDir: userSkillsDir,
		ExtraDirs:     s.cfg.SkillsDirs,
		Plugins:       sources,
	})
	discovered := s.skills.Diagnostics
	s.skills.Diagnostics = slices.Concat(diagnostics, discovered)
	for _, diagnostic := range diagnostics {
		// A plugin-manifest collision is between two plugin dirs that share a
		// manifest name, not between skills. It stays in the diagnostics for
		// session inspection, and initPlugins reports the skipped duplicate
		// plugin, but it must not reach the activation warning: a project skill
		// that happens to share the plugin's name never displaced either plugin.
		if diagnostic.Category == "collision" {
			continue
		}
		s.pendingHookWarnings = append(s.pendingHookWarnings, skillDiagnosticWarning(diagnostic))
	}
	s.skillCollisions = nil
	for _, diagnostic := range discovered {
		// A collision is about which source an invocation resolves to, so it is
		// reported when a genuine activation resolves that name, not at startup.
		// Other diagnostics still describe discovery problems the user should
		// see immediately.
		if diagnostic.Category == "collision" {
			if s.skillCollisions == nil {
				s.skillCollisions = make(map[string][]skill.Diagnostic)
			}
			s.skillCollisions[diagnostic.Name] = append(s.skillCollisions[diagnostic.Name], diagnostic)
			continue
		}
		s.pendingHookWarnings = append(s.pendingHookWarnings, skillDiagnosticWarning(diagnostic))
	}
	s.pluginCommands = make(map[string]plugin.Command)

	// Initialize plugins (skills, agents, hooks). Plugin agents override builtins.
	if err := s.restoreSideEffect("init_plugins", func() error { return s.initPlugins(sessionStartKind, runSessionStartHooks) }); err != nil {
		return nil, fmt.Errorf("plugin initialization: %w", err)
	}
	// Evener-wide commands (project .evener/commands + user-global config dir)
	// merge with plugin commands in one place. This runs for every session,
	// including PluginDirs == nil, so it must not live inside initPlugins
	// (which early-returns on empty PluginDirs). Discovery is fail-soft;
	// warnings join the same session-start queue as command frontmatter
	// warnings.
	evenerwide, cmdWarnings := plugin.DiscoverEvenerWideCommands(s.currentEnv())
	s.pluginCommands = plugin.MergeCommands(s.plugins, evenerwide)
	s.pendingHookWarnings = append(s.pendingHookWarnings, cmdWarnings...)
	s.applyAgentRolePromptOverride()

	if err := s.validateModelFallbacks(); err != nil {
		return nil, err
	}

	s.contextMgr = contextmgr.NewManager(s.profile, s.client, s.auxLLM)
	s.contextMgr.AdapterTimeout = s.providerAdapterTimeout()
	s.contextMgr.ResultToolName = s.resultToolName()

	var reg *tool.Registry
	if s.cfg.testOnly.minimalWorktreeToolRegistry {
		reg = tool.NewRegistry()
		if err := s.restoreSideEffect("register_minimal_tools", func() error { return registerMinimalWorktreeTools(reg, s) }); err != nil {
			return nil, err
		}
	} else {
		reg = newProfileToolRegistry(s.profile)
		s.reg = reg
		if err := s.restoreSideEffect("register_core_tools", func() error { return registerCoreTools(reg, s) }); err != nil {
			return nil, err
		}
	}
	reg.OverrideLimits(s.cfg.ToolOutputLimits)
	enforceShellToolJSONLimit(reg)
	enforceJobToolJSONLimits(reg)
	enforceModelListJSONLimits(reg)
	s.reg = reg

	s.coreToolNames = reg.RegisteredNames()
	s.coreToolNames["tool_search"] = true

	if err := s.initMCP(); err != nil {
		return nil, fmt.Errorf("MCP initialization: %w", err)
	}
	effectiveAllowedToolNames := ensureRecoveryReader(s.cfg.spawn.allowedToolNames, reg)
	if len(effectiveAllowedToolNames) > 0 {
		allowed := make(map[string]bool, len(effectiveAllowedToolNames))
		for _, name := range effectiveAllowedToolNames {
			allowed[name] = true
		}
		s.reg.Restrict(allowed, s.resultToolName())
	}
	for _, name := range s.cfg.spawn.deniedToolNames {
		s.reg.Remove(name)
	}
	// An isolation delegate's manage_worktree deny must survive both the
	// spawn path and delegate restore, and must win over an all-tools agent
	// type (native worktree tools spec §9 lifecycle step 2's named new
	// plumbing) — so it is applied here, after and regardless of the
	// allowed/denied policy above, rather than folded into baseSubagentToolPolicy's
	// deny list (which frozenSubagentToolNames drops on restore, and which
	// the allTools branch skips entirely).
	if s.cfg.spawn.isolation == "worktree" {
		if s.delegationAllowance > 0 {
			// A worktree-isolated coordinator keeps manage_worktree, but only its
			// dispose operation, so it can retire its own sub-delegates' lanes
			// (spec §P1 "Availability"). The registry serves whole tools, so the
			// full definition is swapped for the dispose-only variant and the
			// handler gates the other ops via worktreeDisposeOnlySurface().
			s.serveDisposeOnlyWorktreeTool()
		} else {
			s.reg.Remove("manage_worktree")
		}
	}
	if s.delegationAllowance <= 0 {
		rootSession := !s.isSubagentSession()
		for _, name := range rootOnlySubagentTools() {
			// manage_worktree is the root session's own worktree lifecycle,
			// independent of delegation: a root that turned subagents off
			// still creates, switches and exits its lane. Children keep the
			// denial.
			if rootSession && name == "manage_worktree" {
				continue
			}
			s.reg.Remove(name)
		}
	}
	if len(s.cfg.spawn.toolNameCeiling) > 0 {
		effective := effectiveChildToolCeiling(s.cfg.spawn.toolNameCeiling, s.cfg.spawn.ceilingReachabilityExcluded, s.reg)
		ceiling := make(map[string]bool, len(effective))
		for _, name := range effective {
			ceiling[name] = true
		}
		// Stable delegates freeze a capability ceiling before their durable start.
		// Apply the final intersection after NewSession has added every intrinsic
		// tool so neither the live registry nor its model-facing cache can widen it.
		s.reg.Restrict(ceiling, s.resultToolName())
	}
	// Only the coordinator writes the session URL list, and a subagent cannot
	// ask the human (#6080, ask_user). This gate is the last removal, after the
	// allowed/denied policy and the frozen ceiling, so an all-tools role or a
	// restored descriptor cannot reintroduce a protected tool.
	if s.isSubagentSession() {
		for _, name := range protectedGrantTools() {
			s.reg.Remove(name)
		}
	}
	s.filterUnavailableMemoryTools()
	// Ceremony tools come out after the result tool's collision check and after
	// all allowed/denied/ceiling/protected filters so --result-tool-name still
	// refuses them and oneShotOmittedTools records only policy-eligible names.
	omitOneShotCeremonyTools(s.reg, s)
	// A role preload is prepared on the creating parent and a frozen descriptor
	// replays the body frozen at creation; drop what this session cannot follow
	// before the permanent prompt and inventory carry it.
	s.dropUnavailableSkillPreloads()

	// Manager is a start-time property carried by the session itself: the
	// hub tools are installed here, before the first tool cache build, and no
	// later hub state read can add or remove them. hubClient may still be nil
	// at this point; it is transport, not authority.
	s.mu.Lock()
	s.hubEnabled = s.cfg.Manager
	s.mu.Unlock()

	// Cache tool definitions and the rendered prompt. A render failure here is a
	// construction-time diagnostic, so it BUFFERS rather than emitting: nothing
	// may reach the stream before SESSION_START (see emitSessionStartEnvelope).
	// Settle the delegate roster decision FIRST. These two caches are what the
	// transcript's system prelude records, and the roster they carry reflects
	// that decision. Building them with it still unknown writes a prelude that
	// request preparation then corrects before the first model call, so the saved
	// prelude and the request after it describe one session two ways. initMCP has
	// already installed the classification and its evidence here; this probe turns
	// it into the decision. It does I/O — config reads and one git fork — and must
	// run without s.mu, which this point in construction satisfies.
	//
	// Bounded, not Background: startup runs on a path a user can cancel, and a
	// mount that stalls must not hold session construction open forever. An
	// expired probe leaves reachability unknown, which keeps the names eligible and
	// lets construction finish; the first model request probes again.
	startupFreshCtx, cancelStartupFresh := context.WithTimeout(context.Background(), exclusionFreshnessRequestBudget)
	s.setRosterExclusion(s.probeCLIEvidenceFresh(startupFreshCtx, env))
	cancelStartupFresh()
	s.rebuildToolDefsCache()
	warning, renderFailed := "", false
	if restoredPrompt != "" {
		s.cachedSystemPrompt, s.systemPromptFrozen = restoredPrompt, true
		s.promptSourceLog = []promptSource{{Label: restoredSystemPromptLabel, Size: len(restoredPrompt)}}
	} else {
		// Load instruction docs only when rendering a fresh launch prompt.
		var docWarning *events.WarningData
		s.projectDocs, docWarning = loadInstructionDocs(s.currentEnv(), personalDocPath(s.cfg.AgentsDocPath), s.profile.ProjectDocFiles()...)
		if docWarning != nil {
			s.projectDocsTruncated = true
			// A truncated doc silently drops the tail of the user's standing
			// instructions from the prompt. Buffer the diagnostic here and let
			// emitSessionStartEnvelope release it after SESSION_START (#1048).
			s.pendingInstructionWarnings = append(s.pendingInstructionWarnings, *docWarning)
		}
		warning, renderFailed = s.refreshSystemPromptCache(env)
		// Nothing was frozen, so the header this session writes carries no prompt
		// and meta is the only place a later successful render survives a restart.
		if renderFailed {
			s.persistFallbackPrompt = true
		}
	}
	if warning != "" {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings,
			events.WarningData{Message: warning})
	}
	// A disclosed unreadable append degrades the prompt but does not fail the
	// render: the permanent prompt carrying the role preloads was admitted, so
	// they still join the skill inventory. Only a failed render skips them.
	if !renderFailed {
		// Role preloads join the skill inventory only after the permanent
		// prompt carrying their complete instructions was admitted.
		s.seedFrozenSkillPreloads()
		// A resume with a restored prompt already seeded meta's baseline; a launch
		// (or a resume that rendered a fresh prompt) captures its baseline now.
		if sessionStartKind != plugin.SessionStartKindResume || restoredPrompt == "" {
			s.launchEnvBaseline = s.envRuntimeSnapshot(envctx.Snapshot{})
			s.launchEnvBaseline.GitBranch = cmp.Or(s.launchEnvBaseline.GitBranch, s.envInfo.GitBranch)
			s.envTracker.SeedRuntime(s.launchEnvBaseline)
		} else {
			if !restoredPromptHasLegacyCommunicateGuidance(restoredPrompt, s.resultToolName()) {
				s.launchEnvBaseline.CommunicateContract = cmp.Or(s.launchEnvBaseline.CommunicateContract, s.communicateContractLine())
				s.envTracker.SeedRuntime(envctx.Snapshot{CommunicateContract: s.launchEnvBaseline.CommunicateContract})
			}
			s.filterEnvTrackerBundledGuidesLocked()
		}
	}
	if warning := s.commitProvenanceWarning(); warning != "" {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings,
			events.WarningData{Message: warning})
	}

	// Take the root session's process livelock (issue #5471): the lifetime
	// flock whose release-by-OS at process death is what a later sweep's
	// owner-liveness REPORTING reads. Root sessions only, non-blocking, and
	// silent on failure — nothing gates or retries on it (see
	// acquireSessionLivelock).
	if !s.cfg.ToolsOnly {
		s.acquireSessionLivelock()
	}

	return s.promptSourceLog, nil
}

// restoredPromptHasLegacyCommunicateGuidance reports whether a restored
// frozen prompt still teaches a retired communicate or whiteboard field.
func restoredPromptHasLegacyCommunicateGuidance(prompt, resultTool string) bool {
	if prompt == "" {
		return false
	}
	if strings.Contains(prompt, "notes_agent_set") && strings.Contains(prompt, "a single `note` string") {
		return true
	}
	if strings.Contains(prompt, schema.CommunicateNextLogQuietlyAndEndTurn) {
		return false
	}
	if resultTool == "" {
		resultTool = tool.DefaultResultToolName
	}
	return strings.Contains(prompt, "end_turn") ||
		strings.Contains(prompt, "communicate({})") ||
		strings.Contains(prompt, resultTool+"({})")
}

func (s *Session) validateModelFallbacks() error {
	for _, fbModel := range s.cfg.ModelFallbacks {
		if err := s.validateModelFallbackEntry(s.profile, fbModel); err != nil {
			return err
		}
	}
	return nil
}

// validateModelFallbackEntry checks a single model_fallbacks entry against
// profile. It backs both validateModelFallbacks (all-or-nothing, run at
// session init) and revalidateModelFallbacksLocked (per-entry, run after a
// mid-session model switch commits).
//
// A slashed ref naming another instance is allowed when the two instances
// share a surface (spec §7.5): the refusal exists because prompt and tool
// surfaces differ, so a same-surface hop across instances is fine.
func (s *Session) validateModelFallbackEntry(profile *provider.Profile, fbModel string) error {
	parts := strings.SplitN(fbModel, "/", 2)
	if len(parts) != 2 || !profile.CrossProviderRef(fbModel) {
		if profile != nil {
			fbProfile := profile.WithModel(fbModel)
			if err := validateVertexInteractionsModel(s.client, fbProfile); err != nil {
				return fmt.Errorf("model_fallbacks entry %q: %w", fbModel, err)
			}
		}
		return nil
	}
	fbProfile, crossProvider, err := s.resolveProfileForRef(profile, fbModel)
	if err != nil {
		if s.savedModelFallbacks && errors.Is(err, registry.ErrModelDisabled) {
			reg := profile.Registry()
			if reg == nil && s.client != nil {
				reg = s.client.Registry()
			}
			if reg != nil {
				if res, ferr := reg.ResolveInstanceModelFacts(parts[0], parts[1]); ferr == nil && res.Surface != profile.Surface() {
					return fmt.Errorf("model_fallbacks entry %q switches surface from %q to %q; cross-surface fallbacks are not supported because prompt/tool surfaces differ", fbModel, profile.Surface(), res.Surface)
				}
			}
			return nil
		}
		return fmt.Errorf("model_fallbacks entry %q: %w", fbModel, err)
	}
	if !crossProvider {
		// Without a resolver the target instance never materializes as a
		// profile, so its surface is unknowable and the entry cannot be shown
		// compatible.
		return fmt.Errorf("model_fallbacks entry %q switches from surface %q to instance %q, whose surface cannot be resolved; cross-surface fallbacks are not supported because prompt/tool surfaces differ", fbModel, profile.Surface(), strings.ToLower(parts[0]))
	}
	if fbProfile.Surface() != profile.Surface() {
		return fmt.Errorf("model_fallbacks entry %q switches surface from %q to %q; cross-surface fallbacks are not supported because prompt/tool surfaces differ", fbModel, profile.Surface(), fbProfile.Surface())
	}
	if err := validateVertexInteractionsModel(s.client, fbProfile); err != nil {
		return fmt.Errorf("model_fallbacks entry %q: %w", fbModel, err)
	}
	return nil
}

// revalidateModelFallbacksLocked re-checks cfg.ModelFallbacks against the
// session's current profile after a mid-session model switch commits,
// dropping entries that no longer validate (cross-surface, or otherwise
// unresolvable against the new profile) and returning their names in order.
// A same-surface switch leaves every still-valid entry in place. Must be
// called with s.mu held.
func (s *Session) revalidateModelFallbacksLocked() []string {
	kept, dropped := s.partitionModelFallbacks(s.profile)
	s.cfg.ModelFallbacks = kept
	return dropped
}

// partitionModelFallbacks splits cfg.ModelFallbacks, in order, into the entries
// that validate under profile and those that do not. Must be called with s.mu
// held.
func (s *Session) partitionModelFallbacks(profile *provider.Profile) (kept, dropped []string) {
	for _, fbModel := range s.cfg.ModelFallbacks {
		if err := s.validateModelFallbackEntry(profile, fbModel); err != nil {
			dropped = append(dropped, fbModel)
			continue
		}
		kept = append(kept, fbModel)
	}
	return kept, dropped
}

func modelFallbackEligible(err error, policy llm.RetryPolicy) bool {
	// An unhealthy verdict settles the round: it indicts the provider's endpoint
	// and transport, which every same-provider fallback entry shares. Decided
	// here rather than left to llm.Classify, which would walk into the wrapped
	// attempt error and land wherever that happens to classify.
	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); ok {
		return false
	}
	// A response discarded by the per-response tool-call cap indicts the shape
	// of that one response. Replaying the same request against a fallback model
	// would let the runaway loose again.
	if _, ok := errors.AsType[*responseToolCallLimitError](err); ok {
		return false
	}
	switch llm.Classify(err) {
	case llm.ErrorClassPermanent:
		return true
	case llm.ErrorClassRetryable:
		return retryLoopDeclined(err, policy)
	default:
		return false
	}
}

// retryLoopDeclined reports whether the retry chain refused to retry err at all
// because the server asked for a longer wait than the backoff cap allows.
//
// Attempt-counted policies retain the unified-llm-spec refusal for a long
// Retry-After. Wall-budgeted rate limits deliberately honor the provider's
// longer wait in llm.retry_util, so they must not be redirected to a fallback
// immediately by this helper.
func retryLoopDeclined(err error, policy llm.RetryPolicy) bool {
	if policy.WallBudgetedRateLimit(err) {
		return false
	}
	if policy.MaxDelay <= 0 {
		return false
	}
	var le llm.Error
	if !errors.As(err, &le) {
		return false
	}
	retryAfter := le.RetryAfter()
	return retryAfter != nil && *retryAfter > policy.MaxDelay
}

// sandboxWrapper returns the session's kernel sandbox wrapper when its execution
// environment is sandboxed, else nil. The stdio MCP manager and the hook runner
// bypass execenv when they spawn, so they read the wrapper here to confine their
// own children under the same session policy. Nil (the non-sandboxed case, and
// every session until the flag goes live in M5) leaves those spawns unconfined.
func (s *Session) sandboxWrapper() *sandbox.Wrapper {
	if p, ok := s.env.(interface {
		KernelWrapper() *sandbox.Wrapper
	}); ok {
		return p.KernelWrapper()
	}
	return nil
}

// conversationSignals reports the two numbers the re-injection detector weighs,
// read together under one lock so they describe the same instant.
//
// The turn count is conversation only, excluding hook execution records and the
// harness-injected context turns — environment context saved before the user's
// first input and the shared-notes and memory projections delivered at a turn
// boundary — that no user or model utterance produced. It answers
// "does this session already carry a conversation?" — the question the detector asks — with a number no hook
// dispatch or context projection can inflate. modelResponses is guarded by the
// same mutex (see the field's documentation on Session), and the detector
// reaches it on the drain path, where steering turns append from other
// goroutines.
func (s *Session) conversationSignals() (historyTurns, modelResponses int) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.history {
		if t.Kind == schema.TurnHookCompleted || t.Kind.HarnessContext() {
			continue
		}
		if t.Kind.TranscriptOnly() {
			continue // never in history; counted as absent if one got there
		}
		historyTurns++
	}
	return historyTurns, s.modelResponses
}

func (s *Session) sessionInitFault(point string) error {
	if s != nil && s.cfg.testOnly.sessionInitFault != nil {
		return s.cfg.testOnly.sessionInitFault(point)
	}
	return nil
}

func (s *Session) restoreSideEffect(point string, run func() error) error {
	if fault := s.sessionInitFault(point); fault != nil {
		return fault
	}
	return run()
}

// skillCollisionWarning summarizes one catalog name's collision history for the
// copy the session actually resolved to.
func skillCollisionWarning(name, winner string, shadowed []string) events.WarningData {
	return skillDiagnosticWarning(skill.Diagnostic{
		Name:        name,
		Category:    "collision",
		Source:      winner,
		OtherSource: strings.Join(shadowed, ", "),
		Message:     "higher-precedence skill replaces earlier sources",
	})
}

func skillDiagnosticWarning(d skill.Diagnostic) events.WarningData {
	target := d.Source
	if d.Field != "" {
		target += " (" + d.Field + ")"
	}
	warning := events.WarningData{
		Source:  string(diagnostic.SourceEvener),
		Code:    events.WarningCodeSkillDiagnostic,
		Title:   "Skill diagnostic",
		Message: fmt.Sprintf("skill %s [%s] %s: %s", d.Name, d.Category, d.Source, d.Message),
		Hint:    fmt.Sprintf("Review %s. Source changes are picked up on the next catalog discovery or session startup. Other skills remain usable.", target),
	}
	switch d.Category {
	case "allowed_tools_not_enforced", "unsupported_control", "missing_frontmatter_delimiter", "unquoted_description":
		warning.Code = events.WarningCodePluginCompatibility
		warning.Title = "Skill compatibility"
		warning.Hint = fmt.Sprintf("Review %s when convenient. The source file was left unchanged.", target)
	case "collision":
		warning.Message += "; displaced: " + d.OtherSource
		warning.Hint = fmt.Sprintf("Review %s and %s. This session resolves to the copy at %s; source changes are picked up on the next catalog discovery or session startup. Other skills remain usable.", d.Source, d.OtherSource, d.Source)
	}
	return warning
}

// effectiveChildToolCeiling is the ceiling a child session should enforce: the
// frozen role ceiling, plus any name that ceiling dropped only for REACHABILITY
// and that this session's registry can register right now.
//
// The two halves have different lifetimes. A role denial is a statement about
// what the delegate MAY use, and it never expires. A reachability exclusion is a
// statement about one workspace's configuration at the moment the ceiling was
// computed — the child could not register the name then — and an operator adding
// the CLI-only server to the project or global config makes it registrable. When
// that happens the frozen name must come back, or cold resume strips a tool the
// child has successfully registered.
//
// Registration is the test, not configuration: a name in the registry exists, so
// the child can call it. A role-forbidden name is never in the registry, so it
// cannot be re-admitted by this path.
//
// One function, called by the enforcement point AND by the post-restore check, so
// the ceiling the child runs under and the ceiling it is judged against are the
// same set.
func effectiveChildToolCeiling(ceiling, reachabilityExcluded []string, reg *tool.Registry) []string {
	if len(reachabilityExcluded) == 0 || reg == nil {
		return ceiling
	}
	registered := reg.RegisteredNames()
	effective := append([]string(nil), ceiling...)
	for _, name := range reachabilityExcluded {
		if !registered[name] || hasString(ceiling, name) {
			continue
		}
		effective = append(effective, name)
	}
	return effective
}

// nameRootScratch names a session's scratch after it, unless its launcher
// already did, so the scratch the environment mints is that session's directory
// in its tree: kept across the session's ends, reopened on resume, and removed
// when the hub archives or deletes the root. A scratch the environment already
// minted is unaffected. rootID is the tree the scratch lives in and sessionID
// the session whose directory in it the scratch occupies. Both come from the
// session for a fresh root, and from the durable record for a restore —
// SessionMeta.RestoredScratchTreeRoot and SessionMeta.RestoredScratchDirSession,
// which name the same two halves the hub composes a scratch path from. recordedBase
// is the restored SessionMeta.ScratchTempDir, empty for a fresh root.
func nameRootScratch(env execenv.ExecutionEnvironment, rootID, sessionID, recordedBase string) {
	local, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return
	}
	if root, _ := local.ScratchIdentity(); root == "" {
		local.SetScratchIdentity(rootID, sessionID)
		local.SetRecordedScratchBase(recordedBase)
	}
}

// PickFreshSessionID picks the ID a new top-level session will take, unless cfg
// already names one, and names env's scratch after it. A launcher calls it
// before enabling env's sandbox, which mints the scratch before NewSession runs.
func PickFreshSessionID(env execenv.ExecutionEnvironment, cfg *SessionConfig) error {
	if strings.TrimSpace(cfg.SessionID) == "" {
		id, err := identifier.NewSessionID()
		if err != nil {
			return fmt.Errorf("generate session ID: %w", err)
		}
		cfg.SessionID = id
	}
	nameRootScratch(env, cfg.SessionID, cfg.SessionID, "")
	return nil
}

// prepareSessionStateDirs readies every directory the session keeps state in:
// its state dir and, when memory is on, the root native memory lives under,
// which is the default state root even when the state dir was chosen explicitly.
func prepareSessionStateDirs(cfg SessionConfig) {
	userdirs.PrepareStateDir(cfg.StateDir)
	if !memoryNamespaceUnavailable(&cfg) {
		userdirs.PrepareStateDir(cfg.MemoryStateRoot)
	}
}
