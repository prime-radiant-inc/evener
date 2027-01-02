package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func (c *delegateTreeController) delegateOwnerRuntime(lease delegateLease) *Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate, _, err := c.exactLeaseLocked(lease)
	if err != nil {
		return nil
	}
	if aggregate.Descriptor.ParentDelegateID == "" {
		return c.rootRuntime
	}
	parent := c.live[aggregate.Descriptor.ParentDelegateID]
	if parent == nil {
		return nil
	}
	return parent.runtime
}

func delegateInputWasPreseeded(ctx context.Context, sessionID, input string) bool {
	preseeded, ok := ctx.Value(delegatePreseededInputContextKey{}).(delegatePreseededInput)
	return ok && preseeded.sessionID == sessionID && preseeded.input == input
}

func (s *Session) createDelegate(ctx context.Context, args delegateArgs) delegateResult {
	return (delegateRuntime{owner: s}).create(ctx, args)
}

func (s *Session) requestedDelegateSandbox(args delegateArgs, toolNameCeiling []string) (*sandbox.SandboxPolicy, error) {
	return delegatebox.Requested(args.Sandbox, args.SandboxNet, toolNameCeiling, s.currentEnv, s.delegateSandboxHost, s.delegateFileToolEnforceable)
}

func (runtime delegateRuntime) create(ctx context.Context, args delegateArgs) delegateResult {
	s := runtime.owner
	if s == nil || s.delegateController == nil {
		return delegateStartFailed(errors.New("delegate controller is unavailable"))
	}
	retirementRelease, retirementErr := s.beginRetirementMutation("delegate")
	if retirementErr != nil {
		return delegateStartFailed(retirementErr)
	}
	defer retirementRelease()
	task := strings.TrimSpace(args.Task)
	if task == "" {
		return delegateStartFailed(errors.New("invalid_request: prompt is required"))
	}
	isolationName := strings.TrimSpace(args.Isolation)
	if isolationName != "" && isolationName != "worktree" {
		return delegateStartFailed(fmt.Errorf("invalid_request: isolation %q is not supported (expected \"worktree\")", isolationName))
	}
	if len(args.TaskList) > 0 && s.cfg.ShareTasksWithChildren {
		// A shared store already has the parent's tasks and is never
		// re-seeded, so the items would vanish; say so instead.
		return delegateStartFailed(errors.New("invalid_request: task_list cannot seed a delegate that shares your task store; add the steps to your own task_list instead"))
	}
	if strings.TrimSpace(s.stateDir) == "" {
		return delegateStartFailed(errors.New("delegate creation requires a durable state directory"))
	}
	s.mu.Lock()
	ownAllowance := s.delegationAllowance
	s.mu.Unlock()
	if args.DelegationAllowance == nil {
		args.DelegationAllowance = new(defaultDelegateGrant(ownAllowance))
	}
	if ok, validRange := validateDelegateGrant(args.GrantedAllowance(), ownAllowance); !ok {
		return delegateStartFailed(fmt.Errorf("invalid_request: delegation_allowance must be less than your own allowance (%d); valid grants: %s", ownAllowance, validRange))
	}
	if err := llm.ValidateReasoningEffort(llm.NormalizeReasoningEffort(args.ReasoningEffort)); err != nil {
		return delegateStartFailed(err)
	}
	selection, err := s.selectSubagentModel(ctx, args.Model, args.AgentType)
	if err != nil {
		return delegateStartFailed(err)
	}
	if args.ForkContext {
		parent := s.currentProfile()
		if selection.profile.ID() != parent.ID() || selection.profile.Model() != parent.Model() {
			return delegateStartFailed(errors.New("invalid_request: fork_context requires the parent's model and provider; use a clean session with a self-contained prompt for a different model"))
		}
	}
	if selection.warning != nil {
		s.emitDiagnosticWarning(*selection.warning)
	}
	toolNameCeiling, ceilingReachabilityExcluded := s.delegateEffectiveToolNameCeiling(ctx, selection, args, isolationName)
	requestedSandbox, err := s.requestedDelegateSandbox(args, toolNameCeiling)
	if err != nil {
		return delegateStartFailed(err)
	}
	descriptor, worktreeProject, err := runtime.describe(ctx, args, task, isolationName, requestedSandbox, selection, toolNameCeiling)
	descriptor.CeilingReachabilityExcluded = append([]string(nil), ceilingReachabilityExcluded...)
	if err != nil {
		return delegateStartFailed(err)
	}
	actor, err := s.delegateActor(ctx)
	if err != nil {
		return delegateStartFailed(err)
	}
	if err := s.reclaimDelegateRuntimeCapacity(1); err != nil {
		return delegateStartFailed(err)
	}
	// Read the overlap before this delegate is prepared or tracked, while the
	// siblings it would join are still the only running children.
	sharedWorkspaceAdvisory := s.sharedWorkspaceDelegateWarning(isolationName, &descriptor)
	reservation, err := s.delegateController.ReserveCreate(actor, descriptor)
	if err != nil {
		return delegateStartFailed(err)
	}
	inlineSpec, _ := ctx.Value(ctxInlineDelegateSpecKey{}).(*inlineDelegateCreateSpec)
	var (
		inlineWaiter    *delegateInlineWaiter
		releaseCodeSlot func()
		slotTransferred bool
	)
	defer func() {
		if releaseCodeSlot != nil && !slotTransferred {
			releaseCodeSlot()
		}
	}()
	if inlineSpec != nil {
		abortInlineStart := func(cause error) delegateResult {
			abortErr := s.delegateController.AbortStart(reservation)
			return delegateStartFailed(errors.Join(cause, abortErr))
		}
		if slices.Contains(toolNameCeiling, "run_code") {
			rel, ok := s.codeMode.ReserveDescendantSlot(reservation.descriptor.ChildSessionID)
			if !ok {
				return abortInlineStart(errCodeWorkerHeadroomExhausted)
			}
			releaseCodeSlot = rel
		}
		if err := s.delegateController.markReservationInlineOnly(reservation, inlineSpec.cellID, inlineSpec.outerCallID); err != nil {
			return abortInlineStart(err)
		}
		inlineWaiter, err = s.delegateController.RegisterInlineWaiter(reservation)
		if err != nil {
			return abortInlineStart(err)
		}
	}
	// The lane this spawn is about to cut is taken back by every failure below,
	// and each of those rollbacks forks git on the PARENT's environment, whose
	// process table a close reaps. prepareIsolation admits its own create, but
	// that admission dies with it, and the rollbacks that matter run long after
	// it returns: CommitStart's failure, failCommittedStart's arms, and
	// failAdoptedStart. An admission asked for where one of those rollbacks
	// starts would be refused by the very close that caused it, so it is taken
	// HERE, before the lane exists, and released once by this defer — every exit
	// from this function passes through it, including the arms that retain a
	// candidate and roll nothing back, so no path leaks it.
	//
	// It overlaps prepareIsolation's create admission for the length of the
	// create. Two live admissions on the same fence are just two things the
	// close waits for; this one is named for the spawn, not the rollback: a
	// healthy spawn holds it for its whole run, and a fence warning printed
	// during that ordinary run must not read as a rollback in progress, which
	// is why worktreeCreate and prepareIsolation both rename theirs only once
	// an undo actually starts.
	//
	// A refusal needs no answer of its own: `closing` only ever goes false to
	// true, so prepareIsolation's own admission is refused too and the spawn
	// fails with no lane cut and nothing to take back.
	var (
		laneAdmission envWorkID
		laneFenced    bool
	)
	if reservation.worktreePath != "" {
		laneAdmission, laneFenced = s.beginEnvWork("delegate start on lane " + reservation.worktreePath)
		if laneFenced {
			defer s.endEnvWork(laneAdmission)
		}
	}
	isolation, err := runtime.prepareIsolation(ctx, reservation, worktreeProject, requestedSandbox)
	if err != nil {
		err = delegatebox.FallbackHint(args.SandboxNet, err, s.delegateSandboxHost)
		abortErr := s.delegateController.AbortStart(reservation)
		isolation.cleanup(s, reservation.delegateID)
		return delegateStartFailed(errors.Join(err, abortErr))
	}
	// The arms reached from here own the rename, because they are where a
	// rollback actually starts.
	isolation.laneAdmission, isolation.laneFenced = laneAdmission, laneFenced
	started, err := s.delegateController.CommitStart(reservation)
	if err != nil {
		isolation.cleanup(s, reservation.delegateID)
		return delegateStartFailed(err)
	}
	// Every delegation gets its own durable artifacts directory at creation,
	// under its own session state (<stateDir>/sessions/<childSessionID>) rather
	// than a /tmp scratch base, so a seat with write access has a private place
	// for report artifacts that survives it and is named in the creation result.
	// A failure here aborts the committed start through the same construction-
	// failure path as any later failure.
	var artifactsDir string
	// removeArtifacts takes back the just-created artifacts directory on an exit
	// that leaves no child session to dispose. A start that fails before a child
	// run exists (ensure or construct failing) reaches failCommittedStart with a
	// nil prepared run, so its disposeUnadopted arm never runs and nothing else
	// would remove the directory. If the removal fails, keep advertising the
	// path (so the residue stays discoverable) and surface the failure.
	var artifactsCleanupWarning string
	removeArtifacts := func() {
		if artifactsDir == "" {
			return
		}
		if err := delegatestore.RemoveArtifactsDir(s.stateDir, started.descriptor.ChildSessionID); err != nil {
			artifactsCleanupWarning = "delegate artifacts directory cleanup failed: " + err.Error()
			return
		}
		// The path is gone, so the failure result must not advertise it.
		artifactsDir = ""
	}
	createResult := func(result delegateResult) delegateResult {
		if selection.warning != nil {
			result.Warnings = []string{selection.warning.Message}
		}
		if artifactsCleanupWarning != "" {
			result.Warnings = append(result.Warnings, artifactsCleanupWarning)
		}
		result.Worktree = s.descriptorWorktreeReport(started.descriptor, true)
		// Advertise the artifacts directory only when it still exists: a failure
		// path that disposed the child removed it, and the result must not name a
		// path that is gone. A retained candidate keeps its directory and so keeps
		// advertising it.
		result.ArtifactsDir = advertiseArtifactsDir(artifactsDir)
		return result
	}
	// A start that fails answers the inline caller from this result, so its
	// waiter must not claim the report: nobody would commit it.
	withdrawInline := func() {
		s.delegateController.withdrawInlineWaiter(started.lease.delegateID, started.lease.generation, inlineWaiter)
	}
	// ReserveCreate always mints a child session id, so an empty one is a bug:
	// fail closed rather than silently skip the per-delegation artifacts dir.
	artifactsDir, err = delegatestore.EnsureArtifactsDir(s.stateDir, started.descriptor.ChildSessionID)
	if err != nil {
		withdrawInline()
		return createResult(runtime.failCommittedStart(started, isolation, nil, false, err, "artifacts_dir_failed"))
	}
	s.delegateController.emitDelegateUpdate(started.plan)
	prepared, err := runtime.construct(ctx, args, selection, started, isolation)
	if err != nil {
		removeArtifacts()
		withdrawInline()
		return createResult(runtime.failCommittedStart(started, isolation, nil, false, err, "construction_failed"))
	}
	if err := s.delegateController.AttachRuntime(started.lease, prepared.sub.sess); err != nil {
		withdrawInline()
		return createResult(runtime.failCommittedStart(started, isolation, prepared, false, err, "construction_failed"))
	}
	if err := runtime.adopt(prepared); err != nil {
		withdrawInline()
		return createResult(runtime.failCommittedStart(started, isolation, prepared, true, err, "construction_failed"))
	}
	claim, err := s.delegateController.BeginStartInput(started.lease)
	if err != nil {
		withdrawInline()
		return createResult(runtime.failAdoptedStart(started, isolation, prepared, err, "input_admission_failed"))
	}
	preseedErr := runtime.preseedInput(prepared.sub.sess, task, started.transcriptPath, s.transcriptAuthor())
	if preseedErr != nil {
		withdrawInline()
		finish := delegatePermanentStartFailure(preseedErr, delegatestore.ReasonInputPersistFailed)
		plans, completeErr := s.delegateController.CompleteStartInput(claim, false, finish)
		s.announceSettledGeneration(plans)
		runtime.retainAdoptedWithoutLaunch(prepared)
		s.scheduleFailedStartRetry(started.lease, backoff.InitialDelay)
		return createResult(startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, errors.Join(preseedErr, completeErr)))
	}
	plans, err := s.delegateController.CompleteStartInput(claim, true, delegateFinish{})
	s.delegateController.emitDelegateUpdates(plans)
	if err != nil {
		runtime.retainAdoptedWithoutLaunch(prepared)
		return createResult(startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, err))
	}
	bindDelegateActivity(prepared.sub.sess, s.delegateController, started.lease)
	if inlineSpec == nil {
		s.startDelegateQuietWatchdog(started.ctx, started.lease)
	}
	degradedSandboxAdvisory := degradedReadOnlyDelegateAdvisory(prepared.sub.sess.currentEnv())
	s.launchSubagentRun(prepared.runCtx, prepared.sub, prepared.runCancel, prepared.input, started.descriptor.Provenance)
	result := createResult(startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, nil))
	// The advisories ride the launched delegate's own result only: they are
	// metadata for the caller's next isolation choice, not delegate output, not
	// an EventWarning, and not durable job state a later delegate_send replays.
	// The sandbox one fires when a derived read-only scope had to degrade on this
	// host, so the parent learns the boundary is advisory for the child's shell
	// rather than discovering it from a clobbered file.
	result.Warnings = appendUniqueStrings(result.Warnings, sharedWorkspaceAdvisory, degradedSandboxAdvisory)
	if inlineSpec != nil {
		slotTransferred = true
		inlineSpec.handle = &InlineDelegateHandle{
			DelegateID:     started.lease.delegateID,
			ChildSessionID: started.descriptor.ChildSessionID,
			Generation:     started.lease.generation,
			AgentType:      started.descriptor.AgentType,
			Model:          started.descriptor.ResolvedModel,
			TranscriptRef:  started.descriptor.TranscriptRef,
			ArtifactsDir:   result.ArtifactsDir,
			Isolation:      started.descriptor.Isolation,
			WorktreePath:   started.descriptor.WorkingDir,
			OuterCallID:    inlineSpec.outerCallID,
			CellID:         inlineSpec.cellID,
			HasSchema:      len(started.descriptor.ResultSchema) > 0,
			state: &inlineDelegateState{
				waiter:          inlineWaiter,
				releaseCodeSlot: releaseCodeSlot,
				childSession:    prepared.sub.sess,
			},
		}
	}
	return result
}

