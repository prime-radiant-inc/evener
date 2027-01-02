package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/displaytool"
	"primeradiant.com/evener/agent/internal/doctortool"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/webfetch"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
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
	postDelegateUpdate func(ctx context.Context, message string) *toolexec.DelegateUpdateDelivery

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
	readGuard filetool.Tracker

	// taskGuard exposes task-store access and the task reminder bookkeeping,
	// all guarded by the session's own mutex.
	taskGuard taskGuard

	// blockingDelegateIDs reports this session's live inline-waited delegates.
	// Background delegates and terminal delegates are intentionally excluded.
	blockingDelegateIDs func() []string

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

func (s *Session) fileToolTracker(env execenv.ExecutionEnvironment) filetool.Tracker {
	warn := s.readBeforeWriteWarning
	if env != nil {
		warn = func(path string) string { return s.readBeforeWriteWarningIn(env, path) }
	}
	return filetool.Tracker{
		TrackRead:              s.trackReadFile,
		TrackChange:            s.trackFileChange,
		PatchFileState:         s.patchFileState,
		ReadBeforeWriteWarning: warn,
	}
}

// taskGuard is a thin facade over Session-owned task state. It uses the same
// s.mu as the rest of the session — it does NOT introduce a second mutex.
type taskGuard struct {
	getOrCreateTaskStore func() *taskpkg.TaskStore
	markUsed             func()
}

func (g taskGuard) Store() *taskpkg.TaskStore { return g.getOrCreateTaskStore() }

// MarkUsed records that the task_list tool was invoked this round (updates the
// reminder counters under s.mu).
func (g taskGuard) MarkUsed() { g.markUsed() }

type taskToolHost struct{ deps *toolDeps }

func (h taskToolHost) Store() *taskpkg.TaskStore { return h.deps.taskGuard.Store() }
func (h taskToolHost) MarkUsed()                 { h.deps.taskGuard.MarkUsed() }
func (h taskToolHost) Emit(d events.EventData)   { h.deps.emit(d) }
func (h taskToolHost) Steer(t, k string) error   { return h.deps.steer(t, k) }
func (h taskToolHost) BlockingDelegateIDs() []string {
	if h.deps.blockingDelegateIDs == nil {
		return nil
	}
	return h.deps.blockingDelegateIDs()
}
func (h taskToolHost) SendCompletionSteering(blockingDelegateIDs []string, allDone bool) error {
	return h.deps.sendTaskCompletionSteering(taskReminderTerminalWhileDelegatesRun(h.deps.resultToolName(), blockingDelegateIDs, allDone), blockingDelegateIDs)
}

func registerTaskTools(reg *tool.Registry, deps *toolDeps) error {
	return tasktool.Register(reg, deps.register, deps.reasoningEffortLevels, taskToolHost{deps: deps})
}

type shellToolHost struct {
	session *Session
	deps    *toolDeps
}

func (h shellToolHost) RefuseSleepOnly(command string) error {
	return h.session.refuseSleepOnlyShell(command)
}

func (h shellToolHost) RecordDetached(started execenv.DetachedProcess) {
	if h.session != nil {
		h.session.recordDetachedProcess(started)
	}
}

func (h shellToolHost) CommandTimeouts() (int, int) {
	if h.deps == nil || h.deps.cmdTimeouts == nil {
		return 0, 0
	}
	return h.deps.cmdTimeouts()
}

func (h shellToolHost) RunStreaming(ctx context.Context, se execenv.StreamingExecutor, req shelltool.Request) (shelltool.Result, error) {
	if h.session == nil || h.session.jobManager == nil {
		return shelltool.Result{}, errors.New("shell jobs require an initialized JobManager")
	}
	return runShell(ctx, h.session.jobManager, se, req), nil
}

func (h shellToolHost) Notice() shelltool.Notice {
	return shelltool.Notice{
		TurnEndsProcess: h.session.cfg.TurnEndsProcess,
		ResultToolName:  h.session.resultToolName(),
		NoResultTool:    h.session.cfg.ToolsOnly,
		NoAutoWake:      h.session.cfg.ToolsOnlyChild,
	}
}

func registerShellTools(reg *tool.Registry, s *Session, deps *toolDeps) error {
	outerCallID := func(ctx context.Context) string {
		id, _ := ctx.Value(ctxOuterToolCallID).(string)
		return id
	}
	return shelltool.Register(reg, deps.register, outerCallID, shellToolHost{session: s, deps: deps})
}

type compactToolHost struct{ deps *toolDeps }

func (h compactToolHost) SkillInventory() map[string]schema.SkillInventoryEntry {
	return h.deps.skillInventory()
}

func (h compactToolHost) RequestCompaction(ctx context.Context, note, instructions string, sel schema.SkillReloadSelection) (uint64, error) {
	return h.deps.requestSkillCompaction(ctx, note, instructions, sel)
}

func (h compactToolHost) ExternalCompaction(ctx context.Context, req skillstate.ExternalCompactionRequest) (string, bool, error) {
	if h.deps.externalCompaction == nil {
		return "", false, nil
	}
	out, err := h.deps.externalCompaction(ctx, req)
	return out, true, err
}

func (h compactToolHost) Pressure() float64 {
	return h.deps.pressure()
}

func (h compactToolHost) HasFoldableHistory() bool {
	return h.deps.hasFoldableHistory != nil && h.deps.hasFoldableHistory()
}

func registerCompactTool(reg *tool.Registry, deps *toolDeps) error {
	return skillstate.RegisterCompact(reg, deps.register, compactToolHost{deps: deps})
}

