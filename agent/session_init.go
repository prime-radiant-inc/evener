package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/installid"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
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
		events:                        make(chan events.SessionEvent, 256),
		history:                       []schema.Turn{},
		frontierStartupPending:        true,
		responsesContinuationDisabled: map[responsesContinuationDisabledKey]bool{},
		readFiles:                     map[string]bool{},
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
		s.pendingTranscriptTurns = append(s.pendingTranscriptTurns, inheritedBoundary)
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
	s.subagents = newSubagentManager(cfg.MaxRetainedTerminal)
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
			s.steeringQueue = daemonSourcedSteering(steering)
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
			s.missingTranscript = &hdr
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
	if err := validateRestoreInputs(client, profile, env, meta); err != nil {
		return nil, err
	}
	restoreComplete := false
	meta, ownershipAcquired, err := acquireRestoredSessionOwnership(client, env, meta, restoreCfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete && ownershipAcquired {
			_ = client.ReleaseSessionAPILog(meta.ID)
		}
	}()

	cfg, savedModelFallbacks, err := buildRestoredSessionConfig(meta, restoreCfg, env)
	if err != nil {
		return nil, err
	}
	store, ownsArtifactStore, artifactStoreErr, workerPool, ownsCodeWorkerPool := resolveRestoredResources(cfg, env)
	defer func() {
		if !restoreComplete {
			if ownsArtifactStore {
				_ = store.Close()
			}
			if ownsCodeWorkerPool && workerPool != nil {
				workerPool.Close()
			}
		}
	}()
	clientMutations, err := loadRestoredClientMutationStore(cfg, meta)
	if err != nil {
		return nil, err
	}

	resumeTranscript, transcriptEntries, resumeStored, restoredTranscriptHeader, failures, err := openRestoredTranscript(cfg, meta, clientMutations)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete && resumeTranscript != nil {
			_ = resumeTranscript.Close()
		}
	}()
	if err := prepareRestoredSessionState(cfg, env, restoreCfg, meta, transcriptEntries); err != nil {
		return nil, err
	}

	resumeHistory, divergenceTurn, restoredNotesBlock, notesEverProjected, restoredClientMutationTurns, restoredClientMutationItems := recoverRestoredHistory(transcriptEntries, meta, cfg, clientMutations, store, resumeStored)
	env, err = bindRestoredSessionApps(env, cfg, meta, restoreCfg)
	if err != nil {
		return nil, err
	}
	defer releaseConstructorApps(env, &restoreComplete)
	sessCtx, sessCancel, delegationAllowance, tc, dc, jobClock := startRestoredSessionRuntime(&cfg, meta)
	s := &Session{
		id:                       meta.ID,
		skillLifecycle:           schema.SkillLifecycleSnapshot{Inventory: make(map[string]schema.SkillInventoryEntry)},
		cfg:                      cfg,
		descendantEvent:          cfg.spawn.descendantEvent,
		transcriptRecorded:       descendantRecordedHook(cfg.spawn.descendantRecorded, meta.ID),
		client:                   client,
		profile:                  profile,
		resolveProfile:           cfg.ResolveProfile,
		savedModelFallbacks:      savedModelFallbacks,
		depth:                    cfg.spawn.depth,
		delegationAllowance:      delegationAllowance,
		jobActivityClock:         jobClock,
		hubWatchSignal:           make(chan struct{}),
		treeCounter:              tc,
		driveCounter:             dc,
		env:                      env,
		clock:                    cfg.clock,
		stateDir:                 cfg.StateDir,
		installID:                resolveInstallationID(cfg, cfg.StateDir),
		state:                    SessionIdle,
		events:                   make(chan events.SessionEvent, 256),
		history:                  resumeHistory,
		frontierStartupPending:   true,
		turns:                    meta.AcceptedInputTurns,
		turnBudgetWarningEmitted: meta.TurnBudgetWarningEmitted || turnBudgetWarningInHistory(resumeHistory),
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
		naming: sessionName{
			value:   meta.Name,
			source:  meta.NameSource,
			updated: meta.NameUpdatedAt,
			set:     strings.TrimSpace(meta.Name) != "",
		},
		readFiles:                   map[string]bool{},
		sessionCtx:                  sessCtx,
		cancelFunc:                  sessCancel,
		clientMutations:             clientMutations,
		restoredClientMutationTurns: restoredClientMutationTurns,
		restoredClientMutationItems: restoredClientMutationItems,
		artifactStore:               store,
		ownsArtifactStore:           ownsArtifactStore,
		codeWorkerPool:              workerPool,
		ownsCodeWorkerPool:          ownsCodeWorkerPool,
		subscriberCountFn:           cfg.spawn.subscriberCount,
	}
	s.codeAgents = newSessionCodeAgentHost(s)
	s.bindDescendantTranscriptPublication()
	defer func() {
		if !restoreComplete {
			s.abortFrontierStartup()
			s.releaseTranscriptFrontier()
		}
	}()
	s.applyRestoredTranscriptState(transcriptEntries, artifactStoreErr, cfg)
	restoredPrompt, persistFallbackPrompt := s.restoreEnvironmentContext(env, meta, cfg, restoreCfg, restoredTranscriptHeader, resumeHistory)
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
	profile, modelChanged, err := s.resolveRestoredModel(client, profile, meta, savedModelFallbacks, restoreCfg)
	if err != nil {
		return nil, err
	}
	jm, err := s.createRestoredJobManager(cfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !restoreComplete {
			_ = jm.closeStoreOnly()
		}
	}()
	s.attachRestoredJobManager(jm)
	if err := s.reconcileRestoredJobsBeforeInit(jm, restoreCfg); err != nil {
		return nil, err
	}
	s.restoreGoalState(meta)
	s.restoreSessionNotes(meta, restoredNotesBlock, notesEverProjected)
	if err := s.restoreSessionSkills(meta, env); err != nil {
		return nil, err
	}
	s.restoreSessionMetadata(meta, restoreCfg)

	// Re-enter the persisted active worktree BEFORE initSessionState runs, so
	// the session is rooted in it before the environment snapshot, system
	// prompt, and tool registry are built (native worktree tools spec §7
	// "Persistence and resume": this ordering is load-bearing).
	reenteredEnv, err := s.resumeRestoredWorktree(meta)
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

	s.prepareRestoredFallbackPrompts(meta, modelChanged, savedModelFallbacks, persistFallbackPrompt)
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
		if !restoreComplete && s.mcpMgr != nil {
			s.mcpMgr.Close()
		}
	}()

	s.restoreContextUsage(meta)

	// Open or create transcript for appending. Resume defers its SessionStart
	// hooks to the first user turn, so nothing has been recorded yet — but
	// attachTranscript still runs on both branches so the readiness gate that
	// writeTranscript consults is closed exactly once, on every path.
	tw, resumeTranscript, err := s.attachRestoredTranscript(meta, resumeTranscript, failures, transcriptEntries)
	if err != nil {
		return nil, err
	}
	transcriptEntries, err = s.replayRestoredTranscript(tw, transcriptEntries)
	if err != nil {
		return nil, err
	}

	if err := s.runPostInitRestoreSideEffects(jm, restoreCfg); err != nil {
		return nil, err
	}

	if err := s.installContextStrategy(); err != nil {
		return nil, err
	}

	s.restoreDerivedSessionState(meta, divergenceTurn, transcriptEntries, restoreCfg)
	s.emitRestoredSessionStart(profile, promptSources, transcriptEntries)
	s.finishRestoredSessionStart(restoreCfg, modelChanged, meta)
	restoreComplete = true
	return s, nil
}