func (s *Session) delegateActor(ctx context.Context) (delegateActor, error) {
	if lease, ok := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok {
		if s.owningDelegateID == "" || lease.delegateID != s.owningDelegateID {
			return delegateActor{}, errDelegateStaleLease
		}
		return delegateActor{lease: &lease}, nil
	}
	if s.owningDelegateID != "" {
		return delegateActor{}, errDelegateStaleLease
	}
	return rootDelegateActor(s.delegateRootSessionID), nil
}

// delegateEffectiveToolNameCeiling returns the child's ceiling and, separately,
// the names REACHABILITY removed from it. Both are recorded: the ceiling keeps
// authorization and recovery on one bound, and the removed names let a cold
// resume tell a role denial (permanent) from a reachability denial, which is a
// fact about the workspace the ceiling was computed in.
//
// The caller's requested tools narrow the durable grant before reachability is
// applied, so the recorded reachability half stays inside that grant and a
// workspace change can never re-admit a tool the caller withheld.
//
// The reachability half is decided HERE, from a bounded probe of this session's
// current workspace, and the outcome is used locally: it reaches the descriptor
// this spawn records and nothing else. A worktree lane skips the probe entirely,
// because its ceiling ignores the MCP half whatever the answer says.
//
// ctx is the CALLER's, because the probe waits on I/O. That wait must end when
// the caller does: a delegate tool call stalled on a dead mount would otherwise
// wait past Stop cancelling the turn. An expired probe answers "unknown", which
// keeps the names eligible and lets the spawn proceed.
func (s *Session) delegateEffectiveToolNameCeiling(ctx context.Context, selection subagentModelSelection, args delegateArgs, isolationName string) (ceiling, reachabilityExcluded []string) {
	excludeCLIMCP := s.probeExclusionForSpawn(ctx, isolationName)
	var registered map[string]bool
	if s.reg != nil {
		registered = s.reg.RegisteredNames()
	}
	grant := newSubagentToolGrant(selection.agent, args.GrantsDelegation(), isolationName,
		s.registeredWithOneShotOmitted(registered), s.reg, s.resultToolName())
	var nameMap map[string]string
	if len(args.Tools) > 0 {
		nameMap = s.currentToolNameMap()
	}
	durable := grant.ceiling(args.Tools, nameMap)
	kept := s.removeChildUnreachableTools(durable, isolationName, excludeCLIMCP)
	if s.cfg.TurnEndsProcess {
		kept = removeStrings(kept, oneShotCeremonyToolNames)
	}
	return kept, diffToolNames(durable, kept)
}

