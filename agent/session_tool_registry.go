package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/webfetch"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// toolDeps is the dependency surface the core tool handler closures need from
// their owning session. The registerXxxTools helpers capture a *toolDeps
// instead of a *Session, which cuts the tools⇄session back-cycle: the handler
// closures no longer reference the concrete *Session type. Every member
// forwards to an existing *Session method or field, preserving all locking and
// ordering; toolDeps adds no behavior of its own.
type toolDeps struct {
	// emit publishes a session event (best-effort, same as Session.emit).
	emit func(data events.EventData)

	// deliverCommunicate records a communicate message in the transcript and
	// then announces it, or reports why it did not (Session.deliverCommunicate).
	deliverCommunicate func(data events.CommunicateData) error

	// postDelegateUpdate hands a delegate's end_turn=false message to its
	// parent (Session.postDelegateUpdate); it returns nil for a root.
	postDelegateUpdate func(ctx context.Context, message string) *delegateUpdateDelivery

	// inlineDelegateProgress reports whether the running generation is
	// InlineOnly and forwards concise progress telemetry to the owning cell
	// without queueing a parent L1 PacketUpdate.
	inlineDelegateProgress func(ctx context.Context, message string) bool

	// steering queue access for the communicate handler.
	steer               func(msg, kind string) error
	steerTaskCompletion func(msg string, blockingDelegateIDs []string) error
	drainSteering       func() []steeringMessage
	prependSteering     func(entries []steeringMessage)

	// abort returns a non-nil error when the session is closing (= Session.abortIfClosing).
	abort func(ctx context.Context) error

	// resultToolName is the effective name of the communicate tool.
	resultToolName         func() string
	communicateOutputBound bool

	// memoryToolsStripped reports that this session has no memory namespace
	// (memoryNamespaceUnavailable), so filterUnavailableMemoryTools will remove
	// every memory_-prefixed name — which makes the whole prefix unavailable as
	// a result tool name (issue #4218). The flag is fixed for a session.
	memoryToolsStripped bool

	// toolNameMap is the profile's canonical→provider-visible tool name map
	// (provider.Profile.ToolNameMap). The result tool's registration refuses a
	// name that is already advertised as a registered tool's wire alias
	// (issue #4218): rebuildToolDefsCache drops a registry tool whose wire name
	// is taken, so a result tool named that way is never advertised at all.
	// Nil for surfaces that keep canonical names.
	toolNameMap map[string]string

	// nativeWebSearch reports that this session's request will carry the
	// provider's own web_search tool: the profile capability, narrowed by a
	// network-off sandbox policy (Session.providerWebSearchEnabled) and by the
	// wire protocol actually injecting it (protocolInjectsNativeWebSearch). The
	// anthropic protocol strips any function tool of that name before injecting
	// its server-side tool (llm/providers/anthropic/request.go), so the name
	// cannot hold the result tool there.
	nativeWebSearch bool

	// cmdTimeouts is a live getter for the default and max shell command
	// timeouts. It reads cfg on every call so cfg mutations are visible;
	// the values are NOT snapshotted at registration time.
	cmdTimeouts func() (def, maxTimeout int)

	// registerTool defaults to Registry.Register. Tests may inject registration
	// failures to exercise the error propagation contract of register helpers.
	registerTool func(*tool.Registry, tool.RegisteredTool) error

	// readGuard exposes read-before-write checks without exposing the history.
	readGuard readGuard

	// taskGuard exposes task-store access and the task reminder bookkeeping,
	// all guarded by the session's own mutex.
	taskGuard taskGuard

	// blockingDelegateIDs reports this session's live inline-waited delegates.
	// Background delegates and terminal delegates are intentionally excluded.
	blockingDelegateIDs func() []string

	// goalGuard exposes goal-store access and the ordered terminal mutation.
	goalGuard goalGuard

	// notesGuard exposes the shared-notes store (Task 3 methods) without
	// leaking the concrete *Session type into the handler closures.
	notesGuard notesGuard

	// worktreeGuard admits whole manage_worktree operations on the close fence.
	worktreeGuard worktreeGuard

	// now reports the session's current time through its injected clock, so
	// goal-terminal timestamps run on the same clock as the rest of the lifecycle.
	now func() time.Time

	// compact-tool surface: forward the atomic, generation-owned compaction
	// request (note + instructions + reload selection) and current pressure to
	// the handler.
	requestSkillCompaction func(ctx context.Context, note, instructions string, selection schema.SkillReloadSelection) (uint64, error)
	externalCompaction     func(ctx context.Context, req ExternalCompactionRequest) (string, error)
	pressure               func() float64
	hasFoldableHistory     func() bool

	// skillInventory exposes the session's successful-activation inventory so
	// the compact tool can validate a reload selection.
	skillInventory func() map[string]schema.SkillInventoryEntry

	// setCommunicateTerminal is the terminal communicate result writer (issue
	// #570). Live sessions get the Session-owned atomic capture
	// (Session.acceptCommunicateTerminal): a call's message/reply/output and its
	// raw structured value are accepted together under one lock — the first
	// completed terminal call wins BOTH slots, so one call's structured value can
	// never fill another call's capture. It returns whether this call won.
	// Direct tool dependency constructions that predate lease-aware stable
	// delegates may inject simpler writers.
	//
	// structured is the raw output value the model emitted, before communicate
	// canonicalization, for delegate structured_result capture. Nil means the
	// call carried no explicit structured output; an explicit JSON null is
	// passed as json.RawMessage("null"), which is non-nil and therefore present.
	setCommunicateTerminal func(ctx context.Context, message, reply, output string, structured any) bool
	// setCommunicateTerminalAwaitAnswer is setCommunicateTerminal carrying the
	// call's await-answer verdict, so one atomic capture records both.
	setCommunicateTerminalAwaitAnswer func(ctx context.Context, message, reply, output string, structured any, awaitAnswer bool) bool
	// canAwaitAnswer reports whether this session has a human partner to wait
	// on. It is fixed for a session's lifetime, keeping the advertised tool list
	// KV-cache invariant.
	canAwaitAnswer         func() bool
	communicateStopPending func() bool

	// runningJobIDs lists this session's own running (session-launched,
	// non-nested) job ids. The communicate handler uses it to warn when
	// end_turn=true is called while work is still in flight.
	runningJobIDs func() []string

	// Quiet yields end the turn without capturing or delivering a report.
	canQuietlyYield  func(context.Context) error
	recordQuietYield func()

	// turnEndsProcess mirrors SessionConfig.TurnEndsProcess so the end_turn
	// warning can tell the truth about what happens to those jobs. Captured by
	// value: the flag is fixed for a session's lifetime.
	turnEndsProcess bool

	// skillActivate runs one use_skill invocation through the shared
	// activation pipeline (Session.skillToolActivate): full-catalog
	// resolution, current policy, shared loading/rendering, and the typed
	// pending identity for the delivery pipeline.
	skillActivate func(ctx context.Context, skillName, toolCallID string) (any, error)

	// skillLoadDoc runs one use_skill companion-doc invocation through the same
	// resolution and policy checks, reading bundled content from the embedded
	// tree or a filesystem doc through read_file.
	skillLoadDoc func(ctx context.Context, skillName, docPath, toolCallID string) (any, error)

	// advertisedBundledFile reads one raw embedded file under a bundled skill
	// directory the launch prompt advertised to this session, so a read_file-only
	// delegate can follow the prompt's read_file pointer for a bundled skill.
	advertisedBundledFile func(source string) ([]byte, bool)

	// reasoningEffortLevels is captured once for the task_list tool definition.
	reasoningEffortLevels []string

	// stateDir and sessionID locate the current session's transcript bucket and
	// transcript file. They are the inputs the transcript tools pass to
	// transcriptsearch.Resolve; an empty stateDir means state persistence is off, in
	// which case archived session transcript tools are not advertised.
	stateDir  string
	sessionID string

	// flushLiveJobOutput publishes a job's output metadata when this process
	// still runs the job, so a path-based transcript or artifact read observes
	// bytes appended since the output store's last periodic barrier. A closed or
	// out-of-process job has no live owner and needs no flush.
	flushLiveJobOutput func(jobID string) error

	// currentMeta returns the live SessionMeta of the current session, used as
	// the render metadata when a transcript read resolves to the current session
	// (a non-current session's meta is loaded from its meta.json instead).
	currentMeta func() schema.SessionMeta

	// openArtifact resolves only opaque capabilities in this root session tree.
	// The store, its paths, and the owning Session remain hidden behind this
	// read-only closure.
	openArtifact func(ref string) (artifactReadSeekCloser, error)
}