func validateRestoreInputs(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta) error {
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

func acquireRestoredSessionOwnership(client *llm.Client, env execenv.ExecutionEnvironment, meta schema.SessionMeta, restoreCfg RestoreSessionConfig) (schema.SessionMeta, bool, error) {
	ownershipAcquired := false
	if restoreCfg.AcquireSessionOwnership != nil {
		if !restoreCfg.OwnershipAlreadyAcquired {
			if err := restoreCfg.AcquireSessionOwnership(meta.ID); err != nil {
				return meta, false, fmt.Errorf("acquire session ownership: %w", err)
			}
			ownershipAcquired = true
		}
		if restoreCfg.StateDir != "" {
			var currentMeta schema.SessionMeta
			var err error
			if fs := restoreCfg.testOnly.metaFS; fs != nil {
				currentMeta, err = schema.LoadSessionMetaWithFS(fs, restoreCfg.StateDir, meta.ID)
			} else {
				currentMeta, err = schema.LoadSessionMeta(restoreCfg.StateDir, meta.ID)
			}
			if err != nil {
				if ownershipAcquired {
					_ = client.ReleaseSessionAPILog(meta.ID)
				}
				return meta, ownershipAcquired, fmt.Errorf("reload session metadata after ownership: %w", err)
			}
			meta = currentMeta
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
		nameRootScratch(env, meta.RestoredScratchTreeRoot(), meta.RestoredScratchDirSession(), meta.ScratchTempDir)
	}
	return meta, ownershipAcquired, nil
}

func buildRestoredSessionConfig(meta schema.SessionMeta, restoreCfg RestoreSessionConfig, env execenv.ExecutionEnvironment) (SessionConfig, bool, error) {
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
		cfg.MemoryProjectID = homeMemoryProjectID(env, meta)
	}
	// A pre-normalization meta.json may carry a mixed-case level or disable
	// alias; canonicalize so the loop detector's and request builder's
	// comparisons hold on restored sessions too. A value outside the
	// vocabulary (a hand-edited file, a level a future release retired)
	// falls back to unset — resuming with the default beats bricking the
	// session or letting garbage reach a provider.
	cfg.ReasoningEffort = llm.NormalizeReasoningEffort(cfg.ReasoningEffort)
	if llm.ValidateReasoningEffort(cfg.ReasoningEffort) != nil {
		cfg.ReasoningEffort = ""
	}
	cfg.LifetimeContext = restoreCfg.LifetimeContext
	cfg.StateDir = canonicalStateDir(restoreCfg.StateDir)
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
		cfg.PreloadTools = mergePreloadTools(cfg.PreloadTools, restoreCfg.PreloadTools)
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

func resolveRestoredResources(cfg SessionConfig, env execenv.ExecutionEnvironment) (artifactStore, bool, error, *codemode.WorkerPool, bool) {
	store, ownsArtifactStore, artifactStoreErr := resolveArtifactStore(cfg.artifactStore, cfg.artifactStoreInherited)
	workerPool, ownsCodeWorkerPool := resolveCodeWorkerPool(cfg, env)
	return store, ownsArtifactStore, artifactStoreErr, workerPool, ownsCodeWorkerPool
}

func loadRestoredClientMutationStore(cfg SessionConfig, meta schema.SessionMeta) (*clientMutationStore, error) {
	clientMutations, err := newClientMutationStore(cfg.StateDir, meta.ID)
	if err != nil {
		return nil, fmt.Errorf("load client mutation state: %w", err)
	}
	return clientMutations, nil
}

func openRestoredTranscript(cfg SessionConfig, meta schema.SessionMeta, clientMutations *clientMutationStore) (*transcript.Writer, *transcript.Entries, []schema.TurnStored, transcript.Header, *transcript.FailureCounter, error) {
	// Validate and reserve the existing transcript before initialization can
	// mutate any session artifacts. Missing transcripts are created later;
	// every other open or parse error fails the resume closed.
	var resumeTranscript *transcript.Writer
	var transcriptEntries *transcript.Entries
	// failures counts the failed tool calls of the entries a compaction replaced,
	// which the scan drops once it has counted them.
	failures := transcript.NewFailureCounter(meta.DivergenceTurn)
	var resumeStored []schema.TurnStored
	var restoredTranscriptHeader transcript.Header
	if cfg.StateDir != "" {
		tpath := schema.SessionTranscriptPath(cfg.StateDir, meta.ID)
		var openErr error
		resumeTranscript, transcriptEntries, resumeStored, openErr = transcript.OpenWriterForRestore(tpath, meta.ID, releaseSupersededEntry(cfg.ResultToolName, failures))
		if openErr != nil && !errors.Is(openErr, os.ErrNotExist) {
			return nil, nil, nil, transcript.Header{}, nil, fmt.Errorf("open transcript for resume: %w", openErr)
		}
		if resumeTranscript != nil {
			restoredTranscriptHeader = resumeTranscript.Header()
		}
	}
	// A fork's copied prefix names turns this session's store never reserved;
	// its own turns are named above them.
	clientMutations.raiseTurnSequence(highestClientMutationTurnSequence(transcriptEntries.All()))
	return resumeTranscript, transcriptEntries, resumeStored, restoredTranscriptHeader, failures, nil
}

func prepareRestoredSessionState(cfg SessionConfig, env execenv.ExecutionEnvironment, restoreCfg RestoreSessionConfig, meta schema.SessionMeta, transcriptEntries *transcript.Entries) error {
	// After the transcript is accepted, so a resume refused for a damaged
	// transcript leaves the state dir exactly as it found it.
	prepareSessionStateDirs(cfg)

	// Engage enforcement for the RESUMED session from its PERSISTED mode. The flag
	// layer governs only a fresh session; on resume the persisted request is
	// authoritative (immutable across restart) and is RE-RESOLVED against
	// freshly-probed host facts against the restored cwd — so a host that can no
	// longer enforce the mode fails closed here (a *sandbox.RefusalError) rather
	// than resuming unconfined, and config drift can never widen an old session's
	// box. An off/empty mode skips the probe and restores byte-identically.
	if !restoreCfg.sandboxProvisioned {
		if err := provisionRestoredSandbox(cfg, env); err != nil {
			return err
		}
	}
	if err := env.Initialize(); err != nil {
		return fmt.Errorf("env initialize: %w", err)
	}

	// Reconcile the typed compaction handoff receipts from ALL decoded
	// transcript entries into the persisted lifecycle snapshot BEFORE
	// ResumeHistory seeds the session's history: the receipts live on
	// pre-marker entries the resume anchor would discard, and the snapshot
	// may be staler than the transcript (a crash or failed save between a
	// winning publication and its metadata write). A stale snapshot cannot
	// repeat a delivered operation or attach a retired selection to another
	// fold; nothing is inferred from old text or tool calls.
	reconcileSkillCompactionReceipts(transcriptEntries.All(), meta.Skills, meta.ID)
	return nil
}

func recoverRestoredHistory(transcriptEntries *transcript.Entries, meta schema.SessionMeta, cfg SessionConfig, clientMutations *clientMutationStore, store artifactStore, resumeStored []schema.TurnStored) ([]schema.Turn, int, string, bool, map[string]string, map[string]clientMutationTranscriptItems) {
	// Recover history from transcript JSONL. No snapshot fallback.
	var resumeHistory []schema.Turn
	var repairInsertions []int
	// The superseded attention identities the history build and the
	// coordinate mappers below share: the transcript folds for them once,
	// not once per reopen marker and boundary they map.
	var superseded map[string]bool
	if transcriptEntries.Len() > 0 {
		superseded = supersededDelegateAttentionIDs(transcriptEntries)
		// The scan's ranges are indexed by entry position in the full
		// transcript. Attach them to the retained suffix so the existing
		// conversion copies each range onto the turn it builds; a compacted
		// prefix's ranges stay out of resident history instead of pinning the
		// scan's whole range table for the session.
		start := retainedFrom(transcriptEntries)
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
		resumeHistory, repairInsertions = resumeHistoryIndexedWithSuperseded(transcriptEntries, superseded)
	}
	if resumeHistory == nil {
		resumeHistory = []schema.Turn{}
	}
	// The durable transcript keeps the raw notes block for display, so model
	// context must receive the escaped copy: rewrite those turns before the
	// history becomes model context. The projection record is read first, because
	// it is compared against raw renders (see lastNotesProjection).
	restoredNotesBlock, notesEverProjected := lastNotesProjection(resumeHistory)
	// A fork's inherited prefix belongs to the parent's session, so only the
	// session's own turns consult its journal (see
	// escapeHistoryWithSessionProvenance). DivergenceTurn indexes the full
	// transcript, and a compacted transcript resumes partway through it, so the
	// bound shifts by where the retained history begins.
	divergenceTurn := meta.DivergenceTurn
	if transcriptEntries.Len() > 0 {
		// The resumed history starts at the retained window, leaves out the
		// transcript-only entries, and repair insertions before the fork
		// boundary shift it right by one each (resumedDivergence carries the
		// mechanism).
		divergenceTurn = resumedDivergence(transcriptEntries, divergenceTurn, repairInsertions, superseded)
	}
	resumeHistory = escapeHistoryWithSessionProvenance(resumeHistory, divergenceTurn, clientMutations.steeringOrigins())
	if transcriptEntries.Len() > 0 {
		resumeHistory = foldTranscriptGrepResults(resumeHistory, transcriptEntries, superseded, repairInsertions, false, cfg.ToolOutputLimits, store)
	}
	restoredClientMutationTurns := make(map[string]string)
	restoredClientMutationItems := make(map[string]clientMutationTranscriptItems)
	for _, entry := range transcriptEntries.All() {
		if entry.Turn.ClientMutationID != "" {
			restoredClientMutationTurns[entry.Turn.ClientMutationID] = entry.Turn.StableTurnID
			noteClientMutationTranscriptItem(restoredClientMutationItems, entry.Turn)
		}
	}
	return resumeHistory, divergenceTurn, restoredNotesBlock, notesEverProjected, restoredClientMutationTurns, restoredClientMutationItems
}

func bindRestoredSessionApps(env execenv.ExecutionEnvironment, cfg SessionConfig, meta schema.SessionMeta, restoreCfg RestoreSessionConfig) (execenv.ExecutionEnvironment, error) {
	env, err := bindSessionApps(env, cfg, meta.ID, meta.IsSubagent, restoreCfg.NonInteractiveLaunch)
	if err != nil {
		return nil, err
	}
	return env, nil
}

func startRestoredSessionRuntime(cfg *SessionConfig, meta schema.SessionMeta) (context.Context, context.CancelFunc, int, *treeCounter, *treeCounter, *jobActivityClock) {
	owner := cfg.LifetimeContext
	if owner == nil {
		owner = context.Background()
	}
	sessCtx, sessCancel := context.WithCancel(owner)
	delegationAllowance, tc, dc := cfg.bindSpawnCounters()
	// A restore without the parent's live tree carrier is a new root runtime.
	// Persisted ancestor identity remains useful to durable history traversal,
	// but must not route new lifecycle notifications to that old tree.
	jobClock := cfg.bindJobActivityClock(meta.ID)
	if jobClock != nil {
		jobClock.ensureAtLeast(meta.JobTreeRevision)
	}
	return sessCtx, sessCancel, delegationAllowance, tc, dc, jobClock
}

func (s *Session) applyRestoredTranscriptState(transcriptEntries *transcript.Entries, artifactStoreErr error, cfg SessionConfig) {
	s.restoreConversation(transcriptEntries.All())
	s.reconcileCodeWorkspaceFromTranscript(transcriptEntries.All())
	s.bufferArtifactStoreWarning(artifactStoreErr)
	s.retirementController.Store(cfg.spawn.retirementController)
}

func (s *Session) restoreEnvironmentContext(env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg SessionConfig, restoreCfg RestoreSessionConfig, restoredTranscriptHeader transcript.Header, resumeHistory []schema.Turn) (string, bool) {
	s.initEnvContext(meta.EnvContext)
	// The environment turn is durable before meta.EnvContext is checkpointed.
	// Replay only the effective resumed history, not folded transcript prefix
	// entries. Starting from zero also honors a compaction boundary: a retained
	// post-compaction environment block is a full snapshot, while an absent one
	// means the next turn must emit a fresh full block even if meta is stale.
	restoredPrompt, ignoreLaunchBaseline := resolveEffectiveSavedSystemPrompt(
		func(id string) (schema.SessionMeta, error) {
			return loadSessionMetaForRestore(restoreCfg, cfg.StateDir, id)
		},
		meta, restoredTranscriptHeader.SystemPrompt,
	)
	persistFallbackPrompt := schema.ValidSavedSystemPrompt(restoredTranscriptHeader.SystemPrompt) == "" || schema.ValidSavedSystemPrompt(meta.LaunchSystemPrompt) != "" || ignoreLaunchBaseline
	s.envTracker = envctx.NewTracker(envctx.State{})
	s.envContextState = nil
	scrubbed := promptWithoutAppsDisclosure(restoredPrompt, sandboxPromptLine(env))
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
	scrubbedAppsDisclosure = projectRetainedAppsHistory(env, resumeHistory) || scrubbedAppsDisclosure
	for _, turn := range resumeHistory {
		if turn.Kind == schema.TurnEnvironment && s.envTracker.ReplayBlock(turn.Message.Text()) {
			state := s.envTracker.State()
			s.envContextState = &state
		}
	}
	if scrubbedAppsDisclosure { // after ReplayBlock: a replayed baseline still lists the removed surface
		s.envTracker.RequireFullInventory()
	}
	if !s.envTracker.State().HasSent && len(resumeHistory) > 0 { // resumed into a moved worktree
		s.armEnvContext()
	}
	return restoredPrompt, persistFallbackPrompt
}

func (s *Session) resolveRestoredModel(client *llm.Client, profile *provider.Profile, meta schema.SessionMeta, savedModelFallbacks bool, restoreCfg RestoreSessionConfig) (*provider.Profile, bool, error) {
	modelChanged := meta.ProfileID != profile.ID() || meta.Model != profile.Model()
	var selectedModels liveModelEnumeration
	if restoreCfg.SelectedModel || modelChanged {
		var resolveErr error
		profile, selectedModels, resolveErr = resolveStartupModelProfile(client, profile, s.id, *s.providerAdapterTimeout(), restoreCfg.StartupModelListing)
		if resolveErr != nil {
			return nil, false, resolveErr
		}
	} else {
		profile, selectedModels = resolveStartupModelProfileWithReuse(client, profile, s.id, *s.providerAdapterTimeout(), restoreCfg.StartupModelListing)
	}
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return nil, false, err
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
	if savedModelFallbacks {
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
	return profile, modelChanged, nil
}

func (s *Session) createRestoredJobManager(cfg SessionConfig) (*jobManager, error) {
	s.subagents = newSubagentManager(cfg.MaxRetainedTerminal)
	newJM := newJobManager
	if cfg.testOnly.noSyncJobStore || testSpeedIO(cfg) {
		newJM = newJobManagerNoSync
	}
	jm, err := newJM(s.stateDir, s.id, nil)
	if err != nil {
		return nil, fmt.Errorf("job manager: %w", err)
	}
	return jm, nil
}

func (s *Session) attachRestoredJobManager(jm *jobManager) {
	s.wireJobManager(jm)
	jm.enqueue = s.enqueueJobNotificationAndNotify
	// Restore daemon steering before restore side effects can enqueue a
	// restart-owned notification. Loading it later would overwrite that new
	// notification with the pre-restart snapshot.
	if steering, err := loadQueues(s.stateDir, s.id); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("restore: queue reload failed: %v", err)})
	} else {
		s.steeringQueue = daemonSourcedSteering(steering)
	}
}