func (runtime delegateRuntime) describe(ctx context.Context, args delegateArgs, brief, isolationName string, requestedSandbox *sandbox.SandboxPolicy, selection subagentModelSelection, toolNameCeiling []string) (delegatestore.Descriptor, identifier.Project, error) {
	s := runtime.owner
	s.mu.Lock()
	childConfig := s.cfg.toSnapshot().Clone()
	sharedTaskStoreOwnerSessionID := s.cfg.spawn.sharedTaskStoreOwnerSessionID
	s.mu.Unlock()
	agentType := strings.TrimSpace(args.AgentType)
	if agentType == "" {
		agentType = "default"
	}
	if err := validateDelegateLabel(args.Name); err != nil {
		return delegatestore.Descriptor{}, identifier.Project{}, err
	}
	agentName, rolePrompt := delegateRole(selection, args.GrantsDelegation(), s)
	reasoningEffort := llm.NormalizeReasoningEffort(args.ReasoningEffort)
	var frozenSkillNames, frozenSkillBodies []string
	var frozenSkillMetadata []schema.FrozenSkillPreload
	if selection.agent != nil {
		for _, name := range selection.agent.Skills {
			// Fresh role preloads use the shared loader/renderer; the frozen
			// descriptor keeps the complete rendered bodies plus their typed
			// provenance for the delegate's lifetime.
			invocationID, err := s.mintSkillOperationID()
			if err != nil {
				// As in prepareSubagentRunFromSelection: a persistence failure is
				// not a resolution failure, and continuing would commit a
				// descriptor whose role preloads are silently missing.
				return delegatestore.Descriptor{}, identifier.Project{}, fmt.Errorf("persisting the skill operation identity for role preload %q: %w", name, err)
			}
			batch, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{
				skillstate.RolePreloadInvocation(name, invocationID),
			})
			if err != nil || len(batch.Items) == 0 {
				continue
			}
			if preloadName, body, metadata, ok := skillstate.FrozenPreload(batch.Items[0]); ok {
				frozenSkillNames = append(frozenSkillNames, preloadName)
				frozenSkillBodies = append(frozenSkillBodies, body)
				frozenSkillMetadata = append(frozenSkillMetadata, metadata)
			}
		}
	}
	resultSchema, err := delegatestore.AcceptResultSchema(args.ResultSchema)
	if err != nil {
		return delegatestore.Descriptor{}, identifier.Project{}, err
	}
	if reasoningEffort == "" {
		// Inherited effort is evidence about the parent's model: the child's
		// own ladder decides what survives before the descriptor freezes, so
		// the descriptor, its reports, and the child's configuration agree.
		// Read after the result schema is accepted, like every other profile
		// fact the descriptor records.
		reasoningEffort = llm.NormalizeReasoningEffort(childConfig.ReasoningEffort)
		if llm.ValidateReasoningEffortForLadder(reasoningEffort, selection.profile.ReasoningEffortLevels()) != nil {
			reasoningEffort = ""
		}
	}
	sandboxSnapshot := delegatebox.Snapshot(requestedSandbox)
	if requestedSandbox == nil {
		sandboxSnapshot = delegatebox.SnapshotFromEnv(s.currentEnv())
	}
	childConfig.MaxTurns = 500
	// Owned delegates are ordinary sessions, including when this descriptor resumes.
	childConfig.Manager = false
	childConfig.ProjectManager = false
	childConfig.SessionSpawning = false
	childConfig.AgentName = agentName
	childConfig.ReasoningEffort = reasoningEffort
	childConfig.MCPConfigFiles = nil
	childConfig.ProjectMCPConfigFiles = nil
	childConfig.MCPInline = nil
	// Resolve inherited ToolMode/CodeMode after the child's final effective tool
	// ceiling: when the ceiling or explicit role allowlist omits run_code, fall
	// back to direct so authorized direct tools stay callable instead of stranded.
	parentHasRunCode := s.reg != nil && s.reg.Get("run_code") != nil
	childDropsRunCode := (parentHasRunCode && !slices.Contains(toolNameCeiling, "run_code")) ||
		(selection.agent != nil && len(selection.agent.Tools) > 0 && !slices.Contains(selection.agent.Tools, "run_code"))
	roleName := ""
	if selection.agent != nil {
		roleName = selection.agent.Name
	}
	applyChildCodeToolMode(&childConfig.CodeMode, &childConfig.ToolMode, childDropsRunCode, roleName)
	childConfig.Sandbox = ""
	childConfig.SandboxNet = nil
	if sandboxSnapshot != nil {
		childConfig.Sandbox = sandboxSnapshot.Mode
		if sandboxSnapshot.Network != nil {
			network := *sandboxSnapshot.Network
			childConfig.SandboxNet = &network
		}
	}
	if childConfig.ShareTasksWithChildren {
		if sharedTaskStoreOwnerSessionID == "" {
			sharedTaskStoreOwnerSessionID = s.id
		}
	} else {
		sharedTaskStoreOwnerSessionID = ""
	}
	descriptor := delegatestore.Descriptor{
		VisibleSessionID:              s.id,
		Task:                          brief,
		Description:                   "",
		AgentType:                     agentType,
		RequestedModel:                selection.requestedModel,
		ResolvedProfileID:             selection.profile.ID(),
		ResolvedModel:                 selection.profile.Model(),
		FrozenRolePrompt:              rolePrompt,
		ToolNameCeiling:               append([]string(nil), toolNameCeiling...),
		FrozenSkillNames:              frozenSkillNames,
		FrozenSkillBodies:             frozenSkillBodies,
		FrozenSkillMetadata:           frozenSkillMetadata,
		LocalEnvPolicy:                localEnvPolicyName(s.currentEnv()),
		ResultSchema:                  resultSchema,
		DelegationAllowance:           args.GrantedAllowance(),
		WorkingDir:                    s.currentEnv().WorkingDirectory(),
		Isolation:                     isolationName,
		Name:                          args.Name,
		Sandbox:                       sandboxSnapshot,
		Config:                        childConfig,
		SharedTaskStoreOwnerSessionID: sharedTaskStoreOwnerSessionID,
		ParentWatchGranted:            args.WatchParent,
		Provenance:                    s.activeCausalProvenance(),
		Resumable:                     true,
	}
	var roleTasks []task.TaskTemplate
	if selection.agent != nil {
		roleTasks = selection.agent.Tasks
	}
	descriptor.TaskTemplates = task.ExpandParentTasks(roleTasks, args.TaskList)
	if callID, ok := ctx.Value(ctxToolCallID).(string); ok {
		descriptor.OriginToolCallID = callID
	}
	if itemID, ok := ctx.Value(ctxToolItemID).(string); ok {
		descriptor.OriginItemID = itemID
	}
	var project identifier.Project
	if isolationName == "worktree" {
		local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
		if !ok {
			return delegatestore.Descriptor{}, identifier.Project{}, errors.New(`delegate isolation:"worktree" requires a local execution environment`)
		}
		// A dead session anchor cannot cut an honest lane: createDelegateWorktree
		// -> worktreeCreateCore re-resolves the project AND the base SHA from the
		// active root, so refuse here with the named recovery rather than leak the
		// resolve-project lstat (issue #4671).
		if err := s.worktreeAnchorGone(); err != nil {
			return delegatestore.Descriptor{}, identifier.Project{}, fmt.Errorf("delegate isolation: %w", err)
		}
		resolvedProject, err := worktree.ResolveProject(local, local.WorkingDirectory())
		if err != nil {
			return delegatestore.Descriptor{}, identifier.Project{}, fmt.Errorf("delegate isolation: resolve project: %w", err)
		}
		// Assign the outer `project`, which describe() returns; `:=` here
		// would shadow it and return the zero Project.
		project = resolvedProject
		root, err := s.worktreeRecordsRootForProject(s.currentStateDir(), project)
		if err != nil {
			return delegatestore.Descriptor{}, identifier.Project{}, err
		}
		dir, err := worktree.CreationDir(root, project, s.cfg.WorktreeDir)
		if err != nil {
			return delegatestore.Descriptor{}, identifier.Project{}, fmt.Errorf("delegate isolation: %w", err)
		}
		descriptor.WorkingDir = dir
		// Only a worktree lane has a branch to name; everywhere else the name
		// stays the display label the descriptor already carries.
		descriptor.WorktreeBranch = args.Name
	}
	return descriptor, project, nil
}

