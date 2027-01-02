package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
)

const delegateSalvagedDraftNote = "partial draft salvaged in the child transcript — resume it with delegate_send rather than re-dispatching"

// SubagentStatus tracks the lifecycle of a sub-agent run. It is the declared
// delegate run machine, so the in-memory subagent model and the durable
// delegate store name the same states.
type SubagentStatus = appwire.DelegateRunStatus

const (
	// SubagentRunning indicates the sub-agent is currently executing a run.
	SubagentRunning = appwire.DelegateRunRunning
	// SubagentCompleted indicates the sub-agent's run finished without error.
	SubagentCompleted = appwire.DelegateRunCompleted
	// SubagentFailed indicates the sub-agent's run finished with an error.
	SubagentFailed = appwire.DelegateRunFailed
	// SubagentCancelled indicates the sub-agent's run was cancelled.
	SubagentCancelled = appwire.DelegateRunCancelled
	// SubagentExhausted indicates the sub-agent stopped at a configured budget.
	SubagentExhausted = appwire.DelegateRunExhausted
)

// subagentResult is the structured output from a completed sub-agent.
type subagentResult struct {
	AgentID       string         `json:"agent_id"`
	Status        SubagentStatus `json:"status"`
	Closed        bool           `json:"closed"`
	Output        string         `json:"output"`
	Success       bool           `json:"success"`
	TurnsUsed     int            `json:"turns_used"`
	TranscriptRef string         `json:"transcript_ref,omitempty"`
}

// defaultSubagentInstructions is the role-specific prompt for default subagents
// (no agent_type). Appended after the common subagent base prompt.
const defaultSubagentInstructions = `You are a general-purpose subagent. Do the work yourself using the tools
available in this session.
Do NOT try to spawn further subagents.

Your job is to complete the task and report your findings.`

const defaultDelegatingSubagentInstructions = `You are a general-purpose subagent. Do the work yourself using the tools
available in this session.

You may delegate scoped subwork when it reduces context, parallelizes independent
work, or gives you a focused verifier. You remain responsible for inspecting the
delegate's result before relying on it.

Your job is to complete the task and report your findings.`

var rootOnlyJobPresenceTools = []string{"delegate"}

// rootOnlyWorktreeTools are worktree lifecycle tools reserved for the root
// session. Delegates receive worktree isolation via delegate(isolation:"worktree"),
// which the parent-side harness manages; no child flow needs to call
// manage_worktree, and a child that could would be able to force-remove
// sibling worktrees the parent created.
var rootOnlyWorktreeTools = []string{"manage_worktree"}

type subagent struct {
	id   string
	sess *Session

	mu                    locktrace.Mutex
	running               bool
	status                SubagentStatus
	turnsUsed             int
	done                  chan struct{}
	result                string
	err                   error
	resultConsumed        bool // true after the first wait returns this run's result
	endEmitted            bool
	runProvenance         *provenance.Causal // immutable causal provenance for the completed run result
	runStructured         any                // communicate structured result captured before this run releases its finalization gate
	runStructuredCaptured bool               // runStructured was captured, including an authoritative nil result
	nudgeEnabled          bool               // true for default subagents that should be nudged to communicate
	cancel                context.CancelFunc // cancels the current run's context
	cancelRequested       bool               // set by requestRunCancel (either caller), so finalize maps a context.Canceled run to cancelled
	userStopRequested     bool               // set by requestRunCancel(true): S6's direct user stop (StopDelegateRun), read by buildDelegateFinish so only this path reports "Stopped by the user."
	settlementClaimed     bool               // cancellation admission closes after the run's final pre-settlement check
	// hookStopped is set when a SubagentStop continue:false ended this run. The
	// terminal packet is then built from the hook's reason alone: the child's own
	// communicated report belongs to an earlier turn, and both the drain and
	// captureCommunicateReport would otherwise replace the hook's result with it.
	hookStopped      bool
	agentType        string                    // plugin agent type name; empty for default subagents
	createdAt        time.Time                 // set once at spawn; never reset on resume
	startedAt        time.Time                 // set at spawn; re-stamped at each idle-resume
	endedAt          *time.Time                // set at run finalize; cleared to nil at idle-resume
	stableDescriptor *delegatestore.Descriptor // immutable committed identity/config for stable terminal evidence
	closed           bool                      // session torn down; record retained as terminal history
	closeTimedOut    bool                      // session-close wait exceeded its bound; close not confirmed
	driving          bool                      // a drive-down notification turn (§3), or a committed delegate start not yet handed to its run, is in flight on this idle child
	driveCancel      context.CancelFunc        // cancels the drive turn in flight; nil when none is
	driveStopped     bool                      // a Stop (stopDrive) cancelled the drive turn in flight
	fatalRunGated    bool                      // terminal run error freezes automatic drives until an explicit resume
	finalizing       bool                      // the run accepts no input while owned work drains and terminal state/notify ownership are handed off
	// disposeGated freezes a quiescent, retained TERMINAL child while a dispose op
	// (spec §P1 step 4) evaluates and evicts it: no wake-edge drive may launch and
	// no delegate_send may resume the child while it is set. Guarded by sub.mu; set
	// only after re-verifying !running && !driving under the same hold, so a drive
	// or resume that raced ahead wins and the gate is refused. Reversed on every
	// pre-eviction dispose refusal/failure exit.
	disposeGated bool
	// attentionDriveRefused records that an attention drive was refused while
	// another drive held this child's drive guard (driving), dropping its
	// wake. The holder reads and clears it when it gives the guard back
	// (releaseDriveGuard): an attention drive that launched no run, or a
	// notification turn, then re-drives the child. A holder that hands the
	// guard to a run clears it instead (resetSubagentForRunLocked), since that
	// run drains the child. Guarded by sub.mu.
	attentionDriveRefused bool
}

// startBlockedLocked reports whether the child can't take a new generation
// now: a run, a drive or a finalizer is in flight, or worktree disposal holds
// it. The caller holds a.mu.
func (a *subagent) startBlockedLocked() bool {
	return a.running || a.driving || a.finalizing || a.disposeGated
}

type preparedSubagentRun struct {
	sub                *subagent
	input              string
	runCtx             context.Context
	runCancel          context.CancelFunc
	parentSessionID    string
	originToolCallID   string
	originItemID       string
	task               string
	agentType          string
	requestedModel     string
	resolvedAgentName  string
	reasoningEffort    string
	frozenRolePrompt   string
	frozenTaskPrompt   string
	frozenToolNames    []string
	frozenSkillNames   []string
	frozenSkillBodies  []string
	workingDir         string
	localEnvPolicy     string
	sandboxSnapshot    *delegatestore.SandboxSnapshot
	isolation          string
	resultSchema       map[string]any
	explicitToolGrants []string
}

// subagentHookAgentType is the agent type a SubagentStart/SubagentStop matcher
// targets and the value the same hooks receive as agent_type input. A plugin
// agent is named by its catalog key (plugin:agent); an unnamed delegate's
// descriptor carries the sentinel "default" and must report its resolved name.
func subagentHookAgentType(requested, agentName string) string {
	if r := strings.TrimSpace(requested); r != "" && r != "default" {
		return r
	}
	// A legacy frozen descriptor and an unnamed plugin agent can both carry an
	// empty agent name; the type must still never be empty inside a subagent.
	if agentName == "" {
		return "subagent"
	}
	return agentName
}
func (s *Session) prepareDelegateRun(ctx context.Context, descriptor delegatestore.Descriptor, watchParent bool, selection subagentModelSelection, inheritedContext []transcript.Entry) (*preparedSubagentRun, error) {
	if selection.profile == nil || selection.profile.ID() != descriptor.ResolvedProfileID || selection.profile.Model() != descriptor.ResolvedModel {
		actual := "<nil>"
		if selection.profile != nil {
			actual = selection.profile.ID() + "/" + selection.profile.Model()
		}
		return nil, fmt.Errorf("committed delegate profile %s/%s is unavailable from frozen selection %s", descriptor.ResolvedProfileID, descriptor.ResolvedModel, actual)
	}
	resultSchema, err := descriptor.RestoreResultSchema()
	if err != nil {
		return nil, err
	}
	if len(resultSchema) > 0 {
		ctx = context.WithValue(ctx, ctxCommunicateOutputSchema, resultSchema)
	}
	if watchParent {
		ctx = context.WithValue(ctx, ctxWatchParent, true)
	}
	selection.agent = nil
	return s.prepareSubagentRunFromSelection(
		ctx, descriptor.Task, descriptor.WorkingDir, 0, descriptor.AgentType, descriptor.Config.ReasoningEffort,
		nil, nil, selection, &descriptor, inheritedContext,
	)
}

// subagentConfigFromFrozenDescriptor rebuilds a stable delegate's SessionConfig
// from its frozen descriptor snapshot, re-taking every process-scoped field
// from the LIVE parent. The snapshot answers "what was this delegate asked to
// be"; anything about the process now hosting it — paths, credentials, clocks,
// test wiring, process lifetime — belongs to the restorer, and inheriting it
// from the freeze-time snapshot would carry one process's answer into another
// (a one-shot run's descriptor restored under serve, or the reverse).
func subagentConfigFromFrozenDescriptor(frozenConfig schema.ConfigSnapshot, parentCfg SessionConfig) SessionConfig {
	subCfg := configFromSnapshot(frozenConfig.Clone())
	subCfg.MemoryStateRoot = parentCfg.MemoryStateRoot
	subCfg.DisableMemory = subCfg.DisableMemory || parentCfg.DisableMemory
	subCfg.MemoryProjectID = parentCfg.MemoryProjectID
	subCfg.Project = parentCfg.Project
	subCfg.LifetimeContext = parentCfg.LifetimeContext
	subCfg.LLMRetryPolicy = parentCfg.LLMRetryPolicy
	subCfg.LLMSleep = parentCfg.LLMSleep
	subCfg.clock = parentCfg.clock
	subCfg.StateDir = parentCfg.StateDir
	// A delegate shares the host-local MCP OAuth store and run directory of the
	// process hosting the tree now, like StateDir; the snapshot cannot carry
	// those runtime paths.
	subCfg.MCPOAuthStoreRoot = parentCfg.MCPOAuthStoreRoot
	subCfg.RendezvousDir = parentCfg.RendezvousDir
	subCfg.AcquireSessionOwnership = parentCfg.AcquireSessionOwnership
	subCfg.ExportATIFPath = parentCfg.ExportATIFPath
	subCfg.ExportATIFProviderHandles = parentCfg.ExportATIFProviderHandles
	subCfg.ResolveProfile = parentCfg.ResolveProfile
	// The personal doc belongs to whoever is running the tree now — the hub's
	// root — so a delegate reads the same file its live parent does.
	subCfg.AgentsDocPath = parentCfg.AgentsDocPath
	subCfg.testOnly = parentCfg.testOnly
	subCfg.TurnEndsProcess = parentCfg.TurnEndsProcess
	subCfg.ForceRealIO = parentCfg.ForceRealIO
	subCfg.spawn.descendantEvent = parentCfg.spawn.descendantEvent
	subCfg.spawn.descendantRecorded = parentCfg.spawn.descendantRecorded
	subCfg.spawn.descendantPublication = parentCfg.spawn.descendantPublication
	subCfg.spawn.driveCounter = parentCfg.spawn.driveCounter
	subCfg.spawn.jobActivityClock = parentCfg.spawn.jobActivityClock
	return subCfg
}

