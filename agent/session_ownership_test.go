package agent

import (
	"go/ast"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
)

// TestSessionOwnershipFields verifies that every top-level field of Session has
// one owner from the closed owner set, and that the field table names no stale
// field.
func TestSessionOwnershipFields(t *testing.T) {
	t.Parallel()
	fields := map[string]bool{}
	for field := range reflect.TypeFor[Session]().Fields() {
		fields[field.Name] = true
	}
	var missing []string
	for name := range fields {
		if _, ok := sessionFieldOwners[name]; !ok {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	for _, name := range missing {
		t.Errorf("Session field %q has no owner in sessionFieldOwners", name)
	}
	var stale, unknownOwners []string
	for name, owner := range sessionFieldOwners {
		if !fields[name] {
			stale = append(stale, name)
		}
		if !sessionOwners[owner] {
			unknownOwners = append(unknownOwners, owner)
		}
	}
	slices.Sort(stale)
	for _, name := range stale {
		t.Errorf("sessionFieldOwners names Session field %q, which Session does not declare", name)
	}
	slices.Sort(unknownOwners)
	for _, owner := range unknownOwners {
		t.Errorf("sessionFieldOwners uses owner %q, which is not in the closed owner set", owner)
	}
}

// TestSessionOwnershipLockRules verifies that every lock rule names a
// well-formed lock present in Session or an explicitly named nested type, and
// that every test it cites is declared in an agent test file.
func TestSessionOwnershipLockRules(t *testing.T) {
	t.Parallel()
	declared := declaredTestFuncs(t)
	seen := map[string]bool{}
	for _, rule := range sessionLockRules {
		if rule.id == "" {
			t.Error("sessionLockRules contains a rule with an empty id")
			continue
		}
		if seen[rule.id] {
			t.Errorf("sessionLockRules contains duplicate rule id %q", rule.id)
		}
		seen[rule.id] = true
		switch rule.kind {
		case sessionRuleOrder, sessionRuleExclusion, sessionRuleMode, sessionRuleInstance:
		default:
			t.Errorf("lock rule %q has unknown kind %q", rule.id, rule.kind)
		}
		switch {
		case strings.TrimSpace(rule.invariant) == "":
			t.Errorf("lock rule %q has no invariant restatement", rule.id)
		case strings.ContainsAny(rule.invariant, "\r\n"):
			t.Errorf("lock rule %q invariant must be one line", rule.id)
		}
		if len(rule.locks) == 0 {
			t.Errorf("lock rule %q names no locks", rule.id)
		}
		for _, lock := range rule.locks {
			owner, field, ok := splitLockRef(lock)
			if !ok {
				t.Errorf("lock rule %q has malformed lock reference %q, want Owner.field", rule.id, lock)
				continue
			}
			typ, ok := sessionLockOwnerTypes[owner]
			if !ok {
				t.Errorf("lock rule %q names lock %q, whose owner type %q is not named in sessionLockOwnerTypes", rule.id, lock, owner)
				continue
			}
			fieldType, ok := structFieldType(typ, field)
			if !ok {
				t.Errorf("lock rule %q names lock %q, which does not exist on %s", rule.id, lock, owner)
				continue
			}
			if !isLockFieldType(fieldType) {
				t.Errorf("lock rule %q names %q, whose type %s is not a mutex or sync.Once", rule.id, lock, fieldType)
			}
		}
		for _, name := range rule.tests {
			if name == "" {
				t.Errorf("lock rule %q lists an empty test name", rule.id)
				continue
			}
			if !declared[name] {
				t.Errorf("lock rule %q lists test %q, which no agent test file declares", rule.id, name)
			}
		}
	}
}

// declaredTestFuncs returns every Test function declared in an agent test file.
func declaredTestFuncs(t *testing.T) map[string]bool {
	t.Helper()
	_, files, err := parseAgentTestFiles(".")
	if err != nil {
		t.Fatalf("parse agent test files: %v", err)
	}
	names := map[string]bool{}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !isTestFuncDecl(fn) {
				continue
			}
			names[fn.Name.Name] = true
		}
	}
	return names
}

func isTestFuncDecl(fn *ast.FuncDecl) bool {
	if fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
		return false
	}
	if fn.Type.Params.NumFields() != 1 || fn.Type.Results.NumFields() != 0 {
		return false
	}
	param := fn.Type.Params.List[0]
	star, ok := param.Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing" && sel.Sel.Name == "T"
}

func splitLockRef(ref string) (owner, field string, ok bool) {
	owner, field, ok = strings.CutLast(ref, ".")
	if !ok || owner == "" || field == "" {
		return "", "", false
	}
	return owner, field, true
}

func structFieldType(typ reflect.Type, name string) (reflect.Type, bool) {
	for field := range typ.Fields() {
		if field.Name == name {
			return field.Type, true
		}
	}
	return nil, false
}

func isLockFieldType(typ reflect.Type) bool {
	return typ == reflect.TypeFor[sync.Mutex]() ||
		typ == reflect.TypeFor[sync.RWMutex]() ||
		typ == reflect.TypeFor[sync.Once]()
}