func delegateRole(selection subagentModelSelection, childCanDelegate bool, s *Session) (string, string) {
	if selection.agent != nil && strings.TrimSpace(selection.agent.SystemPrompt) != "" {
		return selection.agent.Name, selection.agent.SystemPrompt
	}
	if selection.agent == nil && childCanDelegate {
		return "subagent", defaultDelegatingSubagentInstructions
	}
	if subagentAgent, ok := s.plugins.agents["subagent"]; ok {
		return "subagent", subagentAgent.SystemPrompt
	}
	return "subagent", defaultSubagentInstructions
}

func (runtime delegateRuntime) prepareIsolation(ctx context.Context, reservation *delegateStartReservation, project identifier.Project, requestedSandbox *sandbox.SandboxPolicy) (delegateIsolation, error) {
	s := runtime.owner
	isolation := delegateIsolation{worktreeProject: project}
	workingDir := reservation.worktreePath
	var (
		laneAdmission envWorkID
		laneFenced    bool
	)
	// The lane's admission is named for the create until an undo actually
	// starts: a create still in flight must not read as a rollback in a fence
	// warning (worktreeCreate renames its own for the same reason). It renames
	// itself to the lane BEING UNDONE, which is the created path, not the
	// reserved one the admission was opened under — the mismatch arm below is
	// the case where those differ, and it is the created lane the rollback
	// removes.
	rollback := func() {
		if laneFenced {
			s.relabelEnvWork(laneAdmission, "delegate lane rollback for "+isolation.worktreePath)
		}
		isolation.cleanup(s, reservation.delegateID)
	}
	if workingDir != "" {
		// Cutting the lane forks git on the PARENT's environment, whose process
		// table a close reaps, and so does the rollback every failure below owes
		// it. Neither is a manage_worktree operation, so the dispatch's close
		// fence never sees them; admit them here as ONE span, for the reason
		// worktreeCreate's create/rollback admission is one span — an admission
		// asked for where the rollback starts would be refused by the very close
		// that made the rollback necessary, and an unfenced rollback races the
		// environment cleanup it exists to keep residue out of.
		//
		// A refused admission refuses the spawn, which is the dispatch's answer
		// for the dispatch's reason: no lane has been cut yet, and cutting one
		// against an environment being reaped and stores being closed leaves
		// exactly the locked worktree, branch and sidecar this admission is here
		// to prevent.
		laneAdmission, laneFenced = s.beginEnvWork("create delegate lane " + workingDir)
		if !laneFenced {
			return isolation, fmt.Errorf(`delegate isolation:"worktree": %w`, errWorktreeOpWhileClosing)
		}
		defer s.endEnvWork(laneAdmission)
		// createDelegateWorktree owns the empty-means-id default and returns
		// the branch it actually cut, so the isolation record never resolves
		// the rule itself.
		path, laneBranch, _, _, createdProject, err := s.createDelegateWorktree(ctx, reservation.delegateID, reservation.descriptor.WorktreeBranch)
		if err != nil {
			return isolation, err
		}
		isolation.laneBranch = laneBranch
		isolation.worktreePath = path
		isolation.worktreeProject = createdProject
		if filepath.Clean(path) != filepath.Clean(workingDir) {
			rollback()
			return delegateIsolation{}, fmt.Errorf("delegate isolation path %q does not match reserved path %q", path, workingDir)
		}
	}
	env, ownsFresh, err := s.prepareSubagentEnvironmentFor(workingDir, requestedSandbox, reservation.descriptor.ChildSessionID, "")
	if err != nil {
		rollback()
		return delegateIsolation{}, err
	}
	isolation.env = env
	isolation.ownsFreshEnv = ownsFresh
	return isolation, nil
}

// cleanup runs every rollback the isolation step owes: prepareIsolation's own
// rollback, and the four arms reached after it returns (CommitStart's
// failure, failCommittedStart's arms, and failAdoptedStart). Every one of
// those callers runs inside the lane admission delegateRuntime.create holds
// across the whole spawn, so this takes none of its own.
//
// The rename lives here because every post-prepareIsolation arm funnels
// through this method, and the retain arms that roll nothing back never
// reach it, so the admission reads "rollback" only when one is actually
// running.
func (isolation delegateIsolation) cleanup(s *Session, delegateID string) {
	if isolation.laneFenced && isolation.worktreePath != "" {
		s.relabelEnvWork(isolation.laneAdmission, "delegate lane rollback for "+isolation.worktreePath)
	}
	if isolation.ownsFreshEnv {
		// prepareSubagentRunFromSelection leaves a PREPARED environment alone (it
		// belongs to this isolation step), so this is the only rollback for the
		// scratch the construction's git snapshot minted on an unsandboxed lane,
		// as well as for a sandboxed lane's owned one.
		endEnvironmentScratch(isolation.env)
	}
	if isolation.worktreePath != "" {
		s.rollbackFreshDelegateWorktree(delegateID, isolation.laneBranch, isolation.worktreePath, isolation.worktreeProject)
	}
}

func (runtime delegateRuntime) construct(_ context.Context, args delegateArgs, selection subagentModelSelection, started delegateStartCommit, isolation delegateIsolation) (*preparedSubagentRun, error) {
	s := runtime.owner
	ctx := started.ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if started.descriptor.OriginToolCallID != "" {
		ctx = context.WithValue(ctx, ctxToolCallID, started.descriptor.OriginToolCallID)
	}
	if started.descriptor.OriginItemID != "" {
		ctx = context.WithValue(ctx, ctxToolItemID, started.descriptor.OriginItemID)
	}
	ctx = context.WithValue(ctx, ctxParentDelegateID, started.lease.delegateID)
	ctx = context.WithValue(ctx, ctxDelegationAllowance, started.descriptor.DelegationAllowance)
	ctx = context.WithValue(ctx, delegateChildSessionIDContextKey{}, started.descriptor.ChildSessionID)
	ctx = context.WithValue(ctx, delegatePreparedEnvironmentContextKey{}, delegatePreparedEnvironment{
		env:       isolation.env,
		ownsFresh: isolation.ownsFreshEnv,
	})
	if requested := started.descriptor.Sandbox; requested != nil {
		ctx = context.WithValue(ctx, ctxDelegateSandboxPolicy, delegatebox.PolicyFromSnapshot(requested))
	}
	if started.descriptor.Isolation != "" {
		ctx = context.WithValue(ctx, ctxIsolation, started.descriptor.Isolation)
	}
	if started.descriptor.ParentWatchGranted {
		ctx = context.WithValue(ctx, ctxWatchParent, true)
	}
	var forkSnap delegateForkSnapshot
	if args.ForkContext {
		var err error
		forkSnap, err = s.snapshotDelegateContextWithWorkspace()
		if err != nil {
			return nil, err
		}
	}
	prepared, err := s.prepareDelegateRun(ctx, started.descriptor, started.descriptor.ParentWatchGranted, selection, forkSnap.entries)
	if err != nil {
		return nil, err
	}
	if err := started.ctx.Err(); err != nil {
		prepared.disposeUnadopted()
		return nil, err
	}
	if prepared.sub.id != started.descriptor.ChildSessionID {
		prepared.disposeUnadopted()
		return nil, fmt.Errorf("constructed child session %q does not match durable descriptor %q", prepared.sub.id, started.descriptor.ChildSessionID)
	}
	if forkSnap.activeWorkspaceGen != "" {
		if err := s.applyForkedDelegateWorkspace(prepared.sub.sess, forkSnap.activeWorkspaceGen); err != nil {
			prepared.disposeUnadopted()
			return nil, err
		}
	}
	prepared.runCancel()
	runContext, runCancel := context.WithCancel(started.ctx)
	runContext = context.WithValue(runContext, delegateRunLeaseContextKey{}, started.lease)
	runContext = context.WithValue(runContext, delegatePreseededInputContextKey{}, delegatePreseededInput{sessionID: prepared.sub.id, input: prepared.input})
	prepared.runCtx = runContext
	prepared.runCancel = runCancel
	prepared.sub.mu.Lock()
	prepared.sub.cancel = runCancel
	prepared.sub.startedAt = started.startedAt
	prepared.sub.mu.Unlock()
	return prepared, nil
}