// registerFileTools registers read_file, write_file and edit_file at the
// session's registration point, binding each handler to the session's read
// guard and advertised bundled files.
func registerFileTools(reg *tool.Registry, deps *toolDeps) error {
	return filetool.RegisterCore(reg, deps.register, filetool.Core{
		Tracker:               deps.readGuard,
		AdvertisedBundledFile: deps.advertisedBundledFile,
	})
}

// readAdvertisedBundledFile returns one raw embedded file under a bundled
// skill directory the launch prompt advertised to this session. It uses the
// prompt's own skill filter, so a read_file-only delegate can read what the
// prompt told it to read and nothing the session was not offered.
func (s *Session) readAdvertisedBundledFile(source string) ([]byte, bool) {
	embeddedPath, ok := strings.CutPrefix(source, skill.BundledSourcePrefix)
	if !ok || embeddedPath == "" {
		return nil, false
	}
	for _, descriptor := range s.skills.Catalog().ModelEntries() {
		if !descriptor.Bundled {
			continue
		}
		dirName, ok := strings.CutPrefix(descriptor.Meta.Dir, skill.BundledSourcePrefix)
		if !ok || dirName == "" || !strings.HasPrefix(embeddedPath, dirName+"/") {
			continue
		}
		if !s.skillAvailableToSession(descriptor.CatalogName) || skill.IsAutoDisclosedGuideSkill(descriptor) {
			return nil, false
		}
		data, _, err := skill.ReadBundledFile(descriptor, embeddedPath)
		if err != nil {
			return nil, false
		}
		return data, true
	}
	return nil, false
}

func registerModelListTool(reg *tool.Registry, s *Session) error {
	return reg.Register(tool.RegisteredTool{
		Definition: tool.DefModelList(), ReadOnly: true,
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			cursor, _ := args["cursor"].(string)
			// Zero leaves a bound unspecified, for Page to fill from the
			// cursor or the defaults.
			count, bytes := 0, 0
			if n, ok := args["max_count"].(float64); ok && n > 0 {
				count = int(n)
			}
			if n, ok := args["max_bytes"].(float64); ok && n > 0 {
				bytes = int(n)
			}
			if count > modelavailability.DefaultInlineMaxCount || bytes > modelavailability.DefaultInlineMaxBytes {
				return nil, errors.New("page bounds exceed contract")
			}
			page, err := s.modelSnapshot.Page(cursor, count, bytes)
			if err != nil {
				// A non-nil value beside an error is rendered instead of the
				// error, so the model would see an empty page.
				return nil, err
			}
			return page, nil
		},
	})
}

func enforceModelListJSONLimits(reg *tool.Registry) {
	if reg == nil {
		return
	}
	registered := reg.Get("model_list")
	if registered == nil {
		return
	}

	override := schema.ToolOutputLimit{Strategy: registered.Limit.Strategy}
	if registered.Limit.MaxChars < modelavailability.DefaultInlineMaxBytes {
		override.MaxChars = modelavailability.DefaultInlineMaxBytes
	}
	if registered.Limit.MaxLines > 0 && registered.Limit.MaxLines <= modelavailability.DefaultInlineMaxBytes {
		override.MaxLines = modelavailability.DefaultInlineMaxBytes + 1
	}
	if override.MaxChars == 0 && override.MaxLines == 0 {
		return
	}
	reg.OverrideLimits(map[string]schema.ToolOutputLimit{"model_list": override})
}

// StopJobForManager delegates to the ordinary human job_stop owner. The
// preflight prevents a refused terminal or unknown target from stopping its
// children before the owner can report the refusal.
func (s *Session) StopJobForManager(ctx context.Context, params appwire.SessionJobStopParams) (appwire.SessionJobStopResponse, error) {
	if !strings.HasPrefix(params.JobID, "job_") || params.MaxWaitMS < 0 {
		return appwire.SessionJobStopResponse{}, appwire.InvalidParams("job stop requires a job_ target and non-negative maxWaitMs")
	}
	_, record, err := s.nestedOrLocalJobManager(params.JobID)
	if err != nil {
		return appwire.SessionJobStopResponse{}, err
	}
	if record == nil || record.Status.IsTerminal() {
		return appwire.SessionJobStopResponse{}, appwire.InvalidParams("job is already terminal")
	}
	args := map[string]any{"job_id": params.JobID, "include_children": params.IncludeChildren, "max_wait_ms": params.MaxWaitMS}
	result, err := jobStopTool(ctx, s, args, 0)
	if err != nil {
		return appwire.SessionJobStopResponse{}, err
	}
	state := result.(tool.StateResult).State.(jobStopResult)
	return appwire.SessionJobStopResponse{JobID: state.JobID, Status: state.Status, Outcome: state.Outcome}, nil
}