// sendTaskCompletionSteering keeps direct toolDeps constructions compatible
// with the pre-metadata contract: their generic steer callback still delivers
// the model-visible machine payload and tasks-done kind. Normal sessions take
// the typed callback branch and retain the parallel event metadata as well.
func (d *toolDeps) sendTaskCompletionSteering(msg string, blockingDelegateIDs []string) error {
	if d.steerTaskCompletion != nil {
		return d.steerTaskCompletion(msg, blockingDelegateIDs)
	}
	if d.steer != nil {
		return d.steer(msg, events.SteeringKindTasksDone)
	}
	return nil
}

// register installs a tool through the test registration seam when one is set.
func (d *toolDeps) register(reg *tool.Registry, t tool.RegisteredTool) error {
	if d != nil && d.registerTool != nil {
		return d.registerTool(reg, t)
	}
	return reg.Register(t)
}

type artifactReadSeekCloser interface {
	io.ReaderAt
	io.Seeker
	io.Closer
}

// readGuard lets handlers record reads and changes through the session,
// which resolves paths and serializes access to the file history.
type readGuard struct {
	trackRead              func(path string)
	trackChange            func(path string, deleted bool)
	patchFileState         func(path string) tool.PatchFileState
	readBeforeWriteWarning func(path string) string
}