func (runtime delegateRuntime) adopt(prepared *preparedSubagentRun) error {
	s := runtime.owner
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return errors.New("session is closed")
	}
	s.subagents.track(prepared.sub)
	s.sendersWG.Add(1)
	s.mu.Unlock()
	return nil
}

func (runtime delegateRuntime) preseedInput(child *Session, input, transcriptPath string, author schema.TranscriptAuthor) error {
	// The child's first input arrives before any tool round exists, so the
	// per-round disclosure triggers have nothing to fire on: preload the
	// schemas the input names plus the delegate starter kit before the first
	// drive. The disclosure precedes the input turn, keeping the assignment
	// the newest user message.
	child.appendDelegateStarterKitDisclosure(input)
	if err := child.maybeAppendEnvironmentContext(); err != nil {
		return fmt.Errorf("append environment context: %w", err)
	}
	message := admission.BuildUserInputMessage(input, nil, nil)
	if observer := child.cfg.testOnly.delegateInitialInputAppend; observer != nil {
		observer(child)
	}
	turn := schema.NewTurn(schema.TurnUserInput, message)
	turn.Authorship = &schema.TranscriptAuthorship{Author: author}
	if err := child.appendTurnAfterTranscriptWrite(turn,
		func() error { return child.writeTranscriptSyncedLocked(turn) },
		func() { child.history = append(child.history, turn) },
	); err != nil {
		return err
	}
	data, err := transcriptview.ReadStrictChildTranscript(transcriptPath, child.stateDir, child.ID(), child.strictTranscriptMaxLineBytes)
	if err != nil {
		return fmt.Errorf("read back child input transcript: %w", err)
	}
	for _, entry := range slices.Backward(data.Entries) {
		turn := entry.Turn
		if turn.Kind == schema.TurnUserInput {
			if turn.Message.Text() != input {
				return errors.New("read back child input transcript: latest user input differs")
			}
			return nil
		}
	}
	return errors.New("read back child input transcript: user input is absent")
}

func (runtime delegateRuntime) failCommittedStart(started delegateStartCommit, isolation delegateIsolation, prepared *preparedSubagentRun, controllerAttached bool, constructionErr error, reason string) delegateResult {
	finish := delegatePermanentStartFailure(constructionErr, reason)
	var runtimeForClose *Session
	if controllerAttached && prepared != nil {
		runtimeForClose = prepared.sub.sess
	}
	plans, claimedForClose, finishErr := runtime.owner.delegateController.FailCommittedStart(started.lease, finish, reason, runtimeForClose)
	runtime.owner.announceSettledGeneration(plans)
	if committedStartFailureDisposition(finishErr) == delegateCommittedStartFailureStopWon {
		// The stop settled the generation, so this exit owns the rollback of
		// whatever nobody else holds: the unadopted child, unless the controller
		// kept its runtime for its own close, and with it the isolation the
		// construction was building on. The lane and its clone's scratch have no
		// other owner once the start is dead, whether or not a child was built.
		if prepared == nil || !controllerAttached || claimedForClose {
			if prepared != nil {
				prepared.runCancel()
				prepared.disposeUnadopted()
			}
			isolation.cleanup(runtime.owner, started.lease.delegateID)
		}
		return startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, constructionErr)
	}
	if finishErr != nil {
		retainErr := runtime.retainFailedStartCandidate(prepared)
		retained := prepared
		if retainErr != nil {
			retained = nil
		}
		runtime.owner.delegateController.discardStartOnceSettled(started.lease, func() {
			runtime.discardRetainedStart(started, isolation, retained)
		})
		runtime.owner.scheduleFailedStartRetry(started.lease, backoff.InitialDelay)
		return startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, errors.Join(constructionErr, finishErr, retainErr))
	}
	if prepared != nil {
		prepared.runCancel()
		prepared.disposeUnadopted()
	}
	isolation.cleanup(runtime.owner, started.lease.delegateID)
	return startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, constructionErr)
}

func (runtime delegateRuntime) retainFailedStartCandidate(prepared *preparedSubagentRun) error {
	if prepared == nil {
		return nil
	}
	prepared.runCancel()
	existing, retained, err := runtime.owner.subagents.trackIfAbsent(prepared.sub)
	if err != nil {
		prepared.disposeUnadopted()
		return err
	}
	if retained || existing == prepared.sub {
		return nil
	}
	prepared.disposeUnadopted()
	return errDelegateTargetBusy
}

// announceSettledGeneration publishes a generation's settlement and delivers its
// report to the delegate's owner. A delivery that cannot land yet stays queued.
func (s *Session) announceSettledGeneration(plans delegateMutationPlans) {
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		s.emit(delivery.WarningDataFromError("delegate result delivery incomplete", err))
	}
}

// scheduleFailedStartRetry settles a committed start whose failure the journal
// refused, once the journal takes it. A stop or a close that comes first owns
// the generation and ends the retries. It does nothing when the start owes no
// failure.
func (s *Session) scheduleFailedStartRetry(lease delegateLease, delay time.Duration) {
	if !s.delegateController.failedStartOwed(lease) {
		return
	}
	s.sclock().AfterFunc(delay, func() {
		plans, settled := s.delegateController.retryFailedStart(lease)
		if !settled {
			s.scheduleFailedStartRetry(lease, min(delay*2, backoff.MaxDelay))
			return
		}
		s.announceSettledGeneration(plans)
	})
}

// discardRetainedStart takes back what a failed start kept until the journal
// held its end: its child, when it has one, and its isolation. A session
// that is closing refuses the lane rollback and leaves the lane to the sweep.
func (runtime delegateRuntime) discardRetainedStart(started delegateStartCommit, isolation delegateIsolation, prepared *preparedSubagentRun) {
	if prepared != nil {
		runtime.owner.delegateController.discardStartRuntime(started.lease.delegateID, prepared.sub.sess)
		runtime.owner.subagents.removeSession(prepared.sub.id, prepared.sub.sess)
		prepared.disposeUnadopted()
	}
	if isolation.worktreePath != "" {
		admission, fenced := runtime.owner.beginEnvWork("delegate lane rollback for " + isolation.worktreePath)
		if !fenced {
			return
		}
		defer runtime.owner.endEnvWork(admission)
		isolation.laneAdmission, isolation.laneFenced = admission, true
	}
	isolation.cleanup(runtime.owner, started.lease.delegateID)
}

func (runtime delegateRuntime) failAdoptedStart(started delegateStartCommit, isolation delegateIsolation, prepared *preparedSubagentRun, startErr error, reason string) delegateResult {
	finish := delegatePermanentStartFailure(startErr, reason)
	plans, _, finishErr := runtime.owner.delegateController.FailCommittedStart(started.lease, finish, reason, nil)
	runtime.owner.announceSettledGeneration(plans)
	if finishErr != nil {
		runtime.retainAdoptedWithoutLaunch(prepared)
		runtime.owner.delegateController.discardStartOnceSettled(started.lease, func() {
			runtime.discardRetainedStart(started, isolation, prepared)
		})
		runtime.owner.scheduleFailedStartRetry(started.lease, backoff.InitialDelay)
		return startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, errors.Join(startErr, finishErr))
	}
	runtime.discardAdopted(prepared)
	isolation.cleanup(runtime.owner, started.lease.delegateID)
	return startedDelegateResult(started.descriptor, started.lease.delegateID, started.plan, plans, startErr)
}

func (runtime delegateRuntime) retainAdoptedWithoutLaunch(prepared *preparedSubagentRun) {
	prepared.runCancel()
	runtime.owner.sendersWG.Done()
}

func (runtime delegateRuntime) discardAdopted(prepared *preparedSubagentRun) {
	runtime.owner.subagents.remove(prepared.sub.id)
	prepared.runCancel()
	prepared.disposeUnadopted()
	runtime.owner.sendersWG.Done()
}