// StopOwnedDelegateForManager uses the human job_stop dlg_ route, not the
// distinct single-run DelegateStopParams RPC.
func (s *Session) StopOwnedDelegateForManager(ctx context.Context, params appwire.SessionOwnedDelegateStopParams) (appwire.SessionJobStopResponse, error) {
	if !strings.HasPrefix(params.DelegateID, "dlg_") || params.MaxWaitMS < 0 {
		return appwire.SessionJobStopResponse{}, appwire.InvalidParams("owned delegate stop requires a dlg_ target and non-negative maxWaitMs")
	}
	if controller := s.delegateController; controller != nil {
		controller.mu.Lock()
		members := controller.subtreeMembersLocked(params.DelegateID)
		settled := !controller.runtimeReclamationIntersectsProcessWorkLocked(members)
		for id := range members {
			aggregate := controller.durable[id]
			if aggregate == nil || aggregate.CurrentRunOpen || aggregate.PendingStopSeq != 0 {
				settled = false
				break
			}
		}
		var status string
		if settled {
			// A closed generation can still own shell receipts after exhaustion.
			// Only a work-free subtree may bypass the shared human stop owner.
			status = string(controller.captureDelegateSnapshotLocked(params.DelegateID).lifecycle)
		}
		controller.mu.Unlock()
		if settled {
			return appwire.SessionJobStopResponse{JobID: params.DelegateID, Status: status, Outcome: "already_stopped"}, nil
		}
	}
	result, err := jobStopTool(ctx, s, map[string]any{"job_id": params.DelegateID, "max_wait_ms": params.MaxWaitMS}, 0)
	if err != nil {
		return appwire.SessionJobStopResponse{}, err
	}
	state := result.(tool.StateResult).State.(jobStopResult)
	return appwire.SessionJobStopResponse{JobID: state.JobID, Status: state.Status, Outcome: state.Outcome}, nil
}

// flushLiveJobOutput publishes the output metadata of a job this process is
// still running. Path readers clamp to the published window, so the publish is
// what makes bytes appended since the last barrier visible to them. The job ID
// encodes its owner, and watchHolderSessions names every live session in this
// process (the root, delegates, and their descendants), so one lookup covers a
// reader in this session, a delegate, or an ancestor. A saved or out-of-process
// job has no live holder and keeps the sidecar it has.
func (s *Session) flushLiveJobOutput(jobID string) error {
	holder := s.jobOwnerSession(jobID)
	if holder == nil || holder.jobManager == nil {
		return nil
	}
	return holder.jobManager.flushLiveJobOutput(jobID)
}

// jobOwnerSession finds the live session a job ID's encoded owner names, when
// that session is in this process's session tree. It covers reads in either
// direction: a delegate reading its root's job, or a session reading another
// live delegate's job. An unencoded ID or an owner outside the live tree names
// no running store.
func (s *Session) jobOwnerSession(jobID string) *Session {
	encoded := jobview.EncodedJobOwner(jobID)
	if encoded == "" {
		return nil
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.id == encoded {
			return holder
		}
	}
	return nil
}

var rootOnlyJobControlTools = []string{"delegate"}

func registerJobTools(reg *tool.Registry, s *Session, deps *toolDeps) error {
	return registerJobToolsWith(reg, func(registered tool.RegisteredTool) error {
		return deps.register(reg, registered)
	}, s)
}

func registerJobToolsWith(reg *tool.Registry, register func(tool.RegisteredTool) error, s *Session) error {
	if err := register(tool.RegisteredTool{
		Definition: tool.DefJobStatusNamed(s.resultToolName()), ReadOnly: true,
		Limit: schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			if _, hub := args["hub"]; hub {
				return s.hub.InvokeRead(ctx, sessionHubHost{s: s}, "job_status", args)
			}
			value, err := jobStatusTool(s, args, jobToolResultMaxChars(reg, "job_status"))
			return s.refuseRepeatedJobStatus(strings.TrimSpace(tool.StringArg(args, "job_id")), value, err)
		},
	}); err != nil {
		return err
	}
	jobList := tool.DefJobListNamed(s.resultToolName())
	if s.peerMessagingEnabled() {
		jobList = tool.WithPeerListing(jobList)
	}
	if err := register(tool.RegisteredTool{
		Definition: jobList, ReadOnly: true,
		PreValidate: func(args map[string]any) error {
			return hubtool.RejectUnavailablePeersArg(s.peerMessagingEnabled(), args)
		},
		Limit: schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			if _, hub := args["hub"]; hub {
				return s.hub.InvokeRead(ctx, sessionHubHost{s: s}, "job_list", args)
			}
			if _, peers := args["peers"]; peers {
				return s.hub.ListPeers(ctx, sessionHubHost{s: s}, args, jobToolResultMaxChars(s.reg, "job_list"))
			}
			return jobListTool(s, args, jobListOutputMaxChars(reg))
		},
	}); err != nil {
		return err
	}
	if err := register(tool.RegisteredTool{
		Definition: tool.DefJobStop(),
		Limit:      schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return jobStopTool(ctx, s, args, jobToolResultMaxChars(reg, "job_stop"))
		},
	}); err != nil {
		return err
	}
	return register(tool.RegisteredTool{
		Definition:  tool.DefJobWatchNamed(availableEventKindNames(), s.resultToolName()),
		Limit:       schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		PreValidate: watch.RejectHubArgs,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return jobWatchToolWithContext(ctx, s, args, jobToolResultMaxChars(reg, "job_watch"))
		},
	})
}

type jobToolHost struct {
	session *Session
}