func (s *Session) prepareSubagentRunFromSelection(
	ctx context.Context,
	task, workingDir string,
	maxTurns int,
	agentType, reasoningEffort string,
	parentTasks []taskpkg.TaskTemplate,
	grantTools []string,
	selection subagentModelSelection,
	frozen *delegatestore.Descriptor,
	inheritedContext []transcript.Entry,
) (*preparedSubagentRun, error) {
	s.mu.Lock()
	depth := s.depth
	parentCfg := s.cfg
	subscriberCount := s.subscriberCountFn
	s.mu.Unlock()
	agentType = strings.TrimSpace(agentType)
	agent := selection.agent
	subProfile := selection.profile

	subCfg := parentCfg
	if frozen != nil {
		subCfg = subagentConfigFromFrozenDescriptor(frozen.Config, parentCfg)
	}
	// The project MCP layer a SANDBOXED child may expand through the process
	// environment is the one this process read at ITS own startup. That read
	// belongs to the live parent hosting the tree now, for the same reason
	// AgentsDocPath above does: it is a fact about this workspace as THIS
	// process discovered it, and it replaces whatever a frozen snapshot could
	// not have carried.
	subCfg.StartupMCPProjectEvidence = s.startupMCPProjectLayer()
	subCfg.ApproveProjectMCP = parentCfg.ApproveProjectMCP
	subCfg.StartupWarnings = nil
	// Ordinary children never inherit the parent's session-start role.
	subCfg.Manager = false
	subCfg.ProjectManager = false
	subCfg.SessionSpawning = false
	subCfg.artifactStore = s.artifactStore
	subCfg.artifactStoreInherited = true
	subCfg.codeWorkerPool = s.codeMode.Pool()
	subCfg.codeWorkerPoolInherited = true
	subCfg.MCPConfigFiles = nil
	subCfg.ProjectMCPConfigFiles = nil
	subCfg.MCPInline = nil
	subCfg.spawn.sessionID = ""
	subCfg.spawn.parentDelegateID = ""
	subCfg.spawn.delegateController = s.delegateController
	subCfg.spawn.lockTracer = s.lockTracer
	subCfg.spawn.retirementController = s.retirementController.Load()
	subCfg.spawn.delegateRootSessionID = s.delegateRootSessionID
	subCfg.spawn.owningDelegateID = ""
	subCfg.spawn.subscriberCount = subscriberCount
	subCfg.spawn.forwardJobEvent = nil
	subCfg.spawn.parentWatchGranted = false
	subCfg.spawn.ownWorktree = false
	if frozen != nil {
		subCfg.spawn.rolePromptOverride = ""
		subCfg.spawn.activatedSkillNames = nil
		subCfg.spawn.activatedSkillBodies = nil
		subCfg.spawn.frozenSkillMetadata = nil
		subCfg.spawn.allowedToolNames = nil
		subCfg.spawn.deniedToolNames = nil
		subCfg.spawn.communicateOutputSchema = nil
		subCfg.spawn.isolation = frozen.Isolation
		subCfg.spawn.ownWorktree = frozen.Isolation == "worktree"
		subCfg.spawn.delegationAllowance = frozen.DelegationAllowance
	}
	subCfg.spawn.parentSessionID = s.id
	subCfg.spawn.subagentTask = task
	subCfg.spawn.inheritedContext = inheritedContext
	subCfg.spawn.depth = depth + 1
	subCfg.spawn.parentSteer = s.steerWithProvenance
	subCfg.spawn.parentSystemNotification = s.routeSystemNotification
	if subCfg.ShareTasksWithChildren {
		ownerSessionID := parentCfg.spawn.sharedTaskStoreOwnerSessionID
		sharedStore := s.getOrCreateTaskStore()
		if frozen != nil {
			ownerSessionID = frozen.SharedTaskStoreOwnerSessionID
			var err error
			sharedStore, err = s.resolveStableSharedTaskStore(ownerSessionID)
			if err != nil {
				return nil, err
			}
		} else if ownerSessionID == "" {
			ownerSessionID = s.id
		}
		subCfg.spawn.sharedTaskStore = sharedStore
		subCfg.spawn.sharedTaskStoreOwnerSessionID = ownerSessionID
	} else {
		subCfg.spawn.sharedTaskStore = nil
		subCfg.spawn.sharedTaskStoreOwnerSessionID = ""
	}
	s.applyCallerContext(ctx, &subCfg)
	childCanDelegate := subCfg.spawn.delegationAllowance > 0
	if schema, ok := ctx.Value(ctxCommunicateOutputSchema).(map[string]any); ok && len(schema) > 0 {
		subCfg.spawn.communicateOutputSchema = schema
	}
	if frozen == nil {
		if maxTurns > 0 {
			subCfg.MaxTurns = maxTurns
		} else {
			subCfg.MaxTurns = 500
		}
		if reasoningEffort = strings.TrimSpace(reasoningEffort); reasoningEffort != "" {
			subCfg.ReasoningEffort = reasoningEffort
		}
	}
	canonicalGrantTools := s.canonicalizeToolNames(grantTools)

	agentName, rolePrompt := s.applyChildRole(&subCfg, agent, frozen, childCanDelegate)
	requestedAgentType := agentType
	if frozen != nil {
		requestedAgentType = frozen.AgentType
	}
	subCfg.spawn.agentType = subagentHookAgentType(requestedAgentType, agentName)
	if err := s.applyChildSkillPreloads(ctx, &subCfg, agent, frozen); err != nil {
		return nil, err
	}

	allTools, allowedTools, deniedTools, err := s.applyChildToolPolicy(&subCfg, agent, frozen, childCanDelegate, canonicalGrantTools)
	if err != nil {
		return nil, err
	}
	// Resolve inherited ToolMode/CodeMode after computing the child's final
	// effective tool policy/ceiling: when run_code is excluded, fall back to
	// direct so authorized direct tools stay callable.
	parentHasRunCode := s.reg != nil && s.reg.Get("run_code") != nil
	childDropsRunCode := slices.Contains(subCfg.spawn.deniedToolNames, "run_code")
	if frozen != nil {
		childDropsRunCode = childDropsRunCode || (parentHasRunCode && !slices.Contains(subCfg.spawn.toolNameCeiling, "run_code"))
	} else if !allTools {
		if len(allowedTools) > 0 && !slices.Contains(allowedTools, "run_code") {
			childDropsRunCode = true
		} else if slices.Contains(deniedTools, "run_code") {
			childDropsRunCode = true
		}
	}
	roleName := ""
	if agent != nil {
		roleName = agent.Name
	}
	applyChildCodeToolMode(&subCfg.CodeMode, &subCfg.ToolMode, childDropsRunCode, roleName)

	subEnv, ownsFreshEnv, hasPreparedEnv, err := s.prepareChildEnvironment(ctx, workingDir, subCfg.spawn.sessionID, allTools, allowedTools, frozen)
	if err != nil {
		return nil, err
	}

	if schema := subCfg.spawn.communicateOutputSchema; len(schema) > 0 {
		var err error
		subProfile, err = provider.WithCommunicateOutputSchema(subProfile, schema)
		if err != nil {
			return nil, err
		}
	}

	// Each child gets its own client when a factory is injected (the fuzz
	// harness's per-child adapter seam); production leaves it nil and shares the
	// parent's client.
	childClient := s.client
	if factory := parentCfg.testOnly.childClientFactory; factory != nil {
		childClient = factory()
	}
	var subSess *Session
	if fault := s.subagentPrepareFault("new_session"); fault != nil {
		err = fault
	} else {
		subSess, err = NewSession(childClient, subProfile, subEnv, subCfg)
	}
	if err != nil {
		// A fresh environment that failed before session adoption never reaches the
		// session cleanup path, so dispose every scratch it provisioned: the
		// sandbox-owned one AND the one an unsandboxed environment mints on its
		// first command, which the construction above reaches through its own git
		// snapshot. The child never existed, so its named scratch goes too
		// rather than waiting for the root's archive. A prepared environment
		// belongs to whoever prepared it.
		if local, ok := subEnv.(*execenv.LocalExecutionEnvironment); ok && ownsFreshEnv && !hasPreparedEnv {
			_ = local.DisposeSessionScratch()
		}
		return nil, err
	}
	// The child owns a fresh env iff we re-rooted to a lane and/or enforced a
	// per-delegate sandbox; otherwise subEnv is the shared parent env.
	subSess.recordEnvironmentOwnership(subEnv, ownsFreshEnv)
	disposeUnadopted := func() {
		disposeUnadoptedSubagentSession(subSess)
	}
	if err := subSess.mintBootGeneration(); err != nil {
		disposeUnadopted()
		return nil, fmt.Errorf("child boot generation: %w", err)
	}
	if len(canonicalGrantTools) > 0 {
		var missing []string
		for _, toolName := range canonicalGrantTools {
			if subSess.reg.Get(toolName) == nil {
				missing = append(missing, toolName)
			}
		}
		if len(missing) > 0 {
			disposeUnadopted()
			return nil, fmt.Errorf("cannot grant tool(s) to spawned subagent: %s", strings.Join(missing, ", "))
		}
	}

	if err := s.seedChildTasks(subSess, agent, frozen, parentTasks, subCfg.spawn.sharedTaskStore); err != nil {
		disposeUnadopted()
		return nil, err
	}

	now := s.sclock().Now()
	nudgeEnabled := subagentNeedsCommunicateNudge(agent)
	if frozen != nil {
		nudgeEnabled = frozen.Config.AgentName == "subagent"
	}
	sub := &subagent{
		mu:           s.subagents.childLock(),
		id:           subSess.id,
		sess:         subSess,
		running:      true,
		status:       SubagentRunning,
		done:         make(chan struct{}),
		nudgeEnabled: nudgeEnabled,
		agentType:    agentType,
		createdAt:    now,
		startedAt:    now,
	}
	if frozen != nil {
		descriptor := cloneDelegateStartDescriptor(*frozen)
		sub.stableDescriptor = &descriptor
	}

	// Drive-down wake (spec §3): a child's notify must reach its parent, which
	// drives the child's own drain loop for a notification turn. This is the
	// parent-side analog of serve.go's SetNotifyFunc on the root — the child's
	// jm.wake (= subSess.notify) fires whenever the child arms a job notification
	// (enqueueJobNotificationAndNotify), so the parent learns of undelivered
	// attention on an idle child and drives it. The drive is launched only when
	// the child is live and idle (driveSubagentNotificationTurn's guard) and not
	// stop-gated (a deliberately stopped child is never resurrected by a wake for
	// pre-stop attention — spec §3 stop-gating).
	subSess.SetNotifyFunc(func() { s.driveChildIfNotStopGated(sub) })

	// Subagent execution must outlive the parent tool-call context.
	// The parent may stop waiting, finish its input, or time out while the
	// child keeps running. Child cancellation is handled by subSess.Close(),
	// including when the parent session closes. The per-run context lets
	// parent stops interrupt this run without destroying the child session.
	runCtx, runCancel := context.WithCancel(s.sessionCtx)
	sub.mu.Lock()
	sub.cancel = runCancel
	sub.cancelRequested = false
	sub.mu.Unlock()
	prepared := &preparedSubagentRun{
		sub:                sub,
		input:              task,
		runCtx:             runCtx,
		runCancel:          runCancel,
		parentSessionID:    subCfg.spawn.parentSessionID,
		originToolCallID:   subCfg.spawn.parentToolCallID,
		originItemID:       subCfg.spawn.parentItemID,
		task:               task,
		agentType:          agentType,
		requestedModel:     selection.requestedModel,
		resolvedAgentName:  agentName,
		reasoningEffort:    reasoningEffort,
		frozenRolePrompt:   rolePrompt,
		frozenToolNames:    frozenSubagentToolNames(allTools, allowedTools, deniedTools),
		frozenSkillNames:   append([]string(nil), subCfg.spawn.activatedSkillNames...),
		frozenSkillBodies:  append([]string(nil), subCfg.spawn.activatedSkillBodies...),
		workingDir:         subEnv.WorkingDirectory(),
		localEnvPolicy:     localEnvPolicyName(subEnv),
		sandboxSnapshot:    delegatebox.SnapshotFromEnv(subEnv),
		isolation:          subCfg.spawn.isolation,
		resultSchema:       cloneMap(subCfg.spawn.communicateOutputSchema),
		explicitToolGrants: append([]string(nil), canonicalGrantTools...),
	}
	if frozen != nil {
		prepared.task = frozen.Task
		prepared.agentType = frozen.AgentType
		prepared.requestedModel = frozen.RequestedModel
		prepared.resolvedAgentName = frozen.Config.AgentName
		prepared.reasoningEffort = frozen.Config.ReasoningEffort
		prepared.frozenRolePrompt = frozen.FrozenRolePrompt
		prepared.frozenToolNames = append([]string(nil), frozen.ToolNameCeiling...)
		prepared.frozenSkillNames = append([]string(nil), frozen.FrozenSkillNames...)
		prepared.frozenSkillBodies = append([]string(nil), frozen.FrozenSkillBodies...)
		prepared.workingDir = frozen.WorkingDir
		prepared.localEnvPolicy = frozen.LocalEnvPolicy
		prepared.isolation = frozen.Isolation
		prepared.resultSchema = cloneMap(subCfg.spawn.communicateOutputSchema)
	} else if agent != nil && len(agent.Tasks) > 0 {
		if current, ok := subSess.getOrCreateTaskStore().CurrentInProgress(); ok {
			prepared.frozenTaskPrompt = current.Prompt
		}
	}
	return prepared, nil
}