func delegatePermanentStartFailure(err error, reason string) delegateFinish {
	message := "delegate start failed"
	if err != nil {
		message = err.Error()
	}
	message = cutFinishText(message)
	raw, _ := json.Marshal(message)
	packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: raw}
	return delegateFinish{
		outcome:     delegatestore.OutcomeFailed,
		disposition: delegatestore.DispositionTerminalError,
		reason:      reason,
		packet:      packet,
	}
}

func startedDelegateResult(descriptor delegatestore.Descriptor, delegateID string, committed delegateUpdatePlan, plans delegateMutationPlans, err error) delegateResult {
	snapshot := latestDelegateMutationSnapshot(delegateID, committed, plans)
	resumable := snapshot.resumable
	status := jobstore.Status(snapshot.lifecycle)
	if status == "" {
		status = jobstore.StatusRunning
	}
	result := delegateResult{
		DelegateID:          delegateID,
		ChildSessionID:      descriptor.ChildSessionID,
		Type:                jobstore.DelegateResourceType,
		Status:              status,
		Name:                descriptor.Name,
		AgentType:           descriptor.AgentType,
		Tools:               append([]string(nil), descriptor.ToolNameCeiling...),
		Resumable:           &resumable,
		RunningInBackground: true,
		TranscriptRef:       descriptor.TranscriptRef,
		Model:               descriptor.ResolvedProfileID + "/" + descriptor.ResolvedModel,
		Err:                 err,
	}
	if snapshot.lastOutcome != nil {
		result.Reason = snapshot.lastOutcome.Reason
	}
	if descriptor.Sandbox != nil {
		network := true
		if descriptor.Sandbox.Network != nil {
			network = *descriptor.Sandbox.Network
		}
		result.Sandbox = &delegateSandboxReport{Mode: descriptor.Sandbox.Mode, Network: network}
	}
	return result
}

func latestDelegateMutationSnapshot(delegateID string, committed delegateUpdatePlan, plans delegateMutationPlans) delegateSnapshot {
	var latest delegateSnapshot
	for _, row := range committed.rows {
		if row.id == delegateID {
			latest = row
		}
	}
	if latest.id == "" && len(committed.rows) > 0 {
		latest = committed.rows[len(committed.rows)-1]
	}
	for _, update := range plans.updates {
		for _, row := range update.rows {
			if row.id == delegateID {
				latest = row
			}
		}
	}
	return latest
}

// applyChildCodeToolMode resolves a child delegate's effective CodeMode and
// ToolMode after its final tool ceiling/policy is known.
func applyChildCodeToolMode(codeMode *bool, toolMode *string, childDropsRunCode bool, roleName string) {
	if codeMode == nil || toolMode == nil {
		return
	}
	if childDropsRunCode {
		if *codeMode || strings.TrimSpace(*toolMode) != "" {
			*toolMode = ToolModeDirect
		}
		*codeMode = false
		return
	}
	// Explorer keeps direct read/search/shell tools upfront alongside run_code
	// in Hybrid mode even under a code_mode_only parent.
	if roleName == "explorer" && *codeMode && strings.EqualFold(strings.TrimSpace(*toolMode), ToolModeCodeModeOnly) {
		*toolMode = ToolModeHybrid
	}
}

type delegateForkSnapshot struct {
	entries            []transcript.Entry
	activeWorkspaceGen string
}

// snapshotDelegateContextWithWorkspace takes an independent, durable
// conversation snapshot of the parent's completed rounds and captures the
// latest completed-round code_workspace generation ID from that exact slice.
// attentionMu excludes both appends and compaction publication while we read;
// decoding the transcript gives the child its own message and content objects.
func (s *Session) snapshotDelegateContextWithWorkspace() (delegateForkSnapshot, error) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	data, err := transcriptview.ReadStrictChildTranscript(transcriptPath(s.stateDir, s.id), s.stateDir, s.id, s.strictTranscriptMaxLineBytes)
	if err != nil {
		return delegateForkSnapshot{}, fmt.Errorf("fork delegate context: %w", err)
	}
	completed := branch.CompletedDelegateContext(data.Entries)
	activeGen, _ := conversation.LatestCommittedWorkspace(slices.All(completed))
	return delegateForkSnapshot{
		entries:            branch.DelegateConversationEntries(completed),
		activeWorkspaceGen: activeGen,
	}, nil
}

// applyForkedDelegateWorkspace gives a forked delegate child its own copy of the
// parent's active code_workspace generation. A child without code workspace
// access (or whose completed generation was already pruned) gets a steering
// boundary notice instead, so its inherited context cannot silently claim
// variables it cannot resolve. Any error cleans up the destination workspace.
func (s *Session) applyForkedDelegateWorkspace(child *Session, activeGenID string) error {
	if child == nil || activeGenID == "" {
		return nil
	}
	if child.codeMode.CanRunCode() && child.reg != nil && child.reg.Get("run_code") != nil {
		srcSessionDir := schema.SessionWorkDir(s.stateDir, s.id)
		dstSessionDir := schema.SessionWorkDir(child.stateDir, child.id)
		dstWorkspaceDir := filepath.Join(dstSessionDir, codemode.WorkspaceDirName)
		err := codemode.CopyGeneration(srcSessionDir, dstSessionDir, activeGenID)
		if err == nil {
			if err := child.codeMode.WorkspaceStore().PromoteHead(activeGenID); err != nil {
				_ = os.RemoveAll(dstWorkspaceDir)
				return fmt.Errorf("promote forked delegate code workspace head: %w", err)
			}
			return nil
		}
		_ = os.RemoveAll(dstWorkspaceDir)
		if !errors.Is(err, codemode.ErrPrunedGeneration) {
			return fmt.Errorf("copy parent code workspace for forked delegate: %w", err)
		}
	}
	notice := schema.NewTurn(schema.TurnSteering, llm.User("Parent code_workspace state was not copied to this delegate, so any workspace variables referenced in its inherited context are unavailable in this session."))
	if err := child.appendTurnAfterTranscriptWrite(
		notice,
		func() error { return child.writeTranscriptSyncedLocked(notice) },
		func() { child.history = append(child.history, notice) },
	); err != nil {
		return fmt.Errorf("record workspace-empty boundary notice: %w", err)
	}
	return nil
}

