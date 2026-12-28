# Daemon thread/clear replacement

A daemon started with `evener serve` owns one live session. `bindServerCallbacks`
registers a callback for `thread/clear` that prepares a replacement session on a
fresh execution environment and, once every fallible step has passed, swaps the
live session, the AppWire identity and the thread history in one projection
commit. The old session closes after the swap unless shutdown has claimed it, in
which case it closes before the swap. `bridge.bridgeSession` registers the
replacement or declines after the teardown snapshot.

The daemon path differs from the one-shot run path on purpose. `evener run`
builds one session and closes it directly when the run ends; it has no live
owner and no thread/clear replacement. `evener serve` hands its session to the
live owner, and this closure is the daemon's path for replacing that owner's
session. The two launch paths stay separate.

## Exit map

Every exit after exit 1 holds the retirement admission lease taken by
`BeginMutation` and releases it through a deferred call, so `releaseAdmission`
runs last: after the row's cleanup on exits 2-12, and after `bridgeSession`
returns on exit 13. `Swap` records whether the live session and AppWire identity
already name the old session (`before`) or the replacement (`after`).
`Close replacement` is `newSess.Close()` (session teardown: environment cleanup,
transcript and hooks closed, scratch lease released; a named scratch is kept).
Any metadata and transcript already written remain on disk under the
replacement's session ID. `abandon` is `abandonReplacement`: when
`TransferWorktreeLaneTo` moves a managed lane marker, it attempts a best-effort
undo of that transfer (the undo returns without effect when its cleanup run
fails and ignores the marker rewrite error); it writes an empty workspace ref
(setting `live.claimLeft` and logging when that write fails), then closes the
replacement. When shutdown has claimed the predecessor,
`closeSupersededSession(oldSess, true)` and the old-bridge drain complete before
`updateIdentity` and the swap; otherwise `closeSupersededSession(oldSess, false)`
runs after the swap and before `transitionMu` unlocks. Only registered daemons
have rendezvous entries. With a configured hub token, the daemon can still
serve if registration fails. `UpdateIdentity` returns nil without writing when
unregistered, but returns an error for a removed registration.