// applyCallerContext folds what the delegating tool call carries on its context
// (origin ids, the delegate lineage, isolation, the granted allowance, the
// parent watch) into the child's spawn configuration.
func (s *Session) applyCallerContext(ctx context.Context, subCfg *SessionConfig) {
	if callID, ok := ctx.Value(ctxToolCallID).(string); ok {
		subCfg.spawn.parentToolCallID = callID
	}
	if itemID, ok := ctx.Value(ctxToolItemID).(string); ok {
		subCfg.spawn.parentItemID = itemID
	}
	if delegateID, ok := ctx.Value(ctxParentDelegateID).(string); ok {
		subCfg.spawn.parentDelegateID = delegateID
		subCfg.spawn.owningDelegateID = delegateID
		if s.jobManager != nil {
			subCfg.spawn.forwardJobEvent = s.jobManager.forwardEvent
		}
	}
	if childSessionID, ok := ctx.Value(delegateChildSessionIDContextKey{}).(string); ok {
		subCfg.spawn.sessionID = childSessionID
	}
	if isolation, ok := ctx.Value(ctxIsolation).(string); ok {
		subCfg.spawn.isolation = isolation
		subCfg.spawn.ownWorktree = isolation == "worktree"
	}
	// The granted delegation_allowance (validated by createDelegate against this
	// session's own allowance) shapes the child's grant capability. The delegate
	// path always sets it (0 = leaf); other spawn paths leave it at the inherited
	// default.
	if grantedAllowance, ok := ctx.Value(ctxDelegationAllowance).(int); ok {
		subCfg.spawn.delegationAllowance = grantedAllowance
	}
	if watchParent, ok := ctx.Value(ctxWatchParent).(bool); ok && watchParent {
		subCfg.spawn.parentWatchGranted = true
	}
}

// applyChildRole picks the child's agent name and role prompt, and sets the
// role prompt override when the role does not come from the built-in default.
func (s *Session) applyChildRole(subCfg *SessionConfig, agent *plugin.Agent, frozen *delegatestore.Descriptor, childCanDelegate bool) (string, string) {
	// Determine agent name and role prompt for the subagent.
	// Named agents use their own SystemPrompt; unnamed agents get the "subagent" persona.
	var agentName string
	var rolePrompt string
	if frozen != nil {
		agentName = frozen.Config.AgentName
		rolePrompt = frozen.FrozenRolePrompt
	} else if agent != nil && strings.TrimSpace(agent.SystemPrompt) != "" {
		agentName = agent.Name
		rolePrompt = agent.SystemPrompt
	} else if agent == nil && childCanDelegate {
		agentName = "subagent"
		rolePrompt = defaultDelegatingSubagentInstructions
	} else if subagentAgent, ok := s.plugins.agents["subagent"]; ok {
		agentName = "subagent"
		rolePrompt = subagentAgent.SystemPrompt
	} else {
		agentName = "subagent"
		rolePrompt = defaultSubagentInstructions
	}
	subCfg.AgentName = agentName // ensure subagent gets its own tasks, not parent's

	if frozen != nil {
		subCfg.spawn.rolePromptOverride = rolePrompt
	} else if (agent != nil && strings.TrimSpace(agent.SystemPrompt) != "" && agent.PluginName != "builtin") ||
		(agent == nil && childCanDelegate) {
		subCfg.spawn.rolePromptOverride = rolePrompt
	}
	return agentName, rolePrompt
}

// applyChildSkillPreloads sets the skills preloaded into the child's permanent
// prompt: the descriptor's saved ones on a restore, the role's own on a fresh
// spawn.
func (s *Session) applyChildSkillPreloads(ctx context.Context, subCfg *SessionConfig, agent *plugin.Agent, frozen *delegatestore.Descriptor) error {
	if frozen != nil {
		// Frozen restoration uses the saved names/bodies exactly — never a
		// disk reload of legacy frozen bytes. The typed metadata is optional:
		// a legacy descriptor without it keeps unknown provenance.
		bodies, err := frozen.RestoreFrozenSkillBodies()
		if err != nil {
			return err
		}
		subCfg.spawn.activatedSkillNames = append([]string(nil), frozen.FrozenSkillNames...)
		subCfg.spawn.activatedSkillBodies = bodies
		subCfg.spawn.frozenSkillMetadata = append([]schema.FrozenSkillPreload(nil), frozen.FrozenSkillMetadata...)
	} else if agent != nil && len(agent.Skills) > 0 {
		// A delegate parent's preload slices are shared with this spawn by the
		// struct copy above. Clone them before appending so concurrent sibling
		// spawns cannot write through the same spare capacity.
		subCfg.spawn.activatedSkillNames = append([]string(nil), subCfg.spawn.activatedSkillNames...)
		subCfg.spawn.activatedSkillBodies = append([]string(nil), subCfg.spawn.activatedSkillBodies...)
		subCfg.spawn.frozenSkillMetadata = append([]schema.FrozenSkillPreload(nil), subCfg.spawn.frozenSkillMetadata...)
		for _, skillName := range agent.Skills {
			// Fresh role preloads use the shared loader/renderer: the
			// permanent prompt carries the complete rendered document, and
			// the typed preload metadata freezes its provenance for the
			// delegate's lifetime.
			invocationID, err := s.mintSkillOperationID()
			if err != nil {
				// Persisting the operation identity is not a skill-resolution
				// failure: continuing here starts the delegate WITHOUT the
				// configured role preloads, silently, so the parent must see it.
				return fmt.Errorf("persisting the skill operation identity for role preload %q: %w", skillName, err)
			}
			batch, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{
				skillstate.RolePreloadInvocation(skillName, invocationID),
			})
			if fault := s.subagentPrepareFault("skill_resolve"); fault != nil {
				err = fault
			}
			if err != nil || len(batch.Items) == 0 {
				continue
			}
			if preloadName, body, metadata, ok := skillstate.FrozenPreload(batch.Items[0]); ok {
				subCfg.spawn.activatedSkillNames = append(subCfg.spawn.activatedSkillNames, preloadName)
				subCfg.spawn.activatedSkillBodies = append(subCfg.spawn.activatedSkillBodies, body)
				subCfg.spawn.frozenSkillMetadata = append(subCfg.spawn.frozenSkillMetadata, metadata)
			}
		}
	}
	return nil
}

// applyChildToolPolicy resolves the child's tool ceiling, including explicit
// grants, and records it in the child's spawn configuration.
func (s *Session) applyChildToolPolicy(subCfg *SessionConfig, agent *plugin.Agent, frozen *delegatestore.Descriptor, childCanDelegate bool, canonicalGrantTools []string) (bool, []string, []string, error) {
	var allTools bool
	var allowedTools, deniedTools []string
	if frozen != nil {
		// The ceiling was captured at creation, when baseSubagentToolPolicy had
		// already added the intrinsic tools, so a restore honors it instead of
		// re-applying the current policy: the frozen ceiling is authoritative,
		// and a descriptor written before an intrinsic tool existed keeps that
		// older set by design (widening it here is what the session-init ceiling
		// comment forbids). Fresh spawns carry every intrinsic tool.
		allowedTools = append([]string(nil), frozen.ToolNameCeiling...)
		// The reachability half travels SEPARATELY, exactly as cold restore hands
		// it over. It is a fact about the workspace the ceiling was computed in,
		// not about the role, and it can have stopped being true — an operator
		// adding the CLI-only server to the project or global config makes the
		// tool discoverable. But the authority on "the child can register it now"
		// is the CHILD's registry, so NewSession applies effectiveChildToolCeiling
		// against its own registrations before it caches tools. Re-admitting here
		// from the PARENT's registry answers a different question: the parent
		// holds tools the child cannot construct, so a name would enter the
		// child's ceiling on the parent's evidence and then be unavailable.
		//
		// Role denials are untouched. They were never in the reachability list,
		// and a name the role forbids is in no registry, so neither path admits
		// it.
		subCfg.spawn.toolNameCeiling = allowedTools
		subCfg.spawn.ceilingReachabilityExcluded = append([]string(nil), frozen.CeilingReachabilityExcluded...)
	} else {
		// The policy follows the CHILD's granted allowance, not this session's:
		// a leaf loses the delegation tools it cannot use, while the intrinsic
		// job tools stay — they act on the leaf's own jobs, not the parent's.
		allTools, allowedTools, deniedTools = baseSubagentToolPolicy(agent, childCanDelegate)
	}
	if frozen == nil && len(canonicalGrantTools) > 0 {
		currentTools := s.reg.RegisteredNames()
		for _, toolName := range canonicalGrantTools {
			if isProtectedGrantTool(toolName) {
				return false, nil, nil, fmt.Errorf("%s is root-only or coordinator-only and cannot be granted to subagents", toolName)
			}
			if isRootOnlySubagentTool(toolName) {
				return false, nil, nil, fmt.Errorf("cannot grant tool %q via grant_tools: delegation tools are enabled by the delegate tool's delegation_allowance parameter, not grant_tools", toolName)
			}
			baseHasTool := allTools ||
				hasString(allowedTools, toolName) ||
				(len(allowedTools) == 0 && !hasString(deniedTools, toolName))
			if baseHasTool {
				continue
			}
			if !currentTools[toolName] {
				return false, nil, nil, fmt.Errorf("cannot grant tool %q: it is not currently callable in this session", toolName)
			}
			if len(allowedTools) > 0 {
				allowedTools = appendUniqueStrings(allowedTools, toolName)
			}
		}
	}
	if frozen == nil && !allTools {
		allowedTools = ensureRecoveryReader(allowedTools, s.reg)
	}

	if frozen != nil {
		// The descriptor's ceiling was captured from the effective parent registry
		// before CommitStart. NewSession intersects it with the complete registry the
		// child can build, including intrinsic recovery tools, before caching tools.
	} else if allTools {
		// Leave the registry unrestricted for explicit all-tools agents.
	} else if len(allowedTools) > 0 {
		subCfg.spawn.allowedToolNames = append([]string(nil), allowedTools...)
	} else {
		subCfg.spawn.deniedToolNames = append([]string(nil), deniedTools...)
	}
	// Frozen descriptors remember old allowances, never a live parent's revoked
	// native capability. Apply this on all construction paths, even all-tools.
	subCfg.spawn.deniedToolNames = appendUniqueStrings(subCfg.spawn.deniedToolNames, s.unavailableMemoryToolNames()...)
	return allTools, allowedTools, deniedTools, nil
}