func (runtime delegateRuntime) restoreIdle(started delegateStartCommit) (*subagent, bool, error) {
	s := runtime.owner
	if s == nil || started.lease.delegateID == "" {
		return nil, false, errors.New("delegate restore reservation is unavailable")
	}
	release, err := s.beginRetirementMutation("delegate_restore")
	if err != nil {
		return nil, false, err
	}
	defer release()
	descriptor := cloneDelegateStartDescriptor(started.descriptor)
	if err := s.reviveValidateIsolationLane(started); err != nil {
		return nil, false, err
	}
	if retained := s.subagents.get(descriptor.ChildSessionID); retained != nil && retained.sess != nil {
		return retained, false, nil
	}
	policy, err := delegatebox.Restore(&descriptor, s.currentEnv, s.delegateSandboxHost, s.delegateFileToolEnforceable)
	if err != nil {
		return nil, false, err
	}
	if err := s.reclaimDelegateRuntimeCapacity(1); err != nil {
		return nil, false, err
	}
	meta, err := schema.LoadSessionMeta(s.stateDir, descriptor.ChildSessionID)
	if err != nil {
		return nil, false, fmt.Errorf("load committed delegate session metadata: %w", err)
	}
	if meta.ID != descriptor.ChildSessionID {
		return nil, false, errors.New("committed delegate session metadata has the wrong identity")
	}
	meta.Config = descriptor.Config.Clone()
	profile, err := s.resolveDelegateRestoreProfileRef(s.currentProfile(), descriptor.ResolvedProfileID, descriptor.ResolvedModel)
	if err != nil {
		return nil, false, fmt.Errorf("resolve committed delegate profile: %w", err)
	}
	resultSchema, err := descriptor.RestoreResultSchema()
	if err != nil {
		return nil, false, err
	}
	if len(resultSchema) != 0 {
		bound, err := provider.WithCommunicateOutputSchema(profile, resultSchema)
		if err != nil {
			return nil, false, fmt.Errorf("bind committed delegate result schema: %w", err)
		}
		profile = bound
	}
	childEnv, wantDir, ownsFresh, err := s.restoreDelegateEnvironmentFor(descriptor, meta, policy)
	if err != nil {
		return nil, false, err
	}
	discardEnv := true
	defer func() {
		// The construction below runs the child's git snapshot, which is what
		// mints an unsandboxed environment's scratch, so a failure after that
		// point has one to drop as surely as a sandboxed restore has its owned one.
		// A shared environment belongs to the live parent, which keeps its scratch.
		if discardEnv && ownsFresh {
			endEnvironmentScratch(childEnv)
		}
	}()
	if childEnv == nil || localEnvPolicyName(childEnv) != descriptor.LocalEnvPolicy || !frozenDelegateSandboxMatches(childEnv, descriptor.Sandbox) {
		return nil, false, errors.New("committed delegate environment is unavailable")
	}
	if wantDir != "" && filepath.Clean(childEnv.WorkingDirectory()) != filepath.Clean(wantDir) {
		return nil, false, fmt.Errorf("committed delegate environment is rooted at %s, want %s", childEnv.WorkingDirectory(), wantDir)
	}
	activatedSkillBodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		return nil, false, err
	}
	var sharedStore *task.TaskStore
	if descriptor.Config.ShareTasksWithChildren {
		sharedStore, err = s.resolveStableSharedTaskStore(descriptor.SharedTaskStoreOwnerSessionID)
		if err != nil {
			return nil, false, err
		}
	}
	inherited := s.configSnapshot().spawn
	restoreCfg := RestoreSessionConfig{
		MemoryStateRoot:         s.cfg.MemoryStateRoot,
		DisableMemory:           s.cfg.DisableMemory || descriptor.Config.DisableMemory,
		parentMemoryProjectID:   s.cfg.MemoryProjectID,
		LifetimeContext:         s.cfg.LifetimeContext,
		StateDir:                s.stateDir,
		MCPOAuthStoreRoot:       s.cfg.MCPOAuthStoreRoot,
		RendezvousDir:           s.cfg.RendezvousDir,
		Project:                 s.cfg.Project,
		ResolveProfile:          s.resolveProfile,
		AcquireSessionOwnership: s.cfg.AcquireSessionOwnership,
		LLMRetryPolicy:          s.cfg.LLMRetryPolicy,
		LLMSleep:                s.cfg.LLMSleep,
		clock:                   s.clock,
		testOnly:                s.cfg.testOnly,
		// The personal doc belongs to whoever runs the tree now, not to the run that froze this delegate.
		AgentsDocPath: s.cfg.AgentsDocPath,
		// Likewise the project MCP layer this process read at startup: a restored
		// sandboxed delegate may expand that layer through the process environment
		// only if the layer still says what this process saw.
		StartupMCPProjectEvidence: s.startupMCPProjectLayer(),
		ApproveProjectMCP:         s.cfg.ApproveProjectMCP,
		TurnEndsProcess:           s.cfg.TurnEndsProcess,
		ForceRealIO:               s.cfg.ForceRealIO,
		artifactStore:             s.artifactStore,
		artifactStoreInherited:    true,
		codeWorkerPool:            s.codeMode.Pool(),
		codeWorkerPoolInherited:   true,
		deferRestoreSideEffects:   true,
		sandboxProvisioned:        true,
		spawn: spawnConfig{
			delegateController:            s.delegateController,
			lockTracer:                    s.lockTracer,
			retirementController:          s.retirementController.Load(),
			delegateRootSessionID:         s.delegateRootSessionID,
			owningDelegateID:              started.lease.delegateID,
			subscriberCount:               s.subscriberCountFn,
			parentSessionID:               s.id,
			agentType:                     subagentHookAgentType(descriptor.AgentType, descriptor.Config.AgentName),
			parentToolCallID:              descriptor.OriginToolCallID,
			parentItemID:                  descriptor.OriginItemID,
			parentDelegateID:              started.lease.delegateID,
			forwardJobEvent:               s.jobManager.forwardEvent,
			descendantEvent:               inherited.descendantEvent,
			descendantRecorded:            inherited.descendantRecorded,
			descendantPublication:         inherited.descendantPublication,
			driveCounter:                  s.cfg.spawn.driveCounter,
			parentSteer:                   s.steerWithProvenance,
			parentSystemNotification:      s.routeSystemNotification,
			subagentTask:                  descriptor.Task,
			depth:                         s.depth + 1,
			delegationAllowance:           descriptor.DelegationAllowance,
			sharedTaskStore:               sharedStore,
			sharedTaskStoreOwnerSessionID: descriptor.SharedTaskStoreOwnerSessionID,
			rolePromptOverride:            descriptor.FrozenRolePrompt,
			activatedSkillNames:           append([]string(nil), descriptor.FrozenSkillNames...),
			activatedSkillBodies:          activatedSkillBodies,
			frozenSkillMetadata:           append([]schema.FrozenSkillPreload(nil), descriptor.FrozenSkillMetadata...),
			toolNameCeiling:               append([]string(nil), descriptor.ToolNameCeiling...),
			ceilingReachabilityExcluded:   append([]string(nil), descriptor.CeilingReachabilityExcluded...),
			deniedToolNames:               s.unavailableMemoryToolNames(),
			isolation:                     descriptor.Isolation,
			ownWorktree:                   descriptor.Isolation == "worktree",
			communicateOutputSchema:       cloneMap(resultSchema),
			parentWatchGranted:            descriptor.ParentWatchGranted,
			jobActivityClock:              s.jobActivityClock,
		},
	}
	child, err := RestoreSessionFromMetaWithConfig(s.client, profile, childEnv, meta, restoreCfg)
	if err != nil {
		return nil, false, err
	}
	child.recordEnvironmentOwnership(childEnv, ownsFresh)
	discardEnv = false
	if err := child.mintBootGeneration(); err != nil {
		child.discardRestoredCandidate()
		return nil, false, fmt.Errorf("child boot generation: %w", err)
	}
	if child.delegateController != s.delegateController || child.owningDelegateID != started.lease.delegateID {
		child.discardRestoredCandidate()
		return nil, false, errors.New("restored delegate did not inherit the exact controller binding")
	}
	// Judge the child against the ceiling it was actually constructed with, not
	// the bare frozen list: NewSession re-admits a registered name the frozen
	// ceiling had excluded only for reachability, so checking against the frozen
	// list here would reject exactly the names that re-admission restored.
	effective := effectiveChildToolCeiling(descriptor.ToolNameCeiling, descriptor.CeilingReachabilityExcluded, child.reg)
	for name := range child.reg.RegisteredNames() {
		if name == "tool_search" && child.hasDeferredToolsLocked() {
			continue
		}
		if !hasString(effective, name) {
			child.discardRestoredCandidate()
			return nil, false, fmt.Errorf("restored delegate tool %q exceeds the committed ceiling", name)
		}
	}
	if len(descriptor.TaskTemplates) != 0 {
		childStore := child.getOrCreateTaskStore()
		// seeded records that THIS restore populated the store. A spawned
		// delegate always writes its own task file, so a normal restore finds
		// the tasks already there and the persisted queue redelivers the plan.
		// Only a store that lost its tasks needs the announcement back.
		seeded := false
		if err := childStore.MutateAndPublish(func(epoch, revision uint64) error {
			if len(childStore.View()) != 0 {
				return nil
			}
			if err := childStore.PopulateFromTemplates(descriptor.TaskTemplates, nil); err != nil {
				return err
			}
			seeded = true
			summary := task.Summarize(childStore.View())
			child.emit(tasktool.UpdatedData(summary, child.taskStoreOwnerSessionID(), epoch, revision))
			return nil
		}); err != nil {
			child.discardRestoredCandidate()
			return nil, false, fmt.Errorf("restore committed delegate tasks: %w", err)
		}
		// A shared store is the parent's list, not this child's plan, so it is
		// never announced. Keep the single current-task reminder for it.
		if descriptor.SharedTaskStoreOwnerSessionID != "" {
			if current, ok := childStore.CurrentInProgress(); ok {
				if err := child.steerKind(sysmsg.FormatCurrentTaskSteering(current, child.canInstructTool("task_list")), events.SteeringKindCurrentTask); err != nil {
					child.discardRestoredCandidate()
					return nil, false, err
				}
			}
		} else if seeded || !child.hasTaskListAnnouncement() {
			// Tasks present is not proof the plan was announced: the store is
			// written before the steering, so a crash between them leaves tasks
			// with nothing queued and nothing delivered. The transcript is the
			// durable record of delivery, so announce when it shows no plan.
			if err := steerDelegatePlan(child, childStore); err != nil {
				child.discardRestoredCandidate()
				return nil, false, err
			}
		}
	}
	now := s.sclock().Now()
	stableDescriptor := cloneDelegateStartDescriptor(descriptor)
	sub := &subagent{
		mu:               s.subagents.childLock(),
		id:               descriptor.ChildSessionID,
		sess:             child,
		status:           SubagentCompleted,
		nudgeEnabled:     descriptor.Config.AgentName == "subagent",
		agentType:        descriptor.AgentType,
		createdAt:        now,
		startedAt:        now,
		endedAt:          &now,
		stableDescriptor: &stableDescriptor,
	}
	// The parent-drive notify edge installed here fires from inside the
	// restore, so a test-side disarm cannot fence it in the window before the
	// test takes control; fixtures that script the restored delegate's
	// presentation drives themselves suppress the edge through the owner's
	// test config (the read shares the setter's session mutex).
	s.mu.Lock()
	notifyDriveSuppressed := s.cfg.testOnly.disableRestoredDelegateNotifyDrive
	s.mu.Unlock()
	if notifyDriveSuppressed {
		child.SetNotifyFunc(nil)
	} else {
		child.SetNotifyFunc(func() { s.driveChildIfNotStopGated(sub) })
	}
	return sub, true, nil
}