func (g readGuard) TrackRead(path string) { g.trackRead(path) }

func (g readGuard) TrackChange(path string, deleted bool) {
	if g.trackChange != nil {
		g.trackChange(path, deleted)
	} else if !deleted && g.trackRead != nil {
		g.trackRead(path)
	}
}

func (g readGuard) PatchFileState(path string) tool.PatchFileState {
	if g.patchFileState != nil {
		return g.patchFileState(path)
	}
	return tool.PatchFileStateUnknown
}

func (g readGuard) ReadBeforeWriteWarning(path string) string {
	return g.readBeforeWriteWarning(path)
}

func (s *Session) fileReadGuard(env execenv.ExecutionEnvironment) readGuard {
	warn := s.readBeforeWriteWarning
	if env != nil {
		warn = func(path string) string { return s.readBeforeWriteWarningIn(env, path) }
	}
	return readGuard{
		trackRead:              s.trackReadFile,
		trackChange:            s.trackFileChange,
		patchFileState:         s.patchFileState,
		readBeforeWriteWarning: warn,
	}
}

// fileToolTracker is the session's read-before-write guard for file
// operations over env, as the file tools' tracker.
func (s *Session) fileToolTracker(env execenv.ExecutionEnvironment) filetool.Tracker {
	return fileToolTrackerFrom(s.fileReadGuard(env))
}

// fileToolTrackerFrom adapts a read guard to the file tools' tracker.
func fileToolTrackerFrom(g readGuard) filetool.Tracker {
	return filetool.Tracker{
		TrackRead:              g.trackRead,
		TrackChange:            g.trackChange,
		PatchFileState:         g.patchFileState,
		ReadBeforeWriteWarning: g.readBeforeWriteWarning,
	}
}

