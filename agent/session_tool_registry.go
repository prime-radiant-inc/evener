package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/doctortool"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/model/vision"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/webfetch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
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
	var resultTool string
	if h.session != nil {
		resultTool = h.session.resultToolName()
	}
	return toolexec.RefuseSleepOnlyShell(command, resultTool)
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
			var state string
			if err == nil {
				if sr, ok := value.(tool.StateResult); ok {
					state = jobStatusPollState(sr.State)
				}
			}
			return toolexec.RefuseRepeatedJobStatus(&s.jobNotifs.statusPolls, strings.TrimSpace(tool.StringArg(args, "job_id")), state, s.resultToolName(), value, err)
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

func jobStopTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	return delegatetree.ExecJobStop(ctx, jobToolHost{session: s}, args, maxChars)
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
		if err := deps.register(reg, displayHTMLTool(s.stateDir, s.id, callIDFromContext)); err != nil {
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
			if err := toolexec.RegisterModelListTool(reg, func() *modelavailability.Snapshot { return s.modelSnapshot }); err != nil {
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

// ToolDefinitions returns the model-facing tool definitions currently
// advertised by this session.
func (s *Session) ToolDefinitions() []llm.ToolDefinition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.toolAdvert.Definitions()
}

// canonicalToolsForAgent returns the canonical tool names a role's delegate
// receives when this session starts one with no delegation_allowance and no
// isolation: the ceiling the spawn applies, so the roster cannot advertise a
// capability the grant withholds.
func (s *Session) canonicalToolsForAgent(registered map[string]bool, agent plugin.Agent) []string {
	grant := newSubagentToolGrant(&agent, canGrantDelegation(s.delegationAllowance), "", registered, s.reg, s.resultToolName())
	canonical := s.removeChildUnreachableTools(grant.ceiling(nil, nil), "", s.rosterExclusion())
	return ensureRecoveryReader(canonical, s.reg)
}

// delegatableAgentNames returns the role names this session may offer through
// delegate, sorted, or nil when it may offer none.
//
// It is the ONE answer to "which roles exist for this session": the prompt
// roster, the schema enum, and the capability roster the schema's description
// carries all read it, so they cannot list different roles.
func (s *Session) delegatableAgentNames() []string {
	allowance := s.delegationAllowance // read under caller's lock or during single-threaded init
	if allowance <= 0 || !s.canPromptDelegation() {
		return nil
	}
	return slices.Sorted(maps.Keys(s.plugins.agents))
}

// availableAgentEntries is the <available_agents> input: what each role is for
// and which tasks it starts with.
//
// It deliberately carries NO tool list. That list used to be rendered here as
// "Default tools:", computed at launch and then frozen with the rest of the
// launch prompt (#6959), so a project MCP config edited mid-session left the
// prompt advertising the launch-time capabilities while the delegate schema
// advertised the current ones — two capability lists on one request, one of
// them wrong. The delegate tool's agent_type description is the single source
// for current per-role capabilities precisely because it is rebuilt per
// request; keeping tools out of this data is what makes that source single.
func (s *Session) availableAgentEntries() []agentEntry {
	names := s.delegatableAgentNames()
	entries := make([]agentEntry, 0, len(names))
	for _, name := range names {
		agent := s.plugins.agents[name]
		entries = append(entries, agentEntry{
			Name:        name,
			Description: agent.Description,
			TaskList:    agentTaskEntries(agent.Tasks),
		})
	}
	return entries
}

// delegateCapabilityRoster is the per-role capability summary the delegate
// schema's agent_type description carries, derived dynamically from the live
// tool ceiling each role receives with no delegation_allowance.
//
// This is the authoritative list. It is computed from the live registry and the
// current exclusion verdict every time the schema is built, which is every
// request, so it describes what a child spawned now can actually register while
// keeping universal shared tools out of the way of role-distinguishing signals.
func (s *Session) delegateCapabilityRoster() string {
	names := s.delegatableAgentNames()
	if len(names) == 0 {
		return ""
	}
	var registered map[string]bool
	if s.reg != nil {
		registered = s.reg.RegisteredNames()
	}
	parent := delegatebox.Parent(s.env)
	parentReadOnly := parent.Mode == sandbox.ModeReadOnly || parent.WriteBlocked
	capabilities := make([]string, 0, len(names))
	for _, name := range names {
		canonical := s.canonicalToolsForAgent(registered, s.plugins.agents[name])
		capabilities = append(capabilities, fmt.Sprintf("%s (%s)", name, s.roleCapabilitySummary(canonical, parentReadOnly)))
	}
	return strings.Join(capabilities, "; ")
}

func (s *Session) roleCapabilitySummary(canonical []string, parentReadOnly bool) string {
	if len(canonical) == 0 {
		return "none"
	}
	tags, custom := delegatebox.RoleCapabilityTags(canonical, s.coreToolNames, parentReadOnly)
	if len(custom) > 0 {
		visible := s.providerVisibleToolNames(custom)
		slices.Sort(visible)
		tags = append(tags, visible...)
	}
	return strings.Join(tags, ", ")
}

func (s *Session) delegateToolDefinition() llm.ToolDefinition {
	sandboxSchema := s.delegateSandboxSchemaForEnv(s.env)
	sandboxSchema.ModelDescription = s.delegateModelDescription
	definition := tool.DefDelegateWithSandbox(s.delegateAgentTypeNames(), sandboxSchema)
	s.applyDelegateCapabilityRoster(&definition)
	return definition
}

func (s *Session) applyDelegateCapabilityRoster(definition *llm.ToolDefinition) {
	if s == nil || definition == nil {
		return
	}
	toolcatalog.ApplyDelegateCapabilityRoster(definition, s.delegateCapabilityRoster())
}

func (s *Session) delegateAgentTypeNames() []string {
	return s.delegatableAgentNames()
}

// sessionShellDefinition is the shell schema for this session's live
// environment: mode "detached" is advertised only when the environment reports
// it can disown a process (issue #4422). Both the advertised cache and the
// prompt's profile-definition comparison use it, so they cannot disagree.
// Callers run at construction time or hold s.mu, as rebuildToolDefsCache and
// the prompt render do; it reads s.env directly and must not call currentEnv.
func (s *Session) sessionShellDefinition() llm.ToolDefinition {
	return tool.DefShellWithDetach(shelltool.DetachSupported(s.env), s.canInstructTool("read_transcript"))
}

// sessionReadFileDefinition returns the read_file tool definition tailored to
// this session's active vision regime (Jesse's ruling on #6190).
//
// Regime 1 — Neither images nor PDFs run the side-channel (e.g. visionOff is
// true, or AgentName == "explorer", or VisionModel == "" and the active profile
// on the client's registry sees both "image/png" and "application/pdf" inline):
// vision_prompt is omitted from advertised properties and description.
//
// Regime 2 — Images are native inline, while PDFs use the side-channel (VisionModel
// == "" and active profile sees "image/png" inline but not "application/pdf" inline):
// vision_prompt is kept and scoped to PDFs in description and parameter text.
//
// Regime 3 — Side-channel active for both images and PDFs (VisionModel != "" and
// not off, or active profile does not see "image/png" inline): base DefReadFile().
//
// Callers hold s.mu or run at single-threaded init.
func (s *Session) sessionReadFileDefinition() llm.ToolDefinition {
	if s == nil {
		return tool.DefReadFile()
	}
	if s.cfg.AgentName == "explorer" {
		return tool.DefReadFileNativeVision()
	}
	visionSetting := strings.TrimSpace(s.cfg.VisionModel)
	if vision.Disabled(visionSetting) {
		return tool.DefReadFileNativeVision()
	}
	if visionSetting != "" {
		return tool.DefReadFile()
	}
	if s.profile == nil || s.client == nil || s.profile.Registry() != s.client.Registry() {
		return tool.DefReadFile()
	}
	seesImages := s.seesToolResultMediaLocked(s.profile, "image/png")
	seesPDFs := s.seesToolResultMediaLocked(s.profile, "application/pdf")
	if seesImages && seesPDFs {
		return tool.DefReadFileNativeVision()
	}
	if seesImages && !seesPDFs {
		return tool.DefReadFilePDFVisionOnly()
	}
	return tool.DefReadFile()
}

func (s *Session) profileWireToolDefs() []llm.ToolDefinition {
	nameMap := s.profile.ToolNameMap()
	defs := s.profile.ToolDefinitions()
	for i := range defs {
		// The profile's communicate definition is this session's result tool.
		// Present it under the configured name so the prompt's comparison with
		// the advertised set does not report the canonical name as an
		// unavailable provider tool when the result tool is renamed (issue #4906).
		if defs[i].Name == tool.DefaultResultToolName {
			defs[i].Name = s.resultToolName()
		}
		switch defs[i].Name {
		case "delegate":
			sandboxSchema := s.delegateSandboxSchemaForEnv(s.env)
			sandboxSchema.ModelDescription = s.delegateModelDescription
			defs[i] = tool.DefDelegateWithSandbox(s.delegateAgentTypeNames(), sandboxSchema)
		case "shell":
			defs[i] = s.sessionShellDefinition()
		case "read_file":
			defs[i] = s.sessionReadFileDefinition()
		case "memory_read":
			defs[i] = tool.MemoryDefinition(s.sessionReadFileDefinition(), "memory_read")
		}
		defs[i] = toolcatalog.WireToolDef(defs[i], nameMap, s.resultToolName())
	}
	return defs
}

// effectiveToolMode returns the session's active normalized tool mode.
func (s *Session) effectiveToolMode() toolcatalog.Mode {
	if s == nil {
		return toolcatalog.Hybrid
	}
	return toolcatalog.ParseMode(s.cfg.ToolMode)
}

// isCodeModeOnlySurfaceLocked reports whether this session actively serves the
// code_mode_only direct surface (ToolMode == code_mode_only and run_code is registered).
func (s *Session) isCodeModeOnlySurfaceLocked() bool {
	if s == nil || s.reg == nil {
		return false
	}
	if s.effectiveToolMode() != toolcatalog.CodeModeOnly {
		return false
	}
	return s.reg.Get("run_code") != nil
}

func (s *Session) isCodeModeOnlySurface() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isCodeModeOnlySurfaceLocked()
}