func (h jobToolHost) ListJobs(filter jobview.Filter) (delegatetree.JobListSnapshot, error) {
	s := h.session
	jm, err := sessionJobManager(s)
	if err != nil {
		return delegatetree.JobListSnapshot{}, err
	}
	shellFilter := filter
	if shellFilter.Type == "" {
		shellFilter.Type = jobstore.JobShell
	} else if shellFilter.Type != jobstore.JobShell {
		shellFilter.Types = []jobstore.JobType{jobstore.JobShell}
	}
	shellFilter.Offset = 0
	shellFilter.Limit = 0

	snap := delegatetree.JobListSnapshot{
		Now:           s.sclock().Now(),
		ToolNameMap:   s.currentToolNameMap(),
		TurnSlots:     turnSlotOccupancyOf(s),
		Watches:       jm.liveWatchSummaries(),
		RecentWatches: jm.recentWatchSummaries(),
	}
	if filter.IncludeDescendants {
		shellFilter.Status = ""
		shellFilter.Statuses = nil
		rows, _, err := s.walkDescendantJobs(shellFilter)
		if err != nil {
			return delegatetree.JobListSnapshot{}, err
		}
		snap.ShellItems = rows
	} else {
		records, _, err := jm.listing().ListPage(shellFilter)
		if err != nil {
			return delegatetree.JobListSnapshot{}, err
		}
		snap.ShellRecords = records
	}
	visible := delegateRowsForSession(s, filter.IncludeNested || filter.IncludeDescendants)
	if len(visible) > 0 {
		snap.Delegates = make([]delegatetree.DelegateRow, len(visible))
		for i, row := range visible {
			snap.Delegates[i] = delegateTreeRowFromSnapshot(row.snapshot, row.depth)
		}
	}
	s.mu.Lock()
	allowance := s.delegationAllowance
	s.mu.Unlock()
	if canGrantDelegation(allowance) {
		snap.DelegationAllowance = allowance
	}
	return snap, nil
}

func (h jobToolHost) JobStatus(jobID string) (time.Time, *jobstore.JobRecord, error) {
	jm, rec, err := h.session.nestedOrLocalJobManager(jobID)
	if err != nil {
		return time.Time{}, nil, err
	}
	if string(rec.Type) == jobstore.DelegateResourceType {
		return time.Time{}, rec, nil
	}
	if live, liveErr := jm.findJobRecord(jobID); liveErr == nil {
		rec = live
	}
	return jm.now(), rec, nil
}

func (h jobToolHost) DelegateStatus(delegateID string) (delegatetree.DelegateStatusSnapshot, error) {
	s := h.session
	if s == nil || s.delegateController == nil {
		return delegatetree.DelegateStatusSnapshot{}, errors.New("delegate controller is unavailable")
	}
	for _, row := range delegateRowsForSession(s, true) {
		if row.snapshot.id == delegateID {
			return delegatetree.DelegateStatusSnapshot{
				Now:         s.sclock().Now(),
				Row:         delegateTreeRowFromSnapshot(row.snapshot, row.depth),
				ToolNameMap: s.currentToolNameMap(),
			}, nil
		}
	}
	return delegatetree.DelegateStatusSnapshot{}, fmt.Errorf("not_controllable: stable delegate %s is not visible to this session", delegateID)
}

func (h jobToolHost) StopJob(ctx context.Context, jobID string, includeChildren bool, maxWaitMS int) (jobstore.Status, *jobstore.JobRecord, error) {
	s := h.session
	jm, err := sessionJobManager(s)
	if err != nil {
		return "", nil, err
	}
	targetJM := jm
	if routed, rec, err := s.nestedOrLocalJobManager(jobID); err == nil {
		if string(rec.Type) == jobstore.DelegateResourceType {
			return "", nil, fmt.Errorf("legacy_delegate_activation: %s is a retired delegate activation alias; use its stable delegate_id", jobID)
		}
		targetJM = routed
	}
	var childStopErr error
	if includeChildren {
		_, childStopErr = s.stopChildren(jobID)
	}
	var previousStatus jobstore.Status
	if _, pre, lookupErr := s.nestedOrLocalJobManager(jobID); lookupErr == nil && pre != nil {
		previousStatus = pre.Status
	}
	rec, err := s.stopNestedOrLocal(jobID)
	if err != nil {
		return "", nil, errors.Join(childStopErr, err)
	}
	if maxWaitMS > 0 {
		done := targetJM.waitForJobDone(ctx, jobID, clampJobBlockTimeout(maxWaitMS))
		if _, latest, err := s.nestedOrLocalJobManager(jobID); err == nil {
			rec = latest
		}
		if !done && rec != nil && !rec.Status.IsTerminal() {
			pending := rec.Clone()
			pending.Reason = "stop_pending"
			rec = pending
		}
	}
	if childStopErr != nil {
		return "", nil, childStopErr
	}
	return previousStatus, rec, nil
}

func (h jobToolHost) StopDelegate(ctx context.Context, delegateID string, maxWaitMS int) (delegatetree.DelegateStopSnapshot, error) {
	s := h.session
	if s == nil || s.delegateController == nil {
		return delegatetree.DelegateStopSnapshot{}, errors.New("delegate controller is unavailable")
	}
	actor, err := s.delegateActor(ctx)
	if err != nil {
		return delegatetree.DelegateStopSnapshot{}, err
	}
	result, cancelPlan, plans, err := s.delegateController.StopSubtreeAndDrive(ctx, actor, delegateID)
	if err != nil {
		return delegatetree.DelegateStopSnapshot{}, err
	}
	executeDelegateCancelPlan(cancelPlan)
	s.stopSubtreeDrives(delegateID)
	s.endSubtreeOwnTimers(delegateID)
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		return delegatetree.DelegateStopSnapshot{}, err
	}
	completed := false
	if maxWaitMS > 0 {
		completed = waitForDelegateStopDone(ctx, s, result.done, clampJobBlockTimeout(maxWaitMS))
	}
	snap := delegatetree.DelegateStopSnapshot{
		Result: delegatetree.DelegateStopInput{
			ID:                result.id,
			PreviousLifecycle: result.previousLifecycle,
			Lifecycle:         result.lifecycle,
			Outcome:           result.outcome,
		},
		Completed:   completed,
		RequestedBy: actor.describe(),
		LiveWatches: s.liveWatchesDeliveringToDelegate(delegateID),
	}
	if completed {
		for _, row := range delegateRowsForSession(s, true) {
			if row.snapshot.id == delegateID {
				dr := delegateTreeRowFromSnapshot(row.snapshot, row.depth)
				snap.Row = &dr
				break
			}
		}
	}
	return snap, nil
}