// prepareChildEnvironment returns the environment the child runs on: the one
// the caller prepared, or a fresh one. A restore checks that it matches the
// committed descriptor.
func (s *Session) prepareChildEnvironment(ctx context.Context, workingDir, sessionID string, allTools bool, allowedTools []string, frozen *delegatestore.Descriptor) (execenv.ExecutionEnvironment, bool, bool, error) {
	var reqSandbox *sandbox.SandboxPolicy
	if v, ok := ctx.Value(ctxDelegateSandboxPolicy).(*sandbox.SandboxPolicy); ok {
		reqSandbox = v
	}
	if reqSandbox == nil && delegatebox.ReadOnlyScope(allTools, allowedTools) {
		var sandboxErr error
		reqSandbox, sandboxErr = s.readOnlyDelegateSandbox()
		if sandboxErr != nil {
			return nil, false, false, fmt.Errorf("read-only delegate sandbox: %w", sandboxErr)
		}
	}
	preparedEnv, hasPreparedEnv := ctx.Value(delegatePreparedEnvironmentContextKey{}).(delegatePreparedEnvironment)
	subEnv := preparedEnv.env
	ownsFreshEnv := preparedEnv.ownsFresh
	if !hasPreparedEnv {
		var err error
		subEnv, ownsFreshEnv, err = s.prepareSubagentEnvironmentFor(workingDir, reqSandbox, sessionID, "")
		if err != nil {
			return nil, false, false, err
		}
	}
	if frozen != nil {
		if subEnv == nil || subEnv.WorkingDirectory() != frozen.WorkingDir || localEnvPolicyName(subEnv) != frozen.LocalEnvPolicy || !frozenDelegateSandboxMatches(subEnv, frozen.Sandbox) {
			actualWorkingDir := ""
			if subEnv != nil {
				actualWorkingDir = subEnv.WorkingDirectory()
			}
			return nil, false, false, fmt.Errorf("committed delegate environment is unavailable: cwd %q/%q policy %q/%q", actualWorkingDir, frozen.WorkingDir, localEnvPolicyName(subEnv), frozen.LocalEnvPolicy)
		}
	}
	return subEnv, ownsFreshEnv, hasPreparedEnv, nil
}

// seedChildTasks populates the child's task list from its role's templates and
// the parent's tasks, then queues the child's first plan announcement.
func (s *Session) seedChildTasks(subSess *Session, agent *plugin.Agent, frozen *delegatestore.Descriptor, parentTasks []taskpkg.TaskTemplate, sharedTaskStore *taskpkg.TaskStore) error {
	// Populate default tasks from agent definition + parent tasks.
	var defaultTasks []taskpkg.TaskTemplate
	if frozen != nil {
		defaultTasks = append(defaultTasks, frozen.TaskTemplates...)
	} else if agent != nil {
		defaultTasks = agent.Tasks
	}
	if len(defaultTasks) > 0 {
		subStore := subSess.getOrCreateTaskStore()
		populateErr := subStore.MutateAndPublish(func(epoch, revision uint64) error {
			err := subStore.PopulateFromTemplates(defaultTasks, parentTasks)
			if fault := s.subagentPrepareFault("task_populate"); fault != nil {
				err = fault
			}
			if err != nil {
				return err
			}
			summary := taskpkg.Summarize(subStore.View())
			subSess.emit(tasktool.UpdatedData(summary, subSess.taskStoreOwnerSessionID(), epoch, revision))
			return nil
		})
		if err := populateErr; err != nil {
			// Non-fatal: surface as a warning so the spawn still proceeds but the
			// failure is observable instead of silently swallowed.
			s.emit(delivery.WarningDataFromError("failed to populate subagent tasks from templates", err))
		}
		// A shared store is the parent's list, not this child's plan. Announcing
		// it would push every parent step and prompt into a leaf delegate's
		// first request, so that mode keeps its single current-task reminder.
		if sharedTaskStore == nil {
			if err := steerDelegatePlan(subSess, subStore); err != nil {
				return err
			}
		} else if current, ok := subStore.CurrentInProgress(); ok {
			if err := subSess.steerKind(sysmsg.FormatCurrentTaskSteering(current, subSess.canInstructTool("task_list")), events.SteeringKindCurrentTask); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Session) noteParentJobActivity(phase string) {
	if s == nil {
		return
	}
	if reports := s.parentReports.Load(); reports != nil {
		reports.activity(phase)
	}
}

// noteParentJobIntent reports the open generation's newest stated tool-call
// intent to the child's own delegate row, or the explicit clear an execution
// start states. Plain phase reports never touch this channel.
func (s *Session) noteParentJobIntent(intent string) {
	if s == nil {
		return
	}
	if reports := s.parentReports.Load(); reports != nil {
		reports.intent(intent)
	}
}

// markSalvagedTurnPersisted records that Component 3 settlement just appended
// a salvaged assistant turn to this session's transcript, stamping the round
// it happened in (totalRounds). Called only from persistSalvagedTurn, on the
// success path, so it can never stamp a draft that never actually reached
// the transcript. Overwritten on every subsequent salvage — see
// hasSalvageFromFinalRound for why the round stamp matters.
func (s *Session) markSalvagedTurnPersisted() {
	s.mu.Lock()
	s.salvagedTurnRound = s.totalRounds
	s.mu.Unlock()
}

// hasSalvageFromFinalRound reports whether this session's transcript holds a
// Component 3 salvaged turn from the LAST round the session ever ran — the
// round whose failure actually ended it, not some earlier settlement the
// session ran past on its way to a later, unrelated failure. A delegating
// parent calls this on a failed child's session at finalize time to decide
// whether the failed delegate result should point at resuming the draft
// (delegate_send).
//
// The round scope matters: a session can salvage a transient stall on round
// 2, run several more rounds, and finally die of context length on round 8 —
// a class Component 3 deliberately excludes from salvage/steering, because
// appending more input to an already-overflowing history makes it worse.
// Recommending delegate_send off the stale round-2 salvage would defeat that
// exclusion by a side door. Comparing salvagedTurnRound to the CURRENT
// totalRounds (read after the child has fully stopped, so both are stable)
// is exact: equal means nothing ran after the salvage, so it explains why
// the session stopped; unequal means the salvage is stale.
func (s *Session) hasSalvageFromFinalRound() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.salvagedTurnRound != 0 && s.salvagedTurnRound == s.totalRounds
}

// trySetDisposeGate arms the dispose gate on a quiescent retained child, but only
// after re-verifying under sub.mu that no run or drive turn is live. It returns
// false (gate NOT set) when the child is running or driving — a drive/resume that
// raced the dispose op wins, and the caller must refuse the dispose. On success
// the child is frozen: driveSubagentNotificationTurn and the retained delegate_send
// path refuse until clearDisposeGate reverses it.
func (a *subagent) trySetDisposeGate() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running || a.driving || a.finalizing || a.disposeGated {
		return false
	}
	a.disposeGated = true
	return true
}

// clearDisposeGate reverses trySetDisposeGate. The dispose op calls it on every
// pre-eviction refusal/failure exit so a child that survives disposal is drivable
// and resumable again.
func (a *subagent) clearDisposeGate() {
	a.mu.Lock()
	a.disposeGated = false
	a.mu.Unlock()
}

// driveTurnTimeout bounds a single drive-down notification turn: a hung child
// turn is cancelled and its drive slot freed rather than pinned until parent
// close. A var so tests can shrink it.
var driveTurnTimeout = 5 * time.Minute

// driveRedriveMinInterval paces the post-turn re-drive: when attention remains
// after a drive turn, the next drive of the same child waits this long instead
// of launching immediately, so a child whose attention never drains cannot
// hot-loop its budget slot. A var so tests can shrink it.
var driveRedriveMinInterval = 1 * time.Second

// driveSubagentNotificationTurn launches ONE EntryNotification turn on a live,
// idle direct child whose own loop has undelivered attention (spec §3 drive-down:
// a parent never renders a non-owned job's notification; it runs the child whose
// own loop delivers). It is the parent-side analog of serve.go's notify→
// EntryNotification wake, but driven internally by the parent at its loop
// boundaries. NO delegate job record is minted and the child's terminal subagent
// record is left intact — this is the child processing its OWN notification queue
// (acceptNotificationInput drains it), not new tasked work or a delegate resume.
//
// Concurrency discipline (T11-T13): the live/idle guard reads sub.closed and
// sub.running under sub.mu; a child that is closing, mid-run, or already being
// driven is skipped so no run goroutine is launched on a torn-down or active
// child. The driving flag makes the launch idempotent — exactly one drive turn is
// in flight per child at a time (the EntryNotification drain loop self-services
// every queued notification within that single turn, so one launch suffices). No
// session or jobManager lock is held while ProcessInputKind runs.
// notificationDriveBlockedLocked reports whether the child is in a state
// that must refuse a notification drive: gone, closed, busy in a run or a
// drive, or gated against one. The caller holds a.mu; the nil-session term
// short-circuits before the committed-send check reads the session id.
func (a *subagent) notificationDriveBlockedLocked(s *Session) bool {
	return a.sess == nil || a.closed || a.running || a.driving || a.disposeGated || a.fatalRunGated || a.finalizing || a.sess.sessionContext().Err() != nil || (s != nil && s.childCommittedSend.held(a.sess.id))
}