func (s *Session) isCodeModeOnlyDirectToolLocked(canonicalName string) bool {
	// update_goal is offered exactly while a goal is configured, and the
	// goal store is consulted only for it.
	if canonicalName == "update_goal" {
		return s.hasGoalConfigured()
	}
	return toolcatalog.IsDirectControlTool(canonicalName, s.resultToolName())
}

// preloadRulesLocked captures the facts the preload rule reads as they stand
// now. Caller holds s.mu.
func (s *Session) preloadRulesLocked() toolcatalog.PreloadRules {
	var nativeMemoryTools []string
	if !memoryNamespaceUnavailable(&s.cfg) {
		nativeMemoryTools = nativeMemoryToolNames
	}
	return toolcatalog.PreloadRules{
		AllPreloaded:       s.resultToolOwnsToolSearch() || s.isCodeModeOnlySurfaceLocked(),
		ResultToolName:     s.resultToolName(),
		CoreToolNames:      s.coreToolNames,
		ConfiguredPreloads: s.cfg.PreloadTools,
		InteractiveRoot:    s.isInteractiveRoot(),
		NativeMemoryTools:  nativeMemoryTools,
		JobToolsPreloaded:  s.hub.Enabled() || s.cfg.spawn.parentWatchGranted,
		PeerToolsPreloaded: s.hub.Enabled(),
	}
}