// sessionOwners is the closed set of owners a Session field can belong to.
var sessionOwners = map[string]bool{
	"identity": true, "metadata": true, "hub": true, "models": true, "environment": true,
	"conversation": true, "context": true, "execution": true, "transcript": true, "events": true,
	"attention": true, "delegation": true, "jobs": true, "lifecycle": true, "worktree": true,
	"memory": true, "notes": true, "goals": true, "tasks": true, "steering": true,
	"clientMutations": true, "ask": true, "hooks": true, "plugins": true, "skills": true,
	"mcp": true, "tools": true, "prompts": true, "codemode": true, "failClosed": true,
}

// sessionFieldOwners maps every top-level field of Session to one owner.
var sessionFieldOwners = map[string]string{
	"conversation": "conversation", "hubClient": "hub", "hubGeneration": "hub", "hubEnabled": "hub",
	"hubWatchSignal": "hub", "hubWatchCancels": "hub", "hubOrdinary": "hub", "managerOnlyTools": "tools",
	"cliMCPServers": "mcp", "cliMCPToolNames": "mcp", "oneShotOmittedTools": "delegation", "cliMCPEvidence": "mcp",
	"rosterExcludesCLIMCP": "mcp", "delegateExclusionsMu": "mcp", "evidenceProbesMu": "mcp", "evidenceProbes": "mcp",
	"hubRegistry": "hub", "id": "identity", "cfg": "identity", "delegateController": "delegation",
	"quietWatch": "delegation", "delegateRootSessionID": "delegation", "owningDelegateID": "delegation", "ownsDelegateController": "delegation",
	"drainHeld": "delegation", "jobTreeDraining": "jobs", "subagentTallyForTest": "delegation", "artifactStore": "codemode",
	"ownsArtifactStore": "codemode", "codeWorkerPool": "codemode", "ownsCodeWorkerPool": "codemode", "outerToolResults": "codemode",
	"outerToolResultsBytes": "codemode", "codeWorkspace": "codemode", "lastCodeWorkspaceGenID": "codemode", "lastCodeWorkspaceManifest": "codemode",
	"codeEscalationMu": "codemode", "codeCellSeq": "codemode", "codeAgents": "codemode", "hasMutated": "execution",
	"client": "models", "auxLLM": "models", "profile": "models", "resolveProfile": "models",
	"savedModelFallbacks": "models", "delegateModelDescription": "models", "modelSnapshot": "models", "lastDroppedModelFallbacks": "models",
	"roundFallbackSource": "models", "roundFallbackSourceSet": "models", "rejectedToolResultDocuments": "tools", "evictedToolResultImages": "tools",
	"pendingToolResultDocuments": "tools", "nativeImageUnsupported": "tools", "describedToolResultImages": "tools", "rejectedUserImages": "conversation",
	"httpClient": "tools", "env": "environment", "ownsEnv": "environment", "parentSharedEnv": "environment",
	"clock": "identity", "stateDir": "identity", "installID": "identity", "origin": "identity",
	"workspaceRef": "identity", "strictTranscriptMaxLineBytes": "transcript", "events": "events", "eventsMu": "events",
	"closeCtxMu": "events", "closeCtx": "events", "closeSignal": "events", "testOnlyBlockedSendEntered": "events",
	"eventsClosed": "events", "descendantEvent": "events", "authoritativeConsumer": "events", "envInfo": "environment",
	"capabilities": "prompts", "envCollector": "environment", "envTracker": "environment", "envContextState": "environment",
	"launchEnvBaseline": "environment", "notesLastProjected": "notes", "notesEverProjected": "notes", "pendingToolPreviews": "tools",
	"memoryMu": "memory", "memoryEnvs": "memory", "memoryRoots": "memory", "memoryEnvUsers": "memory",
	"memoryEnvFlights": "memory", "memoryClosed": "memory", "memoryLastProjected": "memory", "memoryEverProjected": "memory",
	"memoryBaseline": "memory", "memoryReadPages": "memory", "memoryReadPageOrder": "memory", "memoryIndexFlights": "memory",
	"memoryIndexReaders": "memory", "mu": "conversation", "retirementController": "lifecycle", "parentReports": "delegation",
	"metaSaveMu": "metadata", "jobTreeShapeUnsaved": "jobs", "goalUpdateMu": "goals", "notesUpdateMu": "notes",
	"worktreeRestoreEnv": "worktree", "worktreeCurrentPath": "worktree", "worktreeCurrentManaged": "worktree", "worktreeGitVersionOK": "worktree",
	"worktreeLiveWorkStub": "worktree", "worktreeDisposeBeforeRemove": "worktree", "worktreeBeforeStrandedMarkerRelease": "worktree", "worktreeRendezvousDir": "worktree",
	"livelockRelease": "lifecycle", "responseSideEffectsMu": "execution", "drainAbandonedMu": "lifecycle", "laneEvidenceMu": "jobs",
	"laneEvidenceJobs": "jobs", "laneEvidenceStop": "jobs", "drainAbandonedChildren": "lifecycle", "drainGraceChildren": "lifecycle",
	"childCommittedSendMu": "lifecycle", "childCommittedSendChildren": "lifecycle", "toolEventsWG": "events", "sendersWG": "events",
	"disposeWG": "lifecycle", "disposeRetirement": "lifecycle", "sweepWG": "lifecycle", "envWork": "lifecycle",
	"envWorkDrained": "lifecycle", "abandonedEnvs": "environment", "envWorkSeq": "lifecycle", "laneSweepTimer": "worktree",
	"laneReLockRetryTimer": "worktree", "pendingReLock": "worktree", "state": "conversation", "closing": "lifecycle",
	"turns": "conversation", "turnBudgetWarningEmitted": "conversation", "modelResponses": "execution", "createdAt": "metadata",
	"workMillis": "metadata", "turnStartedAt": "conversation", "lastTurnEndedAt": "metadata", "lastMessage": "metadata",
	"turnBoundaries": "conversation", "turnBaselineCaptured": "conversation", "turnInputCarriesImages": "conversation", "history": "conversation",
	"historyRevision": "conversation", "persistedPairLog": "transcript", "persistedPairLogBase": "transcript", "owedResults": "transcript", "newestPublishedFoldRevision": "transcript",
	"responsesContinuationDisabled": "models", "hydration": "transcript", "requestMeasurement": "execution", "currentRoundRecorder": "execution",
	"salvagedTurnRound": "execution", "fork": "identity", "reg": "tools", "closeDrainWarnings": "events",
	"closeDrainHooksWG": "events", "steeringQueue": "steering", "steeringInFlight": "steering", "steeringParked": "steering",
	"visionTurnOwners": "steering", "activeProvenance": "events", "completedInputProvenance": "events", "unrenewedSessionMessageIDs": "conversation",
	"inputQueue": "steering", "queueEventsMu": "steering", "publishedQueueRevision": "steering", "queuePersistMu": "steering",
	"clientMutations": "clientMutations", "clientMutationsInitMu": "clientMutations", "clientMutationTranscriptAppend": "clientMutations", "clientMutationPreAppendFailure": "clientMutations",
	"clientMutationFailureRecoveryFault": "clientMutations", "clientMutationInterruptJoined": "clientMutations", "uploadsInitMu": "clientMutations", "uploadsSweepDone": "clientMutations",
	"uploadsSweepHook": "clientMutations", "restoredClientMutationTurns": "clientMutations", "restoredClientMutationItems": "clientMutations", "recoveredTurnID": "clientMutations",
	"execution": "execution", "failedClosed": "failClosed", "disk": "failClosed", "missingTranscript": "transcript",
	"userInputEntry": "transcript", "lastRecorded": "transcript", "openPendingExecutions": "transcript", "cutOffRounds": "transcript",
	"recordedExecutions": "transcript", "roundID": "execution", "roundAuthorship": "transcript", "lastRoundID": "execution",
	"lastRoundEnded": "execution", "sessionStarted": "events", "executionStarted": "execution", "compactionRunning": "context",
	"requestedCompaction": "context", "transcriptRecorded": "transcript", "transcriptFrontier": "transcript", "executionFrontierMu": "execution",
	"executionFrontier": "execution", "frontierWake": "execution", "frontierPending": "execution", "frontierDeferred": "execution",
	"frontierStopped": "execution", "frontierStartupPending": "execution", "frontierEmitterWG": "execution", "transcriptPublished": "transcript",
	"recoveredTurnClaimReturned": "clientMutations", "clientMutationAppendedTurn": "clientMutations", "clientMutationStartWake": "clientMutations", "pendingUserInputWake": "clientMutations",
	"comm": "conversation", "stopHookActive": "hooks", "toolHookStop": "hooks", "toolHookStopReason": "hooks",
	"promptHookStop": "hooks", "sessionStartHookStop": "hooks", "hookStoppedInput": "hooks", "hookStopReason": "hooks",
	"stopHookReplacedReply": "hooks", "batchHookStoppedTurn": "hooks", "dispatchedToolArgs": "hooks", "turnInterrupted": "conversation",
	"latestReport": "conversation", "runProse": "conversation", "proseBeforeTurn": "conversation", "restBeforeInput": "conversation",
	"terminalCommunicateAccepted": "conversation", "inputsInFlight": "execution", "quotaWait": "execution", "quotaWakes": "execution",
	"quotaWaitStamps": "execution", "steerArrivals": "steering", "steerArrivalsDrained": "steering", "askPending": "ask",
	"askPendingRevision": "ask", "bootGeneration": "identity", "awaitingAnswer": "ask", "awaitingAnswerTurnID": "ask",
	"askPendingCallArgs": "ask", "askPendingCallIDs": "ask", "steeringCarrierClaimClientMutationID": "steering", "steeringCarrierStoodDowns": "steering",
	"pendingEscalations": "ask", "idleBlocked": "ask", "subscriberCountFn": "ask", "depth": "delegation",
	"delegationAllowance": "delegation", "jobActivityClock": "delegation", "treeCounter": "delegation", "driveCounter": "delegation",
	"subagents": "delegation", "delegateRestoreBeforeSideEffects": "delegation", "delegateRestoreAfterCommit": "delegation", "restoredMetaIsSubagent": "delegation",
	"restoredMetaParentSessionID": "delegation", "restoredScratchTreeRoot": "delegation", "pendingJobNotifsMu": "jobs", "pendingJobNotifs": "jobs",
	"jobStatusPolls": "jobs", "jobNotifsAwaitingRequest": "jobs", "jobNotifsDelivered": "jobs", "notifyWakeHolds": "jobs",
	"notifyWakeDeferred": "jobs", "notifyFunc": "jobs", "notifyWakeRefused": "jobs", "jobNotifyRetry": "jobs",
	"jobNotifyCallbacks": "jobs", "jobManager": "jobs", "detachedProcesses": "jobs", "contextMgr": "context",
	"strategy": "context", "strategyDegraded": "context", "skills": "skills", "skillCollisions": "skills",
	"skillCollisionWarned": "skills", "skillLifecycle": "skills", "pendingSkillAdmissions": "skills", "mcpMgr": "mcp",
	"mcpTools": "mcp", "startupMCPProjectEvidence": "mcp", "plugins": "plugins", "pendingPluginEvents": "plugins",
	"pendingHookWarnings": "hooks", "pendingMCPWarnings": "mcp", "pendingInstructionWarnings": "prompts", "pendingTranscriptWarnings": "transcript",
	"hookRunner": "hooks", "pluginCommands": "plugins", "pendingSessionStartKind": "hooks", "pendingSessionStartResult": "hooks",
	"pendingSessionStartInFlight": "hooks", "pendingSessionStartCond": "hooks", "externalSessionStartMu": "hooks", "externalStartupContext": "hooks",
	"externalStartupStop": "hooks", "pendingSessionStartWaitEntered": "hooks", "pluginAgents": "plugins", "pluginMCPConfigs": "plugins",
	"cliMCPOtherNamespaces": "mcp", "unsupportedPluginHookEvents": "plugins", "coreToolNames": "tools", "worktreeDisposeOnly": "worktree",
	"projectDocs": "prompts", "projectDocsTruncated": "prompts", "readFiles": "tools", "readFilesMu": "tools",
	"fileStamps": "tools", "priorReads": "tools", "sessionEndEmitted": "events", "naming": "metadata",
	"nameSessionFromTextFunc": "metadata", "closeOnce": "lifecycle", "sessionCtx": "lifecycle", "cancelFunc": "lifecycle",
	"taskStore": "tasks", "taskStoreOnce": "tasks", "goalStore": "goals", "goalStoreOnce": "goals",
	"sandboxHostFactsOnce": "environment", "sandboxHostFactsValue": "environment", "goalInTurn": "goals", "pendingModels": "models",
	"modelPickSeq": "models", "modelPickAccepted": "models", "modelValidating": "models", "modelSwitchPublishMu": "models",
	"goalDependentsHeld": "goals", "goalParkedOnDependents": "goals", "goalHoldEpoch": "goals", "contGoalIdentity": "goals",
	"goalHandoff": "goals", "contLoopBefore": "goals", "contLoopTracked": "goals", "contStoodDown": "goals",
	"kickFunc": "goals", "taskToolLastRound": "tasks", "taskToolEverUsed": "tasks", "totalRounds": "execution",
	"pinnedNoteText": "context", "pinnedNoteGen": "context", "agentNote": "notes", "sessionURLs": "notes",
	"notesCommitted": "notes", "pendingInstructions": "context", "forceRequested": "context", "nudgedSinceCompact": "context",
	"earlyCompactDisclosedSinceCompact": "context", "elicitNoteFn": "context", "loopDetectionCount": "execution", "transcript": "transcript",
	"attentionMu": "attention", "attentionCallbacks": "attention", "delegateDeliveryMu": "delegation", "delegateDeliveryCommits": "delegation",
	"pendingDelegateDeliveries": "delegation", "attentionFoldCursor": "attention", "rootAttentionWakeIDs": "attention", "rootAttentionWake": "attention",
	"rootAttentionRetry": "attention", "rootAttentionPaused": "attention", "attentionCoveredIDs": "attention", "attentionCoverageActive": "attention",
	"attentionFoldedCovered": "attention", "attentionStagedIDs": "attention", "attentionStagedInlineDeliveries": "attention", "attentionStagedDeltaInlineDeliveries": "attention",
	"attentionCausesMergedIDs": "attention", "attentionAcceptedID": "attention", "attentionAcceptedCause": "attention", "attentionAwaitingResolution": "attention",
	"turnNameRetryMu": "clientMutations", "turnNameRetry": "clientMutations", "turnNameStoreUnhealthy": "clientMutations", "releaseRetryMu": "clientMutations",
	"runningTurnReleaseRetry": "clientMutations", "outputReductionMu": "models", "outputReductionWarned": "models", "delegateAttentionWarnMu": "delegation",
	"delegateAttentionWarned": "delegation", "delegateAttentionArmIDs": "delegation", "delegateAttentionArmRetry": "delegation", "stableAttentionRetry": "attention",
	"delegateDeliveryWake": "delegation", "delegateDeliveryPumping": "delegation", "delegateDeliveryRetry": "delegation", "transcriptReady": "transcript",
	"pendingTranscriptTurns": "transcript", "cachedToolDefs": "tools", "cachedDeferredFullDefs": "tools",
	"cachedToolDefsJSONBytes": "tools", "toolDefsGen": "tools", "systemPromptOverride": "prompts", "cachedSystemPrompt": "prompts",
	"promptSourceLog": "prompts", "envContextPending": "environment", "envContextFoldRemoved": "environment", "envContextMCPConnected": "environment",
	"systemPromptFrozen": "prompts", "persistFallbackPrompt": "prompts", "savedFallbackPrompt": "prompts",
}