func (s *Session) reconcileRestoredJobsBeforeInit(jm *jobManager, restoreCfg RestoreSessionConfig) error {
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

func (s *Session) restoreGoalState(meta schema.SessionMeta) {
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

func (s *Session) restoreSessionNotes(meta schema.SessionMeta, restoredNotesBlock string, notesEverProjected bool) {
	s.pinnedNoteText = meta.PinnedNote
	// Legacy values predate the write-path control strip: a note or URL label
	// persisted then can still drive a terminal through the details drawer, the
	// model copy or the tool output. Normalizing at the load boundary closes
	// that for resumed sessions, and the next metadata save persists the cleaned
	// values.
	// Strip rather than normalize: the persisted value already carries the write
	// path's collapse and clamp, and re-normalizing could reshape it (a clamped
	// note can end in a space that a second collapse would drop).
	s.agentNote = stripTextControls(meta.AgentNote)
	s.sessionURLs = sanitizeRestoredURLs(meta.SessionURLs)
	// Seed the notes-projection record from the raw form captured above, so the
	// change-gated projection (maybeAppendNotesContext) does not re-emit a
	// snapshot the model already saw: the last NOTES_CONTEXT turn in the resumed
	// history is the model's latest truth. Any NOTES_CONTEXT turn at all marks
	// the store as having been projected (the transition-to-empty rule), even
	// when the current store is empty — in that case the next projection after
	// new content still emits, and a still-empty store stays silent.
	s.notesLastProjected = restoredNotesBlock
	s.notesEverProjected = notesEverProjected
	s.restoreMemoryProjection(s.history)
}

func (s *Session) restoreSessionSkills(meta schema.SessionMeta, env execenv.ExecutionEnvironment) error {
	if meta.Skills != nil {
		s.skillLifecycle = meta.Skills.Clone()
		s.pinnedNoteGen = meta.Skills.PinnedNoteGen
		if le, ok := env.(*execenv.LocalExecutionEnvironment); !ok || le.AppsDir() == "" {
			// Retrying a pending delivery would announce the unavailable guide.
			s.skillLifecycle.Obligations = slices.DeleteFunc(s.skillLifecycle.Obligations, func(obligation schema.SkillDeliveryObligation) bool {
				return obligation.Identity.Name == appsSkillName
			})
		}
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

func (s *Session) restoreSessionMetadata(meta schema.SessionMeta, restoreCfg RestoreSessionConfig) {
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

func (s *Session) resumeRestoredWorktree(meta schema.SessionMeta) (execenv.ExecutionEnvironment, error) {
	if err := s.resumeWorktreeReentry(meta); err != nil {
		return nil, err
	}
	if st := s.envTracker.State(); st.HasSent && s.currentEnv().WorkingDirectory() != st.Last.Cwd {
		s.armEnvContext()
	}
	return s.env, nil
}

func (s *Session) prepareRestoredFallbackPrompts(meta schema.SessionMeta, modelChanged, savedModelFallbacks, persistFallbackPrompt bool) {
	// meta is the only place a header that carries no prompt can record the one
	// this session renders, so a later restore does not re-render from live inputs.
	s.persistFallbackPrompt = persistFallbackPrompt
	s.savedFallbackPrompt = schema.ValidSavedSystemPrompt(meta.LaunchSystemPrompt)
	// A resume that starts the session on a different model than it persisted
	// re-decides the saved fallback list the way a mid-session switch does:
	// entries that no longer validate against the picked profile drop per
	// entry, before initSessionState's all-or-nothing check can strand a valid
	// pick. An ordinary resume revalidates nothing and keeps the strict check.
	if modelChanged && savedModelFallbacks {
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

func (s *Session) restoreContextUsage(meta schema.SessionMeta) {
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
		s.contextMgr.SetCumulativeUsage(llm.Usage{
			InputTokens:     int(meta.CumulativeUsage.InputTokens),
			OutputTokens:    int(meta.CumulativeUsage.OutputTokens),
			TotalTokens:     int(meta.CumulativeUsage.TotalTokens),
			CacheReadTokens: cacheReadPtr(meta.CumulativeUsage.CacheReadTokens),
		})
	}
}

func (s *Session) attachRestoredTranscript(meta schema.SessionMeta, resumeTranscript *transcript.Writer, failures *transcript.FailureCounter, transcriptEntries *transcript.Entries) (*transcript.Writer, *transcript.Writer, error) {
	var tw *transcript.Writer
	if s.stateDir != "" {
		tw = resumeTranscript
		if tw == nil {
			var twErr error
			tw, twErr = s.createTranscript("restore_new_transcript", s.transcriptHeader(meta.CreatedAt))
			if twErr != nil {
				return nil, resumeTranscript, fmt.Errorf("create transcript for resume: %w", twErr)
			}
			resumeTranscript = tw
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
	return tw, resumeTranscript, nil
}

func (s *Session) replayRestoredTranscript(tw *transcript.Writer, transcriptEntries *transcript.Entries) (*transcript.Entries, error) {
	// readAppended reads what a restore-time replay appended to the transcript,
	// so later restore steps (crash closure, skill reconciliation, delegate
	// attention rearm, and SessionStart TranscriptEntries) see the full file.
	readAppended := func(reason string) error {
		if transcriptEntries == nil {
			transcriptEntries = transcript.EntriesOf(nil)
		}
		appended, err := openTranscriptFileAt(transcriptPath(s.stateDir, s.id), s.stateDir, transcriptEntries.End())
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
	s.mu.Lock()
	clientMutationRecoveryAppended := s.clientMutationAppendedTurn || closedAbandoned
	s.mu.Unlock()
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

func (s *Session) runPostInitRestoreSideEffects(jm *jobManager, restoreCfg RestoreSessionConfig) error {
	if !restoreCfg.deferRestoreSideEffects {
		if err := s.restoreSideEffect("retry_watch_sends", func() error { return s.retryRestoredPendingWatchSends(context.Background()) }); err != nil {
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

func (s *Session) restoreDerivedSessionState(meta schema.SessionMeta, divergenceTurn int, transcriptEntries *transcript.Entries, restoreCfg RestoreSessionConfig) {
	// Only an unanswered ask can restore awaiting. The divergence scopes
	// steering provenance to this session's own turns, never its inherited prefix.
	steeringProvenance := s.clientMutations.steeringOrigins()
	restoredState, restoredAskPending, isAskRound := deriveRestoredState(s.history, divergenceTurn, steeringProvenance)
	// Only a turn that accepted send_and_await_answer (and no later reply)
	// restores the answer pause; it shares SessionAwaiting with an ask round.
	// Read from the full durable transcript so compaction can reclaim later
	// quiet wakes without losing the paused turn identity.
	awaitingAnswer, awaitingAnswerTurnID := deriveRestoredAwaitingAnswer(transcriptEntries, s.resultToolName(), meta.DivergenceTurn, steeringProvenance)
	if awaitingAnswer {
		restoredState = SessionAwaiting
	}
	if isAskRound && len(restoredAskPending) == 0 {
		s.emit(events.WarningData{Message: "restore: found a pending ask_user round but could not parse any of its questions; the pending-ask holds will not apply this session"})
	}
	s.mu.Lock()
	s.state = restoredState
	// setAskPendingLocked also clears askPendingCallArgs: a freshly
	// constructed session already has none, but this keeps every
	// replacement of askPending routed through the one helper that
	// maintains the invariant, restore included.
	s.setAskPendingLocked(restoredAskPending)
	s.applyAwaitingAnswerLocked(awaitingAnswer, awaitingAnswerTurnID)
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

func (s *Session) finishRestoredSessionStart(restoreCfg RestoreSessionConfig, modelChanged bool, meta schema.SessionMeta) {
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

// reconcileCodeWorkspaceFromTranscript scans ALL raw decoded transcript entries
// (including pre-compaction entries) to promote code_workspace/head.json to the
// latest committed Turn.CodeCalls workspace_gen_id on startup.
func (s *Session) reconcileCodeWorkspaceFromTranscript(entries iter.Seq2[int, transcript.Entry]) {
	lastGenID, lastManifest := latestCommittedWorkspaceFromTranscript(entries)
	if lastGenID == "" {
		return
	}
	s.mu.Lock()
	s.lastCodeWorkspaceGenID = lastGenID
	s.lastCodeWorkspaceManifest = lastManifest
	s.mu.Unlock()

	ws := s.codeWorkspaceStore()
	curGenID, _, headErr := ws.LoadHead()
	if headErr == nil && curGenID == lastGenID {
		return
	}
	if err := ws.PromoteHead(lastGenID); err != nil {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
			Source:  "evener",
			Code:    "code_workspace_restore_failed",
			Message: fmt.Sprintf("restore: code workspace generation %s could not be promoted: %v", lastGenID, err),
		})
	}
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

func (s *Session) applyAgentRolePromptOverride() {
	if strings.TrimSpace(s.cfg.spawn.rolePromptOverride) != "" {
		return
	}
	agentName := strings.TrimSpace(s.cfg.AgentName)
	if agentName == "" {
		return
	}
	agent, ok := s.pluginAgents[agentName]
	if !ok || agent.PluginName == "builtin" {
		return
	}
	if prompt := strings.TrimSpace(agent.SystemPrompt); prompt != "" {
		s.cfg.spawn.rolePromptOverride = prompt
	}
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

// initPlugins loads configured plugin components, merging agents and hooks into
// the session. Skills are selected independently before full component loading.
// Fires SessionStart hooks after setup when requested.
func (s *Session) initPlugins(sessionStartKind plugin.SessionStartKind, runSessionStartHooks bool) error {
	if len(s.cfg.PluginDirs) == 0 {
		return nil
	}

	plugins := s.loadPluginsFailSoft(s.cfg.PluginDirs)

	s.plugins = plugins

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
			if s.unsupportedPluginHookEvents == nil {
				s.unsupportedPluginHookEvents = make(map[plugin.HookEvent]bool)
			}
			s.unsupportedPluginHookEvents[event] = true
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

		s.pluginMCPConfigs = append(s.pluginMCPConfigs, p.MCPConfigs...)
		for _, w := range p.MCPConfigWarnings {
			s.pendingMCPWarnings = append(s.pendingMCPWarnings, events.WarningData{
				Source: "mcp", Title: "MCP server unavailable", Message: w, PluginName: p.Manifest.Name,
			})
		}

		s.pendingPluginEvents = append(s.pendingPluginEvents, events.PluginLoadedData{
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
	maps.Copy(s.pluginAgents, allAgents)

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

func (s *Session) runDeferredRestoreSideEffects() error {
	if s == nil || s.jobManager == nil {
		return nil
	}
	// Restoring the job manager ended the watches the released runtime left
	// registered. Every caller has installed this runtime by now, so a read made
	// on the invalidation shows them ended.
	for _, watch := range s.jobManager.watchesLostAtRestore {
		s.jobManager.noteWatchActivity(watch.ReceiverSessionID)
	}
	s.jobManager.publishWatchActivity()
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
	if err := s.restoreSideEffect("retry_watch_sends", func() error { return s.retryRestoredPendingWatchSends(context.Background()) }); err != nil {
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
	if client, ok := s.httpClient.(*http.Client); ok && client != nil {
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
	return sandboxSnapshotFromEnv(env) != nil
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