// isPreloadedToolLocked reports whether canonicalName is sent with its full
// schema upfront rather than deferred as a minimal stub: the rule belongs to
// toolcatalog.PreloadRules and reads this session's facts as they stand now.
func (s *Session) isPreloadedToolLocked(canonicalName string, nameMap map[string]string) bool {
	if s == nil {
		return true
	}
	return s.preloadRulesLocked().Preloads(canonicalName, nameMap)
}

// isDeferredToolLocked reports whether canonicalName is deferred to a minimal
// stub in req.Tools (with full schemas discoverable via tool_search and
// reactive disclosures) rather than preloaded upfront.
func (s *Session) isDeferredToolLocked(canonicalName string) bool {
	if s == nil {
		return false
	}
	return !s.isPreloadedToolLocked(canonicalName, s.toolNameMap())
}

func (s *Session) hasDeferredToolsLocked() bool {
	if s == nil {
		return false
	}
	return s.toolAdvert.HasDeferredTools()
}

func (s *Session) rebuildToolDefsCache() {
	if s == nil {
		return
	}
	if s.reg == nil {
		s.toolAdvert = s.toolAdvert.Cleared()
		return
	}
	advertised, deferredFull := s.composeToolAdvertisementLocked()
	s.toolAdvert = s.toolAdvert.Rebuilt(advertised, deferredFull)
}