// restoreDelegateEnvironmentFor chooses the environment a cold delegate restore
// starts on. A shared child with no persisted worktree reuses the parent's
// environment object (plan 654). A child with a persisted worktree lane gets a
// fresh owned clone rooted at its recorded restore root: re-entry will adopt
// that clone's scratch, so the parent's scratch is never moved out from under
// it. The returned directory is the root the environment must carry; an empty
// value means the shared child had no committed working directory to check.
func (s *Session) restoreDelegateEnvironmentFor(descriptor delegatestore.Descriptor, meta schema.SessionMeta, policy *sandbox.SandboxPolicy) (execenv.ExecutionEnvironment, string, bool, error) {
	if worktreePath := strings.TrimSpace(meta.WorktreePath); worktreePath != "" {
		envDir := strings.TrimSpace(meta.WorktreeRestoreRoot)
		if envDir == "" {
			envDir = strings.TrimSpace(descriptor.WorkingDir)
		}
		if envDir == "" {
			return nil, "", false, errors.New("delegate has a persisted worktree but no restore root or working directory")
		}
		env, ownsFresh, err := s.prepareSubagentEnvironmentFor(envDir, policy, descriptor.ChildSessionID, meta.ScratchTempDir)
		return env, envDir, ownsFresh, err
	}
	// A shared child (no worktree isolation, no per-delegate sandbox) ran on its
	// parent's own environment object; reconstruct it on that SAME parent object
	// rather than a fresh clone.
	if shared := s.sharedRestoreEnvironment(descriptor); shared != nil {
		return shared, strings.TrimSpace(descriptor.WorkingDir), false, nil
	}
	env, ownsFresh, err := s.prepareSubagentEnvironmentFor(descriptor.WorkingDir, policy, descriptor.ChildSessionID, meta.ScratchTempDir)
	return env, strings.TrimSpace(descriptor.WorkingDir), ownsFresh, err
}

// sharedRestoreEnvironment resolves the parent environment a shared child
// occupied before a restart. A delegate created without worktree isolation and
// without a per-delegate sandbox runs on its parent's own environment object
// (prepareSubagentEnvironment returns s.currentEnv() for an empty working-dir
// override), so its cold restore must hand it that SAME reconstructed object
// rather than a fresh clone — plan 654's "shared consumers of one binding reuse
// one environment, not fresh scratch", and the reason a parked root's restored
// worktreeRestoreEnv can be the child's environment. A clone would be a second
// owned environment carrying the parent's binding identity and would fail the
// plan's "same reconstructed E0 object" checkpoint. It returns nil for a
// non-shared child, or when no held environment matches the committed working
// directory (the caller then constructs one).
func (s *Session) sharedRestoreEnvironment(descriptor delegatestore.Descriptor) *execenv.LocalExecutionEnvironment {
	if descriptor.Isolation != "" || descriptor.Sandbox != nil {
		return nil
	}
	want := filepath.Clean(descriptor.WorkingDir)
	if want == "" || want == "." {
		return nil
	}
	s.mu.Lock()
	candidates := make([]*execenv.LocalExecutionEnvironment, 0, 3+len(s.abandonedEnvs))
	if local, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
		candidates = append(candidates, local)
	}
	candidates = append(candidates, s.worktree.RestoreEnv())
	if local, ok := s.parentSharedEnv.(*execenv.LocalExecutionEnvironment); ok {
		candidates = append(candidates, local)
	}
	candidates = append(candidates, s.abandonedEnvs...)
	s.mu.Unlock()
	for _, candidate := range candidates {
		if candidate != nil && filepath.Clean(candidate.WorkingDirectory()) == want {
			return candidate
		}
	}
	return nil
}

// reviveValidateIsolationLane re-establishes the tree's claim on the lane a
// delegate's turn runs in before a revive path hands the lane back to a
// child. Every path funnels through it — restoreIdle's retained and
// reconstructed children, and restoreIdleForSend's existing-child return.
// Close-time disposal leaves a kept changed lane unlocked ("switch-able until
// revived", spec §9 Guards), and sweep's orphan arm (#5471) and the
// documented manual unlock can release a resumable delegate's lane; an
// unlocked lane is re-locked, a lane still carrying this session's marker is
// adopted, a lane held by anyone else is a refusal, and a removed lane fails
// the revival before any environment is built on a checkout that is no longer
// there. A non-isolated delegate that shares an isolated ancestor's checkout
// validates that ancestor's lane; a delegate with no lane of this tree's own
// and a non-local environment are not gated.
func (s *Session) reviveValidateIsolationLane(started delegateStartCommit) error {
	if err := s.revalidateLaneForLaunch(started.lease.delegateID); err != nil {
		return err
	}
	// The lane revalidated — including the ungated shapes, where the delegate
	// now has no lane of its own to fail — so any drain-abandonment stamp a
	// notification-drive refusal left on this delegate is resolved: drives and
	// drains wait on the child again instead of skipping it until the next
	// generation.
	s.clearDrainAbandonedDelegate(started.lease.delegateID)
	return nil
}

func (runtime delegateRuntime) restoreIdleForSend(started delegateStartCommit) (*subagent, bool, func(*subagent, error), error) {
	s := runtime.owner
	finish := func(*subagent, error) {}
	if s == nil {
		return nil, false, finish, errors.New("delegate restore reservation is unavailable")
	}
	release, err := s.beginRetirementMutation("delegate_restore")
	if err != nil {
		return nil, false, finish, err
	}
	// Every caller finishes after installation and deferred effects or rollback.
	finish = func(*subagent, error) { release() }
	childID := strings.TrimSpace(started.descriptor.ChildSessionID)
	if childID == "" {
		return nil, false, finish, errors.New("delegate restore child identity is unavailable")
	}
	existing, pending, leader, err := s.subagents.beginReconstruction(childID)
	if err != nil {
		return nil, false, finish, err
	}
	if !leader {
		if existing != nil {
			if err := s.reviveValidateIsolationLane(started); err != nil {
				return nil, false, finish, err
			}
			return existing, false, finish, nil
		}
		reconstructed, waitErr := pending.Wait()
		return reconstructed, false, finish, waitErr
	}
	finish = func(sub *subagent, restoreErr error) {
		defer release()
		s.subagents.finishReconstruction(childID, pending, sub, restoreErr)
	}
	sub, restored, restoreErr := runtime.restoreIdle(started)
	return sub, restored, finish, restoreErr
}

func (s *Session) resolveStableSharedTaskStore(ownerSessionID string) (*task.TaskStore, error) {
	if s == nil || s.delegateController == nil || strings.TrimSpace(ownerSessionID) == "" {
		return nil, errors.New("committed shared task store owner is unavailable")
	}
	c := s.delegateController
	c.mu.Lock()
	var owner *Session
	if c.rootRuntime != nil && c.rootRuntime.id == ownerSessionID {
		owner = c.rootRuntime
	}
	if owner == nil {
		for _, live := range c.live {
			if live != nil && live.runtime != nil && live.runtime.id == ownerSessionID {
				owner = live.runtime
				break
			}
		}
	}
	c.mu.Unlock()
	if owner == nil {
		return nil, fmt.Errorf("committed shared task store owner %q is not resident", ownerSessionID)
	}
	return owner.getOrCreateTaskStore(), nil
}