// taskGuard is a thin facade over Session-owned task state. It uses the same
// s.mu as the rest of the session — it does NOT introduce a second mutex.
type taskGuard struct {
	getOrCreateTaskStore func() *taskpkg.TaskStore
	markUsed             func()
	// beforeBareTaskView is a test-only scheduling seam immediately before a
	// bare task-list view. Production leaves it nil.
	beforeBareTaskView func()
	// afterFailedTaskReload is a test-only scheduling seam after a failed retry
	// Load has released the store lock. Production leaves it nil.
	afterFailedTaskReload func()
	// beforeAutoAdvance is a test-only seam immediately before a post-commit
	// auto-advance update. Production leaves it nil.
	beforeAutoAdvance func()
}

func (g taskGuard) Store() *taskpkg.TaskStore { return g.getOrCreateTaskStore() }

// MarkUsed records that the task_list tool was invoked this round (updates the
// reminder counters under s.mu).
func (g taskGuard) MarkUsed() { g.markUsed() }

// goalGuard is a thin lazy-accessor facade over the session's goal store.
// The goal store carries its own mutex (unlike taskGuard which uses s.mu).
type goalGuard struct {
	getOrCreateGoalStore func() *goal.Store
	transitionTerminal   func(goal.Status, string) (goal.Snapshot, goal.SetTerminalResult)
}

// Store returns the session's goal store, initializing it if needed.
func (g goalGuard) Store() *goal.Store { return g.getOrCreateGoalStore() }

// TransitionTerminal transitions the goal store terminal status through the
// owning Session when available.
func (g goalGuard) TransitionTerminal(status goal.Status, reason string, now time.Time) (goal.Snapshot, goal.SetTerminalResult) {
	if g.transitionTerminal != nil {
		return g.transitionTerminal(status, reason)
	}
	return g.Store().TransitionTerminal(status, reason, now)
}

// notesGuard is a thin facade over the session's shared-notes store. It uses
// the same s.mu as the rest of the session — it does NOT introduce a second
// mutex. Every method forwards to an existing *Session method, preserving all
// locking; notesGuard adds no behavior of its own.
type notesGuard struct {
	// mutateAgentNote stores the agent note, persists it, and emits the
	// resulting snapshot as one serialized unit under notesUpdateMu.
	mutateAgentNote func(note string) (stored string, changed bool, human, agent string, err error)
	// mutateAddURL appends the URL entry, persists it, and emits the
	// resulting list as one serialized unit under notesUpdateMu.
	mutateAddURL func(rawURL, label string) (entry schema.SessionURL, urls []schema.SessionURL, err error)
	// mutateRemoveURL deletes the entry, persists the removal, and emits the
	// resulting list as one serialized unit under notesUpdateMu.
	mutateRemoveURL func(id string) (removed bool, urls []schema.SessionURL, err error)
	// snapshotAll reads human note, agent note, and URL list under s.mu.
	snapshotAll func() (human, agent string, urls []schema.SessionURL)
}

// SnapshotAll reads human note, agent note, and URL list together.
func (g notesGuard) SnapshotAll() (human, agent string, urls []schema.SessionURL) {
	return g.snapshotAll()
}