// composeToolAdvertisementLocked composes the next tool advertisement from the
// current profile, MCP tools, and registry state without installing it.
// Caller holds s.mu.
func (s *Session) composeToolAdvertisementLocked() ([]llm.ToolDefinition, map[string]llm.ToolDefinition) {
	s.composeHubToolsLocked()
	registered := s.reg.RegisteredNames()

	var nameMap map[string]string // canonical → provider, may be nil
	var profileDefs []llm.ToolDefinition
	if s.profile != nil {
		nameMap = s.profile.ToolNameMap()
		profileDefs = s.profile.ToolDefinitions()
	}

	var hubOrdinary map[string]bool
	if s.hub.Enabled() {
		hubOrdinary = make(map[string]bool)
		for _, td := range profileDefs {
			if registered[td.Name] && s.hub.HasOrdinary(td.Name) {
				hubOrdinary[td.Name] = true
			}
		}
	}

	var delegateDef llm.ToolDefinition
	hasDelegateDef := false
	for _, td := range profileDefs {
		if td.Name != "delegate" || !registered["delegate"] {
			continue
		}
		hasDelegateDef = true
		if s.hub.Enabled() && hubOrdinary["delegate"] {
			delegateDef = s.reg.Get("delegate").Definition
		} else if !s.hub.Enabled() {
			delegateDef = s.delegateToolDefinition()
		} else {
			delegateDef = td
		}
		if !canGrantDelegation(s.delegationAllowance) {
			delegateDef = toolcatalog.WithoutDelegateAllowance(delegateDef)
		}
		if !s.hub.Enabled() && s.delegationAllowance > 0 && s.reg != nil && s.reg.Get("delegate") != nil {
			regTool := s.reg.Get("delegate")
			regTool.Definition = delegateDef
			// The registry executor validates calls against regTool.Schema.
			// Remove the static enum from regTool's parameters so tests and runtime plugins
			// can add agents dynamically to s.plugins.agents without failing schema validation.
			if paramsJSON, err := json.Marshal(delegateDef.Parameters); err == nil {
				var regParams map[string]any
				if err := json.Unmarshal(paramsJSON, &regParams); err == nil {
					if props, ok := regParams["properties"].(map[string]any); ok {
						if agentTypeProp, ok := props["agent_type"].(map[string]any); ok {
							delete(agentTypeProp, "enum")
						}
					}
					regTool.Definition.Parameters = regParams
				}
			}
			regTool.Schema = nil
			_ = s.reg.Register(*regTool)
		}
		break
	}

	readFileDef := s.sessionReadFileDefinition()
	codeModeOnly := s.isCodeModeOnlySurfaceLocked()
	defs, deferredFull := toolcatalog.ComposeAdvertisement(toolcatalog.AdvertisementInput{
		Registered:               registered,
		ProfileDefs:              profileDefs,
		RegistryDefs:             s.reg.Definitions(),
		MCPTools:                 s.mcp.ToolDefinitions(),
		NameMap:                  nameMap,
		HasDelegateDef:           hasDelegateDef,
		DelegateDef:              delegateDef,
		ShellDef:                 s.sessionShellDefinition(),
		ReadFileDef:              readFileDef,
		MemoryReadDef:            tool.MemoryDefinition(readFileDef, "memory_read"),
		RunCodeDef:               codemode.DefRunCodeForMode(codeModeOnly),
		HubEnabled:               s.hub.Enabled(),
		HubOrdinary:              hubOrdinary,
		ToolMode:                 s.effectiveToolMode(),
		CodeModeOnlySurface:      codeModeOnly,
		RunCodeCallable:          s.codeMode.CanRunCode(),
		HasGoal:                  s.hasGoalConfigured(),
		ResultToolOwnsToolSearch: s.resultToolOwnsToolSearch(),
		CanAwaitAnswer:           s.canAwaitAnswer(),
		ReportsToParent:          s.reportsToParent(),
		CanMessageDelegates:      s.reg.Get("delegate_send") != nil,
		PreloadRules:             s.preloadRulesLocked(),
	})
	if !s.resultToolOwnsToolSearch() {
		if len(deferredFull) == 0 {
			s.reg.Remove("tool_search")
		} else if s.ensureToolSearchRegisteredLocked() {
			if rt := s.reg.Get("tool_search"); rt != nil {
				defs = append(defs, tool.WithIntentParameterRequired(toolcatalog.NormalizeRegistryToolDefinition(rt.Definition)))
			}
		}
	}

	return defs, deferredFull
}