func waitForDelegateStopDone(ctx context.Context, s *Session, done <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-done:
		return true
	default:
	}
	timer := s.sclock().NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C():
		return false
	case <-ctx.Done():
		return false
	}
}

func jobListTool(s *Session, args map[string]any, maxChars int) (any, error) {
	if _, hub := args["hub"]; hub {
		return nil, errors.New("hub discovery requires authenticated dispatch")
	}
	if _, err := sessionJobManager(s); err != nil {
		return "", err
	}
	return delegatetree.ExecJobList(jobToolHost{session: s}, args, maxChars)
}

func jobStatusTool(s *Session, args map[string]any, maxChars int) (any, error) {
	return delegatetree.ExecJobStatus(jobToolHost{session: s}, args, maxChars)
}

func delegateStatusTool(s *Session, delegateID string, maxChars int) (any, error) {
	return delegatetree.ExecJobStatus(jobToolHost{session: s}, map[string]any{"job_id": delegateID}, maxChars)
}

func jobStopTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	return delegatetree.ExecJobStop(ctx, jobToolHost{session: s}, args, maxChars)
}

func stopDelegate(ctx context.Context, s *Session, delegateID string, maxWaitMS int) (any, error) {
	return delegatetree.ExecJobStop(ctx, jobToolHost{session: s}, map[string]any{"job_id": delegateID, "max_wait_ms": maxWaitMS}, 0)
}

type watchToolHost struct {
	session *Session
	jm      *jobManager
}

func (h watchToolHost) CreateLocal(req watch.Request) (watch.Result, error) {
	if req.Target != "" && strings.HasPrefix(req.Target, "job_") {
		if ownerRes, forwarded, ownerErr := h.session.configureDescendantReceiverWatch(req); forwarded || ownerErr != nil {
			return ownerRes, ownerErr
		}
	}
	return h.jm.configureWatch(req)
}

func (h watchToolHost) CreateStable(ctx context.Context, source watch.Source, req watch.Request) (watch.Result, error) {
	if h.session.delegateController == nil {
		if source.Kind == watch.ParentSession {
			return watch.Result{}, errors.New("source_not_watchable: stable delegate controller is unavailable")
		}
		return watch.Result{}, errors.New("delegate controller is unavailable")
	}
	actor, err := h.session.delegateActor(ctx)
	if err != nil {
		return watch.Result{}, err
	}
	if source.Kind == watch.ParentSession {
		binding, bindErr := h.session.delegateController.ResolveParentWatchSource(actor)
		if bindErr != nil {
			return watch.Result{}, bindErr
		}
		return h.session.configureStableWatchOnSource("parent", binding, req)
	}
	binding, bindErr := h.session.delegateController.ResolveStableWatchSource(actor, source.Public)
	if bindErr != nil {
		return watch.Result{}, bindErr
	}
	return h.session.configureStableWatchOnSource(source.Public, binding, req)
}

func (h watchToolHost) Clear(watchID string) (watch.Result, error) {
	local, err := h.jm.hasWatchID(watchID)
	if err != nil {
		return watch.Result{}, err
	}
	if local {
		res, clearErr := h.jm.clearWatchByID(watchID)
		if clearErr == nil {
			h.session.cancelHubWatch(watchID)
		}
		return res, clearErr
	}
	if ownerRes, found, ownerErr := h.session.clearStableReceiverWatchByID(watchID); found || ownerErr != nil {
		return ownerRes, ownerErr
	}
	if receiverSession, receiverDelegate, ok := h.session.receiverWatchAnywhereByID(watchID); ok {
		if h.session.delegateController == nil || !h.session.delegateController.watchClearAuthority(h.session.ID(), h.session.owningDelegateID, receiverSession, receiverDelegate) {
			receiver := receiverDelegate
			if receiver == "" {
				receiver = "session " + receiverSession
			}
			return watch.Result{}, fmt.Errorf("invalid_request: watch %s delivers to %s, which this session may not clear", watchID, receiver)
		}
		holder := h.session.jobManagerHoldingWatch(watchID)
		if holder == nil {
			holder = h.jm
		}
		return holder.clearReceiverWatchByID(watchID, receiverSession, receiverDelegate)
	}
	return h.jm.clearWatchByID(watchID)
}

func (h watchToolHost) List() watch.ListResult {
	return h.session.watchListToolResultWithDescendantReceivers(h.jm.watchListToolResult())
}

func (h watchToolHost) Inspect(watchID string) watch.InspectResult {
	inspect := h.jm.inspectWatchByID(watchID)
	if watch.InspectFound(inspect) {
		return inspect
	}
	if ownerInspect, found := h.session.inspectDescendantReceiverWatchByID(watchID); found {
		return ownerInspect
	}
	return inspect
}

func jobWatchToolWithContext(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	jm, err := sessionJobManager(s)
	if err != nil {
		return "", err
	}
	return watch.ExecTool(ctx, watchToolHost{session: s, jm: jm}, args, s.resultToolName(), s.cfg.TurnEndsProcess, maxChars)
}

