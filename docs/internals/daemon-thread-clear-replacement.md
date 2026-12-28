# Daemon thread/clear replacement

A daemon started with `evener serve` owns one live session. `bindServerCallbacks`
registers a callback for `thread/clear` that prepares a replacement session on a
fresh execution environment and, once every fallible step has passed, swaps the
live session, the AppWire identity and the thread history in one projection
commit. The old session is then closed and the replacement is bridged into the
daemon.

The daemon path differs from the one-shot run path on purpose. `evener run`
builds one session and closes it directly when the run ends; it has no live
owner and no thread/clear replacement. `evener serve` hands its session to the
live owner, and this closure is the daemon's path for replacing that owner's
session. The two launch paths stay separate.

## Exit map

After exit 1, every exit holds the retirement admission lease taken by
`BeginMutation` and releases it on return. `Swap` records whether the live
session, AppWire identity and rendezvous already name the old session (`before`)
or the replacement (`after`). `Close replacement` is `newSess.Close()` (session
teardown: environment cleanup, transcript and hooks closed, scratch lease
released; a named scratch is kept). `abandon` is `abandonReplacement`: undo the
managed worktree lane transfer, write an empty workspace ref (setting
`live.claimLeft` and logging when that write fails), then close the replacement.

| # | Trigger | Swap | Effects already kept | Cleanup | Tests |
| --- | --- | --- | --- | --- | --- |
| 1 | `BeginMutation(oldSess.ID(), "admission")` fails because retirement is preparing or retiring | before | None; nothing has been read or built | None; no lease was taken | no test |
| 2 | `oldSess.RefuseClearWithUnreadPeerMessage()` fails | before | None | Admission lease released | `TestRunServeClearRefusesAnUnreadPeerMessage` |
| 3 | Worktree lane `os.Stat(lane)` fails | before | None; old session, lane and identity are untouched | Admission lease released | no test |
| 4 | Worktree lane path is not a directory | before | None; old session, lane and identity are untouched | Admission lease released | no test |
| 5 | `deps.provisionSandbox` fails | before | No persisted change; old session stays current. Provisioning leaves no scratch behind | Admission lease released; `EnableSandbox` disposes what it opened | `TestServeClearProvisioningFailureKeepsOldIdentity` |
| 6 | `deps.newClearSession` fails | before | No session built; old session stays current | `clearEnv.Cleanup()`, then `clearEnv.DisposeSessionScratch()`; admission lease released | `TestRunServeClearSessionFailureDisposesUnadoptedScratch` |
| 7 | `schema.NextBootGeneration` fails | before | Replacement session and fresh environment built; no boot generation recorded; old session stays current | Close replacement; admission lease released | no test |
| 8 | `deps.prepareAppIdentity` fails | before | Replacement built; durable boot-generation counter written and generation set on the replacement; old session stays current | Close replacement; admission lease released | `TestRunServeClearFailureKeepsOldIdentity` (`preparation failure` subtest) |
| 9 | Managed `oldSess.TransferWorktreeLaneTo(newSess.ID())` fails | before | Replacement built with boot generation and prepared identity; no workspace-ref claim saved; lane marker not moved | Close replacement; admission lease released | no test |
| 10 | `newSess.SetWorkspaceRef(workspaceRef)` fails | before | Replacement built with boot generation and prepared identity; managed lane transfer already performed and is reversed; no workspace-ref claim saved | `abandon`; admission lease released | no test |
| 11 | Shutdown has claimed the old session, `closeSupersededSession(oldSess, true)` runs, and `bridge.waitForSessionBridgeDrain(oldSess.ID())` returns false at the deadline | before | Old session closed at the shutdown boundary with its environment cleaned up; replacement built with lane transfer and workspace-ref claim; old bridge still undrained; live identity and rendezvous still name the old (closed) session | Unlock `transitionMu`; `abandon`; admission lease released; old bridge left to shutdown teardown | `TestServeClearAbortsWhenShutdownOwnedSessionDrainExpires` |
| 12 | `deps.updateIdentity` fails | before | Replacement fully prepared (boot generation, prepared identity, lane marker moved, workspace-ref claim saved); if shutdown had claimed the old session, it is already closed and its bridge drained; rendezvous and server identity still name the old session | Unlock `transitionMu`; `abandon`; admission lease released | `TestRunServeClearFailureKeepsOldIdentity` (`rendezvous failure` subtest), `TestRunServeFailedClearWithdrawsItsClaimOnceTheDiskAllows`, `TestRunServeFailedClearLeavesTheConversationToTheOldSession` |
| 13 | All fallible steps passed; the `ReplaceAppIdentity` callback installs the replacement and the closure returns nil | after | Replacement is live with swapped AppWire identity, history, working dir, boot generation and refreshed envelope; retirement controller re-attached (failure logged only) and `root_published` observed; rendezvous names the replacement; old session closed (shutdown boundary if claimed, otherwise `CloseWithReason("clear")`) with its environment cleaned up | Unlock `transitionMu`; admission lease released; old session closed and old environment cleaned up. If `live.shutdownClosed()` is true after the swap, close the replacement before `bridge.bridgeSession`; otherwise the still-pending shutdown pass finds and closes it. `bridgeSession` registers the replacement or declines after the teardown snapshot | `TestRunServeClearSuccessClosesOldStreamAndInstallsPreparedIdentity`, `TestServeShutdownAndClearPublishOneClosedBoundaryForOldIdentity`, `TestServeClearWaitsForOldSessionEndBeforeSwappingIdentity`, `TestServeClosesAReplacementInstalledDuringShutdown`, `TestServeStartsNoBridgeOnceTeardownHasSnapshotItsDrains`, `TestRunServeClearPicksANewSessionIDForItsScratch`, `TestClearSeedsTheReplacementEnvelopeBeforeItsBridgeRuns`, `TestServeClearServesAboveTheReplacedGeneration`, `TestRunServeClearKeepsTheWorktreeLane`, `TestRunServeClearKeepsTheDirectoryInTheLane`, `TestRunServeClearHoldsAutomaticInputAdmission`, `TestRunServeResumedReplacementServesTheConversationItTookOver`, `TestRunServeEveryClearKeepsItsSessionInTheConversation`, `TestRunServeResumedSessionTakesTheConversationBack`, `TestRunServeRetrySafeQueueUsesReplacementAfterClear`, `TestServeIdleTimeoutSetRevertsDeadlineWhenClearSwapsOwnership`, `TestServeRetirementClaimRevalidatesOwnershipAfterClear`, `TestSessionActivityServeAliasReadFencedAcrossClear`, `TestSessionActivityServeAliasSubscribersFollowClear`, `TestWorkspaceIdentityClearKeepsReferenceAndChangesInstance`, `TestResumeThenClearKeepsSessionLaunchChoices`, `TestLegacyClearKeepsTheConversationRefAcrossRestart`, `TestThreadClear_PreservesPredecessorWorkspaceAndCopiesCodeModeConfig`, `TestRunServeClearSessionInheritsTheShutdownLifetime`, `TestRunServeCompactionGoesOnAfterItsAnswer`, `TestServeInstallsTheRootsSubagentTallyAndFollowsClear`, `TestServeAskFenceBootInitializedBeforeIdentityProjection` |

The closure has thirteen `return` statements and no `goto` labels; the table has
one row per exit in code order (twelve before the swap, one after it).

## Exits without a test

Six of the thirteen exits have no test:

- exit 1: retirement admission refuses the clear (`BeginMutation`);
- exit 3: the worktree lane stat fails;
- exit 4: the worktree lane path is not a directory;
- exit 7: boot generations cannot be advanced (`NextBootGeneration`);
- exit 9: the managed worktree lane cannot be transferred (`TransferWorktreeLaneTo`);
- exit 10: the replacement's workspace-ref initial write fails (`SetWorkspaceRef`).

No `cmd/evener` test drives these failures through this closure; the underlying
boot-generation, lane-transfer and workspace-ref helpers have direct
agent-package tests.

## Making the closure a named method

A named method is worth extracting only where it makes the identity handoff and
cleanup clearer: the preparation exits share an admission lease, a fresh
environment and an ordered undo path, while the swap and post-swap shutdown
handling form a separate contract that must stay infallible. A method should not
hide which effects survive each exit. The run path's direct session close and
the daemon's live-owner replacement remain separate; a daemon-side method does
not take over or unify the run path.