// partitionsMCPIntoRunCodeForDefs reports whether this session's hybrid mode
// partitions connected MCP server tools out of direct req.Tools into run_code,
// supplying the session's own facts to the rule. Caller holds s.mu or runs at
// single-threaded init.
func (s *Session) partitionsMCPIntoRunCodeForDefs(defs []llm.ToolDefinition, nameMap map[string]string) bool {
	return toolcatalog.PartitionsMCPIntoRunCode(defs, nameMap, s.codeMode.CanRunCode(), s.effectiveToolMode(), s.mcp.ToolDefinitions())
}

func (s *Session) hasGoalConfigured() bool {
	if s == nil {
		return false
	}
	return s.goal.HasConfigured()
}

const deferredSchemaNoticeHeading = toolcatalog.DeferredSchemaNoticeHeading

var skillDeferredToolGroups = toolcatalog.SkillDeferredToolGroups

type searchToolHost struct{ session *Session }

func (h searchToolHost) SearchSnapshot() toolcatalog.SearchSnapshot {
	return h.session.toolSearchSnapshot()
}

func (s *Session) toolSearchSnapshot() toolcatalog.SearchSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	nameMap := s.toolNameMap()
	maxChars, maxLines := s.toolSearchOutputLimitsLocked()
	return toolcatalog.SearchSnapshot{
		Advert:       s.toolAdvert,
		NameMap:      nameMap,
		MCPInRunCode: s.partitionsMCPIntoRunCodeForDefs(s.toolAdvert.Advertised, nameMap),
		MaxChars:     maxChars,
		MaxLines:     maxLines,
	}
}

func (s *Session) resultToolOwnsToolSearch() bool {
	return s != nil && s.resultToolName() == "tool_search"
}

func (s *Session) ensureToolSearchRegisteredLocked() bool {
	if s == nil || s.reg == nil || s.resultToolOwnsToolSearch() {
		return false
	}
	if slices.Contains(s.cfg.spawn.deniedToolNames, "tool_search") {
		s.reg.Remove("tool_search")
		return false
	}
	if s.reg.Get("tool_search") != nil {
		return true
	}
	register := func(reg *tool.Registry, rt tool.RegisteredTool) error {
		return reg.Register(rt)
	}
	if s.cfg.testOnly.registerTool != nil {
		register = s.cfg.testOnly.registerTool
	}
	if err := toolcatalog.RegisterSearch(s.reg, register, searchToolHost{session: s}); err != nil {
		return false
	}
	if lim, ok := s.cfg.ToolOutputLimits["tool_search"]; ok {
		s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"tool_search": lim})
	}
	return s.reg.Get("tool_search") != nil
}

func (s *Session) isDeferredTool(canonicalName string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isDeferredToolLocked(canonicalName)
}

// deferredToolDefinitionLocked returns the live provider-facing schema for an
// advertised deferred tool stub. Caller holds s.mu.
func (s *Session) deferredToolDefinitionLocked(name string) (llm.ToolDefinition, bool) {
	if s == nil {
		return llm.ToolDefinition{}, false
	}
	return s.toolAdvert.DeferredDefinition(name)
}

func (s *Session) toolSearchOutputLimitsLocked() (maxChars, maxLines int) {
	if rt := s.reg.Get("tool_search"); rt != nil {
		return rt.Limit.MaxChars, rt.Limit.MaxLines
	}
	lim := s.cfg.ToolOutputLimits["tool_search"]
	return lim.MaxChars, lim.MaxLines
}

func schemaKeysForPart(keys []string) *[]string {
	if len(keys) == 0 {
		return nil
	}
	return &keys
}

// missingDeferredSchemaLocked returns the exact rendered item and key if the
// current deferred definition needs delivery. Caller holds s.mu.
func (s *Session) missingDeferredSchemaLocked(canonical string) (string, string) {
	def, ok := s.deferredToolDefinitionLocked(canonical)
	if !ok {
		return "", ""
	}
	return toolcatalog.MissingSchema(canonical, def, s.inbox.PendingSchemaKeys(), s.history)
}

