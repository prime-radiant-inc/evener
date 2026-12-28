package agent

import (
	"reflect"
	"slices"
	"testing"
)

// Session field ownership.
//
// TestSessionOwnershipFields enforces that every field of Session has exactly
// one owner from a closed set, that the table names only fields Session
// declares, and that every owner is in the set. Later steps move state out of
// Session by owner.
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
	"salvagedTurnRound": "execution", "fork": "identity", "reg": "tools", "closeDrainWarnings": "events", "lockTracer": "identity",
	"closeDrainHooksWG": "events", "steeringQueue": "steering", "steeringInFlight": "steering", "steeringParked": "steering",
	"visionTurnOwners": "steering", "activeProvenance": "conversation", "completedInputProvenance": "conversation", "unrenewedSessionMessageIDs": "conversation",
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
	"stopHookReplacedReply": "hooks", "batchHookStoppedTurn": "hooks", "dispatchedToolArgs": "tools", "turnInterrupted": "conversation",
	"latestReport": "conversation", "runProse": "conversation", "proseBeforeTurn": "conversation", "restBeforeInput": "conversation",
	"terminalCommunicateAccepted": "conversation", "inputsInFlight": "execution", "quotaWait": "execution", "quotaWakes": "execution",
	"quotaWaitStamps": "execution", "steerArrivals": "steering", "steerArrivalsDrained": "steering", "askPending": "ask",
	"askPendingRevision": "ask", "bootGeneration": "identity", "awaitingAnswer": "ask", "awaitingAnswerTurnID": "ask",
	"askPendingCallArgs": "ask", "askPendingCallIDs": "ask", "steeringCarrierClaimClientMutationID": "steering", "steeringCarrierStoodDowns": "steering",
	"pendingEscalations": "ask", "idleBlocked": "ask", "subscriberCountFn": "ask", "depth": "delegation",
	"delegationAllowance": "delegation", "jobActivityClock": "jobs", "treeCounter": "delegation", "driveCounter": "delegation",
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
