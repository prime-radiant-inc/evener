// threads.ts tracks the ThreadModel for every ref currently open in a pane,
// refcounted across panes sharing the same ref, and routes live wire
// notifications into the reducer for whichever tracked model(s) they target.
// It rides the single AppwireClientLike connection.ts wires via
// connectionStore.getState().connect(client) — this store has no
// connect() of its own — and reactively re-attaches its onNotification/onReady
// handlers to whatever client connectionStore currently holds, via a
// connectionStore.subscribe() wired at module load (see rewireClient).

import type { AppwireClientLike, MethodName, MethodTypes, ThreadModel } from "@evener/appwire-client";
import {
  ClientNotReadyError,
  invalidateHistory,
  pruneBackgroundHistoryBodies,
  retireThreadSubscriptions,
  wireThreadSubscriptions,
} from "@evener/appwire-client";
import { canRemoveQueuedMessage } from "@evener/appwire-client/state/mutation";
import { useEffect, useMemo, useSyncExternalStore } from "react";
import { useStore } from "zustand";
import { useShallow } from "zustand/react/shallow";
import { createStore } from "zustand/vanilla";
import type { BodyHydrator } from "./bodyHydrator";
import { attachCacheChannel, resetCacheLifetimeForTests } from "./cacheLifetime";
import { connectedClientPort, connectionStore } from "./connection";
import { installEntryRouteHost, resetEntryTranscriptRoutesForTests } from "./entryTranscriptRoutes";
import type { MutationOutboxOptions, MutationOutboxRecord } from "./mutationOutbox";
import type { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import {
  outlineHydratorFor,
  resetOutlineTranscriptSyncForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import { createReadyGenerationCallback } from "./readyGenerationCallback";
import { ShardedMap, shardedMap } from "./shardedMap";
import {
  backgroundHeldRefs,
  backgroundLeaseSequence,
  canonicalThreadOwnerActive,
  clearFinalReleaseOwner,
  foregroundHolds,
  holdBackground,
  isFinalReleaseOwner,
  isMutationPinned,
  mutationPinnedRefs,
  nextBackgroundLeaseSequence,
  ownerGeneration,
  releaseBackground,
  resetThreadOwnersForTests,
  setFinalReleaseOwner,
} from "./threadOwners";
import { createThreadsCache } from "./threadsCache";
import {
  beginCanonicalThreadClaim,
  displayConfirmedLive,
  releaseCacheLifetime,
  releaseThreadSubscriptions,
} from "./threadsClaims";
import { createConsumedQueue } from "./threadsConsumedQueue";
import {
  invalidateGoalResponseFallback,
  invalidateNotesResponseFallback,
  resetControlStateForTests,
} from "./threadsControlState";
import { mapConflict } from "./threadsErrors";
import {
  type HydrationOwnerKind,
  isDiscardedReadResult,
  type PendingHydrationRetirementForTests,
  type PendingThreadHydration,
  setPendingHydrationRetirementObserver,
  setThreadRepairing,
  shownWithHeldBackRows,
} from "./threadsHydration";
import { createThreadsHydrationPublish } from "./threadsHydrationPublish";
import { createThreadsHydrationRead } from "./threadsHydrationRead";
import {
  deleteCacheLifetimeHeld,
  getInflightHydrates,
  getInflightWatchHydrates,
  getPendingThreadHydration,
  getPendingWatchedHydration,
  getResidencyIfCreated,
  getThreadReadSequence,
  getThreadsIndex,
  getTrackedHydrationCompletion,
  getWatchedThreadsIndex,
  getWatchGeneration,
  getWatchHydratedIncludeTurns,
  getWatchIncludeTurns,
  getWatchRefCount,
  hydrationIntentFor,
  hydrationOwnerActive,
  isHydrationStillLive,
  openOwnedHydration,
  pendingHydrationEntries,
  pinThreadMutationRef,
  registerHydrationSettlement,
  resetHydrationStateForTests,
  retireAllOwnedHydrations,
  retireOwnedCanonicalThreadIfUnowned,
  retireOwnedHydration,
  retirePendingHydrationByRef,
  retireTrackedHydrationRegistration,
  setWatchHydratedIncludeTurns,
  syncOwnedThreadSubscription,
  syncTranscriptResidencyOwners,
  watchRefEntries,
} from "./threadsHydrationState";
import { createThreadsNotifications } from "./threadsNotifications";
import {
  addDispatchableMutationRef,
  clearAcceptedCopyReplayKey,
  clearDaemonlessResends,
  clearDispatchableMutationRefs,
  deleteDispatchableRef,
  deleteFailedAcceptedCopyReplay,
  getMutationBroadcastChannelFactoryForTests,
  getMutationStateGeneration,
  getMutationRuntime as getStoredMutationRuntime,
  isDispatchableMutationRef,
  resetOutboxStateForTests,
  setDispatchReady,
  setMutationBroadcastChannelFactoryForTests,
  setMutationStorageForTestsInternal,
  subscribeHumanNoteAcknowledgements,
} from "./threadsOutboxState";
import {
  normalizeBackgroundHistoryBodies,
  putThreadModels as putThreadModelsInPeer,
  removeThreadModelIndex,
} from "./threadsPublication";
import { retryFailedAcceptedCopyReplay, runAcceptedCopyReplay, unwindStopCanceledRefresh } from "./threadsResync";
import type { BackgroundThreadLease, HydrationIntent, ThreadsStoreState } from "./threadsTypes";
import type { ReceivedTranscriptUpdate, TranscriptResidencySnapshot } from "./transcriptResidency";
import {
  advanceReadyEpoch,
  getReadyEpoch,
  getWiredClient,
  resetWiredClientForTests,
  setWiredClient,
  watchReadyGenerationRetirement,
} from "./wiredClient";

export { modelCatalogUpdatedHost } from "./threadsHydrationRead";
export type {
  BackgroundThreadLease,
  ComposerMutationRoute,
  DirectSendAdmission,
  ForkFromTurnOptions,
  InputAttachment,
  MutationPersistenceSnapshot,
  PromoteDisplayInput,
  RecordedElsewhereChange,
  ThreadsStoreState,
} from "./threadsTypes";

import { createThreadControlActions } from "./threadsControlActions";
import { createThreadsEnqueue } from "./threadsEnqueue";
import { createThreadLifecycleActions } from "./threadsLifecycleActions";
import { createThreadsOutboxRuntime } from "./threadsOutboxRuntime";
import { createThreadsRecovery } from "./threadsRecovery";
import { createThreadsResumeStop } from "./threadsResumeStop";

export { subscribeHumanNoteAcknowledgements };

const threadsTestResetListeners = new Set<() => void>();
let unwireNotification: (() => void) | null = null;
let unwireReady: (() => void) | null = null;
const readyGenerationCallback = createReadyGenerationCallback();

export function putThreadModel(ref: string, model: ThreadModel): void {
  putThreadModels(ref, model, undefined);
}

function putWatchedThreadModel(ref: string, model: ThreadModel): void {
  putThreadModels(ref, undefined, model);
}

function putThreadModels(
  ref: string,
  threadModel: ThreadModel | undefined,
  watchedModel: ThreadModel | undefined,
): void {
  putThreadModelsInPeer(
    threadsStore,
    getThreadsIndex(),
    getWatchedThreadsIndex(),
    ref,
    threadModel,
    watchedModel,
    outboxRuntime.discardSupersededInstanceCanceled,
  );
}

function removeThreadModel(ref: string): void {
  deleteCacheLifetimeHeld(ref);
  const removed = threadsStore.getState().threads.get(ref);
  if (removed) removeThreadModelIndex(getThreadsIndex(), removed);
  threadsStore.setState((s) => {
    if (!s.cacheLifetimes.has(ref)) return s;
    return { cacheLifetimes: releaseCacheLifetime(s.cacheLifetimes, ref) };
  });
  threadsStore.setState((s) => {
    if (!s.threads.has(ref) && !s.frameTimes.has(ref) && !s.deletedRefs.has(ref)) return s;
    const nextThreads = shardedMap(s.threads).without(ref);
    const nextFrameTimes = new Map(s.frameTimes);
    nextFrameTimes.delete(ref);
    const nextDeletedRefs = new Set(s.deletedRefs);
    nextDeletedRefs.delete(ref);
    return {
      threads: nextThreads,
      frameTimes: nextFrameTimes,
      deletedRefs: nextDeletedRefs,
    };
  });
}

function removeWatchedThreadModel(ref: string): void {
  const removed = threadsStore.getState().watchedThreads.get(ref);
  if (removed) removeThreadModelIndex(getWatchedThreadsIndex(), removed);
  threadsStore.setState((s) => {
    if (!s.watchedThreads.has(ref)) return s;
    return { watchedThreads: shardedMap(s.watchedThreads).without(ref) };
  });
}

export function registerThreadsTestReset(listener: () => void): () => void {
  threadsTestResetListeners.add(listener);
  return () => {
    threadsTestResetListeners.delete(listener);
  };
}

// The reactive form of threadsRecovery's retryBlockedForTarget for a component rendering a
// row's Retry affordance: subscribes to exactly that function's inputs (the
// target's status type, its mutation authority, its restart obligation, its
// storage-blocked fence) and nothing else, so a row re-renders precisely
// when its own verdict flips.
export function useRetryBlockedForTarget(targetRef: string): boolean {
  const statusType = useThreadsStore((s) => s.threads.get(targetRef)?.status.type);
  const hasMutationAuthority = useThreadsStore((s) => s.mutationAuthorityRefs.has(targetRef));
  const restartObligated = useThreadsStore((s) => s.restartBlockingObligations.has(targetRef));
  const storageBlocked = useThreadsStore((s) => s.mutationReconciliationStorageBlocked.has(targetRef));
  return retryBlockedBySnapshot(statusType, hasMutationAuthority, restartObligated) || storageBlocked;
}

export function useEditableQueuedMutationEntries(ref: string): MutationOutboxRecord[] {
  const projection = recovery.queuedMutationProjection;
  if (!projection) throw new Error("Queued mutation projection is not installed");
  const outbox = useSyncExternalStore(projection.subscribe, projection.getOutbox, projection.getOutbox);
  useEffect(() => {
    void projection.refresh(ref);
  }, [ref]);
  // Include removable controls so the strip can offer Remove without Edit,
  // and match a retargeted resend's displayed ref: the row targets the
  // destination a peer retargeted to while the pane that authored it stays
  // its displayedRef (records.ts' own field contract), so the author keeps
  // seeing the waiting row - the same association canceledEntries,
  // recoveryEntries and the blocked message rows already carry. Presentation
  // ownership only; submission routing reads the pending projection, never
  // this selector.
  return useMemo(
    () =>
      [...outbox.values()].filter(
        (record) => (record.targetRef === ref || record.displayedRef === ref) && canRemoveQueuedMessage(record),
      ),
    [outbox, ref],
  );
}

export function setMutationStorageForTests(storage: MutationOutboxIndexedDB): void {
  if (getStoredMutationRuntime())
    throw new Error("setMutationStorageForTests must run before the mutation runtime starts");
  setMutationStorageForTestsInternal(storage);
}

function clearThreadRepairingIfUnowned(ref: string): void {
  if (canonicalThreadOwnerActive(ref)) return;
  if (getWatchRefCount(ref) > 0) return;
  setThreadRepairing(threadsStore, ref, false);
}

// The pending-turns projection's synchronous view of a ref's durable outbox,
// published by pendingTurnsStore.ts at its own module load. Deliberately NOT

export function observePendingHydrationRetirementsForTests(
  observer: PendingHydrationRetirementForTests | undefined,
): () => void {
  return setPendingHydrationRetirementObserver(observer);
}

// Test-only: the mutation runtime's outbox broadcasts its cross-tab wakeups on
// the channel this factory returns, so a store test can install a recording
// channel and assert a retire that removed rows announced to sibling tabs.
export function installMutationBroadcastChannelForTests(
  create: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined,
): () => void {
  const previous = getMutationBroadcastChannelFactoryForTests();
  setMutationBroadcastChannelFactoryForTests(create);
  return () => {
    setMutationBroadcastChannelFactoryForTests(previous);
  };
}

function storeWatchedModel(ref: string, model: ThreadModel, includeTurns: boolean, generation: number): void {
  if (getWatchRefCount(ref) <= 0) return;
  if (getWatchGeneration(ref) !== generation) return;
  const hydratedRich = getWatchHydratedIncludeTurns(ref);
  if (!includeTurns && hydratedRich) return;
  setWatchHydratedIncludeTurns(ref, hydratedRich || includeTurns);
  invalidateGoalResponseFallback(ref);
  invalidateNotesResponseFallback(ref);
  putWatchedThreadModel(ref, !includeTurns ? pruneBackgroundHistoryBodies(model) : model);
}

function scheduleOwnedHydrationRetry(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void {
  if ((kind === "watched" ? getPendingWatchedHydration(ref) : getPendingThreadHydration(ref)) !== pending) return;
  const { threads, watchedThreads } = threadsStore.getState();
  const shown = (kind === "watched" ? watchedThreads : threads).get(ref);
  const kept = shown && shownWithHeldBackRows(shown, ref, pending, normalizeBackgroundHistoryBodies);
  if (kept && kept !== shown) (kind === "watched" ? putWatchedThreadModel : putThreadModel)(ref, kept);
  retirePendingHydrationByRef(kind, ref, pending);
  if (threadsStore.getState().deletedRefs.has(ref)) {
    retireOwnedHydration(kind, ref);
    return;
  }
  const client = pending.client;
  const epoch = pending.epoch;
  if (getWiredClient() !== client || getReadyEpoch() !== epoch) return;
  if (!hydrationOwnerActive(kind, ref)) return;
  const owned = openOwnedHydration(kind, ref);
  if (owned.cancelRetry) return;
  if (client.state !== "ready") return;
  owned.retryAttempt += 1;
  owned.cancelRetry = resumeStop.hydrationRetryScheduler(owned.retryAttempt, () => {
    if (!isHydrationStillLive(kind, ref, owned)) return;
    owned.cancelRetry = null;
    if ((kind === "watched" ? getPendingWatchedHydration(ref) : getPendingThreadHydration(ref)) !== undefined) return;
    const retried =
      kind === "watched" ? retryWatchedHydration(client, epoch, ref) : retryTrackedHydration(client, epoch, ref);
    void retried.catch(() => {});
  });
}

async function retryTrackedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void> {
  deleteDispatchableRef(ref);
  await refreshTrackedThread(client, epoch, ref, true, { intent: hydrationIntentFor(ref) });
  const runtime = getMutationRuntime();
  if (!runtime || getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
  if (isDispatchableMutationRef(ref)) scheduleMutationDispatch(runtime, [ref]);
}

async function retryWatchedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void> {
  await refreshWatchedThread(client, epoch, ref, true);
}

function rearmRestartBlockingObligation(ref: string): void {
  threadsStore.setState((state) => ({
    restartBlockingObligations: new Map(state.restartBlockingObligations).set(ref, Symbol()),
  }));
}

interface TrackedRefreshOptions {
  /** Rethrow a failed read instead of leaving recovery to the owned retry. */
  reportFailure?: boolean;
  beforePublish?: () => void;
  reopenOnlyClientMutationId?: string;
  /** The hub refused the held older cursor, so the read must bring a new one. */
  renewsOlderCursor?: boolean;
  intent?: HydrationIntent;
  /** False when the caller already holds a wider completion registration. */
  registerCompletion?: boolean;
  /** Runs when a published model is also current mutation authority. */
  onAuthoritativePublished?: (model: ThreadModel) => void;
  /** Schedule through the transcript-residency scheduler even for a foreground-intent read. */
  paced?: boolean;
  /** A scheduled foreground recovery a cold pane claim can join as its own. */
  adoptable?: boolean;
}

async function refreshTrackedThread(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
  options: TrackedRefreshOptions = {},
): Promise<number | undefined> {
  // The scheduler can join an existing repository end read. Apply the same
  // owner fence as refreshTrackedThreadNow before joining, so a released ref
  // cannot carry that retired read's rejection into the reconnect callback.
  if (!canonicalThreadOwnerActive(ref)) return undefined;
  const intent = options.intent ?? "foreground";
  if (intent !== "background" && !options.paced)
    return refreshTrackedThreadNow(client, epoch, ref, targetedResync, options);
  let attempt: number | undefined;
  const residency = transcriptResidency();
  residency.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
  await residency.scheduleHydration(
    ref,
    intent === "background" ? "background" : "foreground",
    async (signal, scheduledIntent) => {
      attempt = await refreshTrackedThreadNow(
        client,
        epoch,
        ref,
        targetedResync,
        { ...options, intent: scheduledIntent, ...(scheduledIntent === "foreground" ? { adoptable: true } : {}) },
        signal,
      );
    },
    // Recovery needs a fresh read, even when its pending publication claim was
    // retired before the scheduler's issued predecessor has settled.
    targetedResync ? "replace" : "join",
  );
  return attempt;
}

async function refreshTrackedThreadNow(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
  options: TrackedRefreshOptions = {},
  signal?: AbortSignal,
): Promise<number | undefined> {
  const {
    reportFailure = false,
    beforePublish,
    reopenOnlyClientMutationId,
    renewsOlderCursor,
    intent = "foreground",
  } = options;
  const registerCompletion = options.registerCompletion ?? true;
  // Returns the tracked-hydration attempt this refresh began, or undefined
  // when it never began one (an unowned ref, or an in-flight non-targeted
  // predecessor): refreshThread's tail recheck passes that attempt to
  // unwindStopCanceledRefresh, whose currency check needs to know which
  // attempt a cancellation belongs to.
  if (!canonicalThreadOwnerActive(ref)) return undefined;
  // A durably deleted ref is terminal for this tab (see the `deletedRefs`
  // field doc): no cached open, read, or retry may repopulate it.
  if (threadsStore.getState().deletedRefs.has(ref)) return undefined;
  const previous = getPendingThreadHydration(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return undefined;
  const existing = threadsStore.getState().threads.get(ref);
  const pending = beginThreadHydration(ref, client, existing, epoch);
  const retirePending = () => retirePendingHydration("thread", ref, pending);
  signal?.addEventListener("abort", retirePending, { once: true });
  const mutationStateGeneration = getMutationStateGeneration(ref);
  // No pre-check here: pending.client is this `client` and pending.epoch is this
  // `epoch`, so publishThreadHydration re-decides exactly the same thing one
  // frame later, and returning null from there reconciles nothing either. The
  // gate lives in one place.
  const hydration = readThreadHydration(client, ref, Date.now(), pending, {
    kind: "thread",
    signal,
    renewsOlderCursor,
  }).then((result) => {
    if (signal?.aborted) return null;
    // Evaluated synchronously immediately before publication, with no await in
    // between: a canceled read never reaches putThreadModel, the
    // mutation-authority publication, or capture of the current Stop obligation.
    try {
      beforePublish?.();
    } catch (error) {
      // A Stop that lands while the refreshed read is still in flight cancels
      // HERE, before publication: the rejection propagates out of this
      // refresh's await and back through refreshThread's, so it never reaches
      // the tail recheck whose catch carried the unwind before. This
      // evaluation must unwind the canceled refresh itself, or the state
      // recovery banked before it - the open dispatch gate, the cleared
      // restart-blocking obligation - stays standing for the outbox's own
      // later discovery scan to dispatch against despite the acknowledged
      // Stop. The unwind carries this attempt so only the ref's newest
      // hydration performs it: a superseded read's late cancellation is
      // still its caller's honest rejection, but it banked nothing, and the
      // newer attempt owns the ref's convergence from fresh state.
      unwindStopCanceledRefresh(ref, pending.attempt, rearmRestartBlockingObligation);
      throw error;
    }
    if (isDiscardedReadResult(pending, result.model)) return pending.baseModel ?? null;
    return publishAndReconcileThreadHydration(
      ref,
      pending,
      result,
      reopenOnlyClientMutationId,
      intent === "background" && foregroundHolds(ref) > 0 ? "foreground" : intent,
      options.onAuthoritativePublished,
      mutationStateGeneration,
    );
  });
  if (registerCompletion) registerHydrationSettlement(ref, hydration);
  const hasPublishedModel = displayConfirmedLive(threadsStore.getState().threads.get(ref));
  // A failed targeted predecessor may already have removed `previous`.
  // Keep the newest targeted read adoptable by the still-active initial
  // caller until a sufficient model has actually published.
  const trackForActiveLifecycle =
    !hasPublishedModel &&
    (previous !== undefined || targetedResync || intent === "background" || options.adoptable === true);
  if (trackForActiveLifecycle) {
    getInflightHydrates().start(ref, hydration, client, epoch);
  }
  try {
    const model = await hydration;
    if (model && intent === "foreground" && isMutationPinned(ref)) {
      addDispatchableMutationRef(ref);
      if (!targetedResync && client === getWiredClient() && epoch === getReadyEpoch())
        wakeForegroundDuringRecovery(ref);
    }
  } catch (error) {
    if (reportFailure) throw error;
  } finally {
    signal?.removeEventListener("abort", retirePending);
    retirePendingHydration("thread", ref, pending);
  }
  return pending.attempt;
}

async function refreshWatchedThread(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
): Promise<void> {
  if (getWatchRefCount(ref) <= 0) return;
  const generation = getWatchGeneration(ref);
  const previous = getPendingWatchedHydration(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return;
  const includeTurns = getWatchIncludeTurns(ref);
  const pending = beginWatchedHydration(
    ref,
    client,
    threadsStore.getState().watchedThreads.get(ref),
    epoch,
    includeTurns,
  );
  const hydration = readThreadHydration(client, ref, Date.now(), pending, { kind: "watched", includeTurns }).then(
    ({ model, sourceBootGeneration }) =>
      isDiscardedReadResult(pending, model)
        ? (pending.baseModel ?? null)
        : publishWatchedHydration(ref, pending, model, includeTurns, generation, sourceBootGeneration),
  );
  const hasPublishedModel = threadsStore.getState().watchedThreads.has(ref);
  const hasSufficientPublishedModel = hasPublishedModel && (!includeTurns || getWatchHydratedIncludeTurns(ref));
  const trackForActiveLifecycle =
    (previous !== undefined && !hasPublishedModel) || (targetedResync && !hasSufficientPublishedModel);
  if (trackForActiveLifecycle) {
    getInflightWatchHydrates().start(ref, hydration, client, epoch, includeTurns);
  }
  try {
    await hydration;
  } catch {
    // Same rationale as the real-pane path above.
  } finally {
    retirePendingHydration("watched", ref, pending);
  }
}

// handleReady re-subscribes every currently-tracked ref by default, or only
// targetRef when a relay-recovery hint names one thread. Either path subscribes
// additively and replaces its model wholesale from the fresh snapshot
// (hydrateThread) — snapshot recovery for notifications the old relay missed.
// The full-set path fires on every client.onReady transition into "ready",
// including the very first — a no-op in practice, since nothing is tracked
// yet that early in the app's lifecycle — and every reconnect after it. Also
// called directly (not via onReady) from rewireClient below, for the case
// where a client swap lands on a client that is ALREADY ready — onReady only
// fires on a FUTURE transition, never retroactively for a client that
// reached "ready" before this store ever subscribed to it (see
// rewireClient's own comment).
async function handleReady(
  client: AppwireClientLike,
  epoch: number,
  targetRef?: string,
  // The targeted tail dispatches every dispatchable record of the target in
  // FIFO order, which is right when the caller is user intent on that session.
  // A caller that must not do that - a background note save, which must not
  // submit other pending mutations for the session - passes
  // `suppressTargetDispatch`; `false` suppresses the schedule. Evaluated
  // synchronously at the scheduling point, after every await.
  // `reopenOnlyClientMutationId` narrows the reconciliation's reopen to the
  // one record for the same caller: a background note retry must not return an
  // unrelated blocked row to submitting (#1716).
  options?: {
    suppressTargetDispatch?: () => boolean;
    reopenOnlyClientMutationId?: string;
    replayAcceptedCopies?: boolean;
    /** Shared across a discovered-ref fan-out so the outer replay sees them. */
    authoritativePublishedRefs?: Set<string>;
    /** The caller's outer replay pass covers this ref. */
    deferReplay?: boolean;
    /** Discovery permission to pace a targeted read when no pane holds it. */
    paced?: boolean;
  },
): Promise<void> {
  const targetedResync = targetRef !== undefined;
  if (targetRef) deleteDispatchableRef(targetRef);
  else clearDaemonlessResends();
  const runtime = getMutationRuntime();
  const discoveredPinnedRefs =
    runtime && !targetedResync
      ? runtime.start.then(() => runtime.storage.listTargetRefs()).catch(() => [] as string[])
      : Promise.resolve<string[]>([]);
  const pendingThreadRefs = pendingHydrationEntries("thread").map(([ref]) => ref);
  const refs = new Set<string>(
    targetRef ? [targetRef] : [...pendingThreadRefs, ...backgroundHeldRefs(), ...mutationPinnedRefs()],
  );
  if (!targetRef) {
    for (const [ref, model] of threadsStore.getState().threads) {
      if (displayConfirmedLive(model) || (canonicalThreadOwnerActive(ref) && model.history?.failed !== undefined)) {
        refs.add(ref);
      }
    }
  }
  const watchRefs = targetRef ? new Set([targetRef]) : new Set(watchRefEntries().map(([ref]) => ref));
  const authoritativePublishedRefs = options?.authoritativePublishedRefs ?? new Set<string>();
  const paceRef = (ref: string) => foregroundHolds(ref) === 0 && (!targetedResync || options?.paced === true);
  await Promise.all([
    ...Array.from(refs, (ref) =>
      refreshTrackedThread(client, epoch, ref, targetedResync, {
        reopenOnlyClientMutationId: options?.reopenOnlyClientMutationId,
        intent: hydrationIntentFor(ref),
        paced: paceRef(ref),
        onAuthoritativePublished: () => {
          authoritativePublishedRefs.add(ref);
        },
      }),
    ),
    ...Array.from(watchRefs, (ref) => refreshWatchedThread(client, epoch, ref, targetedResync)),
  ]);

  if (
    !isCurrentMutationRuntime(runtime) ||
    getWiredClient() !== client ||
    getReadyEpoch() !== epoch ||
    client.state !== "ready"
  )
    return;
  const replayRefs = new Set(refs);
  if (!targetedResync) {
    const alreadyHydrated = new Set(refs);
    const discovered = await discoveredPinnedRefs;
    // A pin is a fact about this runtime's storage, while rejoining is a fact
    // about this connection generation. This scan is a real IndexedDB read,
    // so reset or reconnect can land inside it; re-check both owners before
    // mutating the shared pin set or putting reads on the wire.
    if (!isCurrentMutationRuntime(runtime)) return;
    for (const ref of discovered) pinThreadMutationRef(ref, (r) => syncTranscriptResidencyOwners(threadsStore, r));
    for (const ref of discovered) replayRefs.add(ref);
    if (getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
    await Promise.all(
      discovered
        .filter((ref) => !alreadyHydrated.has(ref))
        .map((ref) =>
          handleReady(client, epoch, ref, {
            authoritativePublishedRefs,
            deferReplay: true,
            paced: true,
          }),
        ),
    );
    if (
      !isCurrentMutationRuntime(runtime) ||
      getWiredClient() !== client ||
      getReadyEpoch() !== epoch ||
      client.state !== "ready"
    )
      return;
  }
  if (!targetedResync) {
    setDispatchReady(client, epoch);
    await runtime.outbox.connectionReady();
    if (options?.replayAcceptedCopies) {
      for (const ref of replayRefs) {
        deleteFailedAcceptedCopyReplay(ref);
        if (authoritativePublishedRefs.has(ref)) {
          acceptedCopyReplayRefs.add(ref);
          runAcceptedCopyReplay(runtime, ref, false, isCurrentMutationRuntime);
          continue;
        }
        runAcceptedCopyReplay(runtime, ref, true, isCurrentMutationRuntime);
      }
    }
  } else if (targetRef && isDispatchableMutationRef(targetRef) && (options?.suppressTargetDispatch?.() ?? true)) {
    scheduleMutationDispatch(runtime, [targetRef]);
  }
  if (!targetedResync || !targetRef || options?.deferReplay === true) return;
  const authoritative = authoritativePublishedRefs.has(targetRef);
  if (authoritative && acceptedCopyReplayRefs.has(targetRef)) {
    acceptedCopyReplayRefs.delete(targetRef);
    runAcceptedCopyReplay(runtime, targetRef, false, isCurrentMutationRuntime);
  } else {
    retryFailedAcceptedCopyReplay(runtime, targetRef, authoritative, isCurrentMutationRuntime);
  }
}

function teardownWiring(): void {
  const outgoingClient = getWiredClient();
  const epoch = advanceReadyEpoch();
  getResidencyIfCreated()?.connection(epoch, false);
  threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
  releaseThreadSubscriptions();
  if (outgoingClient) retireThreadSubscriptions(outgoingClient);
  retireAllOwnedHydrations();
  setDispatchReady(null, -1);
  clearDispatchableMutationRefs();
  consumedQueueRows.clear();
  unwireNotification?.();
  unwireNotification = null;
  unwireReady?.();
  unwireReady = null;
}

function rewireClient(client: AppwireClientLike): void {
  if (client === getWiredClient()) return;
  teardownWiring();
  setWiredClient(client);
  wireThreadSubscriptions(client);
  unwireNotification = client.onNotification(handleNotification);
  unwireReady = client.onReady(
    readyGenerationCallback(client, getWiredClient, () => {
      const epoch = advanceReadyEpoch();
      const replayAcceptedCopies = consumedQueue.replayAcceptedCopiesOnReady;
      consumedQueue.replayAcceptedCopiesOnReady = false;
      getResidencyIfCreated()?.connection(epoch, true);
      threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
      retireAllOwnedHydrations();
      setDispatchReady(null, -1);
      clearDispatchableMutationRefs();
      invalidateHeldHistoriesForReconnect();
      void handleReady(client, getReadyEpoch(), undefined, { replayAcceptedCopies });
    }),
  );
  if (client.state === "ready") {
    const replayAcceptedCopies = consumedQueue.replayAcceptedCopiesOnReady;
    consumedQueue.replayAcceptedCopiesOnReady = false;
    getResidencyIfCreated()?.connection(getReadyEpoch(), true);
    invalidateHeldHistoriesForReconnect();
    void handleReady(client, getReadyEpoch(), undefined, { replayAcceptedCopies });
  }
}

// detachClient tears the wiring down when connectionStore loses its client
// (state.client === null — a disconnect or reset). Without it wiredClient
// keeps pointing at the last client and its onNotification/onReady handlers
// stay registered, so a detached client that later reaches "ready" still
// passes readyGenerationCallback's currentClient() guard (which reads
// wiredClient) and runs handleReady for a connection this store no longer
// holds (issue #1749).
function detachClient(): void {
  teardownWiring();
  setWiredClient(null);
}

// A new connection (a reconnect, or a swapped-in client that is already
// ready) cannot be trusted to tell a live merge from a replace by identity
// alone: the daemon it lands on can report the very same boot generation,
// epoch and incarnation the client already held, even though entries were
// missed over the gap (task-15-report.md's "Live-merge gap" concern). Every
// v6 model this store still holds is therefore marked invalid before the
// reconnect's re-read goes out, so that read always replaces whole history
// rather than merging by version. A no-op the first time a client ever
// connects: nothing is tracked yet.
//
// The same connection change also invalidates the resumeOnlyFoldable bit: it
// is the PREVIOUS connection's answer (applyThreadResumeRequirement stamped it
// on a snapshot that connection produced), and the hub's connection-recovery
// fence can refuse a folded turn/start on the new connection. Clearing it here
// - the store's single connection-generation hook - is what keeps a send from
// folding from a bit the current connection has not re-stamped; a fresh read
// on the current connection restores folding.
function invalidateHeldHistoriesForReconnect(): void {
  const { threads, watchedThreads } = threadsStore.getState();
  for (const [ref, model] of threads) {
    if (!displayConfirmedLive(model)) continue;
    const next = invalidateResumeOnlyForReconnect(model.history ? invalidateHistory(model) : model);
    if (next !== model) putThreadModel(ref, next);
  }
  for (const [ref, model] of watchedThreads) {
    const next = invalidateResumeOnlyForReconnect(model.history ? invalidateHistory(model) : model);
    if (next !== model) putWatchedThreadModel(ref, next);
  }
}

// Clears the retained resumeOnlyFoldable bit: the outgoing connection's answer
// on a reconnect, and the shut-down snapshot a status fold ended. A model with
// an absent or already-false bit is returned in place, so neither caller writes
// for the sessions that were not foldable.
function invalidateResumeOnlyForReconnect(model: ThreadModel): ThreadModel {
  return model.resumeOnlyFoldable === true ? { ...model, resumeOnlyFoldable: false } : model;
}

// requireClient reads the client connection.ts wired via
// connectionStore.getState().connect(client) — threads.ts has no
// connect() of its own in the locked interface, so it rides connection.ts's
// single wiring point. The one thing that is threads-specific is the
// defensive rewireClient() call (see above), so it takes only the shared
// resolver and routes every client read through this rewire-aware wrapper -
// nothing here hands out a bare port whose request/onNotification would
// silently skip the rewire.
const { requireClient: resolveCurrentClient } = connectedClientPort("threads");
function requireClient(): AppwireClientLike {
  const client = resolveCurrentClient();
  rewireClient(client);
  return client;
}

// Fork requests whose answer never came, for the life of this page. Pressing
// the same fork again asks for the session the hub may already have made.

async function requestMappingConflict<M extends MethodName>(
  method: M,
  params: MethodTypes[M]["params"],
): Promise<MethodTypes[M]["result"]> {
  const client = requireClient();
  try {
    return await client.request(method, params);
  } catch (err) {
    throw mapConflict(err);
  }
}

// waitForReadyOrRewire resolves once EITHER `client` itself fires its own
// onReady (the common case: the SAME client's automatic reconnect backoff
// lands) OR connectionStore's wired client identity changes out from under
// it (the rarer case: a manual retry - shell/ConnectionBanner.tsx - swaps in
// a genuinely different client while this one is still waiting), or rejects
// once `timeoutMs` elapses with neither. Always cleans up both subscriptions
// and the timer on whichever path settles first.
//
// Subscribes fresh to THIS client's own onReady on every call rather than
// sharing one module-level promise across callers: a single shared promise
// that only ever resolves once per client would need active re-arming every
// time the client leaves "ready" again, and a client that starts out ready
// (the common case - ConnectionBanner's manual retry awaits connect() before
// handing the client to connectionStore.connect()) gives that re-arming
// nothing to trigger off of. A fresh per-call subscription needs no such
// bookkeeping and is correct for every reconnect, not just the first.
function waitForReadyOrRewire(client: AppwireClientLike, timeoutMs: number): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      cleanup();
      reject(new ClientNotReadyError(`threads store: timed out waiting for a ready client after ${timeoutMs}ms`));
    }, timeoutMs);
    const unwireReady = client.onReady(() => {
      cleanup();
      resolve();
    });
    const unsubscribeSwap = connectionStore.subscribe((state) => {
      if (state.client && state.client !== client) {
        cleanup();
        resolve();
      }
    });
    function cleanup(): void {
      clearTimeout(timer);
      unwireReady();
      unsubscribeSwap();
    }
  });
}

// requireReadyClient waits out a reconnect rather than failing the caller
// with AppwireClient's synchronous "cannot call ... while reconnecting"
// rejection - the wait-and-retry shape that used to be hand-duplicated four
// times across ensureThread/watchThread's retry loops below, extracted once
// here and reused by both those call sites and the read-only actions
// (listJobs, listTasks, jobOutput, listModels, loadOlderTurns) that gate on
// it directly.
//
// Issue #195's RCA: transport-level queuing (in client.ts) was rejected as
// unsafe - a queued call retried blind across a reconnect could double-fire
// a non-idempotent mutation whose first attempt the server may already be
// executing. Read-only calls carry no such risk, so instead of queuing at
// the transport, callers that can safely blind-retry wait HERE for the
// client to become ready (or be rewired to one that already is), then issue
// one direct request() against a client already confirmed ready. Mutations
// (setModel, rename, compact, ..., and the outbox's own
// enqueueMutationIntent gate) deliberately do NOT call this - they keep
// AppwireClient's synchronous rejection, so a caller retrying a mutation
// whose first attempt may already be executing server-side can never have
// both attempts land. A composer message pressed while the client is away
// does not wait here either: its first attempt waits in the outbox (see
// waitsForConnection). The one mutation that does wait here is
// enqueueMutationIntent's storage-failure fallback send
// (dispatchMutationDirectly): it reuses ONE clientMutationId across its
// attempts, so the daemon dedups a replay and the double-land reason above
// does not hold.
//
// Loops rather than waiting once: a rewire mid-wait can land on a client
// that is ALSO not yet ready (a fresh client still mid-handshake), so this
// re-arms the wait on whatever client is current until one is actually
// ready or the shared deadline (not reset per iteration) elapses. Always
// returns the CURRENT client (a fresh requireClient() read) once ready,
// never one read before the wait.
//
// Bounded by timeoutMs so a genuinely-down hub cannot hang a caller forever:
// on timeout, throws ClientNotReadyError (protocol/errors.ts) rather than
// AppwireClient's own rejection text, so a caller can tell "gave up after
// waiting" apart from "rejected immediately" - and so friendlyErrorMessage/
// errorKind (protocol/errors.ts) still classify it as hub-unreachable for a
// caller that wants the same friendly message either way (see
// stores/activitySummary.ts's refreshRoot).
const REQUIRE_READY_TIMEOUT_MS = 15_000;

async function requireReadyClient(timeoutMs = REQUIRE_READY_TIMEOUT_MS): Promise<AppwireClientLike> {
  const deadline = Date.now() + timeoutMs;
  let client = requireClient();
  while (client.state !== "ready") {
    const remaining = deadline - Date.now();
    if (remaining <= 0) {
      throw new ClientNotReadyError(`threads store: timed out waiting for a ready client after ${timeoutMs}ms`);
    }
    await waitForReadyOrRewire(client, remaining);
    client = requireClient();
  }
  return client;
}

function _replaceThread(
  models: ReadonlyMap<string, ThreadModel>,
  ref: string,
  update: (model: ThreadModel) => ThreadModel,
): ReadonlyMap<string, ThreadModel> {
  const current = models.get(ref);
  if (!current) return models;
  return shardedMap(models).with(ref, update(current));
}

const lifecycleActions = createThreadLifecycleActions({
  getStore: () => threadsStore,
  dropUnpinnedModel: (...a) => dropUnpinnedModel(...a),
  endResumeSwap: (fromRef) => endResumeSwap(fromRef),
  hydrationPublish: {
    beginThreadHydration: (...a) => beginThreadHydration(...a),
    beginWatchedHydration: (...a) => beginWatchedHydration(...a),
    publishAndReconcileThreadHydration: (...a) => publishAndReconcileThreadHydration(...a),
    publishWatchedHydration: (...a) => publishWatchedHydration(...a),
  },
  models: {
    putThreadModel,
    removeThreadModel,
    removeWatchedThreadModel,
    clearThreadRepairingIfUnowned,
    rearmRestartBlockingObligation,
  },
  readThreadHydration: (...a) => readThreadHydration(...a),
  refreshTrackedThread,
  requireClient,
  requireReadyClient,
  scheduleMutationDispatch: (runtime, targetRefs) => scheduleMutationDispatch(runtime, targetRefs),
});

const controlActions = createThreadControlActions({
  getStore: () => threadsStore,
  requestMappingConflict,
  requireClient,
  requireReadyClient,
  handleNotification: (n) => handleNotification(n),
  putThreadModels,
  refreshWatchedThread,
  enqueue: {
    beginSharedSubmission: (...a) => beginSharedSubmission(...a),
    endSharedSubmission: (...a) => endSharedSubmission(...a),
    enqueueCommittedMutation: (...a) => enqueueCommittedMutation(...a),
    enqueueMutation: (...a) => enqueueMutation(...a),
    enqueueMutationIntent: (...a) => enqueueMutationIntent(...a),
    retryPendingInputNow: (...a) => retryPendingInputNow(...a),
    sendMutationIntent: (...a) => sendMutationIntent(...a),
  },
  resumeStop: {
    armShutdownDispatchGate: (...a) => armShutdownDispatchGate(...a),
    beginStop: (...a) => beginStop(...a),
    cancelPendingUserIntents: (...a) => cancelPendingUserIntents(...a),
    cancelResumeSwapTarget: (toRef) => cancelResumeSwapTarget(toRef),
    endStop: (...a) => endStop(...a),
    resumeFencedForSend: (ref) => resumeFencedForSend(ref),
    resumeSwapTargetFor: (ref) => resumeSwapTargetFor(ref),
  },
  outbox: {
    cancelUnattemptedMutations: (...a) => cancelUnattemptedMutations(...a),
    refreshMutationPins: (...a) => refreshMutationPins(...a),
    requireMutationRuntime: (...a) => requireMutationRuntime(...a),
    takenBackMessage: (...a) => takenBackMessage(...a),
  },
});

export const threadsStore = createStore<ThreadsStoreState>(() => ({
  threads: ShardedMap.empty(),
  mutationWriteStalled: false,
  mutationReconciliationFailures: new Set(),
  mutationReconciliationStorageBlocked: new Set(),
  restartBlockingObligations: new Map(),
  mutationAuthorityRefs: new Set(),
  mutationSnapshotRefs: new Set(),
  transientRefusalPaces: new Map(),
  pendingProjectionLoadedRefs: new Set(),
  resumedIdentities: new Map(),
  resumeFailures: new Map(),
  stoppingRefs: new Set(),
  frameTimes: new Map(),
  hydrations: new Map(),
  localOpenings: new Map(),
  watchedThreads: ShardedMap.empty(),
  deletedRefs: new Set(),
  repairingRefs: new Set(),
  cacheLifetimes: new Map(),
  clearInFlight: undefined,
  ...lifecycleActions,
  ...controlActions,
}));

const resumeStop = createThreadsResumeStop({
  threadsStore,
  cancelUnattemptedMutations: (...a) => cancelUnattemptedMutations(...a),
  notifyMutationPersistence: (...a) => notifyMutationPersistence(...a),
  notifyReadyForMutationDispatch: (...a) => notifyReadyForMutationDispatch(...a),
  scheduleMutationDispatch: (...a) => scheduleMutationDispatch(...a),
  syncTranscriptResidencyOwners: (ref) => syncTranscriptResidencyOwners(threadsStore, ref),
});

const outboxRuntime = createThreadsOutboxRuntime({
  threadsStore,
  backpressureRetryScheduler: () => resumeStop.backpressureRetryScheduler,
  isResumeInFlight: (targetRef) =>
    resumeStop.inFlightResumes.has(targetRef) ||
    Array.from(resumeStop.inFlightResumes.values()).some((drive) => drive.targetRef === targetRef),
  isShutdownDispatchGated: (targetRef) => resumeStop.shutdownDispatchGates.has(targetRef),
  deleteCachedRefs: (...a) => deleteCachedRefs(...a),
  discardCanceledMutations: (...a) => discardCanceledMutations(...a),
  forgetConsumedQueueRows: (...a) => forgetConsumedQueueRows(...a),
  handleReady,
  resumeOnlyDispatchable: (...a) => resumeOnlyDispatchable(...a),
  retryHydration: (kind, client, epoch, ref) =>
    kind === "watched" ? retryWatchedHydration(client, epoch, ref) : retryTrackedHydration(client, epoch, ref),
});

const enqueue = createThreadsEnqueue({
  threadsStore,
  INDEXEDDB_UNAVAILABLE: outboxRuntime.INDEXEDDB_UNAVAILABLE,
  currentDispatchClient: outboxRuntime.currentDispatchClient,
  notifyMutationPersistence: outboxRuntime.notifyMutationPersistence,
  requireClient,
  requireReadyClient,
  resumeFencedForSend: (ref) => resumeStop.resumeFencedForSend(ref),
  syncTranscriptResidencyOwners: (ref) => syncTranscriptResidencyOwners(threadsStore, ref),
  wakeForegroundDuringRecovery: outboxRuntime.wakeForegroundDuringRecovery,
});

const recovery = createThreadsRecovery({
  threadsStore,
  currentDispatchClient: outboxRuntime.currentDispatchClient,
  handleDiscoveredMutations: outboxRuntime.handleDiscoveredMutations,
  handleReady,
  noteUnsentMessage: outboxRuntime.noteUnsentMessage,
  notifyMutationPersistence: outboxRuntime.notifyMutationPersistence,
  requireMutationRuntime: outboxRuntime.requireMutationRuntime,
  resumeFencedForSend: (ref) => resumeStop.resumeFencedForSend(ref),
  sendResumesModel: enqueue.sendResumesModel,
  syncTranscriptResidencyOwners: (ref) => syncTranscriptResidencyOwners(threadsStore, ref),
});

const {
  subscribeUnsentMessages,
  subscribeRecordedElsewhere,
  publishRecordedElsewhere,
  latestReadSequence,
  announceRecorded,
  isCurrentMutationRuntime,
  notifyMutationPersistence,
  dropUnpinnedModel,
  refreshMutationPins,
  scheduleMutationDispatch,
  wakeForegroundDuringRecovery,
  notifyReadyForMutationDispatch,
  transientRefusalRetryPending,
  getMutationRuntime,
  requireMutationRuntime,
  subscribeMutationPersistence,
  readMutationPersistence,
  takenBackMessage,
} = outboxRuntime;
const {
  installHydrationRetrySchedulerForTests,
  installBackpressureRetrySchedulerForTests,
  installResumeRetrySchedulerForTests,
  activeStops,
  cancelPendingUserIntents,
  beginStop,
  endStop,
  armShutdownDispatchGate,
  resumeStopFence,
  resumeFencedForSend,
  endResumeSwap,
  resumeSwapTargetFor,
  cancelResumeSwapTarget,
} = resumeStop;
const {
  retryBlockedBySnapshot,
  retryBlockedMutation,
  editQueuedMutation,
  removeQueuedMutation,
  installQueuedMutationProjection,
  readRecoveryWithStopEpoch,
  updateRecoveryMutation,
  preserveRecoveryMutation,
  discardRecoveryMutation,
  resendRecoveryMutation,
  retryUnansweredClear,
} = recovery;
const {
  installResumeOnlyProjection,
  setPendingProjectionLoaded,
  hasBlockedUnknown,
  hasQueuedNonSend,
  retryPendingInputNow,
  beginSharedSubmission,
  endSharedSubmission,
  sendDrivenModel,
  resumeOnlyDispatchable,
  noteSaveWaits,
  subscribeDirectSendAdmission,
  sendMutationIntent,
  enqueueMutationIntent,
  enqueueCommittedMutation,
  enqueueMutation,
} = enqueue;

export {
  discardRecoveryMutation,
  editQueuedMutation,
  hasBlockedUnknown,
  hasQueuedNonSend,
  installBackpressureRetrySchedulerForTests,
  installHydrationRetrySchedulerForTests,
  installQueuedMutationProjection,
  installResumeOnlyProjection,
  installResumeRetrySchedulerForTests,
  latestReadSequence,
  noteSaveWaits,
  notifyReadyForMutationDispatch,
  preserveRecoveryMutation,
  readMutationPersistence,
  readRecoveryWithStopEpoch,
  removeQueuedMutation,
  resendRecoveryMutation,
  resumeOnlyDispatchable,
  resumeStopFence,
  retryBlockedBySnapshot,
  retryBlockedMutation,
  retryUnansweredClear,
  sendDrivenModel,
  setPendingProjectionLoaded,
  subscribeDirectSendAdmission,
  subscribeMutationPersistence,
  subscribeRecordedElsewhere,
  subscribeUnsentMessages,
  transientRefusalRetryPending,
  updateRecoveryMutation,
};

const consumedQueue = createConsumedQueue({
  threadReadSequence: getThreadReadSequence,
  clearAcceptedCopyReplayKey,
  notifyMutationPersistence,
  announceRecorded,
  refreshMutationPins,
});

const threadsCache = createThreadsCache({
  store: threadsStore,
  putThreadModel,
  putThreadModels,
  requireReadyClient,
  retryTrackedHydration,
  retryWatchedHydration,
  refreshTrackedThread,
  refreshTrackedThreadNow,
  refreshWatchedThread,
});

const threadsNotifications = createThreadsNotifications({
  store: threadsStore,
  activeStops,
  invalidateResumeOnlyForReconnect,
  reserveResidencyPending: (ref, bytes) => threadsCache.transcriptResidency().reservePending(ref, bytes),
  scheduleOwnedHydrationRetry,
  consumedQueue,
  outbox: {
    publishRecordedElsewhere,
    announceRecorded,
    refreshMutationPins,
  },
  handleReady,
  refreshTrackedThread,
  refreshWatchedThread,
});

const hydrationRead = createThreadsHydrationRead({
  store: threadsStore,
  putThreadModel,
  putWatchedThreadModel,
  scheduleOwnedHydrationRetry,
  markCacheSessionsDeleted: threadsCache.markCacheSessionsDeleted,
  notifyMutationPersistence,
  refreshMutationPins,
});

const hydrationPublish = createThreadsHydrationPublish({
  store: threadsStore,
  transcriptResidency: threadsCache.transcriptResidency,
  putThreadModel,
  putWatchedThreadModel,
  storeWatchedModel,
  foldNotificationForStore: threadsNotifications.foldNotificationForStore,
  refreshTrackedThread,
  refreshWatchedThread,
  outbox: {
    notifyMutationPersistence,
    announceRecorded,
    refreshMutationPins,
    discardSupersededInstanceCanceled: outboxRuntime.discardSupersededInstanceCanceled,
    publishRecordedElsewhere,
  },
  consumedQueue,
});

const {
  retirePendingHydration,
  beginThreadHydration,
  beginWatchedHydration,
  publishWatchedHydration,
  publishAndReconcileThreadHydration,
} = hydrationPublish;
const { readThreadHydration, discardCanceledMutations, cancelUnattemptedMutations } = hydrationRead;
const { conversationSnapshots, changedThreadRefs, handleNotification } = threadsNotifications;
const { consumedQueueEntriesFor, forgetConsumedQueueRows, acceptedCopyReplayRefs, consumedQueueRows } = consumedQueue;
const {
  previewCachedThread,
  releaseCachedThreadPreview,
  markCacheSessionsDeleted,
  deleteCachedRefs,
  clearCachedSessions,
  countCachedSessions,
  subscribeCacheWrites,
  transcriptResidency,
  installOutlineCacheHooks,
} = threadsCache;

export {
  changedThreadRefs,
  clearCachedSessions,
  consumedQueueEntriesFor,
  countCachedSessions,
  markCacheSessionsDeleted,
  previewCachedThread,
  releaseCachedThreadPreview,
  subscribeCacheWrites,
};

// The single reactive trigger for rewireClient: every connectionStore
// change is checked for a (possibly new) client, and rewireClient itself
// no-ops unless the reference actually changed — so this fires harmlessly
// on state-only changes (e.g. a client's own onStateChange mirroring) too.
// Registered once, at module load, same lifetime as this module's other
// singleton bookkeeping (the thread owners, wiredClient, ...).
// Module-load side effects (exact original order):
connectionStore.subscribe((state) => {
  if (state.client?.state !== "ready") consumedQueue.replayAcceptedCopiesOnReady = true;
  const current = threadsStore.getState();
  if (
    state.client?.state !== "ready" &&
    (current.mutationAuthorityRefs.size > 0 || current.mutationSnapshotRefs.size > 0)
  ) {
    threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
  }
  if (state.client) rewireClient(state.client);
  else if (getWiredClient() !== null) detachClient();
});

installEntryRouteHost({ store: threadsStore });
attachCacheChannel(threadsCache.onCacheChannelMessage);

export async function settleBackgroundTranscriptsForTests(): Promise<void> {
  await getResidencyIfCreated()?.settled();
  await settleOutlineWritesForTests();
}

export async function settleEntryTranscriptForTests(ref: string): Promise<void> {
  await getTrackedHydrationCompletion(ref);
  await settleOutlineWritesForTests();
}

export function backgroundTranscriptSnapshotForTests(): TranscriptResidencySnapshot {
  return (
    getResidencyIfCreated()?.snapshot() ?? {
      residentBytes: 0,
      pendingBytes: 0,
      workerBytes: 0,
      diskWorkers: 0,
      networkHydrations: 0,
      queuedHydrationRefs: [],
      committedWrites: 0,
      refs: new Map(),
    }
  );
}

export function pendingThreadHydrationUpdatesForTests(): readonly ReceivedTranscriptUpdate[] {
  return pendingHydrationEntries("thread").flatMap(([, pending]) => pending.notifications);
}

export function pendingThreadHydrationBaseModelsForTests(): readonly ThreadModel[] {
  return pendingHydrationEntries("thread").flatMap(([, pending]) => (pending.baseModel ? [pending.baseModel] : []));
}

export function acquireBackgroundThread(ref: string): BackgroundThreadLease {
  beginCanonicalThreadClaim(ref);
  holdBackground(ref);
  syncTranscriptResidencyOwners(threadsStore, ref);
  nextBackgroundLeaseSequence(ref);
  const ownerGenerationAtAcquire = ownerGeneration(ref);
  syncOwnedThreadSubscription(ref);

  let settleRetired: (() => void) | undefined;
  let stopWatchingReadyGeneration: (() => void) | undefined;
  const retired = new Promise<void>((resolve) => {
    settleRetired = resolve;
  });
  const acquisition = (async () => {
    if (threadsStore.getState().deletedRefs.has(ref) || displayConfirmedLive(threadsStore.getState().threads.get(ref)))
      return;
    try {
      const client = await requireReadyClient();
      const epoch = getReadyEpoch();
      if (client !== getWiredClient()) return;
      stopWatchingReadyGeneration = watchReadyGenerationRetirement(epoch, () => settleRetired?.());
      if (ownerGeneration(ref) !== ownerGenerationAtAcquire || !canonicalThreadOwnerActive(ref)) return;
      const completion = getTrackedHydrationCompletion(ref);
      if (completion) {
        await completion;
        return;
      }
      const inflight = getInflightHydrates().get(ref);
      if (inflight) {
        await inflight.catch(() => null);
        return;
      }
      if (displayConfirmedLive(threadsStore.getState().threads.get(ref))) return;
      await refreshTrackedThread(client, epoch, ref, false, { intent: "background" });
    } catch {
      // `ready` settles after its first bounded attempt, not as a currentness
      // certificate. The existing owner-scoped retry scheduler owns recovery.
    }
  })();
  const ready = Promise.race([acquisition, retired]).finally(() => stopWatchingReadyGeneration?.());

  let releasePromise: Promise<void> | undefined;
  return {
    ready,
    release(): Promise<void> {
      if (releasePromise) return releasePromise;
      settleRetired?.();
      const remaining = releaseBackground(ref);
      syncTranscriptResidencyOwners(threadsStore, ref);
      if (remaining > 0) {
        releasePromise = Promise.resolve();
        return releasePromise;
      }
      const releaseGeneration = nextBackgroundLeaseSequence(ref);
      setFinalReleaseOwner(ref, releaseGeneration);
      if (!canonicalThreadOwnerActive(ref)) {
        retireOwnedCanonicalThreadIfUnowned(ref, clearThreadRepairingIfUnowned);
        const pending = getPendingThreadHydration(ref);
        if (pending) retirePendingHydration("thread", ref, pending);
        getInflightHydrates().delete(ref);
        retireTrackedHydrationRegistration(ref);
      }
      releasePromise = (async () => {
        await Promise.resolve();
        if (isFinalReleaseOwner(ref, releaseGeneration)) clearFinalReleaseOwner(ref);
        if (backgroundLeaseSequence(ref) !== releaseGeneration || canonicalThreadOwnerActive(ref)) return;
        dropUnpinnedModel(ref);
        syncOwnedThreadSubscription(ref);
      })();
      return releasePromise;
    },
  };
}

// React reads the live store on every render. Only its wakeups share a deadline;
// ref-specific listeners compare against the state before the whole burst.
const presentationListeners = new Set<Parameters<typeof threadsStore.subscribe>[0]>();
let pendingPresentation: { previous: ThreadsStoreState; timer: ReturnType<typeof setTimeout> } | undefined;

function cancelPresentation(): void {
  if (!pendingPresentation) return;
  clearTimeout(pendingPresentation.timer);
  pendingPresentation = undefined;
}

function presentThreads(previous: ThreadsStoreState): void {
  cancelPresentation();
  for (const listener of presentationListeners) listener(threadsStore.getState(), previous);
}

threadsStore.subscribe((_state, previous) => {
  if (presentationListeners.size === 0) return;
  if (previous === threadsNotifications.beforeStreamDelta) {
    pendingPresentation ??= { previous, timer: setTimeout(() => presentThreads(previous), 60) };
  } else {
    presentThreads(pendingPresentation?.previous ?? previous);
  }
});

export const subscribeThreadPresentation: typeof threadsStore.subscribe = (listener) => {
  presentationListeners.add(listener);
  return () => {
    presentationListeners.delete(listener);
    if (presentationListeners.size === 0) cancelPresentation();
  };
};

const threadPresentation = { ...threadsStore, subscribe: subscribeThreadPresentation };

export function useThreadsStore(): ThreadsStoreState;
export function useThreadsStore<T>(selector: (state: ThreadsStoreState) => T): T;
export function useThreadsStore<T>(selector?: (state: ThreadsStoreState) => T): T | ThreadsStoreState {
  // Not a real conditional hook call - see stores/connection.ts's own
  // useConnectionStore for the full explanation (zustand's useStore has a
  // `selector = identity` JS default param, so both arms run identically).
  // biome-ignore lint/correctness/useHookAtTopLevel: same hook both arms, JS default param not a real conditional - see stores/connection.ts
  return selector ? useStore(threadPresentation, selector) : useStore(threadPresentation);
}

// Activity and liveness consumers subscribe directly to the current thread.
export function useConversationModel(ref: string): ThreadModel | undefined {
  return useThreadsStore((state) => {
    const model = state.threads.get(ref);
    return model && (conversationSnapshots.get(model) ?? model);
  });
}

// Transcript updates must not disturb a draft. Press handlers independently
// check the live thread before dispatching a command or submitting input.
export function useComposerModel(ref: string) {
  return useThreadsStore(
    useShallow((state) => {
      const thread = state.threads.get(ref);
      if (!thread) return undefined;
      return {
        harness: thread.harness,
        parentRef: thread.parentRef,
        status: thread.status,
        capabilities: thread.capabilities,
        capabilitySource: thread.capabilitySource,
        resumeRequired: thread.resumeRequired,
        resumeOnlyFoldable: thread.resumeOnlyFoldable,
        queue: thread.queue,
        diagnostics: thread.diagnostics,
        skills: thread.skills,
        tasks: thread.tasks,
        goal: thread.goal,
        activeTurnId: thread.activeTurnId,
      };
    }),
  );
}

/**
 * The body hydrator a session renders with. Hydration creates it, so the
 * hydration counter is part of the snapshot: the first cached or network
 * publish makes it appear without a separate subscription.
 */
export function useOutlineHydrator(ref: string): BodyHydrator | undefined {
  // Re-render on live hydration bumps as well as pre-ready cache preview paint
  // and teardown transitions.
  useThreadsStore((state) => (state.hydrations.get(ref) ?? 0) * 2 + (state.threads.has(ref) ? 1 : 0));
  return outlineHydratorFor(ref);
}

// resetThreadsStoreForTests resets every module-private/store field to its
// initial state. threads.ts is a singleton store (one Map, one refcount
// table, one wired-client marker) shared by the whole app, so
// threads.test.ts must reset it between tests to keep them isolated — no
// production code should ever call this. Calls the previous wiring's own
// unwire functions (rather than just dropping the references) so the next
// test's first rewireClient() call never fires a stale unwire closure from
// an unrelated, already-discarded FakeClient.
export function resetThreadsStoreForTests(): void {
  resetEntryTranscriptRoutesForTests();
  resumeStop.reset();
  for (const reset of threadsTestResetListeners) reset();
  resetControlStateForTests();
  resetOutboxStateForTests();
  retireAllOwnedHydrations();
  outboxRuntime.reset();
  consumedQueue.reset();
  resetThreadOwnersForTests();
  resetCacheLifetimeForTests();
  resetHydrationStateForTests();
  releaseThreadSubscriptions();
  unwireNotification?.();
  unwireReady?.();
  unwireNotification = null;
  unwireReady = null;
  resetWiredClientForTests();
  // replace:true, rebuilt from getInitialState() rather than a partial merge
  // onto whatever threadsStore currently holds: Zustand's default setState
  // does Object.assign({}, state, partial), which copies every OTHER
  // current property - including any action method a test has vi.spyOn'd,
  // like send/queue/steer - forward into the new state object unchanged. A
  // spy installed before any later setState call (e.g. this file's own
  // focusSession helper, called after vi.spyOn(threadsStore.getState(),
  // "send") in CommandPalette.test.tsx) therefore survives vi.restoreAllMocks()
  // forever: restoreAllMocks() only restores the ORIGINAL object it patched,
  // not the merged object that has since superseded it as threadsStore's
  // current state. getInitialState() returns Zustand's own pristine,
  // closure-captured-once state object, untouched by any setState call ever
  // made, so rebuilding from it guarantees no stale spy on any action method
  // can outlive this reset (kata ycet).
  threadsStore.setState(
    {
      ...threadsStore.getInitialState(),
      threads: ShardedMap.empty(),
      frameTimes: new Map(),
      hydrations: new Map(),
      watchedThreads: ShardedMap.empty(),
      deletedRefs: new Set(),
      repairingRefs: new Set(),
      cacheLifetimes: new Map(),
      clearInFlight: undefined,
    },
    true,
  );
  resetOutlineTranscriptSyncForTests();
  installOutlineCacheHooks();
}

// The outline cache module never imports the store. The store installs the
// state it needs to gate writes and to ask for an authoritative repair.
installOutlineCacheHooks();