// automaticDeferredSchemaDisclosures selects the named tools whose current
// full definition is missing or stale in retained model context and not
// already queued. claimed deduplicates one combined notice across triggers.
func (s *Session) automaticDeferredSchemaDisclosures(names []string, claimed map[string]bool) ([]string, []string) {
	if s == nil || len(names) == 0 {
		return nil, nil
	}
	if claimed == nil {
		claimed = make(map[string]bool)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var items, keys []string
	for _, name := range names {
		if name == "" || claimed[name] {
			continue
		}
		claimed[name] = true
		if item, key := s.missingDeferredSchemaLocked(name); item != "" {
			items = append(items, item)
			keys = append(keys, key)
		}
	}
	return items, keys
}

func (s *Session) discloseAutomaticDeferredTools(leadNote string, names []string, claimed map[string]bool) (string, []string) {
	items, keys := s.automaticDeferredSchemaDisclosures(names, claimed)
	return toolcatalog.FormatDeferredToolItemsWithLead(leadNote, items), keys
}

// appendDelegateStarterKitDisclosure appends a machinery turn BEFORE the
// caller appends the delegate's first input, so the schemas of the deferred
// tools the input names, plus the starter kit, are already retained when the
// first model turn runs — and the assignment remains the newest user message
// a fresh delegate sees.
func (s *Session) appendDelegateStarterKitDisclosure(input string) {
	names := append([]string(nil), toolcatalog.DelegateStarterKitTools...)
	names = append(names, s.deferredToolNamesMentionedIn(input)...)
	items, keys := s.automaticDeferredSchemaDisclosures(names, nil)
	if len(items) == 0 {
		return
	}
	lead := toolcatalog.DelegateRevivalLead
	joined := strings.Join(items, ",")
	for _, name := range toolcatalog.DelegateStarterKitTools {
		if strings.Contains(joined, `"name":"`+name+`"`) {
			lead = toolcatalog.DelegateStarterKitLead
			break
		}
	}
	note := toolcatalog.FormatDeferredToolItemsWithLead(lead, items)
	s.appendKeyedNotificationTurn(note, keys, "delegate starter kit disclosure failed")
}

func (s *Session) deferredToolNamesMentionedIn(text string) []string {
	if s == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	s.mu.Lock()
	advert := s.toolAdvert
	s.mu.Unlock()
	return toolcatalog.MentionedDeferredTools(advert, text)
}

// A fold can remove turns carrying schema disclosures, so capture the tools
// before it runs. Caller holds s.mu.
func (s *Session) deferredToolsCalledOrDisclosedInLocked(history *[]schema.Turn) []string {
	if s == nil || history == nil {
		return nil
	}
	if !s.toolAdvert.HasDeferredTools() {
		return nil
	}
	return s.toolAdvert.DeferredToolsInHistory(*history, s.toolNameMap())
}

// appendFoldedSchemaRedisclosure appends the full schemas of deferred tools
// a fold may have made invisible as a machinery turn in resident history.
func (s *Session) appendFoldedSchemaRedisclosure(names []string) {
	if s == nil || len(names) == 0 {
		return
	}
	note, keys := s.discloseAutomaticDeferredTools(toolcatalog.FoldedSchemaRedisclosureLead, names, nil)
	if note == "" {
		return
	}
	s.appendKeyedNotificationTurn(note, keys, "post-compaction tool schema re-disclosure failed")
}

// appendKeyedNotificationTurn appends a machinery notification turn carrying
// keyed deferred-tool schema items directly to resident history, so the next
// request snapshot carries it — even one being prepared when the append lands.
func (s *Session) appendKeyedNotificationTurn(note string, keys []string, failLabel string) {
	msg := s.steeringMessageToLLM(steeringMessage{
		Text:                 note,
		Kind:                 events.SteeringKindNotification,
		SchemaDisclosureKeys: keys,
	})
	turn := schema.NewTurn(schema.TurnSteering, msg)
	turn.SteeringKind = events.SteeringKindNotification
	if err := s.appendTurnAfterTranscriptWrite(turn,
		func() error { return s.writeTranscriptSyncedLocked(turn) },
		func() { s.history = append(s.history, turn) },
	); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("%s: %v", failLabel, err)})
	}
}

// resolveToolRoundSchemas records explicit lookups before deciding whether
// sibling argument recoveries need to deliver another copy.
func (s *Session) resolveToolRoundSchemas(calls []llm.ToolCallData, results []tool.ExecResult) {
	if len(calls) == 0 || len(results) == 0 {
		return
	}
	s.mu.Lock()
	steerItems, steerKeys := toolcatalog.ResolveToolRoundSchemas(
		s.toolAdvert,
		s.toolNameMap(),
		s.resultToolOwnsToolSearch(),
		s.inbox.PendingSchemaKeys(),
		s.history,
		calls,
		results,
	)
	s.mu.Unlock()
	if len(steerItems) > 0 {
		notice := toolcatalog.FormatDeferredToolItemsWithLead("", steerItems)
		if err := s.steerKindWithSchemaKeys(notice, events.SteeringKindNotification, steerKeys); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("deferred tool schema disclosure failed: %v", err)})
		}
	}
}