// driveSubagentNotificationTurn returns true when it launches a drive turn
// (a successful handoff) and false when the live/idle guard skips the child
// (closed, mid-run, or already being driven). The caller uses the handoff result
// to settle the parent's forwarded drive signal (spec §3 settle).
//
// The turn is an admitted INPUT on the resident runtime, not a delegate
// generation, so no delegate lease rides its context. That is the documented
// exception in docs/subagent-management/11-delegate-resource-model.md
// ("Notification drives are input turns", issue #6797): the controller has no
// generation to admit a notification drive into, and its bounds are the runtime
// input claim, the one tree-wide drive counter the root mints and every
// descendant inherits, the drive's hung-turn bound, the stop that cancels it,
// and the unleased watch-notice split that keeps watch notices out of it (the
// turn credits no attention row, because only a leased generation commits a
// presentation).
func (s *Session) driveSubagentNotificationTurn(sub *subagent) bool {
	if sub == nil {
		return false
	}
	release, err := s.beginRetirementMutation("delegate_drive")
	if err != nil {
		return false
	}
	launched := false
	defer func() {
		if !launched {
			release()
		}
	}()
	// The busy/gated guard runs before the lane revalidation so a closed or
	// gated child never pays the revalidation's git work — and never
	// re-locks a lane a concurrent disposer just unlocked. The revalidation
	// below runs without the guard held, so the guard is re-checked after it
	// for the claim window.
	sub.mu.Lock()
	blocked := sub.notificationDriveBlockedLocked(s)
	sub.mu.Unlock()
	if blocked {
		return false
	}
	if !s.validateDrivenDelegateLane(sub) {
		s.recordDrainAbandonedChildOnLaneRefusal(sub, "its lane failed revalidation before a notification turn")
		return false
	}
	// Admit the drive's turn on the child runtime before marking it driving:
	// admission and a runtime reclamation's claim decide under one controller
	// lock, so either the reclamation already holds the runtime and the drive
	// does not launch, or the turn counts as in flight and no reclamation can
	// select the runtime (claimableRuntimeSubtreeLocked).
	sub.mu.Lock()
	admittedSess := sub.sess
	sub.mu.Unlock()
	if admittedSess == nil || !admittedSess.admitIdleRuntimeInput() {
		return false
	}
	inputHandedOff := false
	defer func() {
		if !inputHandedOff {
			admittedSess.inputsInFlight.Add(-1)
		}
	}()
	sub.mu.Lock()
	if sub.notificationDriveBlockedLocked(s) || sub.sess != admittedSess {
		sub.mu.Unlock()
		return false
	}
	// Reserve a drive-budget slot for the drive turn: a drive launches a running
	// delegate turn (the child's EntryNotification render) and holds the slot for
	// its duration. Drive turns budget separately from spawns (driveCounter), so
	// notification maintenance never starves user fan-out. At capacity the drive
	// does not launch — return false, the not-launched signal the caller already
	// honors (no settle), so the child's durable ledger stays queued and the next
	// loop boundary retries (spec §3). A child call waiting out a usage limit
	// gives the slot back for the wait and takes one again to retry
	// (driveTurn), so waits that can last days never fill the budget.
	reserved, ok := s.reserveDriveSlot()
	if !ok {
		sub.mu.Unlock()
		return false
	}
	// The drive ctx is parented to the session's lifetime ctx (cancelled by
	// cancelFunc at the very start of close(), before child closes and before
	// sendersWG.Wait) — NOT to context.Background(): the drive goroutine holds
	// s.sendersWG, so a drive whose ctx nothing cancels on teardown parks
	// session Close until driveTurnTimeout (5m) whenever the child turn or the
	// paced re-drive wait below is blocked on something close cannot otherwise
	// reach (e.g. a frozen session clock: sclock().After never fires). Close
	// cancelling sessionCtx both interrupts the child's ProcessInputKind turn
	// and fires the driveCtx.Done() arm of the re-drive select, so sendersWG
	// drains promptly and the Close comment "already cancelled above" is true
	// again. The ctx is still independent of the LAUNCHING turn's ctx:
	// sessionCtx outlives every turn and dies only at Close. The timeout is
	// the driveTurn's hung-turn bound: a child turn waiting out a usage limit
	// inside its model call is not hung, so the bound pauses for the wait.
	// A Stop of the delegate reaches the drive through sub.driveCancel.
	driveCtx, driveCancel := context.WithCancel(s.sessionCtx)
	drive := startDriveTurn(s, sub.sess, reserved, driveTurnTimeout, driveCancel)
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		sub.mu.Unlock()
		drive.end()
		driveCancel()
		return false
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	sub.driving = true
	sub.driveCancel = driveCancel
	childSess := sub.sess
	sub.mu.Unlock()
	if hook := s.cfg.testOnly.driveLaunching; hook != nil {
		hook()
	}

	launched = true
	inputHandedOff = true
	go func() {
		defer release()
		defer childSess.inputsInFlight.Add(-1)
		defer s.sendersWG.Done()
		defer driveCancel()
		// The re-check defer is registered BEFORE drive.end so LIFO runs
		// the release first: the paced re-drive wait below holds no slot, and
		// the re-drive can claim one even at drive budget 1.
		defer func() {
			if releaseDriveGuard(sub) {
				s.redriveLiveChild(childSess.id)
			}
			s.redriveChildIfAttentionRemains(driveCtx, sub, childSess)
		}()
		defer drive.end()
		// No lease on this ctx by design (see the function comment and #6797).
		// The unleased predicate this turn sees is what withholds watch
		// notices and defers them to a leased generation; the turn itself
		// credits no attention row.
		_, err := childSess.keepingReport(childSess.ProcessInputKind)(withDriveTurn(driveCtx, drive), "", nil, EntryNotification)
		// A Stop of the delegate (stopDrive) cancelled the turn: that is the
		// ordinary nonfatal end of a stopped run, so the work the delegate
		// owns is left alone.
		sub.mu.Lock()
		stopped := sub.driveStopped
		sub.driveCancel, sub.driveStopped = nil, false
		sub.mu.Unlock()
		if stopped {
			// A tool call already in flight when the Stop landed can have armed
			// a timer behind it. The turn arms no more, so this ends the last.
			childSess.endOwnTimers()
		}
		if err != nil && (!stopped || !errors.Is(err, context.Canceled)) {
			if cleanupErr := sub.gateFatalRun(err); cleanupErr != nil {
				childSess.emit(delivery.WarningDataFromError("delegate owned-work cleanup incomplete", cleanupErr))
			}
		}
	}()
	return true
}

// redriveChildIfAttentionRemains is the post-turn re-drive check (spec §3): a
// notify that fired while driving==true was dropped at the live/idle guard, so
// a notification landing after the child's final in-turn peek would otherwise
// strand (the parent is idle and there is no autonomous poll). It runs AFTER
// sub.driving is cleared so the inner guard passes, and AFTER the drive slot
// is released so the wait holds no budget. It is idempotent and
// self-terminating: it re-drives only when real attention remains, each
// re-drive is a fresh goroutine, and it stops when
// peek==0 && !hasPendingWatchSends. The re-drive is paced: it waits
// driveRedriveMinInterval (or drive cancel) before launching so a child whose
// attention never drains cannot hot-loop its budget slot.
func (s *Session) redriveChildIfAttentionRemains(driveCtx context.Context, sub *subagent, childSess *Session) {
	if sub == nil || childSess == nil {
		return
	}
	if sub.fatalRunGatedSnapshot() {
		return
	}
	if s.childStopGated(childSess.id) {
		return
	}
	if childSess.jobNotifs.peek() > 0 || (childSess.jobManager != nil && childSess.jobManager.hasPendingWatchSends()) {
		select {
		case <-s.sclock().After(driveRedriveMinInterval):
		case <-driveCtx.Done():
			return
		}
		if s.driveSubagentNotificationTurn(sub) {
			s.settleDrivenChildForwardedPendings(childSess.id)
		}
	}
}

func (a *subagent) gateFatalRun(err error) error {
	if a == nil || err == nil {
		return nil
	}
	a.mu.Lock()
	a.fatalRunGated = true
	a.mu.Unlock()
	// A failed child turn must not leave owned managed work alive. Preserve the
	// retained run's error/state even if stopping races with a job-manager error.
	if a.sess != nil {
		// The gate refuses every turn a timer could start, so an armed one would
		// hold the runtime without ever waking the delegate.
		a.sess.endOwnTimers()
		_, cleanupErr := a.sess.stopDelegateSubtreeAndWait(a.sess)
		return cleanupErr
	}
	return nil
}

func (a *subagent) gateFatalRunError(err error) error {
	if cleanupErr := a.gateFatalRun(err); cleanupErr != nil {
		return errors.Join(err, fmt.Errorf("stop delegate-owned work: %w", cleanupErr))
	}
	return err
}

func (s *Session) subagentPrepareFault(point string) error {
	if hook := s.cfg.testOnly.subagentPrepareFault; hook != nil {
		return hook(point)
	}
	return nil
}

func resetSubagentForRunLocked(sub *subagent, cancel context.CancelFunc, startedAt time.Time) {
	sub.done = make(chan struct{})
	sub.running = true
	sub.finalizing = false
	sub.status = SubagentRunning
	sub.result = ""
	sub.err = nil
	sub.resultConsumed = false
	sub.endEmitted = false
	sub.runProvenance = nil
	sub.runStructured = nil
	sub.runStructuredCaptured = false
	// A hook stop belongs to the generation that raised it. A retained child
	// resumed by a later send whose hook allows completion must drain and
	// capture its report like any other run.
	sub.hookStopped = false
	sub.cancel = cancel
	sub.cancelRequested = false
	sub.userStopRequested = false
	sub.settlementClaimed = false
	sub.startedAt = startedAt
	sub.endedAt = nil
	sub.closed = false
	sub.closeTimedOut = false
	// The run drains the child's attention, so a refusal recorded on the guard
	// it takes over is no longer owed a re-drive.
	sub.attentionDriveRefused = false
}

func (s *Session) launchSubagentRun(runCtx context.Context, sub *subagent, runCancel context.CancelFunc, input string, inputProvenance *provenance.Causal) {
	// Resume runs should also be independent of the caller's wait context.
	go func() {
		defer s.sendersWG.Done()
		defer runCancel()
		if stopReason, stop := s.runSubagentStartHook(runCtx, sub, sub.agentTypeName()); stop {
			// continue:false stops Claude's processing after the hook runs, so the
			// child never starts: settle the run the way a finished one settles,
			// closing done and the generation exactly once.
			s.settleStoppedSubagentRun(runCtx, sub, stopReason)
			return
		}
		sub.run(runCtx, input, inputProvenance)
	}()
}

// agentTypeName reports the child's hook-visible agent type: the plugin-scoped
// catalog key for a plugin agent ("toolsmith:toolsmith"). The spawn config holds
// subagentHookAgentType's answer, which owns the never-empty fallback; this only
// reads it. sub.agentType is a different, older field that is empty for unnamed
// delegates, so it is not the answer here.
func (a *subagent) agentTypeName() string {
	if a == nil || a.sess == nil {
		return ""
	}
	a.sess.mu.Lock()
	name := a.sess.cfg.spawn.agentType
	a.sess.mu.Unlock()
	return name
}