| # | Trigger | Swap | Effects already kept | Cleanup | Tests |
| --- | --- | --- | --- | --- | --- |
| 1 | `BeginMutation(oldSess.ID(), "admission")` fails because retirement is preparing or retiring | before | No replacement session was built and no state changed; the closure has read the live session and its ID | None; no lease was taken | no test |
| 2 | `oldSess.RefuseClearWithUnreadPeerMessage()` fails | before | None | Admission lease released last | `TestRunServeClearRefusesAnUnreadPeerMessage` |
| 3 | Worktree lane `os.Stat(lane)` fails | before | None; old session, lane and identity are untouched | Admission lease released last | no test |
| 4 | Worktree lane path is not a directory | before | None; old session, lane and identity are untouched | Admission lease released last | no test |
| 5 | `deps.provisionSandbox` fails | before | No session or identity was installed; old session stays current. Provisioning names the session's scratch directory before enabling the sandbox; a named scratch directory may remain with its lease released | Admission lease released last; no explicit environment cleanup in the closure; when `EnableSandbox` fails after minting a scratch, `scratch.End()` keeps a named scratch and releases its lease | `TestServeClearProvisioningFailureKeepsOldIdentity` (injects failure before real provisioning) |
| 6 | `deps.newClearSession` fails | before | No session built; old session stays current | `clearEnv.Cleanup()`, then `clearEnv.DisposeSessionScratch()`; admission lease released last | `TestRunServeClearSessionFailureDisposesUnadoptedScratch` |
| 7 | `schema.NextBootGeneration` fails | before | The old session stays current. The closure builds the replacement and fresh environment but does not set the replacement's generation. The counter file may already hold the published but unconfirmed increment. | Close replacement; admission lease released last | no test |
| 8 | `deps.prepareAppIdentity` fails | before | Replacement built; durable boot-generation counter written and generation set on the replacement; old session stays current | Close replacement; admission lease released last | `TestRunServeClearFailureKeepsOldIdentity` (`preparation failure` subtest) |
| 9 | Managed worktree lane `oldSess.TransferWorktreeLaneTo(newSess.ID())` fails (only when a managed lane is present) | before | Replacement built with boot generation and prepared identity; no workspace-ref claim saved; for a managed lane when present, the lane marker is not moved | Close replacement; admission lease released last | no test |
| 10 | `newSess.SetWorkspaceRef(workspaceRef)` fails | before | Replacement built with boot generation and prepared identity; no workspace-ref claim saved. If a managed lane is present and the predecessor owns it, a successful transfer moves its marker to the replacement. Only that transfer has a best-effort undo, which may fail and leave the marker assigned to the replacement being closed. | `abandon` (best-effort lane undo, empty workspace-ref write or `live.claimLeft`, close replacement); admission lease released last | no test |
| 11 | Shutdown has claimed the old session, `closeSupersededSession(oldSess, true)` runs, and `bridge.waitForSessionBridgeDrain(oldSess.ID())` returns false at the deadline | before | Predecessor closed at the shutdown boundary with its environment cleaned up and the old-bridge drain timed out before the swap; replacement built, with a lane marker moved when a managed lane is present and the predecessor owns it, and workspace-ref claim; live session and AppWire identity still name the old (closed) session; when registered, the rendezvous entry still names it | Unlock `transitionMu`; `abandon`; admission lease released last; old bridge left to shutdown teardown | `TestServeClearAbortsWhenShutdownOwnedSessionDrainExpires` |
| 12 | `deps.updateIdentity` fails | before | Replacement fully prepared (boot generation, prepared identity, a lane marker moved when a managed lane is present and the predecessor owns it, workspace-ref claim saved). If shutdown had claimed the old session, the predecessor was closed at the shutdown boundary and its bridge drained before this attempt. The live session and AppWire identity still name the old session; when registered, the rendezvous entry still names it (`UpdateIdentity` persists before adopting; a removed registration errors, an unregistered one returns nil before writing) | Unlock `transitionMu`; `abandon` (best-effort undo of a successful lane transfer, which can leave the marker assigned to the replacement being closed); admission lease released last | `TestRunServeClearFailureKeepsOldIdentity` (`rendezvous failure` subtest), `TestRunServeFailedClearWithdrawsItsClaimOnceTheDiskAllows`, `TestRunServeFailedClearLeavesTheConversationToTheOldSession` |
| 13 | All fallible steps passed; the `ReplaceAppIdentity` callback installs the replacement and the closure returns nil | after | Replacement is live with swapped live session and AppWire identity, history, working dir, boot generation and refreshed envelope; retirement controller re-attached (failure logged only) and `root_published` observed; when registered, the rendezvous entry names the replacement. If shutdown had claimed the predecessor, it was closed at the shutdown boundary and drained before `updateIdentity` and the swap; otherwise it is closed after the swap with `CloseWithReason("clear")` before `transitionMu` unlocks | Old environment cleaned up by the predecessor close. Unlock `transitionMu`; if `live.shutdownClosed()` is true after the swap, `newSess.Close()` runs before `bridge.bridgeSession`; when the shutdown pass has yet to run, the callback leaves the replacement open, and the eventual shutdown pass closes whichever session is current then. `bridge.bridgeSession` registers the replacement or declines after the teardown snapshot; `releaseAdmission` runs last, after `bridgeSession` returns | `TestRunServeClearSuccessClosesOldStreamAndInstallsPreparedIdentity`, `TestServeShutdownAndClearPublishOneClosedBoundaryForOldIdentity`, `TestServeClearWaitsForOldSessionEndBeforeSwappingIdentity`, `TestServeClosesAReplacementInstalledDuringShutdown`, `TestServeStartsNoBridgeOnceTeardownHasSnapshotItsDrains`, `TestRunServeClearPicksANewSessionIDForItsScratch`, `TestClearSeedsTheReplacementEnvelopeBeforeItsBridgeRuns`, `TestServeClearServesAboveTheReplacedGeneration`, `TestRunServeClearKeepsTheWorktreeLane`, `TestRunServeClearKeepsTheDirectoryInTheLane`, `TestRunServeClearHoldsAutomaticInputAdmission`, `TestRunServeResumedReplacementServesTheConversationItTookOver`, `TestRunServeEveryClearKeepsItsSessionInTheConversation`, `TestRunServeResumedSessionTakesTheConversationBack`, `TestRunServeRetrySafeQueueUsesReplacementAfterClear`, `TestServeIdleTimeoutSetRevertsDeadlineWhenClearSwapsOwnership`, `TestServeRetirementClaimRevalidatesOwnershipAfterClear`, `TestSessionActivityServeAliasReadFencedAcrossClear`, `TestSessionActivityServeAliasSubscribersFollowClear`, `TestWorkspaceIdentityClearKeepsReferenceAndChangesInstance`, `TestResumeThenClearKeepsSessionLaunchChoices`, `TestLegacyClearKeepsTheConversationRefAcrossRestart`, `TestThreadClear_PreservesPredecessorWorkspaceAndCopiesCodeModeConfig`, `TestRunServeClearSessionInheritsTheShutdownLifetime`, `TestRunServeCompactionGoesOnAfterItsAnswer`, `TestServeInstallsTheRootsSubagentTallyAndFollowsClear`, `TestServeAskFenceBootInitializedBeforeIdentityProjection` |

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