func (s *Session) steerToolRoundSchemaDisclosures(d toolRoundDisclosures) {
	if s == nil || s.reg == nil {
		return
	}
	claimed := make(map[string]bool)
	var keys, blocks []string
	add := func(lead string, names []string) {
		if note, got := s.discloseAutomaticDeferredTools(lead, names, claimed); note != "" {
			keys = append(keys, got...)
			blocks = append(blocks, note)
		}
	}
	for _, skillName := range d.skillNames {
		add("", skillDeferredToolGroups[skillName])
	}
	var jobTools []string
	if d.needDelegateSend {
		jobTools = append(jobTools, "delegate_send")
	}
	if d.guideWants[0] {
		jobTools = append(jobTools, skillDeferredToolGroups[skill.RunningJobsSkillName]...)
	}
	if len(jobTools) > 0 {
		add(d.jobLeadNote, jobTools)
	}
	if d.needReadTranscript {
		add("", []string{"read_transcript"})
	}
	if len(blocks) == 0 {
		return
	}
	kind := events.SteeringKindTranscriptPointer
	if d.guideWants[0] || d.needDelegateSend || len(d.skillNames) > 0 {
		kind = events.SteeringKindNotification
	}
	if err := s.steerKindWithSchemaKeys(strings.Join(blocks, "\n"), kind, keys); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("deferred tool schema disclosure failed: %v", err)})
	}
}

// SessionHubClient is the runtime-private transport used by hub-backed session
// tools.
type SessionHubClient = hubtool.Client

// SetHubClient installs only a runtime-private connection. Spawn and fork
// options carry no binding, authority or enabled state.
func (s *Session) SetHubClient(client SessionHubClient) {
	s.mu.Lock()
	s.hub.SetClientLocked(client)
	s.mu.Unlock()
}

// HubBindingChanged wakes suspended watches after the existing transport has
// installed a new binding. It does not grant authority or select another hub.
func (s *Session) HubBindingChanged() {
	s.mu.Lock()
	s.hub.SignalBindingLocked()
	s.mu.Unlock()
}

const hubClientBindingWait = hubtool.ClientBindingWait

// waitForHubClient returns the session's hub client, waiting up to budget for
// the binding to be installed. It stops early when the session has no hub tools
// to wait for or is closing, and returns nil at the deadline so callers keep
// their own refusal.
func (s *Session) waitForHubClient(ctx context.Context, budget time.Duration) SessionHubClient {
	return s.hub.WaitForClient(ctx, budget, sessionHubHost{s: s})
}

func (s *Session) composeHubToolsLocked() {
	managerOnly := s.hub.Compose(sessionHubHost{s: s}, hubtool.ComposeInput{
		Registry:             s.reg,
		CoreTools:            s.coreToolNames,
		ProfileDefs:          s.profile.ToolDefinitions(),
		ResultToolName:       s.resultToolName(),
		EventKindNames:       availableEventKindNames(),
		Policy:               s.hubToolPolicy(),
		DelegationAllowance:  s.delegationAllowance,
		ProjectManager:       s.cfg.ProjectManager,
		PeerMessagingEnabled: s.peerMessagingEnabled(),
		ApplyDelegateRoster: func(managerOnly map[string]bool, def *llm.ToolDefinition) {
			s.mcp.SetManagerOnlyTools(managerOnly)
			s.applyDelegateCapabilityRoster(def)
		},
	})
	s.mcp.SetManagerOnlyTools(managerOnly)
}

func (s *Session) hubToolPolicy() hubtool.ToolPolicy {
	return hubtool.ToolPolicy{
		DeniedList: s.cfg.spawn.deniedToolNames,
		Allowed:    s.cfg.spawn.allowedToolNames,
		Ceiling:    s.cfg.spawn.toolNameCeiling,
	}
}

func (s *Session) hubToolDenied(name string) bool {
	return s.hubToolPolicy().Denied(name)
}

// hubToolDeniedAgainst is hubToolDenied with an explicit ceiling, for callers
// that must judge against the ceiling the session is actually running with
// rather than the raw frozen list. The allowed and denied lists are unchanged:
// only the reachability half of the ceiling is ever re-admitted, and these two
// lists carry the role's authorization, which never widens.
func (s *Session) hubToolDeniedAgainst(ceiling []string, name string) bool {
	return s.hubToolPolicy().DeniedAgainst(ceiling, name)
}