// runSubagentStartHook fires the parent's SubagentStart hooks for one child run
// launch. additionalContext reaches the child as steering; a copy the child
// already holds, or one an earlier hook in this same launch already delivered,
// is not delivered twice. That is what makes an idle-attention drive (a launch
// on a child that already ran) a no-op when nothing was compacted away. A failed
// hook must not fail the spawn: its summarized warning goes to the operator and
// the run continues.
//
// SubagentStart has no decision control in Claude — its table lists it with
// SessionStart under "Context only ... no blocking or decision control" — so a
// decision:"block" from this event is correctly dropped. Only additionalContext
// and the universal fields (continue/stopReason, systemMessage, exit code) apply.
//
// A true stop means continue:false was honored: the caller must not launch the
// child. stopReason is the hook's reason, already delivered to the user here.
//
// The hook runs on the PARENT's runner — the parent owns the plugin set — but
// reads the CHILD's identity, which is the value a matcher targets.
func (s *Session) runSubagentStartHook(ctx context.Context, sub *subagent, agentType string) (stopReason string, stop bool) {
	if s.hookRunner == nil || sub == nil || sub.sess == nil {
		return "", false
	}
	// subagentHookAgentType owns the never-empty normalization, so the matcher
	// target and the agent_type input are byte-identical.
	agentType = subagentHookAgentType(agentType, "")
	in := s.hookInput(plugin.HookSubagentStart)
	in.AgentID = sub.sess.ID()
	in.AgentType = agentType
	res := s.hookRunner.RunSubagentStartFor(s.apiLogContext(ctx), in, agentType)
	delivered := make(map[string]bool, len(res.ModelContext))
	for _, m := range res.ModelContext {
		if delivered[m] || sub.sess.hookContextAlreadyPresent(m) {
			continue
		}
		delivered[m] = true
		if err := sub.sess.deliverHookContext(m); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: err.Error()})
		}
	}
	for _, m := range res.UserMessages {
		s.deliverHookUserMessage(m)
	}
	if !res.Stopped {
		return "", false
	}
	reason := s.hookStopText(res.StopReason, "SubagentStart hook stopped this run")
	s.deliverHookUserMessage(reason)
	return reason, true
}

// settleStoppedSubagentRun settles a child run that a SubagentStart hook's
// continue:false kept from launching. It hands the SAME finalize tail subagent.run
// uses (finalizeRun) the hook's reason as the run's result, so the two paths
// cannot drift: the attention re-arm, the announcements, the single done close,
// and the idle release all happen exactly as a completed run's do. The stop is an
// ordinary finish, not a failure — classifyRunEnd reads the nil error and the
// run's unset cancel flag as SubagentCompleted — so the parent's delegate result
// reads the hook's reason and the caller returns normally.
//
// The finish is hookStoppedFinish's, not subagent.stableDelegateFinish's: that
// builder reports the child's communicate state, which on a rerun would replace
// the stop reason with the previous run's reply, and which on a first launch
// settles a nil-error run with no report as a FAILED ended_without_report. The
// durable outcome and the local status must agree, so both say Completed.
func (s *Session) settleStoppedSubagentRun(ctx context.Context, sub *subagent, stopReason string) {
	if sub == nil || sub.sess == nil {
		return
	}
	lease, stableRun := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	_, attentionRun := ctx.Value(delegateAttentionRunContextKey{}).(struct{})
	sub.finalizeRun(subagentFinalize{
		result:    stopReason,
		finish:    sub.hookStoppedFinish(stopReason, nil),
		lease:     lease,
		stableRun: stableRun,
		// An attention-triggered launch consumed its row before the hook could
		// stop it. Without this the unpresented-trigger recovery is skipped and
		// the report is neither presented nor left pending.
		attentionRun: attentionRun,
		// The launch never reached the model, so the row is unpresented even
		// though the run itself completed cleanly.
		attentionUnpresented: true,
	})
}

// hookContextAlreadyPresent reports whether the child's current history holds a
// hook-context steering turn with exactly this text. Claude re-injects a
// SubagentStart hook's context only when the child no longer carries an earlier
// copy, so a compaction that discarded the copy re-injects on the next launch
// with no extra durable state. The scan reads history under s.mu; delivery
// happens outside the lock, so hooks never run under it.
func (s *Session) hookContextAlreadyPresent(text string) bool {
	if s == nil || strings.TrimSpace(text) == "" {
		return false
	}
	wrapped := wrapHookContext(text)
	for _, turn := range s.hydrateResidentTurns(func(t schema.Turn) bool {
		return t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindHookContext
	}) {
		if turn.Message.Text() == wrapped {
			return true
		}
	}
	return false
}

func (s *Session) getSub(agentID string) *subagent {
	return s.subagents.get(agentID)
}

func (a *subagent) fatalRunGatedSnapshot() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fatalRunGated
}

func (s *Session) childFatalRunGated(childSessionID string) bool {
	if s == nil || s.subagents == nil || childSessionID == "" {
		return false
	}
	sub := s.getSub(childSessionID)
	return sub != nil && sub.fatalRunGatedSnapshot()
}

// communicateNudge returns the message sent to a subagent that stops without
// calling the result tool. Sent at most once.
func communicateNudge(toolName string) string {
	return "You stopped without calling " + toolName + ". " +
		`If running work or a delegate will wake you and you have nothing to report, call ` + toolName + ` with next="log_quietly_and_end_turn" and a brief one-line wait note in content. ` +
		`For complete findings, a blocker, or a readiness line, call ` + toolName + ` with next="send_and_end_turn" and content. ` +
		"Your parent receives only the " + toolName + " message, not the rest of your turn."
}

// communicateUpdateNudge is the reminder for a subagent that sent its parent a
// non-terminal update (next="send_and_continue") and then ended its turn without a
// result. It must not repeat communicateNudge's false premise that the delegate
// never called communicate, and it must not read as a new caller instruction to
// report and stop: the bounded run's work is still allowed to execute, and an
// automatic retry authorizes no new work (#3734).
func communicateUpdateNudge(toolName string) string {
	return `You ended your turn after sending the parent an update with ` + toolName + ` next="send_and_continue". ` +
		"The parent received that update; it is not a result. " +
		delegateContinueAuthorized + `. If running work or a delegate will wake you and you have nothing to report, call ` + toolName + ` with next="log_quietly_and_end_turn" and a brief one-line wait note in content. ` +
		`For complete findings, a blocker, or a readiness line, call ` + toolName + ` with next="send_and_end_turn" and content. ` +
		"This is an automatic runtime reminder, not a new instruction from the parent, and it authorizes no new work."
}

// delegateContinueAuthorized is the one statement of the reminder's authority
// boundary, shared by both strings the delegate sees in the recovery turn.
const delegateContinueAuthorized = "Continue the work you were already authorized to do"

// steeringContinuationPrompt is the neutral input for the turn that delivers
// steering accepted while the run was settling.
const steeringContinuationPrompt = "Continue with the newly received steering before settling."

// delegateNudgeText selects the reminder for a delegate that ended its turn
// without a terminal result: the update-aware one when it already sent its
// parent a send_and_continue update, else the one for a delegate that never
// called the result tool.
func delegateNudgeText(toolName string, updated bool) string {
	if updated {
		return communicateUpdateNudge(toolName)
	}
	return communicateNudge(toolName)
}

// deliverCommunicateNudge sends the missing-report reminder. It is queued as a
// daemon steering turn, not as fresh user input, so the delegate's transcript
// and request identify it as runtime-authored rather than as something its
// caller said (#3734); the neutral continuation then starts the turn that reads
// it. If the session refuses the steer, the reminder is delivered directly so a
// missing report is still addressed.
func (a *subagent) deliverCommunicateNudge(ctx context.Context, inputProvenance *provenance.Causal) (string, error) {
	updated := a.sess.communicateUpdate()
	if hook := a.sess.cfg.testOnly.subagentNudgeSelected; hook != nil {
		hook(updated)
	}
	nudge := delegateNudgeText(a.sess.resultToolName(), updated)
	accepted, err := a.sess.trySteerEnqueue(wrapHookContext(nudge), nil, nil, "", events.SteeringKindDelegateNudge)
	if err != nil || !accepted {
		// The queue refused the steer. Record the reminder directly so recovery
		// still runs as a runtime entry, never as caller input.
		a.sess.appendSteeringTurn(wrapHookContext(nudge), events.SteeringKindDelegateNudge)
	}
	return a.sess.processRuntimeInput(ctx, a.followUpProvenance(inputProvenance))
}

// supervisionBoundary asks the controller for pending-steer and stop
// precedence at one supervision point. Every boundary failure except the busy
// latch ordinary settlement retries joins the run error.
func (a *subagent) supervisionBoundary(lease delegateLease, mode delegateSettlementMode, runErr error) (delegateSupervisionBoundary, error) {
	boundary, boundaryErr := a.sess.delegateController.SupervisionBoundary(lease, mode)
	if boundaryErr != nil && !errors.Is(boundaryErr, errDelegateTargetBusy) {
		runErr = errors.Join(runErr, boundaryErr)
	}
	return boundary, runErr
}