// newToolDeps builds the tool dependency surface from a session. Every member
// is a forwarder to an existing method or field, so behavior and locking are
// unchanged. Built once in registerCoreTools.
func newToolDeps(s *Session) *toolDeps {
	return &toolDeps{
		registerTool:           s.cfg.testOnly.registerTool,
		emit:                   s.emit,
		deliverCommunicate:     s.deliverCommunicate,
		postDelegateUpdate:     s.postDelegateUpdate,
		inlineDelegateProgress: s.forwardInlineDelegateProgress,
		steer:                  s.steerKind,
		steerTaskCompletion:    s.steerTaskCompletion,
		drainSteering:          s.drainSteeringForCommunicate,
		prependSteering:        s.prependSteering,
		abort:                  s.abortIfClosing,
		resultToolName:         s.resultToolName,
		communicateOutputBound: s.profile.HasCommunicateOutputOverride(),
		cmdTimeouts: func() (int, int) {
			return s.cfg.DefaultCommandTimeoutMS, s.cfg.MaxCommandTimeoutMS
		},
		readGuard: s.fileReadGuard(nil),
		taskGuard: taskGuard{
			getOrCreateTaskStore: s.getOrCreateTaskStore,
			markUsed: func() {
				s.mu.Lock()
				s.taskToolEverUsed = true
				s.taskToolLastRound = s.totalRounds
				s.mu.Unlock()
			},
		},
		blockingDelegateIDs: func() []string {
			if s.delegateController == nil {
				return nil
			}
			return s.delegateController.blockingDelegateIDs(s.delegateRootSessionID, s.owningDelegateID)
		},
		goalGuard: goalGuard{
			getOrCreateGoalStore: s.getOrCreateGoalStore,
			transitionTerminal:   s.transitionGoalTerminal,
		},
		notesGuard: notesGuard{
			mutateAgentNote: s.mutateAgentNoteSerialized,
			mutateAddURL:    s.mutateSessionURLAddSerialized,
			mutateRemoveURL: s.mutateSessionURLRemoveSerialized,
			snapshotAll:     s.notesSnapshotAll,
		},
		worktreeGuard: worktreeGuard{
			beginOp:      s.beginEnvWork,
			endOp:        s.endEnvWork,
			create:       s.worktreeCreate,
			switchByName: s.worktreeSwitchByName,
			switchByPath: s.worktreeSwitchByPath,
			adoptOp:      s.worktreeAdopt,
			exitOp:       s.worktreeExit,
			removeOp:     s.worktreeRemove,
			listOp:       s.worktreeList,
			sweepOp:      s.worktreeSweep,
			disposeOp:    s.worktreeDispose,
			unlockOp:     s.worktreeUnlock,
			disposeOnly:  s.worktreeDisposeOnlySurface,
		},
		now:                               s.sclock().Now,
		requestSkillCompaction:            s.requestSkillCompaction,
		externalCompaction:                s.cfg.ExternalCompaction,
		pressure:                          s.contextPressure,
		hasFoldableHistory:                s.hasFoldableHistory,
		skillInventory:                    s.skillInventorySnapshot,
		setCommunicateTerminal:            s.acceptCommunicateTerminal,
		setCommunicateTerminalAwaitAnswer: s.acceptCommunicateTerminalAs,
		canAwaitAnswer:                    s.canAwaitAnswer,
		communicateStopPending:            s.hasReplyStopHook,
		runningJobIDs:                     func() []string { return sessionRunningWorkIDs(s) },
		canQuietlyYield:                   s.canQuietlyYield,
		recordQuietYield:                  s.recordQuietYield,
		turnEndsProcess:                   s.cfg.TurnEndsProcess,
		memoryToolsStripped:               memoryNamespaceUnavailable(&s.cfg),
		toolNameMap:                       s.profile.ToolNameMap(),
		nativeWebSearch:                   s.providerWebSearchEnabled(s.profile) && protocolInjectsNativeWebSearch(s.profile.Protocol()),
		skillActivate:                     s.skillToolActivate,
		skillLoadDoc:                      s.skillToolLoadDoc,
		advertisedBundledFile:             s.readAdvertisedBundledFile,
		reasoningEffortLevels:             s.profile.ReasoningEffortLevels(),
		stateDir:                          s.stateDir,
		sessionID:                         s.id,
		flushLiveJobOutput:                s.flushLiveJobOutput,
		currentMeta:                       s.Meta,
		openArtifact: func(ref string) (artifactReadSeekCloser, error) {
			if s.artifactStore == nil {
				return nil, artifactstore.ErrExpired
			}
			return s.artifactStore.Open(ref)
		},
	}
}

var (
	profileToolRegistryCacheMu sync.Mutex
	profileToolRegistryCache   = map[string]*tool.Registry{}
)

// newProfileToolRegistry builds a tool registry seeded with the profile's
// canonical tool definitions and placeholder executors; registerCoreTools wires
// the real executors afterward. The registry is keyed by canonical tool names —
// provider-specific renaming is applied only when advertising tools to the
// model (see rebuildToolDefsCache). A definition the registry rejects returns
// an error rather than leaving its placeholder absent.
func newProfileToolRegistry(p *provider.Profile) (*tool.Registry, error) {
	if p == nil {
		return tool.NewRegistry(), nil
	}
	return newProfileToolRegistryForDefs(p.ToolDefinitions())
}