// peerMessagingEnabled reports whether this session is offered the tools for
// its hub's other sessions. Delegates work through their parent. A top-level
// Manager messages a peer through the same send path, beside the input route
// it keeps for explicit Manager input. Every input is fixed when the session
// starts, so the advertised tools never change under a cached prompt.
func (s *Session) peerMessagingEnabled() bool {
	return s.cfg.PeerMessaging && !s.isSubagentSession()
}

// sessionHubHost adapts *Session to hubtool.Host without widening Session's
// method surface.
type sessionHubHost struct {
	s *Session
}

func (h sessionHubHost) ClientState() hubtool.ClientState {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	hubEnabled := h.s.hub.Enabled()
	peerEnabled := h.s.peerMessagingEnabled()
	return hubtool.ClientState{
		Client:                 h.s.hub.Client(),
		HubEnabled:             hubEnabled,
		WaitEnabled:            hubEnabled || peerEnabled || h.s.cfg.SessionSpawning,
		PeerMessagingEnabled:   peerEnabled,
		SessionSpawningEnabled: h.s.cfg.SessionSpawning && !h.s.isSubagentSession(),
		Closing:                h.s.closing,
		WatchSignal:            h.s.hub.WatchSignal(),
		Policy:                 h.s.hubToolPolicy(),
	}
}
func (h sessionHubHost) InlineDelegate(ctx context.Context) bool {
	return ctx.Value(ctxInlineDelegateSpecKey{}) != nil
}
func (h sessionHubHost) ConfigureWatch(ctx context.Context, args map[string]any) (any, error) {
	return h.s.configureHubWatchRuntime(ctx, args)
}
func (h sessionHubHost) ActiveProvenance() *provenance.Causal {
	return h.s.activeCausalProvenance()
}

// displayHTMLTool binds display_html to the owning session and its per-call identity.
func displayHTMLTool(stateDir, sessionID string, callIDFromContext func(context.Context) string) tool.RegisteredTool {
	return tool.RegisteredTool{
		ReadOnly: true,
		Definition: llm.ToolDefinition{
			Name:        "display_html",
			Description: "Show a saved version of one self-contained UTF-8 HTML file from this session’s apps directory. Use its relative path. Inline libraries, data and assets: sibling files and live URLs won’t load. Include full required copyright and permission notices. Success confirms the save, not that the page ran.",
			Parameters: map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"path": map[string]any{"type": "string", "description": "Relative .html path inside the session apps directory."}},
				"required":   []string{"path"},
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			src, ok := env.(*execenv.LocalExecutionEnvironment)
			if !ok || src.AppsDir() == "" || stateDir == "" {
				return displayFailure(htmlapps.ErrOwner), nil
			}
			path, _ := args["path"].(string)
			if len(args) != 1 {
				return displayFailure(htmlapps.ErrInvalid), nil
			}
			d, err := htmlapps.Publish(ctx, stateDir, sessionID, callIDFromContext(ctx), path, src.OpenHTMLApp)
			if err != nil {
				return displayFailure(err), nil
			}
			b, _ := json.Marshal(d)
			return tool.StateResult{State: d, Output: string(b)}, nil
		},
	}
}

func displayFailure(err error) tool.StateResult {
	reason := "invalid_input"
	hint := "Use a relative .html path to a regular UTF-8 file under the apps directory, without symlinks."
	if _, denied := sandbox.AsDenied(err); denied || errors.Is(err, fs.ErrPermission) {
		reason = "denied_access"
		hint = "Choose a source readable under this session's policy."
	} else {
		switch {
		case errors.Is(err, htmlapps.ErrOwner):
			reason = "unavailable_owner"
			hint = "Use a project-bound session on its owning host."
		case errors.Is(err, fs.ErrNotExist):
			reason = "source_disappeared"
			hint = "Write the source in the apps directory before displaying it."
		case errors.Is(err, htmlapps.ErrChanged):
			reason = "source_changed"
			hint = "Retry after edits finish."
		case errors.Is(err, htmlapps.ErrOversized):
			reason = "oversized_content"
			hint = "Reduce the source to at most 1 MiB."
		case errors.Is(err, htmlapps.ErrStorage):
			reason = "storage_failure"
			hint = "Check the owning host's Git installation and storage, then retry."
		}
	}
	b, _ := json.Marshal(map[string]string{"reason": reason, "hint": hint})
	return tool.StateResult{Output: string(b), IsError: true}
}