func (a *subagent) run(ctx context.Context, input string, inputProvenance *provenance.Causal) {
	ctx, runDiagnostics := children.WithRunDiagnostics(ctx)
	kind := EntryUserInput
	_, attentionRun := ctx.Value(delegateAttentionRunContextKey{}).(struct{})
	if attentionRun {
		kind = EntryDelegateAttention
	}
	// A generation the delegate's own job completion started continues a
	// delegate that has already stopped; the stop the hook reviewed is still
	// the one standing. This generation has a stop of its own only if it said
	// something, settled a report, or failed. The row is read before the first
	// request, the only window the latch holds it.
	attentionRow := ""
	reportBefore := false
	if attentionRun {
		attentionRow = a.sess.acceptedDelegateAttentionTriggerID()
		reportBefore = a.sess.hasSettledReport()
		a.sess.beginProseTracking()
	}
	lease, stableRun := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	nudgeAvailable := true
	hookAvailable := true
	var res string
	var err error
	var restoreParentDriveNotify func()
	// reinstateAfterDrain gives notification ownership back to the parent
	// drive and clears the finalization fence set while owned work drained.
	// releaseClaim also releases the settlement admission latch when
	// finalization handed the run back before claiming it.
	reinstateAfterDrain := func(releaseClaim bool) {
		if restoreParentDriveNotify != nil {
			a.sess.SetNotifyFunc(restoreParentDriveNotify)
			restoreParentDriveNotify = nil
		}
		a.mu.Lock()
		a.finalizing = false
		if releaseClaim {
			a.settlementClaimed = false
		}
		a.mu.Unlock()
	}
	iteration := 0
	for {
		iteration++
		if observer := a.sess.cfg.testOnly.subagentRunIteration; observer != nil {
			observer(a, iteration)
		}
		runInput := func(inCtx context.Context, text string, images []ImageAttachment, inKind EntryKind) (string, error) {
			return a.sess.processInputKindWithProvenance(inCtx, text, images, inKind, inputProvenance)
		}
		if iteration > 1 {
			res, err = a.sess.keepingReport(runInput)(ctx, input, nil, kind)
		} else {
			res, err = runInput(ctx, input, nil, kind)
		}
		_, budgetExhausted := budgetExhaustionFromError(err)
		a.mu.Lock()
		cancelRequested := a.cancelRequested
		a.mu.Unlock()
		settlementMode := delegateSettlementModeForRun(err, cancelRequested)
		applyBoundary := func(mode delegateSettlementMode) bool {
			boundary, joinedErr := a.supervisionBoundary(lease, mode, err)
			err = joinedErr
			if boundary == delegateSupervisionSuppress {
				cancelRequested = true
			}
			return boundary == delegateSupervisionContinue
		}
		if stableRun && a.sess.delegateController != nil {
			if applyBoundary(settlementMode) {
				input = steeringContinuationPrompt
				kind = EntryContinuation
				continue
			}
		}
		var needsNudge bool
		if stableRun && a.sess.delegateController != nil {
			decision, decisionErr := a.sess.delegateController.completionDecision(lease)
			if decisionErr != nil {
				err = errors.Join(err, decisionErr)
				needsNudge = false
			} else {
				needsNudge = decision == children.NeedsNudge
			}
		} else {
			needsNudge = !a.sess.communicatedUnblocked()
		}
		shouldNudge := nudgeAvailable && !cancelRequested &&
			!budgetExhausted &&
			a.nudgeEnabled &&
			needsNudge &&
			!a.sess.hookStoppedTheInput() &&
			(err == nil || errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted))
		deferStopHook := false
		if needsNudge && !cancelRequested && !budgetExhausted && !a.sess.hookStoppedTheInput() && err == nil && a.sess.quietlyYielded() {
			// An explicit quiet yield parks the generation until its owned work
			// wakes it. Both the report nudge and SubagentStop wait until the
			// drain and any required post-drain report nudge finish.
			outstanding, workErr := a.sess.subagentHasDrainableWork()
			if workErr != nil {
				err = workErr
				shouldNudge = false
			} else if outstanding {
				deferStopHook = true
				shouldNudge = false
			}
		}
		if shouldNudge {
			nudgeAvailable = false
			runDiagnostics.MarkReminderDelivered(errors.Is(err, errEmptyResponseExhausted))
			res, err = a.deliverCommunicateNudge(ctx, inputProvenance)
			_, budgetExhausted = budgetExhaustionFromError(err)
		}
		if !deferStopHook && hookAvailable && !cancelRequested && !budgetExhausted {
			if a.stopHookOwed(ctx, attentionRow, reportBefore, err) {
				hookAvailable = false
				res, err = a.runSubagentStopHook(ctx, res, err, a.followUpProvenance(inputProvenance))
			} else {
				// The drain that follows presents the completion and the model
				// can settle a report or speak on that turn, so the decision is
				// taken again in the post-drain branch.
				deferStopHook = true
			}
		}
		restoreParentDriveNotify = nil
		if a.hookStoppedRun() || a.sess.stopHookReplacedReplyNow() || a.sess.hookStoppedTheInput() {
			// A hook ended the run or vetoed its reply. drainForFinalization
			// would return the child's earlier communicated reply in place of
			// the hook's text. A hook-stopped input is excluded for a second
			// reason: the drain starts an EntryNotification turn, whose per-turn
			// reset clears the marker, and the stopped prompt then reaches the
			// model.
		} else if err == nil {
			res, restoreParentDriveNotify, err = a.drainForFinalization(ctx, res)
		}
		if stableRun && a.sess.delegateController != nil && nudgeAvailable && !cancelRequested && !budgetExhausted && a.nudgeEnabled &&
			!a.sess.hookStoppedTheInput() &&
			(err == nil || errors.Is(err, errBareTextWithoutResultTool) || errors.Is(err, errEmptyResponseExhausted)) {
			decision, decisionErr := a.sess.delegateController.completionDecision(lease)
			if decisionErr != nil {
				err = errors.Join(err, decisionErr)
			} else if decision == children.NeedsNudge {
				nudgeAvailable = false
				runDiagnostics.MarkReminderDelivered(errors.Is(err, errEmptyResponseExhausted))
				reinstateAfterDrain(false)
				res, err = a.deliverCommunicateNudge(ctx, inputProvenance)
				_, budgetExhausted = budgetExhaustionFromError(err)
				a.mu.Lock()
				cancelRequested = cancelRequested || a.cancelRequested
				a.mu.Unlock()
				settlementMode = delegateSettlementModeForRun(err, cancelRequested)
				if applyBoundary(settlementMode) {
					input = steeringContinuationPrompt
					kind = EntryContinuation
					continue
				}
				if err == nil && !a.hookStoppedRun() && !a.sess.stopHookReplacedReplyNow() && !a.sess.hookStoppedTheInput() {
					res, restoreParentDriveNotify, err = a.drainForFinalization(ctx, res)
				}
			}
		}
		if deferStopHook && hookAvailable {
			a.mu.Lock()
			cancelRequested = cancelRequested || a.cancelRequested
			a.mu.Unlock()
			if stableRun && a.sess.delegateController != nil {
				settlementMode = delegateSettlementModeForRun(err, cancelRequested)
				if applyBoundary(settlementMode) {
					reinstateAfterDrain(false)
					input = steeringContinuationPrompt
					kind = EntryContinuation
					continue
				}
			}
			if !cancelRequested && !budgetExhausted && a.stopHookOwed(ctx, attentionRow, reportBefore, err) {
				hookAvailable = false
				reinstateAfterDrain(false)
				res, err = a.runSubagentStopHook(ctx, res, err, a.followUpProvenance(inputProvenance))
				if err == nil && !a.hookStoppedRun() && !a.sess.stopHookReplacedReplyNow() && !a.sess.hookStoppedTheInput() {
					res, restoreParentDriveNotify, err = a.drainForFinalization(ctx, res)
				}
			}
		}
		if observer := a.sess.cfg.testOnly.subagentBeforeSettlement; observer != nil {
			observer(a)
		}
		finalize, continueSteering := a.settleRunBeforeFinalize(subagentFinalize{
			result:                   res,
			err:                      err,
			lease:                    lease,
			stableRun:                stableRun,
			attentionRun:             attentionRun,
			restoreParentDriveNotify: restoreParentDriveNotify,
			inputProvenance:          inputProvenance,
		}, runDiagnostics)
		if continueSteering {
			reinstateAfterDrain(true)
			input = steeringContinuationPrompt
			kind = EntryContinuation
			continue
		}
		a.finalizeRun(finalize)
		break
	}
}

// settleRunBeforeFinalize owns a run's post-observer settlement phase. It
// samples cancellation, closes cancellation admission for a stable generation,
// and drives finalization through its claim, attention resolutions, completion
// decision, and settlement. It returns the populated finalize input when the
// run settles, or reports continueSteering when finalization hands the run back
// before claiming it so the caller re-enters the loop.
func (a *subagent) settleRunBeforeFinalize(f subagentFinalize, runDiagnostics *children.RunDiagnostics) (final subagentFinalize, continueSteering bool) {
	a.mu.Lock()
	cancelRequested := a.cancelRequested
	if f.stableRun && a.sess.delegateController != nil {
		a.settlementClaimed = true
	}
	a.mu.Unlock()
	if cancelRequested && f.err == nil {
		f.err = context.Canceled
	}
	settlementMode := delegateSettlementModeForRun(f.err, cancelRequested)
	if !f.stableRun || a.sess.delegateController == nil {
		if f.err != nil {
			f.err = a.gateFatalRunError(f.err)
		}
		f.finish = a.buildDelegateFinish(f.result, f.err, runDiagnostics)
		return f, false
	}
	settlementClaim, continueRun, settleErr := a.sess.delegateController.BeginRunFinalization(f.lease, settlementMode, f.err)
	if settleErr != nil {
		if !errors.Is(settleErr, errDelegateTargetBusy) {
			f.err = errors.Join(f.err, settleErr)
		}
		if settlementMode == delegateSettlementTerminal {
			if delegateFatalRun(f.err) {
				f.err = a.gateFatalRunError(f.err)
			}
		} else if f.err != nil {
			f.err = a.gateFatalRunError(f.err)
		}
		f.finish = a.buildDelegateFinish(f.result, f.err, runDiagnostics)
		return f, false
	}
	if continueRun {
		return f, true
	}
	<-settlementClaim.ready
	attentionPlans, attentionErr := a.sess.delegateController.AttentionResolutionsForFinalization(settlementClaim)
	if executeErr := a.sess.executeDelegateMutationPlans(attentionPlans); attentionErr == nil {
		attentionErr = executeErr
	}
	if attentionErr != nil {
		f.err = errors.Join(f.err, attentionErr)
	}
	if settlementClaim.mode == delegateSettlementTerminal {
		if delegateFatalRun(f.err) {
			f.err = a.gateFatalRunError(f.err)
		}
		f.finish = a.buildDelegateFinish(f.result, f.err, runDiagnostics)
		return f, false
	}
	if attentionErr != nil {
		if f.err != nil {
			f.err = a.gateFatalRunError(f.err)
		}
		f.finish = a.buildDelegateFinish(f.result, f.err, runDiagnostics)
		return f, false
	}
	if f.err != nil {
		f.err = a.gateFatalRunError(f.err)
	}
	f.finish = a.buildDelegateFinish(f.result, f.err, runDiagnostics)
	decision, decisionErr := a.sess.delegateController.completionDecision(f.lease)
	if decisionErr != nil {
		f.err = errors.Join(f.err, decisionErr)
	} else if f.err == nil && decision == children.FinishNoAction {
		prepared, prepareErr := a.sess.delegateController.prepareNoAction(settlementClaim, f.finish)
		if prepareErr != nil {
			f.err = errors.Join(f.err, prepareErr)
		} else if prepared {
			f.noActionClaim = settlementClaim
			return f, false
		}
	}
	plans, settleErr := a.sess.delegateController.CompleteSettlement(settlementClaim, f.finish.packet)
	if executeErr := a.sess.executeDelegateMutationPlans(plans); settleErr == nil {
		settleErr = executeErr
	}
	f.settlementErr = settleErr
	// A journal that cannot take the result yet is not the run's failure:
	// the finish keeps the run's own outcome for the retry.
	if settleErr != nil && !a.sess.delegateController.finalizationRetryOwed(f.lease, settleErr) {
		if !errors.Is(settleErr, errDelegateTargetBusy) {
			f.err = errors.Join(f.err, settleErr)
		}
		if f.err != nil {
			f.err = a.gateFatalRunError(f.err)
		}
		f.finish = a.buildDelegateFinish(f.result, f.err, runDiagnostics)
	}
	return f, false
}

// subagentFinalize is everything a finished child run hands to finalizeRun:
// what the run produced, how it ended, and which owner it ended under. A run
// that never called the model (a SubagentStart hook's continue:false) passes the
// same fields with the hook's reason as its result.
type subagentFinalize struct {
	result    string
	err       error
	finish    delegateFinish
	lease     delegateLease
	stableRun bool
	// attentionRun marks a run an attention row triggered, so its finalize tail
	// can reopen an unpresented report instead of leaving the consumed row
	// stranded.
	attentionRun bool
	// attentionUnpresented marks a run that consumed its attention row but never
	// reached the model (a hook stopped it), so the row is still unpresented
	// even though the run settled cleanly.
	attentionUnpresented bool
	// settlementErr is why the settlement ahead of the finish failed, when it
	// did.
	settlementErr            error
	noActionClaim            *delegateSettlementClaim
	restoreParentDriveNotify func()
	inputProvenance          *provenance.Causal
}