type askToolHost struct {
	session *Session
	deps    *toolDeps
}

func (h askToolHost) BeginRetirementMutation(kind string) (func(), error) {
	return h.session.beginRetirementMutation(kind)
}

func (h askToolHost) Abort(ctx context.Context) error {
	return h.deps.abort(ctx)
}

func (h askToolHost) HasHumanPartner() bool {
	return h.session.hasHumanPartnerToAsk()
}

func (h askToolHost) RecordPendingAsk(ctx context.Context, parsed []admission.AskQuestion, argsJSON []byte) {
	h.session.mu.Lock()
	turnID := externalTurnIDFromContext(ctx)
	if turnID == "" {
		turnID = h.session.execution.turnID
	}
	h.session.questions.AppendCall(parsed, argsJSON, turnID, callIDFromContext(ctx))
	h.session.syncIdleBlockedLocked()
	h.session.mu.Unlock()
}

func registerAskTool(reg *tool.Registry, s *Session, deps *toolDeps) error {
	return admission.RegisterAskTool(reg, deps.register, askToolHost{session: s, deps: deps}, s.resultToolName(), s.cfg.ToolsOnly)
}

type communicateToolHost struct{ deps *toolDeps }

func (h communicateToolHost) Abort(ctx context.Context) error {
	return h.deps.abort(ctx)
}

func (h communicateToolHost) CanQuietlyYield(ctx context.Context) error {
	return h.deps.canQuietlyYield(ctx)
}

func (h communicateToolHost) FinishQuietYield(ctx context.Context) ([]string, map[int][]string, string) {
	h.deps.recordQuietYield()
	inbox, inboxKeys := drainCommunicateInbox(h.deps)
	companion, _ := ctx.Value(communicateCompanionKey{}).(*communicateCompanion)
	return inbox, inboxKeys, companion.claim()
}

func (h communicateToolHost) Deliver(ctx context.Context, call toolexec.CommunicateCall) error {
	return h.deps.deliverCommunicate(events.CommunicateData{
		CallID:      callIDFromContext(ctx),
		EndTurn:     call.EndTurn,
		AwaitAnswer: call.AwaitAnswer,
		Message:     call.Message,
	})
}

func (h communicateToolHost) PostUpdate(ctx context.Context, message string) *toolexec.DelegateUpdateDelivery {
	// InlineOnly generations forward concise progress telemetry to the
	// owning cell without touching PendingDeliveries.
	if h.deps.postDelegateUpdate == nil {
		return nil
	}
	if h.deps.inlineDelegateProgress != nil && h.deps.inlineDelegateProgress(ctx, message) {
		return nil
	}
	return h.deps.postDelegateUpdate(ctx, message)
}

func (h communicateToolHost) CaptureTerminal(ctx context.Context, call toolexec.CommunicateCall) (bool, []string, map[int][]string, []string, bool) {
	inbox, inboxKeys := drainCommunicateInbox(h.deps)
	accepted := false
	// Atomic terminal capture: the call's message, canonical output, and raw
	// structured value are handed to the setter together, so a later competing
	// terminal call can never pair its structured value with this call's
	// message — and a losing call reports accepted:false.
	if h.deps.setCommunicateTerminalAwaitAnswer != nil {
		accepted = h.deps.setCommunicateTerminalAwaitAnswer(ctx, call.Message, call.Reply, call.StructuredText, call.CapturedOutput, call.AwaitAnswer)
	} else if h.deps.setCommunicateTerminal != nil {
		accepted = h.deps.setCommunicateTerminal(ctx, call.Message, call.Reply, call.StructuredText, call.CapturedOutput)
	}
	var running []string
	if h.deps.runningJobIDs != nil {
		running = h.deps.runningJobIDs()
	}
	stopPending := accepted && !call.AwaitAnswer && h.deps.communicateStopPending != nil && h.deps.communicateStopPending()
	return accepted, inbox, inboxKeys, running, stopPending
}

func registerCommunicateTool(reg *tool.Registry, deps *toolDeps) error {
	return toolexec.RegisterCommunicateTool(reg, toolexec.CommunicateConfig{
		ResultToolName:      deps.resultToolName(),
		ReservedToolName:    askUserToolName,
		NativeWebSearch:     deps.nativeWebSearch,
		MemoryToolsStripped: deps.memoryToolsStripped,
		ToolNameMap:         deps.toolNameMap,
		CanAwaitAnswer:      deps.canAwaitAnswer != nil && deps.canAwaitAnswer(),
		OutputBound:         deps.communicateOutputBound,
		TurnEndsProcess:     deps.turnEndsProcess,
		SupportsQuietYield:  deps.canQuietlyYield != nil,
		NoticeHeading:       toolcatalog.DeferredSchemaNoticeHeading,
	}, communicateToolHost{deps: deps})
}