type sessionLockRuleKind string

const (
	sessionRuleOrder     sessionLockRuleKind = "order"
	sessionRuleExclusion sessionLockRuleKind = "exclusion"
	sessionRuleMode      sessionLockRuleKind = "mode"
	sessionRuleInstance  sessionLockRuleKind = "instance"
)

// sessionLockRule records one lock rule stated in session.go or its guard tests.
// An empty tests list means no test currently covers the rule.
type sessionLockRule struct {
	id        string
	locks     []string
	kind      sessionLockRuleKind
	invariant string
	tests     []string
}

// sessionLockOwnerTypes names every struct whose mutex fields a rule may name.
var sessionLockOwnerTypes = map[string]reflect.Type{
	"Session":                reflect.TypeFor[Session](),
	"delegateTreeController": reflect.TypeFor[delegateTreeController](),
	"contextmgr.Manager":     reflect.TypeFor[contextmgr.Manager](),
	"tool.Registry":          reflect.TypeFor[tool.Registry](),
	"subagentManager":        reflect.TypeFor[subagentManager](),
	"subagent":               reflect.TypeFor[subagent](),
	"task.TaskStore":         reflect.TypeFor[task.TaskStore](),
	"transcript.Writer":      reflect.TypeFor[transcript.Writer](),
	"transcript.appendTail":  transcriptAppendTailType(),
	"RetirementController":   reflect.TypeFor[RetirementController](),
	"clientMutationStore":    reflect.TypeFor[clientMutationStore](),
	"transcriptHydration":    reflect.TypeFor[transcriptHydration](),
	"jobManager":             reflect.TypeFor[jobManager](),
}