func newProfileToolRegistryForDefs(defs []llm.ToolDefinition) (*tool.Registry, error) {
	key, cacheable := profileToolRegistryCacheKey(defs)
	if !cacheable {
		return buildProfileToolRegistry(defs)
	}

	profileToolRegistryCacheMu.Lock()
	defer profileToolRegistryCacheMu.Unlock()
	if cached := profileToolRegistryCache[key]; cached != nil {
		return cached.Clone(), nil
	}
	reg, err := buildProfileToolRegistry(defs)
	if err != nil {
		return nil, err
	}
	profileToolRegistryCache[key] = reg.Clone()
	return reg, nil
}

func profileToolRegistryCacheKey(defs []llm.ToolDefinition) (string, bool) {
	b, err := json.Marshal(defs)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func buildProfileToolRegistry(defs []llm.ToolDefinition) (*tool.Registry, error) {
	reg := tool.NewRegistry()
	for _, td := range defs {
		if err := reg.Register(tool.RegisteredTool{
			Definition: td,
			OmitIntent: td.Name == "communicate",
			Exec:       profilePlaceholderExecutor,
		}); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// profilePlaceholderExecutor is the executor buildProfileToolRegistry installs
// on every profile definition it seeds. registerCoreTools replaces each seeded
// definition with the real handler; a definition still carrying this executor
// was never wired. It is a named function, not a closure, so tests can identify
// it by symbol without invoking a real tool.
func profilePlaceholderExecutor(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
	return nil, errors.New("tool executor not wired")
}

func registerMinimalWorktreeTools(reg *tool.Registry, s *Session) error {
	deps := newToolDeps(s)
	if err := registerFileTools(reg, deps); err != nil {
		return err
	}
	if err := registerWorktreeTool(reg, deps); err != nil {
		return err
	}
	return registerCommunicateTool(reg, deps)
}

// registerListingTools registers list_dir, grep, glob and apply_patch at the
// session's registration point, binding them to the session's read guard and
// the provider-visible list_dir name.
func registerListingTools(reg *tool.Registry, s *Session, deps *toolDeps) error {
	return filetool.RegisterListing(reg, deps.register, filetool.Listing{
		Tracker: deps.fileToolTracker(),
		ProviderVisibleToolName: func() string {
			if s == nil {
				return ""
			}
			return s.providerVisibleToolName("list_dir")
		},
	})
}

func registerCoreTools(reg *tool.Registry, s *Session) error {
	deps := newToolDeps(s)
	if err := registerFileTools(reg, deps); err != nil {
		return err
	}
	if local, ok := s.env.(*execenv.LocalExecutionEnvironment); ok && local.AppsDir() != "" && s.cfg.Project.ID != "" && s.stateDir != "" {
		if err := deps.register(reg, displayHTMLTool(s.stateDir, s.id)); err != nil {
			return err
		}
	}
	if err := registerMemoryTools(reg, s); err != nil {
		return err
	}
	if err := registerShellTools(reg, s, deps); err != nil {
		return err
	}
	if err := registerListingTools(reg, s, deps); err != nil {
		return err
	}
	if err := registerJobTools(reg, s, deps); err != nil {
		return err
	}
	for _, rt := range transcriptTools(deps) {
		if err := deps.register(reg, rt); err != nil {
			return err
		}
	}
	if !s.cfg.ToolsOnly {
		if err := registerDelegateTool(reg, s); err != nil {
			return err
		}
	}
	if s.cfg.SessionSpawning && !s.isSubagentSession() {
		if err := registerStartSessionTool(reg, s); err != nil {
			return err
		}
	}
	if s.modelSnapshot != nil {
		if _, inline := inlineModelSnapshot(*s.modelSnapshot); !inline {
			if err := registerModelListTool(reg, s); err != nil {
				return err
			}
		}
	}
	if err := registerTaskTools(reg, deps); err != nil {
		return err
	}
	if err := registerGoalTools(reg, deps); err != nil {
		return err
	}
	if err := registerNotesTools(reg, deps); err != nil {
		return err
	}
	if !s.cfg.ToolsOnly {
		if err := registerWorktreeTool(reg, deps); err != nil {
			return err
		}
		if err := registerCompactTool(reg, deps); err != nil {
			return err
		}
	} else if !s.cfg.ToolsOnlyChild && s.cfg.ExternalCompaction != nil {
		if err := registerCompactTool(reg, deps); err != nil {
			return err
		}
	}
	// Read the active profile, auxiliary caller and transport at fetch time.
	web := webfetch.Tool(webfetch.Deps{
		CacheDir:  CacheDir,
		Client:    func() *http.Client { return s.httpClient },
		ToolsOnly: func() bool { return s.cfg.ToolsOnly },
		Profile:   s.currentProfile,
		Complete: func(ctx context.Context, profile *provider.Profile, req singlecall.CompleteRequest) (singlecall.Completion, error) {
			return s.auxLLM.Complete(ctx, profile, req)
		},
	})
	if err := deps.register(reg, web); err != nil {
		return err
	}
	// Interactive roots can ask through the native registry or ACP's
	// full-mode MCP bridge. A one-shot root can attach a responder.
	// Keep the tool out of every child's registry.
	if s.hasHumanPartnerToAsk() {
		if err := registerAskTool(reg, s, deps); err != nil {
			return err
		}
	}
	if err := registerSkillTool(reg, deps); err != nil {
		return err
	}
	for _, rt := range doctorTools(deps) {
		if err := deps.register(reg, rt); err != nil {
			return err
		}
	}
	if err := registerCodeModeTools(reg, s); err != nil {
		return err
	}
	if s.cfg.ToolsOnly {
		// External ACP harnesses own assistant replies and end turns via ACP
		// stopReason rather than Evener's communicate tool, ACP delegation is
		// hosted by acpdelegate rather than native in-process LLM subagents,
		// and external vendor processes keep a fixed launch cwd rather than
		// swapping worktrees mid-session. Remove any profile-seeded
		// placeholders so registry, prompts, and MCP stay aligned.
		reg.Remove(tool.DefaultResultToolName)
		reg.Remove("delegate")
		reg.Remove("delegate_send")
		reg.Remove("manage_worktree")
		reg.SetResultToolName("")
		if s.peerMessagingEnabled() {
			if err := registerPeerSendTool(reg, s); err != nil {
				return err
			}
		}
		if s.cfg.ToolsOnlyChild {
			// Delegated ACP children run discrete parent-driven generations
			// without an autonomous inter-run wake loop, so job_watch cannot
			// wake them asynchronously.
			reg.Remove("job_watch")
		}
		return nil
	}
	// The result tool registers LAST so its own registration sees every other
	// intrinsic tool: a ResultToolName that names one of them is a collision,
	// not a rename (issue #4218). Nothing here depends on communicate being
	// registered earlier — the profile's use_skill stub and every other
	// registration are looked up by their own names.
	return registerCommunicateTool(reg, deps)
}

var oneShotCeremonyToolNames = []string{"notes_agent_set", "notes_read", "urls_add", "urls_remove"}

// omitOneShotCeremonyTools strips ceremony tools that only matter when a
// later turn or session can read them, and records the subset that survived
// earlier policy and subagent filters so one-shot delegates can re-admit
// eligible notes_* tools on persistent resume.
func omitOneShotCeremonyTools(reg *tool.Registry, s *Session) {
	if s == nil || !s.cfg.TurnEndsProcess {
		return
	}
	var omitted map[string]bool
	for _, name := range oneShotCeremonyToolNames {
		if reg.Get(name) != nil {
			if omitted == nil {
				omitted = make(map[string]bool, len(oneShotCeremonyToolNames))
			}
			omitted[name] = true
			reg.Remove(name)
		}
	}
	s.setOneShotOmittedTools(omitted)
}