func registerSkillTool(reg *tool.Registry, deps *toolDeps) error {
	// use_skill (progressive disclosure of skill instructions).
	// Present for provider profiles that include the use_skill tool definition.
	if reg.Get("use_skill") != nil {
		if err := deps.register(reg, tool.RegisteredTool{
			Definition: tool.DefUseSkill(),
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				_ = env
				if rawDoc, ok := args["doc"].(string); ok && rawDoc != "" {
					return deps.skillLoadDoc(ctx, fmt.Sprint(args["skill_name"]), rawDoc, callIDFromContext(ctx))
				}
				return deps.skillActivate(ctx, fmt.Sprint(args["skill_name"]), callIDFromContext(ctx))
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) transcriptSources() *transcripttool.Sources {
	return &transcripttool.Sources{
		StateDir:       s.stateDir,
		SessionID:      s.id,
		CurrentMeta:    s.Meta,
		JobOutputBytes: job.MaxOutputRetentionBytes,
		FlushJobOutput: s.flushLiveJobOutput,
		OpenArtifact: func(ref string) (*os.File, error) {
			if s.artifactStore == nil {
				return nil, artifactstore.ErrExpired
			}
			return s.artifactStore.Open(ref)
		},
	}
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
		readGuard: s.fileToolTracker(nil),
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
		worktreeGuard: worktreeGuard{
			beginOp:     s.beginEnvWork,
			endOp:       s.endEnvWork,
			disposeOnly: s.worktreeDisposeOnlySurface,
			dispatch:    s.dispatchWorktreeTool,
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
	}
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
		Tracker: deps.readGuard,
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
		if err := deps.register(reg, displaytool.Tool(s.stateDir, s.id, callIDFromContext)); err != nil {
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
	for _, rt := range transcripttool.Tools(s.transcriptSources()) {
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
		if err := reg.Register(tool.RegisteredTool{
			Definition: DefStartSession(),
			OmitIntent: true,
			Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				return s.hub.StartSession(ctx, sessionHubHost{s: s}, startSessionToolName, args)
			},
		}); err != nil {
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
	if err := goal.RegisterTools(reg, deps.register, s.transitionGoalTerminal); err != nil {
		return err
	}
	if err := s.notes.RegisterTools(reg, deps.register, s.notesHost()); err != nil {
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
	if err := deps.register(reg, doctortool.Tool(s.stateDir, transcripttool.MaxChars)); err != nil {
		return err
	}
	if err := s.codeMode.RegisterTools(reg, s.execRunCode); err != nil {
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
			if err := reg.Register(tool.RegisteredTool{
				Definition: tool.DefPeerSend(),
				Limit:      schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
				Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					return s.hub.SendToPeer(ctx, sessionHubHost{s: s}, args)
				},
			}); err != nil {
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

// CoreToolNames returns the sorted names of the core tools that carry a compiled
// argument schema — the exact ordered set FuzzToolArgsValidate indexes its table
// by (nameIndex % len). It is the single source of truth a corpus harvester
// (cmd/evener-fuzz-harvest) uses to map a recorded tool-call name to the fuzz
// target's index, so harvested toolargs seeds address the right tool's schema.
//
// It stands up a throwaway session over a temp directory (no network: an empty
// client makes the live-model probe fall back immediately) to run the real
// registerCoreTools wiring, then returns the registry's schema-bearing names.
func CoreToolNames() ([]string, error) {
	dir, err := os.MkdirTemp("", "evener-coretools-")
	if err != nil {
		return nil, fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck

	sess, err := NewSession(llm.NewClient(), provider.NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		return nil, fmt.Errorf("new session: %w", err)
	}
	defer sess.CloseDiscardingScratch()

	names := sess.reg.Names()
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if rt := sess.reg.Get(name); rt == nil || rt.Schema == nil {
			continue
		}
		kept = append(kept, name)
	}
	return kept, nil
}

// errWaitRefused marks a call refused because its only purpose is to wait. The
// runtime offers no wait primitive: an agent with nothing else to do ends its
// turn and the completion wakes it.
var errWaitRefused = errors.New("wait-shaped call")

// waitRefusalError is the refusal's error. Its text follows the breaker's park
// convention (tool.ParkPrefix), which other layers count refusals by.
type waitRefusalError struct{ text string }

func (e waitRefusalError) Error() string        { return tool.ParkPrefix + e.text }
func (e waitRefusalError) Is(target error) bool { return target == errWaitRefused }

func (s *Session) waitRefusal(what string) error {
	return waitRefusalError{what + " " + tool.EndTurnToWait(s.resultToolName())}
}

// jobStatusPollState is the state a running target's job_status result reports
// apart from its ever-advancing clocks, or "" when the target is not running
// (a finished target is always worth reading).
func jobStatusPollState(state any) string {
	switch st := state.(type) {
	case jobview.JobStatus:
		return supervision.JobStatusPollState(st.Status, st.Phase, st.RunningForMS)
	case delegateStatusResult:
		return supervision.DelegateStatusPollState(st.Status, st.Phase, st.NeedsAttention, st.ActivityReports, st.RunningForMS)
	}
	return ""
}

// refuseRepeatedJobStatus turns a job_status result into a refusal when it
// repeats the previous call's news-free state. Results that are not a status
// projection pass through.
func (s *Session) refuseRepeatedJobStatus(target string, value any, err error) (any, error) {
	if err != nil {
		return value, err
	}
	sr, ok := value.(tool.StateResult)
	if !ok {
		return value, nil
	}
	state := jobStatusPollState(sr.State)
	if s.jobStatusPolls.RepeatsWithoutNews(target, state) {
		return "", s.waitRefusal(target + " is still running and its status and phase have not changed since your last job_status call.")
	}
	return value, nil
}

// refuseSleepOnlyShell refuses a shell command that only sleeps.
func (s *Session) refuseSleepOnlyShell(command string) error {
	if !shelltool.IsSleepOnlyCommand(command) {
		return nil
	}
	return s.waitRefusal("this command only sleeps, and it was not run. Run the work you are waiting for as a background job, then do other work or stop.")
}

type delegateCreateResult = delegatetree.CreateResult

var marshalDelegateCreateResult = delegatetree.MarshalCreateResult

func registerDelegateTool(reg *tool.Registry, s *Session) error {
	reg.Remove("delegate")
	if err := reg.Register(tool.RegisteredTool{
		Definition:    s.delegateToolDefinition(),
		NormalizeArgs: delegatetree.NormalizeArgs,
		PreValidate:   delegatetree.SandboxPrevalidator(reg),
		Limit:         schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			return delegateCreateTool(ctx, s, args, jobToolResultMaxChars(reg, "delegate"))
		},
	}); err != nil {
		return err
	}
	reg.Remove("delegate_send")
	definition := tool.DefDelegateSendNamed(s.resultToolName())
	if s.peerMessagingEnabled() {
		definition = tool.WithPeerRecipient(definition)
	}
	return reg.Register(tool.RegisteredTool{
		Definition: definition,
		Limit:      schema.ToolOutputLimit{MaxChars: delegateReportWholeMaxChars, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			return delegateSendTool(ctx, s, args, jobToolResultMaxChars(reg, "delegate_send"))
		},
	})
}

func delegateSendTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	target := strings.TrimSpace(tool.StringArg(args, "to"))
	if target == watch.Caller {
		return nil, errors.New(`invalid_request: delegate_send reaches only your own delegates; to message your parent, call communicate with next="send_and_continue"`)
	}
	message := strings.TrimSpace(tool.StringArg(args, "content"))
	// Inline agents.send inside run_code supplies its send spec through
	// context and can unwrap StructuredResult with exact StructuredResultSource
	// fidelity.
	sendSpec, _ := ctx.Value(ctxInlineDelegateSendSpecKey{}).(*inlineDelegateSendSpec)
	if sendSpec == nil && hubtool.AddressesPeer(target, s.peerMessagingEnabled()) {
		return s.hub.SendToPeer(ctx, sessionHubHost{s: s}, args)
	}
	wait := 0
	if n, ok := tool.IntArg(args, "max_wait_ms"); ok {
		if n < 0 {
			return nil, errors.New("invalid_request: max_wait_ms must be non-negative")
		}
		wait = n
	}
	if wait > 0 {
		wait = int(jobview.ClampBlockTimeout(wait).Milliseconds())
	}
	outcome := (delegateRuntime{owner: s}).send(ctx, target, message, wait)
	if sendSpec != nil {
		copied := outcome.result
		sendSpec.result = &copied
	}
	if outcome.result.Err != nil && outcome.result.DelegateID == "" {
		return nil, outcome.result.Err
	}
	if outcome.commit != nil {
		commits := append(slices.Clone(outcome.earlierCommits), outcome.commit)
		outerCallID, _ := ctx.Value(ctxOuterToolCallID).(string)
		if sendSpec == nil && outerCallID != "" {
			// A nested run_code tools.delegate_send call can filter, discard, or
			// truncate the delegate reply before the outer tool result persists,
			// and may send to the same delegate again in the same cell. Release
			// the inline receipt and replay the durable delivery through the
			// owner's normal notification path so reports and earlier updates are
			// acknowledged only once durably written onto the parent transcript.
			releaseNestedDelegateDeliveryCommits(s, commits)
		} else {
			callID, _ := ctx.Value(ctxToolCallID).(string)
			if sendSpec != nil && sendSpec.outerCallID != "" {
				callID = sendSpec.outerCallID
			}
			if callID == "" {
				for _, commit := range commits {
					_, _ = commit.Complete(false)
				}
				return nil, errors.New("delegate result cannot be committed outside a tool round")
			}
			for _, commit := range commits {
				s.queueDelegateDeliveryCommit(callID, commit)
			}
		}
	}
	if len(outcome.result.Tools) > 0 {
		outcome.result.Tools = toolcatalog.ProviderVisibleNames(outcome.result.Tools, s.currentToolNameMap())
	}
	return marshalDelegateSendResult(outcome.result, maxChars, s.currentToolNameMap())
}

func delegateCreateTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (string, error) {
	if _, exists := args["max_wait_ms"]; exists {
		return "", errors.New("invalid_request: delegate creation does not accept max_wait_ms")
	}
	decoded, err := delegatetree.DecodeArgs(args)
	if err != nil {
		return "", err
	}
	if spec, ok := ctx.Value(ctxInlineDelegateSpecKey{}).(*inlineDelegateCreateSpec); ok && spec != nil && len(decoded.Tools) == 0 && len(spec.tools) > 0 {
		decoded.Tools = spec.tools
	}
	result := s.createDelegate(ctx, decoded)
	if result.Err != nil && result.DelegateID == "" {
		return "", result.Err
	}
	out := delegateCreateResult{
		DelegateID:     result.DelegateID,
		ChildSessionID: result.ChildSessionID,
		Type:           result.Type,
		Status:         string(result.Status),
		Name:           result.Name,
		AgentType:      result.AgentType,
		Tools:          toolcatalog.ProviderVisibleNames(result.Tools, s.currentToolNameMap()),
		Reason:         result.Reason,
		Resumable:      result.Resumable,
		TranscriptRef:  result.TranscriptRef,
		Model:          result.Model,
		Sandbox:        result.Sandbox,
		Worktree:       result.Worktree,
		ArtifactsDir:   result.ArtifactsDir,
		Warnings:       append([]string(nil), result.Warnings...),
	}
	if result.Err != nil {
		out.StartError = result.Err.Error()
	}
	return marshalDelegateCreateResult(out, maxChars)
}