// transcriptAppendTailType returns the type of transcript.Writer's shared
// append-tail field so rules can name its append lock.
func transcriptAppendTailType() reflect.Type {
	fieldType, ok := structFieldType(reflect.TypeFor[transcript.Writer](), "tail")
	if !ok || fieldType.Kind() != reflect.Pointer {
		panic("transcript.Writer has no pointer tail field")
	}
	return fieldType.Elem()
}

var sessionLockRules = []sessionLockRule{
	{id: "delegate-tree-lock-never-waits-on-session", locks: []string{"delegateTreeController.mu", "Session.mu"}, kind: sessionRuleOrder, invariant: "No holder of delegateTreeController.mu waits for Session.mu; shape-change persistence runs outside that controller lock."},
	{id: "delegate-exclusions-not-under-session-mu", locks: []string{"Session.delegateExclusionsMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "Nothing acquires s.mu while holding delegateExclusionsMu; callers already holding s.mu may take delegateExclusionsMu.", tests: []string{"TestWorkspaceChangeResetKeepsTheClassificationWithoutTheSessionLock"}},
	{id: "evidence-probes-dedicated-lock", locks: []string{"Session.evidenceProbesMu"}, kind: sessionRuleInstance, invariant: "evidenceProbesMu guards only the in-flight evidence-probe key set; holds do map bookkeeping with no I/O, emit, or other lock."},
	{id: "attention-then-session-mu", locks: []string{"Session.attentionMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "Paths taking both attentionMu and mu acquire attentionMu first and mu second."},
	{id: "env-context-tracker-requires-attention-mu-and-session-mu", locks: []string{"Session.attentionMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "Environment-context tracker advances and resets take attentionMu then mu together; mu alone cannot keep a tracker generation paired with the transcript entry it describes.", tests: []string{"TestEnvironmentContextResetIsAtomicWithFoldPublication"}},
	{id: "session-mu-collaborator-locks", locks: []string{"Session.mu", "contextmgr.Manager.mu", "tool.Registry.mu", "subagentManager.mu", "subagent.mu", "task.TaskStore.mu", "transcript.Writer.mu"}, kind: sessionRuleExclusion, invariant: "Session.mu does not guard the collaborators that carry their own locks: contextMgr, reg, subagents, taskStore, and transcript."},
	{id: "response-side-effects-before-session-mu", locks: []string{"Session.responseSideEffectsMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "responseSideEffectsMu is acquired before mu; Close waits for a side-effect bundle without holding mu.", tests: []string{"TestCloseWaitsForResponseSideEffectsMuWithoutHoldingSessionMu"}},
	{id: "delegate-delivery-before-session-mu", locks: []string{"Session.delegateDeliveryMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "delegateDeliveryMu is acquired before mu and never while holding mu."},
	{id: "meta-save-before-session-mu", locks: []string{"Session.metaSaveMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "metaSaveMu is acquired before mu so an older metadata snapshot cannot wait behind a newer save and overwrite it."},
	{id: "goal-update-before-session-mu", locks: []string{"Session.goalUpdateMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "goalUpdateMu is acquired before mu so goal mutations and their events publish in store order.", tests: []string{"TestConcurrentGoalMutationsEmitInCommittedOrder"}},
	{id: "notes-update-before-session-mu", locks: []string{"Session.notesUpdateMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "notesUpdateMu is acquired before mu so shared-notes saves publish in store order and a stale event cannot win.", tests: []string{"TestReadersSeeOnlyCommittedNotesWhileSaveIsParked"}},
	{id: "goal-emit-after-session-mu-under-goal-update-lock", locks: []string{"Session.mu", "Session.goalUpdateMu"}, kind: sessionRuleExclusion, invariant: "GOAL_UPDATED is emitted after Session.mu is released while goalUpdateMu remains held, so observers see committed mutation order without emission under mu.", tests: []string{"TestGoalUpdatedEmissionDoesNotHoldSessionMutex", "TestConcurrentGoalMutationsEmitInCommittedOrder"}},
	{id: "notes-emit-after-session-mu-under-notes-update-lock", locks: []string{"Session.mu", "Session.notesUpdateMu"}, kind: sessionRuleExclusion, invariant: "NOTES_UPDATED is emitted after Session.mu is released while notesUpdateMu remains held, so concurrent saves publish in store order and a stale event never wins.", tests: []string{"TestConcurrentNotesDistinctIDsConvergeInStoreOrder"}},
	{id: "goal-hold-sync-outside-session-mu", locks: []string{"Session.mu", "jobManager.mu"}, kind: sessionRuleOrder, invariant: "Goal-hold timer synchronization runs after Session.mu is released and takes jobManager.mu, ordered by goalHoldEpoch so park/unpark transitions cannot reorder."},
	{id: "drain-abandoned-leaf", locks: []string{"Session.drainAbandonedMu", "subagent.mu", "Session.mu", "delegateTreeController.mu"}, kind: sessionRuleOrder, invariant: "drainAbandonedMu is a leaf taken beneath a subagent row lock, Session.mu, or delegateTreeController.mu; nothing is acquired while it is held."},
	{id: "session-mu-above-subagent-row-locks", locks: []string{"Session.mu", "subagent.mu"}, kind: sessionRuleOrder, invariant: "Session.mu sits above subagent row locks: drain and drive paths read shared state under a row lock, and mu is never acquired while a row lock is held."},
	{id: "lane-evidence-leaf", locks: []string{"Session.laneEvidenceMu"}, kind: sessionRuleOrder, invariant: "laneEvidenceMu is a leaf; its hold's ticker goroutine never re-enters it."},
	{id: "child-committed-send-leaf", locks: []string{"Session.childCommittedSendMu"}, kind: sessionRuleOrder, invariant: "childCommittedSendMu is a dedicated leaf separate from drainAbandonedMu; nothing is acquired while it is held."},
	{id: "queue-events-before-session-mu", locks: []string{"Session.queueEventsMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "queueEventsMu is acquired before mu so an inputQueue mutation and its queue-changed event are one atomic publication.", tests: []string{"TestSession_QueueMutationWaitsForQueuePublicationSlot", "TestClientMutation_QueuePublicationRejectsOlderRevision"}},
	{id: "queue-persist-nesting", locks: []string{"Session.queueEventsMu", "Session.queuePersistMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "Queue persistence orders queueEventsMu, then queuePersistMu, then Session.mu held only briefly for the snapshot (never the reverse), and the queuePersistMu hold includes the save-failure warning emitted while reacquiring Session.mu."},
	{id: "client-mutations-serializer-outside-session-mu", locks: []string{"Session.mu", "clientMutationStore.mu"}, kind: sessionRuleExclusion, invariant: "Session.mu is not held while reserving or updating clientMutations, and its serializer never waits on Session.mu across filesystem I/O.", tests: []string{"TestClaimSamplesSessionMuOutsideTheStoreSerializer", "TestFinalizeInterruptHoldsNoSessionLock"}},
	{id: "execution-frontier-leaf", locks: []string{"Session.executionFrontierMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "executionFrontierMu is a leaf: the append hook takes no Session.mu and emits nothing under it, and sampling takes mu before this leaf.", tests: []string{"TestExecutionFrontierListenerDoesNotAcquireSessionLock"}},
	{id: "hydration-own-lock", locks: []string{"transcriptHydration.mu"}, kind: sessionRuleInstance, invariant: "Transcript hydration memoizes decoded payloads under its own mu, not Session.mu.", tests: []string{"TestHydration_DoesNotTakeTheSessionLock"}},
	{id: "pending-job-notifs-never-under-subagent-mu", locks: []string{"Session.pendingJobNotifsMu", "subagent.mu"}, kind: sessionRuleOrder, invariant: "pendingJobNotifsMu is never acquired while a subagent row lock is held."},
	{id: "job-manager-before-pending-job-notifs", locks: []string{"jobManager.mu", "Session.pendingJobNotifsMu"}, kind: sessionRuleOrder, invariant: "When job manager state and pending job notifications are held together, jobManager.mu is taken first and pendingJobNotifsMu second; pendingJobNotifsMu never takes jobManager.mu."},
	{id: "model-switch-publish-before-session-mu", locks: []string{"Session.modelSwitchPublishMu", "Session.mu"}, kind: sessionRuleOrder, invariant: "modelSwitchPublishMu is acquired before s.mu and never while holding s.mu; it spans a switch commit through its published event."},
	{id: "announce-next-model-caller-holds-no-locks", locks: []string{"Session.modelSwitchPublishMu", "Session.mu", "jobManager.mu"}, kind: sessionRuleExclusion, invariant: "applyModelSwitch serializes announceNextModel under modelSwitchPublishMu, which is excluded from the locks its emission and sampling paths take (including Session.mu and jobManager.mu); callers hold none of those locks."},
	{id: "turn-name-retry-alone", locks: []string{"Session.turnNameRetryMu"}, kind: sessionRuleInstance, invariant: "turnNameRetryMu guards the turnNameRetry backoff and the turnNameStoreUnhealthy warning latch.", tests: []string{"TestRunningTurnNameRetryResetWhileArmedStrandsTheFiring", "TestRunningTurnNameRetryDoublesOnlyToItsCeiling"}},
	{id: "turn-name-retry-not-across-session-mu", locks: []string{"Session.turnNameRetryMu", "Session.mu"}, kind: sessionRuleExclusion, invariant: "turnNameRetryMu is never held across notify or s.mu, and its paced retry does not queue behind s.mu."},
	{id: "release-retry-alone", locks: []string{"Session.releaseRetryMu"}, kind: sessionRuleInstance, invariant: "releaseRetryMu guards only the runningTurnReleaseRetry backoff, paced independently of turn naming."},
	{id: "release-retry-not-across-session-mu", locks: []string{"Session.releaseRetryMu", "Session.mu"}, kind: sessionRuleExclusion, invariant: "releaseRetryMu is never held across notify or s.mu."},
	{id: "output-reduction-warning-guard", locks: []string{"Session.outputReductionMu"}, kind: sessionRuleInstance, invariant: "outputReductionMu guards only outputReductionWarned, the last output-clamp warning.", tests: []string{"TestSessionTokenBudgetOutputReductionEmitsOneWarning", "TestSessionOutputReductionWarnsOnlyWhenTheClampChanges"}},
	{id: "delegate-attention-warning-guard", locks: []string{"Session.delegateAttentionWarnMu"}, kind: sessionRuleInstance, invariant: "delegateAttentionWarnMu guards only delegateAttentionWarned, the per-action failure warning latch.", tests: []string{"TestDelegateAttentionRestoreWarnsOncePerFailureEpisode", "TestDelegateAttentionWarningEpisodeEndsWhenTheAttentionIsNoLongerOwed"}},
	{id: "events-send-close-guard", locks: []string{"Session.eventsMu"}, kind: sessionRuleInstance, invariant: "eventsMu guards send-versus-close on the event channel: channel sends take it in read mode at the shared sendEventContext boundary (which reads authoritativeConsumer under that read lock, including direct activity invalidations), and channel close takes it in write mode.", tests: []string{"TestSession_Close_NoRaceWithConcurrentEmit", "TestSessionCloseReleasesBlockedAuthoritativeEmitters"}},
	{id: "session-mu-read-leaf", locks: []string{"Session.mu", "contextmgr.Manager.mu"}, kind: sessionRuleMode, invariant: "Session.mu readers take only the read lock, acquire no other lock except contextMgr's collaborator lock, never emit, and never recursively take Session.mu.", tests: []string{"TestSessionReadLockIsALeaf"}},
	{id: "transcript-published-outside-session-and-append-locks", locks: []string{"Session.mu", "transcript.appendTail.mu", "Session.attentionMu"}, kind: sessionRuleExclusion, invariant: "The recorded hook runs under the shared append lock (transcript.appendTail.mu), while transcriptPublished runs after adoption with Session.mu and the append lock released and attentionMu still held both to exclude the next canonical mutation and while owedResults transcript entries are queued or drained."},
	{id: "session-mu-non-reentrant", locks: []string{"Session.mu"}, kind: sessionRuleMode, invariant: "s.mu is not reentrant under either lock mode; holders read guarded fields directly and release the lock before calling helpers that re-acquire it.", tests: []string{"TestSetModelReportsRenderFailureWithoutSelfDeadlock", "TestRegisterToolReportsRenderFailureWithoutSelfDeadlock", "TestSwapEnvAndRefreshReportsRenderFailureWithoutSelfDeadlock", "TestSetGoalReportsRenderFailureWithoutSelfDeadlock", "TestClearGoalReportsRenderFailureWithoutSelfDeadlock"}},
	{id: "session-mu-io-and-history-scan-outside", locks: []string{"Session.mu"}, kind: sessionRuleExclusion, invariant: "Provider enumeration and network lookups run outside Session.mu, while the pure registry resolve and the history-compatibility check run under it."},
	{id: "transcript-warning-emit-outside-locks", locks: []string{"Session.attentionMu", "Session.mu", "transcript.Writer.mu"}, kind: sessionRuleExclusion, invariant: "Transcript-warning events are emitted after attentionMu and mu are released because the notification hook needs the transcript writer lock."},
	{id: "autosave-meta-lock-through-rollback", locks: []string{"Session.notesUpdateMu", "Session.metaSaveMu"}, kind: sessionRuleExclusion, invariant: "Metadata-backed agent-note and URL changes acquire notesUpdateMu then metaSaveMu and hold metaSaveMu from before staging through the save and any rollback, while the journal-backed human-note path holds notesUpdateMu without taking metaSaveMu.", tests: []string{"TestNotesMetadataFailureCannotEscapeAutosave"}},
	{id: "emit-reacquires-session-mu", locks: []string{"Session.mu"}, kind: sessionRuleExclusion, invariant: "Session.emit takes s.mu on the emitting goroutine through activeCausalProvenance, so emitting while holding s.mu self-deadlocks and is forbidden.", tests: []string{"TestEmitReacquiresSessionMu"}},
	{id: "emit-reacquires-job-manager-mu", locks: []string{"jobManager.mu"}, kind: sessionRuleExclusion, invariant: "Session.emitWithProvenance calls jobManager.onSessionEvent and takes jobManager.mu on the emitting goroutine, so jobManager.mu is never held across an emit.", tests: []string{"TestEmitWithProvenanceReacquiresJobManagerMu"}},
	{id: "diagnostic-warning-skips-job-manager-guard", locks: []string{"Session.mu", "jobManager.mu"}, kind: sessionRuleExclusion, invariant: "emitDiagnosticWarning carries the Session.mu guard through activeCausalProvenance but skips the jobManager.mu guard of onSessionEvent, so its call sites must stay outside any critical section."},
	{id: "job-manager-emit-wiring", locks: []string{"jobManager.mu", "Session.mu"}, kind: sessionRuleExclusion, invariant: "jm.emit is wired only to emitWithProvenance or its emitWithJobTreeRevision wrapper so job emits pass through the jobManager.mu guard.", tests: []string{"TestJobManagerEmitIsWiredToTheGuardedPath"}},
	{id: "envelope-sampling-lock-exclusion", locks: []string{"Session.mu", "Session.executionFrontierMu", "Session.delegateExclusionsMu", "Session.evidenceProbesMu", "subagent.mu", "clientMutationStore.stateMu", "task.TaskStore.mu"}, kind: sessionRuleExclusion, invariant: "An envelope sample may block only on mutex fields of Session and subagent (Session.mu and executionFrontierMu, with delegateExclusionsMu and evidenceProbesMu limited to brief MCP bookkeeping field reads and writes); its committed-state read under clientMutationStore.stateMu and its task-facet read under task.TaskStore.mu are separate permitted collaborator reads, and every other Session or subagent mutex is forbidden.", tests: []string{"TestEnvelopeSamplingNeverBlocksOnAnEmitHeldLock", "TestEverySamplingRelevantMutexIsClassified"}},
	{id: "sync-once-no-emit", locks: []string{"Session.taskStoreOnce", "Session.goalStoreOnce"}, kind: sessionRuleExclusion, invariant: "sync.Once bodies reachable from an envelope sample must not emit; the audit covers this rather than the mutex guard tests."},
	{id: "retirement-controller-no-nesting", locks: []string{"RetirementController.mu", "Session.mu"}, kind: sessionRuleOrder, invariant: "The retirement controller mutex and Session locks are never nested; retirementController is published atomically so admission does not hold both."},
	{id: "uploads-init-serialization", locks: []string{"Session.uploadsInitMu"}, kind: sessionRuleInstance, invariant: "uploadsInitMu serializes the one-time uploads directory creation and leftover sweep so staging cannot overlap a sweep.", tests: []string{"TestEnsureUploadsDirSweepDoesNotDeleteActiveStaging", "TestRestoreAndSweepDoNotFollowSymlinkedUploadsDir"}},
}