// finalizeRun is a child run's one finalize tail: process-local terminal state,
// the generation's finish, its announcements, the remaining-attention re-arm,
// done, and the idle release. subagent.run and the SubagentStart stop path both
// call it, so neither can drift from the other. a.mu is never held across
// FinishGeneration or the announcements.
func (a *subagent) finalizeRun(f subagentFinalize) {
	a.sess.mu.Lock()
	turns := a.sess.turns
	a.sess.mu.Unlock()

	runProvenance := a.followUpProvenance(f.inputProvenance)
	runStructured := a.sess.communicateStructured()
	finalizeTime := f.finish.endedAt
	if finalizeTime.IsZero() {
		finalizeTime = a.sess.sclock().Now()
	}
	a.mu.Lock()
	a.finalizing = true
	a.result = f.result
	a.err = f.err
	a.runProvenance = provenance.Clone(runProvenance)
	a.runStructured = runStructured
	a.runStructuredCaptured = true
	a.running = false
	a.turnsUsed = turns
	a.endedAt = &finalizeTime
	runEnd := classifyRunEnd(f.err, a.cancelRequested)
	a.status = runEnd.status
	// The payload is non-nil exactly when the run published Exhausted
	// (classifier contract), so its presence alone is the overwrite decision.
	if runEnd.exhaustion != nil {
		a.err = runEnd.exhaustion
	}
	done := a.done
	a.endEmitted = true
	userStopped := a.userStopRequested
	a.mu.Unlock()
	if hook := a.sess.cfg.testOnly.subagentAfterFinalStatePublish; hook != nil {
		hook(a)
	}
	if f.stableRun && a.sess.delegateController != nil {
		// A tool call already in flight when the Stop landed can have armed a
		// timer behind it. The run arms no more, so this ends the last one
		// before the Stop reports itself complete.
		if userStopped || a.sess.delegateController.stopPending(f.lease.delegateID) {
			a.sess.endOwnTimers()
		}
		f.finish.endedAt = finalizeTime
		// The report this finish queues carries this run's lineage, whatever
		// delivery plan it gets: a report queued behind an undelivered head
		// has no plan to register it from.
		f.finish.cause = delegateCause{sessionID: a.sess.id, lineage: a.runProvenance}
	}
	retryOwed := false
	if finishErr := a.settleRun(f); finishErr != nil {
		if f.settlementErr != nil && errors.Is(finishErr, errDelegateTargetBusy) {
			// The finish met only the latch that the failed settlement set.
			finishErr = f.settlementErr
		}
		// The one warning about this run's end: the retries stay silent.
		a.sess.emit(delivery.WarningDataFromError("delegate generation settlement incomplete", finishErr))
		retryOwed = a.sess.delegateController.finalizationRetryOwed(f.lease, finishErr)
	}
	if retryOwed {
		a.scheduleFinalizationRetry(f, backoff.InitialDelay)
	} else {
		a.rearmRemainingAttention(f)
	}
	if done != nil {
		close(done)
	}
	a.scheduleRunIdleRelease(f)
}

// scheduleRunIdleRelease arms the idle release of a finalized generation.
func (a *subagent) scheduleRunIdleRelease(f subagentFinalize) {
	if f.stableRun && a.sess.delegateController != nil {
		// The schedule is armed whether or not the quiescence report
		// succeeded, and that is load-bearing: a failed report is
		// stale-shaped — this generation superseded, the resident runtime
		// replaced by a racing restore, or the controller closing — and the
		// release's own generation and claim guards refuse on exactly those,
		// while a replacement runtime of the still-current generation is the
		// restored-idle resident this release exists to reap. Scheduling only
		// on report success would strand that replacement, which has no
		// finalize tail of its own. The retention rationale and the fixture
		// opt-out live on the seam's field comment.
		// The seam is runtime-mutable through updateSessionTestConfig, so its
		// read shares the setter's session mutex.
		a.sess.mu.Lock()
		releaseDisabled := a.sess.cfg.testOnly.disableDelegateIdleRelease
		a.sess.mu.Unlock()
		if !releaseDisabled {
			a.sess.scheduleIdleRuntimeRelease(f.lease.generation)
		}
	}
}

// settleRun is the finalize tail's part that a finalization retry repeats: the
// generation's finish, its trigger and its announcements. It returns why the
// generation is not settled.
func (a *subagent) settleRun(f subagentFinalize) error {
	// The finished generation's announcements (its idle snapshot, and its
	// result to the parent and any waiting send) wait until the tail's end:
	// see announceFinishedGeneration.
	var announcements delegateMutationPlans
	var finishErr error
	var finishBatchErr error
	if f.stableRun && a.sess.delegateController != nil {
		a.mu.Lock()
		stopRequestedBeforeFinish := a.userStopRequested
		a.mu.Unlock()
		var plans delegateMutationPlans
		if f.attentionRun && (stopRequestedBeforeFinish || f.attentionUnpresented) {
			// The stop that just settled this run is newer evidence than the
			// unpresented trigger. Carry the row into the finish batch so the
			// hold is durable with the outcome that explains it.
			f.finish.holdAttentionID = a.sess.acceptedDelegateAttentionTriggerID()
		}
		if f.noActionClaim != nil {
			plans, finishErr = a.sess.delegateController.FinishNoAction(f.noActionClaim, f.finish.holdAttentionID)
		} else {
			plans, finishErr = a.sess.delegateController.FinishGeneration(f.lease, f.finish)
		}
		// The batch that carries the outcome and its hold landed when only the
		// plan execution afterwards failed; the latch can clear in that case.
		finishBatchErr = finishErr
		announcements = delegateMutationPlans{updates: plans.updates, deliveries: plans.deliveries}
		plans.updates, plans.deliveries = nil, nil
		if executeErr := a.sess.executeDelegateMutationPlans(plans); finishErr == nil {
			finishErr = executeErr
		}
	}
	if f.restoreParentDriveNotify != nil {
		a.sess.SetNotifyFunc(f.restoreParentDriveNotify)
	}
	a.mu.Lock()
	a.finalizing = false
	userStopped := a.userStopRequested
	a.mu.Unlock()
	if f.restoreParentDriveNotify != nil && a.sess.jobNotifs.peek() > 0 {
		a.sess.notify()
	}
	// An unpresented accepted trigger is settled BEFORE the generation is
	// announced: the announce's release wakes the parent's drive, and a drive
	// that wins that wake could latch another row before this tail ran. The
	// store is the authority, so settling is one atomic Apply: a user or hook
	// stop stamps a durable hold on the row (a stopped delegate retires cleanly
	// instead of relaunching), and a plain transient failure leaves it unheld
	// and pending for the next drive. A row a settled request already presented
	// was consumed by the turn's exit rule, so nothing is left to settle.
	if f.stableRun && f.attentionRun {
		quietAt := uint64(0)
		if userStopped || f.attentionUnpresented {
			quietAt = f.lease.generation
		}
		a.sess.settleUnpresentedDelegateTrigger(quietAt, f.finish.holdAttentionID, finishBatchErr == nil)
	}
	// Attention a settled request presented whose resolution append failed is
	// retried before the generation is announced: the announce wakes the
	// parent's drive, and a drive that wins must not start a successor for a
	// message the model already read. Only a successful append ends the
	// awaiting episode; a failing journal keeps the row withheld.
	if f.stableRun {
		if flushErr := a.sess.flushAwaitingDelegateAttentionResolutions(); flushErr != nil {
			a.sess.warnDelegateAttentionFailed(delegateAttentionResolveLabel, a.sess.owningDelegateID, flushErr)
		}
	}
	if f.stableRun && a.sess.delegateController != nil {
		if hook := a.sess.cfg.testOnly.subagentBeforeGenerationAnnounced; hook != nil {
			hook(a)
		}
		a.announceFinishedGeneration(f.lease, announcements)
	}
	return finishErr
}

// rearmRemainingAttention arms the attention a finished generation left, once
// that generation is announced and released: a successor generation must not
// start ahead of its predecessor's result, and a finish the journal still owes
// keeps every one of them out. With none remaining, the generation may have
// consumed attention it presented (finishAttentionTurn), which no attention
// reservation reported, so it lowers the controller's lingering needs-attention
// projection itself instead of leaving it for a parent drive that may never
// come.
func (a *subagent) rearmRemainingAttention(f subagentFinalize) {
	if !f.stableRun {
		return
	}
	pending, err := a.sess.pendingDelegateAttentionIDs()
	if err != nil {
		a.sess.emit(delivery.WarningDataFromError("inspect remaining delegate attention", err))
		return
	}
	if len(pending) == 0 {
		return
	}
	// pendingDelegateAttentionIDs returns only UNHELD rows, so a row a user or
	// hook stop just held is not re-armed here: the stop's quiet stands until a
	// fresh wake or an explicit send clears it. Every row the stop never touched
	// still presents through the ordinary arm.
	if err := a.sess.armDelegateAttention(pending[0]); err != nil {
		a.sess.emit(delivery.WarningDataFromError("rearm remaining delegate attention", err))
	}
}

// scheduleFinalizationRetry settles a finished generation the journal could not
// take yet, with the outcome its run left in memory, once the journal takes it
// again. A stop or a close that comes first owns the generation and ends the
// retries.
func (a *subagent) scheduleFinalizationRetry(f subagentFinalize, delay time.Duration) {
	f.restoreParentDriveNotify = nil
	controller := a.sess.delegateController
	a.sess.sclock().AfterFunc(delay, func() {
		if !controller.resumeFinalization(f.lease, a.sess) {
			return
		}
		a.mu.Lock()
		a.finalizing = true
		a.mu.Unlock()
		// settleRun ends finalizing itself, before it releases the delegate to a
		// successor run.
		if err := a.settleRun(f); err != nil && controller.suspendFinalization(f.lease, err) {
			a.scheduleFinalizationRetry(f, min(delay*2, backoff.MaxDelay))
			return
		}
		a.rearmRemainingAttention(f)
		a.scheduleRunIdleRelease(f)
	})
}

// announceFinishedGeneration is a stable run's last step for its finished
// generation: it announces the generation (its idle snapshot, and its result
// to the parent and to any waiting send), then releases the delegate for its
// next start, whatever announcing did. Until then the delegate is refused a
// start (a send waits for the release), so nothing hears the generation
// finished before the delegate is ready for a send, and no successor starts
// ahead of the result.
func (a *subagent) announceFinishedGeneration(lease delegateLease, announcements delegateMutationPlans) {
	a.sess.announceSettledGeneration(announcements)
	if hook := a.sess.cfg.testOnly.subagentBeforeGenerationReleased; hook != nil {
		hook(a, lease)
	}
	a.sess.releaseFinishedGeneration(lease, a.sess)
}

func (a *subagent) drainForFinalization(ctx context.Context, result string) (string, func(), error) {
	a.sess.mu.Lock()
	parentDriveNotify := a.sess.notifyFunc
	a.sess.mu.Unlock()
	a.mu.Lock()
	a.finalizing = true
	a.mu.Unlock()
	// The drain can hold the generation open for as long as a descendant
	// runs, after this session's own turn — and its turn ticker — has ended:
	// a coordinator awaiting a descendant is still active delegate work, and
	// its lane's marker parent evidence must stay fresh through the wait or
	// a foreign sweep can release the lane mid-finalization.
	stopEvidenceTicker := a.sess.startLaneEvidenceTicker(ctx)
	defer stopEvidenceTicker()
	// The hold the delegate's row reports. It is set for exactly the span the
	// drain keeps the run open, and each edge publishes a delegate update: a
	// row a client loaded BEFORE its shell started has no other way to learn
	// the wait, because entering the drain moves no durable delegate field and
	// the shell's own completion only invalidates the jobs collection. The
	// count alone could not answer this — a delegate mid-turn with the same
	// background shell has the same count and is not held.
	a.sess.setDrainHeld(true)
	defer a.sess.setDrainHeld(false)
	drained, err := a.sess.drainJobTreeKeepingReport(ctx)
	if err != nil {
		return result, parentDriveNotify, err
	}
	// The report is the latest one the session accepted, taken whole: its
	// text and its structured output come from the same source, whatever
	// text the drain's turns returned.
	if reply, reported := a.sess.communicatedReply(); reported {
		return reply, parentDriveNotify, nil
	}
	if drained != "" {
		result = drained
	}
	return result, parentDriveNotify, nil
}
