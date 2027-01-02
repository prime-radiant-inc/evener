// Durable outbox runtime lifecycle, transient refusal pacing, persistence/unsent/recorded listeners, dispatch gating, pin refreshes, discovery, and clear-response application for the threads store.

import {
  type AppwireClientLike,
  hydrateThread,
  runsWithoutDaemon,
  type ThreadClearResponse,
  type ThreadModel,
} from "@evener/appwire-client";
import {
  type MutationDiscoveryReason,
  MutationDispatcher,
  neverLeftClient,
  PENDING_TURN_METHODS,
  settledSourceIds,
  unansweredStopsHoldingUnsent,
} from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import { hydrateMutationPayload } from "./attachmentHydration";
import { browserBroadcastChannelFactory } from "./browserBroadcastChannel";
import {
  effectiveWireId,
  type MutationCommit,
  MutationOutbox,
  type MutationOutboxRecord,
  type MutationRecord,
  type MutationRecoveryRecord,
  mayHaveRunInQueue,
  messagesInQueue,
  takenBackMessageId,
} from "./mutationOutbox";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { shardedMap } from "./shardedMap";
import { canonicalThreadOwnerActive, foregroundHolds, hasFinalReleaseOwner } from "./threadOwners";
import { displayConfirmedLive, releaseCacheLifetime, releaseCacheShell } from "./threadsClaims";
import {
  getNotesUpdateGeneration,
  invalidateGoalResponseFallback,
  isCurrentNotesUpdateGeneration,
  isLatestNotesIntentSequence,
  recordNotesIntentSequence,
} from "./threadsControlState";
import { setThreadRepairing } from "./threadsHydration";
import {
  deleteCacheLifetimeHeld,
  deletePendingHydration,
  dispatchReplayGateOpen,
  getInflightHydrates,
  getPendingThreadHydration,
  getPendingWatchedHydration,
  getResidencyIfCreated,
  getThreadReadSequence,
  getThreadsIndex,
  getWatchedThreadsIndex,
  getWatchRefCount,
  pinThreadMutationRef,
  retireOwnedHydration,
  retirePendingHydrationByRef,
  retireTrackedHydrationRegistration,
  syncTranscriptResidencyOwners,
  unpinThreadMutationRef,
} from "./threadsHydrationState";
import {
  clearDaemonlessResends,
  deleteDispatchableRef,
  discoveryReadIsCurrent,
  getDaemonlessResend,
  getDispatchReadyClient,
  getDispatchReadyEpoch,
  getMutationBroadcastChannelFactoryForTests,
  getMutationStateGeneration,
  getMutationStorageForTests,
  getMutationRuntime as getStoredMutationRuntime,
  hasPendingMutationReconciliation,
  isDispatchableMutationRef,
  mutationPersistenceListenerList,
  noteHandledMutation,
  noteMutationStateChange,
  notifyHumanNoteAcknowledged,
  replaceUndeliveredMutations,
  setMutationRuntime,
  subscribeMutationPersistenceListener,
  subscribeUnsentMessageListener,
  unsentMessageListenerList,
} from "./threadsOutboxState";
import {
  putThreadModels as putThreadModelsInPeer,
  removeThreadModelIndex,
  replaceThread,
  threadInstanceID,
} from "./threadsPublication";
import { retryFailedAcceptedCopyReplay } from "./threadsResync";
import { type MutationRuntime, trackedThreadModel } from "./threadsSend";
import type {
  MutationPersistenceListener,
  MutationPersistenceSnapshot,
  RecordedElsewhereChange,
  RecordedElsewhereListener,
  RetryScheduler,
  ThreadsStoreState,
  UnsentMessageChange,
  UnsentMessageListener,
} from "./threadsTypes";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export interface ThreadsOutboxRuntimeDeps {
  threadsStore: StoreApi<ThreadsStoreState>;
  backpressureRetryScheduler(): RetryScheduler;
  isResumeInFlight(targetRef: string): boolean;
  isShutdownDispatchGated(targetRef: string): boolean;
  deleteCachedRefs(refs: string[]): void;
  discardCanceledMutations(targetRef: string): Promise<void>;
  forgetConsumedQueueRows(ref: string): void;
  handleReady(
    client: AppwireClientLike,
    epoch: number,
    ref?: string,
    opts?: {
      replayAcceptedCopies?: boolean;
      deferReplay?: boolean;
      suppressTargetDispatch?: () => boolean;
      reopenOnlyClientMutationId?: string;
      paced?: boolean;
    },
  ): Promise<void>;
  resumeOnlyDispatchable(ref: string): boolean;
  retryHydration(kind: "thread" | "watched", client: AppwireClientLike, epoch: number, ref: string): Promise<void>;
}

export function createThreadsOutboxRuntime(deps: ThreadsOutboxRuntimeDeps) {
  // Per ref, the cancel handle of the paced retry the ref's last in-band
  // refusal armed. Serialized per-ref dispatch means at most one refused row
  // per ref at a time (the FIFO head), so one handle per ref is exact. The
  // refused-row fact itself (the row id and the pace count) lives in the
  // store's transientRefusalPaces — one structure, not two kept in sync — so
  // these handles are the only module-side state: an imperative side-channel to
  // timers the reactive state cannot hold.
  const transientRefusalCancels = new Map<string, () => void>();

  // Records a hub backpressure refusal of one queued row: marks the row busy in
  // the store and arms its paced retry, replacing any timer an earlier
  // refusal for the row already armed. The retry re-drives the ref's ordinary
  // dispatch, which every ready, discovery and lifecycle event also does —
  // the pace only shortens the wait. The published entry leaves with
  // settlement (pruneSettledTransientRefusals), not with the attempt: an
  // in-flight attempt is still the refusal being worked.
  function markTransientMutationRefusal(runtime: MutationRuntime, record: MutationOutboxRecord): void {
    const previous = deps.threadsStore.getState().transientRefusalPaces.get(record.targetRef);
    const attempt = previous?.clientMutationId === record.clientMutationId ? previous.attempt + 1 : 1;
    // The refused row is the ref's one refused row (serialized dispatch), so
    // the retry an earlier refusal for it armed is superseded: cancel it
    // before arming the replacement, or refusals arriving faster than the
    // timer fires would stack one live timer per refusal.
    transientRefusalCancels.get(record.targetRef)?.();
    const cancelRetry = deps.backpressureRetryScheduler()(attempt, () => {
      // The handle is spent at its own fire: `transientRefusalRetryPending`
      // reads this map, and a fired timer must not keep suppressing the
      // projection hand-off once nothing is left to re-drive the ref - the
      // marker outlives the timer (it clears on settlement), so the map is
      // the one structure that tracks the timer's own lifetime.
      transientRefusalCancels.delete(record.targetRef);
      if (!isCurrentMutationRuntime(runtime)) return;
      scheduleMutationDispatch(runtime, [record.targetRef]);
    });
    transientRefusalCancels.set(record.targetRef, cancelRetry);
    deps.threadsStore.setState((state) => ({
      transientRefusalPaces: new Map(state.transientRefusalPaces).set(record.targetRef, {
        clientMutationId: record.clientMutationId,
        attempt,
      }),
    }));
  }

  // The settlement half of the busy marker's contract: the marker clears when
  // the refused record settles — a receipt, a recovery transfer, a blocked
  // reclassification. Every settlement the dispatcher performs changes storage
  // and notifies onStorageChange for the ref, so this prune rides that
  // notification: it re-reads the refused row by its primary key and clears
  // the entry when that row no longer sits submitting there. A refused retry
  // does not disturb the ladder — the transient refusal path changes nothing a
  // reader can see and notifies nothing.
  async function pruneSettledTransientRefusals(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void> {
    for (const targetRef of targetRefs) {
      const entry = deps.threadsStore.getState().transientRefusalPaces.get(targetRef);
      if (!entry) continue;
      const cancelRetry = transientRefusalCancels.get(targetRef);
      // A failed read proves nothing, so it clears nothing: the marker and its
      // armed retry stay for a later recovery pass. The prune is fire-and-forget
      // at every call site, so containing the failure here is also what keeps a
      // storage error from escaping as an unhandled rejection.
      let row: MutationOutboxRecord | undefined;
      try {
        row = await runtime.storage.getOutbox(entry.clientMutationId);
      } catch {
        continue;
      }
      if (!isCurrentMutationRuntime(runtime)) return;
      if (row?.state === "submitting") continue;
      // The refused row settled: its entry, its busy marker, and any retry
      // still armed for it are spent. The identity checks keep a refusal that
      // replaced this entry between the read and the clear.
      cancelRetry?.();
      if (transientRefusalCancels.get(targetRef) === cancelRetry) transientRefusalCancels.delete(targetRef);
      deps.threadsStore.setState((state) => {
        if (state.transientRefusalPaces.get(targetRef)?.clientMutationId !== entry.clientMutationId) return state;
        const next = new Map(state.transientRefusalPaces);
        next.delete(targetRef);
        return { transientRefusalPaces: next };
      });
    }
  }

  // A refused promote that lands in recovery AFTER its queue entry's delivery
  // was already visible (the refusal's transfer follows a hydration that could
  // not see it coming) must settle against the delivery evidence it arrives
  // into: the storage-change notification the transfer fires is the one moment
  // the runtime can reconcile the two without waiting for the next read.
  // Fire-and-forget like the prune above: a storage failure stays contained.
  async function retireDeliveredPromoteRecoveriesForRefs(
    runtime: MutationRuntime,
    targetRefs: Iterable<string>,
  ): Promise<void> {
    for (const targetRef of targetRefs) {
      const settled = settledSourceIds(trackedThreadModel(deps.threadsStore, targetRef));
      if (settled.size === 0) continue;
      let retired: string[] = [];
      try {
        retired = await runtime.storage.retireDeliveredPromoteRecoveries(targetRef, settled);
      } catch {
        continue;
      }
      // The retirement deleted rows this tab's projections may still hold: the
      // storage-side delete reaches IndexedDB but no persistence subscriber
      // hears it, so a cached recovery row would render again until some later
      // read re-projects. The dispatcher's own onStorageChange fired BEFORE
      // this retire ran, so the notification it carried read the row still
      // present. Only a retirement that removed something owes a fresh one:
      // the gate keeps ordinary frames from waking the projection refresh for
      // every session with mere transcript evidence (which would start the
      // mutation runtime in hosts that never opened it). Sibling tabs hold the
      // same stale cache with no local retire to clear it, so the wake goes to
      // them; this tab's own refresh is the notifyMutationPersistence above.
      if (retired.length > 0) {
        notifyMutationPersistence([targetRef]);
        runtime.outbox.announceCrossTabWork(targetRef);
      }
      if (!isCurrentMutationRuntime(runtime)) return;
    }
  }
  function subscribeUnsentMessages(listener: UnsentMessageListener): () => void {
    return subscribeUnsentMessageListener(listener);
  }

  function publishUnsentMessage(change: UnsentMessageChange): void {
    for (const listener of unsentMessageListenerList()) listener(change);
  }

  function noteUnsentMessage(record: MutationOutboxRecord, requeuedAs?: string): void {
    if (!neverLeftClient(record)) return;
    publishUnsentMessage({
      clientMutationId: record.clientMutationId,
      ...(requeuedAs === undefined ? {} : { requeuedAs }),
    });
  }

  // What another tab, or this page's own next read, says about rows that left the
  // shared outbox. "recorded": the other tab removed them because its history
  // names them. "read": a read asked for as `readSequence` told this page the
  // session's state.
  const recordedElsewhereListeners = new Set<RecordedElsewhereListener>();
  function subscribeRecordedElsewhere(listener: RecordedElsewhereListener): () => void {
    recordedElsewhereListeners.add(listener);
    return () => recordedElsewhereListeners.delete(listener);
  }

  function publishRecordedElsewhere(change: RecordedElsewhereChange): void {
    for (const listener of recordedElsewhereListeners) listener(change);
  }

  // The newest read of `ref` that this page asked for.
  function latestReadSequence(ref: string): number {
    return getThreadReadSequence(ref);
  }

  // The tabs share the outbox but not their connections: one whose own connection
  // is behind still has to show what this tab's history already names.
  function announceRecorded(runtime: MutationRuntime, removed: readonly MutationRecord[]): void {
    const idsByRef = new Map<string, string[]>();
    for (const record of removed) {
      if (!PENDING_TURN_METHODS.includes(record.method)) continue;
      idsByRef.set(record.targetRef, [...(idsByRef.get(record.targetRef) ?? []), effectiveWireId(record)]);
    }
    for (const [ref, ids] of idsByRef) runtime.outbox.announceCrossTabWork(ref, ids);
  }

  function isCurrentMutationRuntime(runtime: MutationRuntime | null): runtime is MutationRuntime {
    return runtime?.active === true && getStoredMutationRuntime() === runtime;
  }

  function notifyMutationPersistence(targetRefs: Iterable<string>, committed?: MutationCommit): void {
    const refs = [...new Set(targetRefs)];
    for (const listener of mutationPersistenceListenerList()) {
      try {
        listener(refs, committed);
      } catch (error) {
        // A projection listener cannot change the result of a durable write.
        console.error("Mutation persistence listener failed", error);
      }
    }
  }

  // A clear response describes the replacement session as it stood when the clear
  // ran. A held model that already left the instance the clear closed is at least
  // that new: it is the replacement as a later read or frame left it, or a session
  // that followed it. An unconfirmed cached shell counts only when it names the
  // replacement, since it can also be older than the closed instance.
  function heldPastClear(held: ThreadModel | undefined, closedInstanceId: unknown, cleared: ThreadModel): boolean {
    const heldInstanceId = threadInstanceID(held);
    if (heldInstanceId === undefined || heldInstanceId === closedInstanceId) return false;
    return heldInstanceId === threadInstanceID(cleared) || displayConfirmedLive(held);
  }

  const syncOwners = (ref: string) => syncTranscriptResidencyOwners(deps.threadsStore, ref);
  const clearRepairingIfUnowned = (ref: string) => {
    if (canonicalThreadOwnerActive(ref)) return;
    if (getWatchRefCount(ref) > 0) return;
    setThreadRepairing(deps.threadsStore, ref, false);
  };
  const discardSupersededInstanceCanceled = (targetRef: string, supersededThreadId: string): void => {
    const runtime = getStoredMutationRuntime();
    if (!runtime) return;
    void runtime.storage
      .discardCanceledOfInstance(targetRef, supersededThreadId)
      .then(() => {
        if (!isCurrentMutationRuntime(runtime)) return;
        noteMutationStateChange(targetRef);
        notifyMutationPersistence([targetRef]);
        void refreshMutationPinAfterRemoval(runtime, targetRef).catch(() => {});
      })
      .catch(() => {});
  };
  const putThreadModels = (ref: string, thread: ThreadModel | undefined, watched: ThreadModel | undefined): void => {
    putThreadModelsInPeer(
      deps.threadsStore,
      getThreadsIndex(),
      getWatchedThreadsIndex(),
      ref,
      thread,
      watched,
      discardSupersededInstanceCanceled,
    );
  };

  async function applyClearResponse(
    targetRef: string,
    response: ThreadClearResponse,
    record: MutationOutboxRecord,
  ): Promise<void> {
    invalidateGoalResponseFallback(targetRef);
    const model = hydrateThread({ thread: response.thread }, targetRef, Date.now());
    const closedInstanceId = record.payload.expectedInstanceId;
    const pastClear = (held: ThreadModel | undefined) => heldPastClear(held, closedInstanceId, model);
    if (pastClear(trackedThreadModel(deps.threadsStore, targetRef))) {
      if (typeof closedInstanceId === "string") discardSupersededInstanceCanceled(targetRef, closedInstanceId);
    } else {
      await deps.discardCanceledMutations(targetRef);
    }
    await requireMutationRuntime().storage.moveMessagesBehindClear(response.receipt.clientMutationId, {
      threadId: model.threadId,
      instanceId: model.instanceId,
    });
    deps.forgetConsumedQueueRows(targetRef);
    const stateBefore = deps.threadsStore.getState();
    const keepThread = pastClear(stateBefore.threads.get(targetRef));
    const keepWatched = pastClear(stateBefore.watchedThreads.get(targetRef));
    const keepTracked = pastClear(trackedThreadModel(deps.threadsStore, targetRef));
    if (!keepTracked) deps.deleteCachedRefs([targetRef]);
    const pendingThread = keepThread ? undefined : getPendingThreadHydration(targetRef);
    if (pendingThread) retirePendingHydrationByRef("thread", targetRef, pendingThread);
    const pendingWatched = keepWatched ? undefined : getPendingWatchedHydration(targetRef);
    if (pendingWatched) retirePendingHydrationByRef("watched", targetRef, pendingWatched);
    const shouldReplaceThread = stateBefore.threads.has(targetRef) && !keepThread;
    putThreadModels(
      targetRef,
      shouldReplaceThread ? model : undefined,
      stateBefore.watchedThreads.has(targetRef) && !keepWatched ? model : undefined,
    );
    if (!keepTracked) {
      deps.threadsStore.setState((state) => {
        const cacheLifetimes = releaseCacheShell(state.cacheLifetimes, targetRef);
        const mutationAuthorityRefs = new Set(state.mutationAuthorityRefs);
        if (response.thread.evener.mutationStateAuthoritative === true) mutationAuthorityRefs.add(targetRef);
        else mutationAuthorityRefs.delete(targetRef);
        const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
        if (response.thread.evener.mutationStateAuthoritative === true) mutationSnapshotRefs.add(targetRef);
        else mutationSnapshotRefs.delete(targetRef);
        return {
          cacheLifetimes,
          mutationAuthorityRefs,
          mutationSnapshotRefs,
          hydrations: shouldReplaceThread
            ? new Map(state.hydrations).set(targetRef, (state.hydrations.get(targetRef) ?? 0) + 1)
            : state.hydrations,
        };
      });
    }
    const client = getWiredClient();
    if (client?.state !== "ready") return;
    if (pendingThread) void deps.retryHydration("thread", client, getReadyEpoch(), targetRef).catch(() => {});
    if (pendingWatched) void deps.retryHydration("watched", client, getReadyEpoch(), targetRef).catch(() => {});
  }

  function dispatchGenerationReady(): boolean {
    return getWiredClient() === getDispatchReadyClient() && getReadyEpoch() === getDispatchReadyEpoch();
  }

  // A pane can drain its own durable queue while unrelated sessions recover.
  // Reconnect clears authority. A queue change invalidates the display snapshot,
  // but does not undo the pane's reconciliation with this connection.
  function foregroundDispatchReady(ref: string): boolean {
    return (
      foregroundHolds(ref) > 0 &&
      dispatchReplayGateOpen(ref) &&
      deps.threadsStore.getState().mutationAuthorityRefs.has(ref)
    );
  }

  // currentDispatchClient is the dispatch admission: the wired client and its
  // epoch must still be current, and the named ref must pass its fences. The
  // `requireArmed` clause is the dispatcher's own precondition - a ref is
  // dispatched only while it is in dispatchableMutationRefs, the set of refs with
  // durable work waiting. enqueueMutationIntent's fallback asks the SAME question
  // with requireArmed false: it has no durable row of its own, so it cannot be in
  // that set for its own sake, and the clause's absence only means "the client is
  // current and the ref is not fenced" - the admission the fallback needs. The
  // refs that DO hold durable work are covered separately, by the fallback's own
  // ordering guard: undeliveredMutationIds (the committed rows this tab has not
  // proven delivered) plus inflightDurableEnqueues (a durable enqueue for the ref
  // still in flight).
  function currentDispatchClient(
    targetRef?: string,
    method?: string,
    requireArmed = true,
    options?: { storageBlockedAdmissible?: boolean },
  ): AppwireClientLike | null {
    // The dispatch-ready generation is the reconciled one, and reconciliation
    // needs durable storage. With no runtime there is nothing to reconcile, so the
    // wired ready client IS the dispatch generation: a send must still reach the
    // daemon when the tab has no IndexedDB at all (#4194).
    if (
      getMutationRuntime() !== null &&
      !dispatchGenerationReady() &&
      !(requireArmed && targetRef && foregroundDispatchReady(targetRef))
    )
      return null;
    if (targetRef && requireArmed && !isDispatchableMutationRef(targetRef)) return null;
    const state = deps.threadsStore.getState();
    // A storage-blocked ref (its reconcile failed only because storage would not
    // answer) is fenced here like any reconcile failure: the durable dispatcher
    // waits for discovery's retry to reconcile before it can order anything.
    // The send fallback is the one caller that may admit it
    // ({ storageBlockedAdmissible }): a storage wedge must not strand a send,
    // and the fallback's own in-memory ordering guards carry the ordering
    // responsibility instead. Admitting the ref also waives the reconcile still
    // pending for it - that read sits on the same wedge, so waiting for it
    // cannot produce ordering facts anyway.
    const storageBlocked = targetRef !== undefined && state.mutationReconciliationStorageBlocked.has(targetRef);
    const storageBlockedWaived = storageBlocked && options?.storageBlockedAdmissible === true;
    if (
      targetRef &&
      (((storageBlocked || hasPendingMutationReconciliation(targetRef)) && !storageBlockedWaived) ||
        state.stoppingRefs.has(targetRef) ||
        deps.isResumeInFlight(targetRef) ||
        (requireArmed && deps.isShutdownDispatchGated(targetRef)) ||
        // A merely-resumable session's send must dispatch: the hub folds its
        // resume into turn/start, so the obligation does not park the mutation.
        // Only turn/start is carved out of the hub's recovery admission, though,
        // so the exemption holds only for that method: the dispatcher names the
        // record it is about to send (dispatcher.ts's method-aware lookup), and a
        // queued turn/queue/turn/steer/turn/interrupt parks instead of meeting a
        // refusal. The ref-less and pre-record calls pass no method, where the
        // exemption is the readiness answer they always were. Every other
        // obligation (Stop drain, restartRequired) still blocks it.
        //
        // This gate reads resumeOnlyDispatchable, NOT resumeOnlyModel:
        // dispatch asks "is this exact head record admissible?". At the
        // head-of-loop lookup the named record may itself be the turn/start with
        // nothing ahead of it, while resumeOnlyModel's hasQueuedNonSend
        // clause answers the ADMISSION question ("may a NEW send be minted behind
        // this queue?"), where a queued non-send row is genuinely ahead of the
        // candidate. Used here that clause refused the head turn/start before the
        // method-aware recheck could name it, so a ref holding [turn/start,
        // turn/queue] could neither resume nor drain its outbox. The method check
        // below still parks the tail non-send row.
        (state.restartBlockingObligations.has(targetRef) &&
          !(deps.resumeOnlyDispatchable(targetRef) && (method === undefined || method === "turn/start"))) ||
        state.mutationReconciliationFailures.has(targetRef))
    )
      return null;
    if (targetRef && state.threads.get(targetRef)?.status.type === "restartRequired") return null;
    return getWiredClient()?.state === "ready" ? getWiredClient() : null;
  }

  function dropUnpinnedModel(ref: string): void {
    if (canonicalThreadOwnerActive(ref) || hasFinalReleaseOwner(ref)) return;
    deleteCacheLifetimeHeld(ref);
    deps.forgetConsumedQueueRows(ref);
    retireOwnedHydration("thread", ref);
    deletePendingHydration("thread", ref);
    getInflightHydrates().delete(ref);
    retireTrackedHydrationRegistration(ref);
    const dropped = deps.threadsStore.getState().threads.get(ref);
    if (dropped) removeThreadModelIndex(getThreadsIndex(), dropped);
    // The clear's suppression and its lease end with this same final release
    // (removeThreadModel's own rule): premature suppression decays here too,
    // so a ref the pinned drain retires never stays suppressed with no model.
    deps.threadsStore.setState((state) => {
      if (
        !state.threads.has(ref) &&
        !state.frameTimes.has(ref) &&
        !state.hydrations.has(ref) &&
        !state.cacheLifetimes.has(ref)
      )
        return state;
      const threads = shardedMap(state.threads).without(ref);
      const frameTimes = new Map(state.frameTimes);
      frameTimes.delete(ref);
      const hydrations = new Map(state.hydrations);
      hydrations.delete(ref);
      const cacheLifetimes = releaseCacheLifetime(state.cacheLifetimes, ref);
      return { threads, frameTimes, hydrations, cacheLifetimes };
    });
    getResidencyIfCreated()?.removed(ref);
    // With the last durable claim gone, the repair flag follows unless a
    // watcher still holds the ref.
    clearRepairingIfUnowned(ref);
  }

  async function refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void> {
    if (!isCurrentMutationRuntime(runtime)) return;
    // Every dispatch tail - including the discovery-driven ones - re-reads the
    // ref's shared storage, so a refusal whose row another tab settled (this
    // tab's dispatcher never sees that settle) prunes here.
    void pruneSettledTransientRefusals(runtime, targetRefs);
    for (const targetRef of targetRefs) {
      if (!isCurrentMutationRuntime(runtime)) return;
      const generation = getMutationStateGeneration(targetRef);
      const [outbox, optimistic] = await Promise.all([
        runtime.storage.listOutbox(targetRef),
        runtime.storage.listOptimistic(targetRef),
      ]);
      if (!isCurrentMutationRuntime(runtime)) return;
      if (getMutationStateGeneration(targetRef) !== generation) continue;
      replaceUndeliveredMutations(
        targetRef,
        outbox
          .filter((record) => record.state !== "canceled" && record.state !== "superseded")
          .map((record) => record.clientMutationId),
      );
      if (outbox.length > 0) {
        pinThreadMutationRef(targetRef, syncOwners);
        continue;
      }
      if (optimistic.length > 0) {
        pinThreadMutationRef(targetRef, syncOwners);
        deleteDispatchableRef(targetRef);
        continue;
      }
      unpinThreadMutationRef(targetRef, syncOwners, clearRepairingIfUnowned);
      deleteDispatchableRef(targetRef);
      dropUnpinnedModel(targetRef);
    }
  }

  // The pin half of refreshMutationPins alone, for the supersede-discard
  // listener below: its trigger — rows just left the store through a
  // fire-and-forget cleanup — has authority over whether the ref still needs
  // its model pinned, and NONE over whether the ref is dispatchable. An
  // enqueue mid-chain (a parked save replaying against a deadline, exactly the
  // note editor's gated-save staging) re-arms the ref BEFORE its durable write
  // commits, so a full refresh here can read the stores empty and de-arm a
  // dispatch the enqueue chain already scheduled — the pinned-save tests pin
  // that ordering. A pin left armed with no rows costs one no-op dispatch
  // turn on the next discovery; a dispatch killed here costs the user's save.
  async function refreshMutationPinAfterRemoval(runtime: MutationRuntime, targetRef: string): Promise<void> {
    if (!isCurrentMutationRuntime(runtime)) return;
    const generation = getMutationStateGeneration(targetRef);
    const [outbox, optimistic] = await Promise.all([
      runtime.storage.listOutbox(targetRef),
      runtime.storage.listOptimistic(targetRef),
    ]);
    if (!isCurrentMutationRuntime(runtime)) return;
    if (getMutationStateGeneration(targetRef) !== generation) return;
    replaceUndeliveredMutations(
      targetRef,
      outbox
        .filter((record) => record.state !== "canceled" && record.state !== "superseded")
        .map((record) => record.clientMutationId),
    );
    if (outbox.length > 0 || optimistic.length > 0) {
      pinThreadMutationRef(targetRef, syncOwners);
      return;
    }
    unpinThreadMutationRef(targetRef, syncOwners, clearRepairingIfUnowned);
    dropUnpinnedModel(targetRef);
  }

  function scheduleMutationDispatch(runtime: MutationRuntime, targetRefs: Iterable<string>): void {
    if (!isCurrentMutationRuntime(runtime)) return;
    const refs = [...new Set(targetRefs)].filter((targetRef) => isDispatchableMutationRef(targetRef));
    if (refs.length === 0) return;
    void runtime.dispatcher
      .dispatchTargets(refs)
      .then(() => refreshMutationPins(runtime, refs))
      .catch(() => {
        // Durable records remain discoverable by the next ready/lifecycle scan.
      });
  }

  // The outbox's connection-wide discovery wake waits for all ready reads.
  function wakeForegroundDuringRecovery(ref: string): void {
    if (dispatchGenerationReady() || !foregroundDispatchReady(ref)) return;
    const runtime = getMutationRuntime();
    if (runtime) scheduleMutationDispatch(runtime, [ref]);
  }

  // The dispatch gate a durable projection read opens. A resume-only ref's head
  // send parks while its ref's outbox read is in flight (the pending-turns
  // projection fails readiness closed through that window, and the predicate
  // reads it), so the read resolving is what unparks it. Nothing else re-attempts
  // that dispatch, so the projection hands the refs that (re)gained readiness
  // here - the same explicit send-aside publishAndReconcileThreadHydration makes
  // when its reconciliation opens the gate. A ref with no dispatchable mutation
  // is a no-op.
  function notifyReadyForMutationDispatch(refs: Iterable<string>): void {
    const runtime = getMutationRuntime();
    if (!runtime) return;
    scheduleMutationDispatch(runtime, refs);
  }

  // True while the ref's paced-retry timer is live. That timer owns the
  // re-drive of the ref's refused row, so a projection refresh completing in
  // its window must not hand readiness to the dispatcher: the refusal's own
  // notification can trigger exactly that refresh (a reopened row's rollback
  // changed the projected shape), and the hand-off would redeliver the refused
  // row immediately instead of waiting its pace step. The handle is consumed
  // at the timer's fire (markTransientMutationRefusal), so the suppression
  // always has a live re-drive behind it and ends when the timer does - the
  // fired timer itself schedules the dispatch the hand-off would have.
  function transientRefusalRetryPending(targetRef: string): boolean {
    return transientRefusalCancels.has(targetRef);
  }

  function handleDiscoveredMutations(
    runtime: MutationRuntime,
    targetRefs: string[],
    reason: MutationDiscoveryReason,
    idleKeys?: ReadonlyMap<string, string>,
  ): void {
    if (!isCurrentMutationRuntime(runtime)) return;
    const state = deps.threadsStore.getState();
    // The fast scan still sees new work from a tab whose broadcast was lost.
    // Use the durable key here: reconciling an identical accepted copy can
    // advance the read generation without changing the work waiting in storage.
    if (reason === "interval") {
      const previous = runtime.idleRecovery;
      runtime.idleRecovery = new Map();
      const now = performance.now();
      targetRefs = targetRefs.filter((ref) => {
        const key = idleKeys?.get(ref);
        if (key === undefined) return true;
        const last = previous.get(ref);
        if (getPendingThreadHydration(ref) || hasPendingMutationReconciliation(ref)) {
          // A read spanning a tick still covers its original key, not later work.
          if (last) runtime.idleRecovery.set(ref, last);
          return last?.key !== key;
        }
        if (
          last?.key === key &&
          now < last.retryAt &&
          state.threads.has(ref) &&
          state.pendingProjectionLoadedRefs.has(ref)
        ) {
          runtime.idleRecovery.set(ref, last);
          return false;
        }
        // Only a read sends an unanswered request again, so one that waits out
        // its pause is read when that ends. A resend re-queues under a new row,
        // so a pause it starts always comes with a new key.
        const dueAt = getDaemonlessResend(ref)?.dueAt ?? 0;
        runtime.idleRecovery.set(ref, { key, retryAt: dueAt > now ? dueAt : now + 60_000 });
        return true;
      });
    } else {
      for (const ref of targetRefs) runtime.idleRecovery.delete(ref);
    }
    // Storage-blocked refs ride the same retry: the wedge that failed their
    // reconcile lifts with storage itself, and this pass is what re-reads the
    // outbox and re-arms the ref once it does.
    const refs = [
      ...new Set([
        ...targetRefs,
        ...state.mutationReconciliationFailures,
        ...state.mutationReconciliationStorageBlocked,
      ]),
    ];
    // An empty discovery requests a global projection; a fully deferred one does not.
    if (idleKeys && refs.length === 0) return;
    for (const targetRef of refs) pinThreadMutationRef(targetRef, syncOwners);
    notifyMutationPersistence(refs);
    scheduleMutationDispatch(runtime, refs);

    const client = currentDispatchClient();
    if (!client) return;
    const epoch = getDispatchReadyEpoch();
    for (const targetRef of refs) {
      if (hasPendingMutationReconciliation(targetRef)) continue;
      const refState = deps.threadsStore.getState();
      if (
        isDispatchableMutationRef(targetRef) &&
        !refState.mutationReconciliationFailures.has(targetRef) &&
        !refState.mutationReconciliationStorageBlocked.has(targetRef)
      ) {
        retryFailedAcceptedCopyReplay(
          runtime,
          targetRef,
          refState.mutationAuthorityRefs.has(targetRef),
          isCurrentMutationRuntime,
        );
        void refreshUncertainMutationAuthority(runtime, client, epoch, targetRef).catch(() => {
          runtime.idleRecovery.delete(targetRef);
        });
        continue;
      }
      const pending = getPendingThreadHydration(targetRef);
      if (pending?.client === client && pending.epoch === epoch) continue;
      if (
        reason === "interval" &&
        refState.threads.has(targetRef) &&
        refState.mutationAuthorityRefs.has(targetRef) &&
        !refState.mutationReconciliationFailures.has(targetRef) &&
        !refState.mutationReconciliationStorageBlocked.has(targetRef) &&
        discoveryReadIsCurrent(targetRef)
      ) {
        retryFailedAcceptedCopyReplay(runtime, targetRef, true, isCurrentMutationRuntime);
        void hydrateDiscoveryRefForWork(runtime, client, epoch, targetRef, getMutationStateGeneration(targetRef));
        continue;
      }
      void deps.handleReady(client, epoch, targetRef, { paced: true });
    }
  }

  // The only reasons discovery still reads a ref whose last authoritative
  // snapshot is current: live outbox work this pass has not seen (another tab's
  // enqueue, or a send this tab has not dispatched yet), or a durable change
  // that advanced the generation while the storage read was in flight. A
  // canceled or superseded row is dead work. A failed read proves nothing, so
  // it hydrates rather than leaving the ref unreconciled.
  async function hydrateDiscoveryRefForWork(
    runtime: MutationRuntime,
    client: AppwireClientLike,
    epoch: number,
    targetRef: string,
    generation: number,
  ): Promise<void> {
    const hasWork = await runtime.storage
      .listOutbox(targetRef)
      .then((records) => records.some((record) => record.state !== "canceled" && record.state !== "superseded"))
      .catch(() => true);
    if (!hasWork && getMutationStateGeneration(targetRef) === generation) return;
    if (
      !isCurrentMutationRuntime(runtime) ||
      getWiredClient() !== client ||
      getReadyEpoch() !== epoch ||
      client.state !== "ready"
    )
      return;
    const pending = getPendingThreadHydration(targetRef);
    if (pending?.client === client && pending.epoch === epoch) return;
    void deps.handleReady(client, epoch, targetRef, { paced: true });
  }

  async function refreshUncertainMutationAuthority(
    runtime: MutationRuntime,
    client: AppwireClientLike,
    epoch: number,
    targetRef: string,
  ): Promise<void> {
    const records = await runtime.storage.listOutbox(targetRef);
    const model = deps.threadsStore.getState().threads.get(targetRef);
    const stopsRest =
      model !== undefined &&
      runsWithoutDaemon(model.status, model.servingFacts) &&
      unansweredStopsHoldingUnsent(records).length === 0;
    if (
      !records.some((record) => record.state === "blockedUnknown" && !(stopsRest && record.method === "turn/interrupt"))
    )
      return;
    if (!isCurrentMutationRuntime(runtime) || currentDispatchClient() !== client || getDispatchReadyEpoch() !== epoch)
      return;
    if (hasPendingMutationReconciliation(targetRef) || getPendingThreadHydration(targetRef)) return;
    await deps.handleReady(client, epoch, targetRef);
  }

  function getMutationRuntime(): MutationRuntime | null {
    if (getStoredMutationRuntime()) return getStoredMutationRuntime();
    if (!globalThis.indexedDB) return null;

    let runtime: MutationRuntime | null = null;
    const storage =
      getMutationStorageForTests() ??
      new MutationOutboxIndexedDB({
        onWriteStalled: (waiting) => {
          if (isCurrentMutationRuntime(runtime)) deps.threadsStore.setState({ mutationWriteStalled: waiting });
        },
      });
    // A proven delivery is what resolves a committed row's id: the two settle
    // writes are the only place this tab learns that a committed row reached the
    // daemon. `settleReceipt` is the dispatcher's receipt commit and
    // `settleApplied` the live-submission reconciliation. This is what clears a
    // settled row: no read has to succeed for the guard to stand down. The
    // invalidation is unconditional and comes with the settled record's own ref,
    // so a settle for a row this tab never registered still invalidates that
    // ref's in-flight reads (see noteMutationStateChange).
    const settleReceipt = storage.settleReceipt.bind(storage);
    storage.settleReceipt = async (clientMutationId, projectionState, queueEntryIds) => {
      const settled = await settleReceipt(clientMutationId, projectionState, queueEntryIds);
      if (settled) noteHandledMutation(clientMutationId);
      return settled;
    };
    const settleApplied = storage.settleApplied.bind(storage);
    storage.settleApplied = async (clientMutationId, options) => {
      const settled = await settleApplied(clientMutationId, options);
      if (settled) noteHandledMutation(clientMutationId);
      return settled;
    };
    storage.setRetiredIdsListener?.((retiredIds) => {
      for (const retired of retiredIds) noteHandledMutation(retired);
    });
    storage.setSettledListener((targetRef) => noteMutationStateChange(targetRef));
    // §6's note-row supersede discard commits fire-and-forget AFTER the settle
    // that spawned it has already notified — the dispatcher's post-settlement
    // refresh may have completed before the cleanup's write does, and a
    // fire-and-forget write no other path observes leaves the removal invisible
    // to this runtime's projections and pins (the store's supersede-discard
    // test pins the notification; the pin refresh lets a releaseThread drop a
    // model whose row just left). Zero-deletion cleanups included: another tab
    // may have removed the rows, and zero is what leaves this tab's cached
    // projection and pin stale.
    storage.setSupersededDiscardListener((targetRef) => {
      if (!isCurrentMutationRuntime(runtime)) return;
      notifyMutationPersistence([targetRef]);
      void refreshMutationPinAfterRemoval(runtime, targetRef).catch(() => {});
    });
    // One client lookup for both halves of the mutation runtime: the dispatcher
    // asks it per target ref (with the record's method, for the resume-only
    // carve-out), and the outbox asks it ref-less for "is any client ready right
    // now". Wiring them from one function is what keeps the dispatcher's
    // readiness and the outbox's from drifting apart; the method is optional so
    // the same function satisfies the outbox's ref-only lookup too.
    const getClient = (targetRef?: string, method?: string): AppwireClientLike | null =>
      isCurrentMutationRuntime(runtime) ? currentDispatchClient(targetRef, method) : null;
    const dispatcher = new MutationDispatcher(storage, {
      getClient,
      hydratePayload: hydrateMutationPayload,
      getReplayClient: (targetRef, method) =>
        isCurrentMutationRuntime(runtime) ? currentDispatchClient(targetRef, method, false) : null,
      onStorageChange: (targetRefs, cause) => {
        // The dispatcher's own state changes - a settle, a recovery transfer, a
        // blocked reclassification - invalidate in-flight reads for every ref it
        // names, on the rule noteMutationStateChange states.
        for (const targetRef of targetRefs) noteMutationStateChange(targetRef);
        if (isCurrentMutationRuntime(runtime)) {
          // #4342 (round-11 review): the transient refusal's rollback
          // reverted only attempt evidence - fields no queue projection
          // carries - so the browser's projection refresh would read an
          // identical queue, and its newly-loaded hand-off would immediately
          // redispatch the refused row (observed 222 requests in ~350ms for
          // a clean rollback, 169 in ~370ms with residual evidence). Skip the
          // refresh for the unchanged shape; the fence-held cancellation
          // still refreshes, every non-refusal notification refreshes as
          // before, and native's own consumer ignores the cause and re-reads
          // regardless.
          if (cause?.kind !== "transientRefusal" || !cause.projectedShapeUnchanged) {
            notifyMutationPersistence(targetRefs);
          }
          void pruneSettledTransientRefusals(runtime, targetRefs);
          void retireDeliveredPromoteRecoveriesForRefs(runtime, targetRefs);
        }
      },
      onBlockedMutation: (targetRef, client) => {
        if (
          !isCurrentMutationRuntime(runtime) ||
          (currentDispatchClient() ?? currentDispatchClient(targetRef)) !== client
        )
          return;
        deps.threadsStore.setState((state) => {
          const mutationAuthorityRefs = new Set(state.mutationAuthorityRefs);
          mutationAuthorityRefs.delete(targetRef);
          const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
          mutationSnapshotRefs.delete(targetRef);
          // The durable blocking write may have failed, leaving a submitting
          // record. New enqueues must wait for successful reconciliation too.
          return {
            mutationAuthorityRefs,
            mutationSnapshotRefs,
            mutationReconciliationFailures: new Set(state.mutationReconciliationFailures).add(targetRef),
          };
        });
        // Let the periodic discovery pass refresh and reconcile. An immediate
        // read can prove absence while journal writes still fail, creating a
        // read/retry loop without giving persistence time to recover.
        deleteDispatchableRef(targetRef);
      },
      onTransientRefusal: (record) => {
        if (!isCurrentMutationRuntime(runtime)) return;
        markTransientMutationRefusal(runtime, record);
      },
      onRefused: (record) => {
        if (isCurrentMutationRuntime(runtime)) publishUnsentMessage({ clientMutationId: effectiveWireId(record) });
      },
      onClearResponse: applyClearResponse,
      onHumanNoteReconciled: (record) => {
        if (!isCurrentMutationRuntime(runtime)) return;
        const model = trackedThreadModel(deps.threadsStore, record.targetRef);
        if (model) notifyHumanNoteAcknowledged(record, model.humanNote);
      },
      prepareHumanNoteResponse: (record) => {
        const ref = record.targetRef;
        const generation = getNotesUpdateGeneration(ref);
        recordNotesIntentSequence(ref, record.intentSequence);
        return (response) => {
          if (!isCurrentMutationRuntime(runtime)) return;
          const current =
            isCurrentNotesUpdateGeneration(ref, generation) && isLatestNotesIntentSequence(ref, record.intentSequence);
          if (current) {
            deps.threadsStore.setState((state) => ({
              threads: replaceThread(state.threads, ref, (model) => ({ ...model, humanNote: response.note })),
              watchedThreads: replaceThread(state.watchedThreads, ref, (model) => ({
                ...model,
                humanNote: response.note,
              })),
            }));
          }
          notifyHumanNoteAcknowledged(
            record,
            current ? response.note : (trackedThreadModel(deps.threadsStore, ref)?.humanNote ?? response.note),
          );
        };
      },
    });
    const outbox = new MutationOutbox(storage, {
      getClient,
      onDiscover: (targetRefs, reason, idleKeys) => {
        if (runtime) handleDiscoveredMutations(runtime, targetRefs, reason, idleKeys);
      },
      onRecordedElsewhere: (ref, clientMutationIds) => {
        if (isCurrentMutationRuntime(runtime)) publishRecordedElsewhere({ kind: "recorded", ref, clientMutationIds });
      },
      // The browser's own discovery capabilities, named here rather than reached
      // for inside the shared class: sibling tabs over BroadcastChannel, the
      // window's online/focus, the document's visibility, and a timer. A host
      // without them passes nothing and the class does nothing with them.
      createBroadcastChannel: getMutationBroadcastChannelFactoryForTests() ?? browserBroadcastChannelFactory(),
      lifecycleWindow: typeof window === "undefined" ? undefined : window,
      lifecycleDocument: typeof document === "undefined" ? undefined : document,
      setInterval: (callback, milliseconds) => globalThis.setInterval(callback, milliseconds),
      clearInterval: (intervalId) => globalThis.clearInterval(intervalId),
    });
    const initializedRuntime: MutationRuntime = {
      storage,
      dispatcher,
      outbox,
      idleRecovery: new Map(),
      start: Promise.resolve(),
      active: true,
    };
    runtime = initializedRuntime;
    setMutationRuntime(initializedRuntime);
    initializedRuntime.start = outbox.start();
    return initializedRuntime;
  }

  // The refusal for a mutation that needed local persistence this tab does not
  // have. Shared by requireMutationRuntime and the send funnel's no-IndexedDB
  // branch so the two text cannot drift.
  const INDEXEDDB_UNAVAILABLE = "threads store: IndexedDB is unavailable; mutation was not sent";

  function requireMutationRuntime(): MutationRuntime {
    const runtime = getMutationRuntime();
    if (!runtime) throw new Error(INDEXEDDB_UNAVAILABLE);
    return runtime;
  }

  function subscribeMutationPersistence(listener: MutationPersistenceListener): () => void {
    return subscribeMutationPersistenceListener(listener);
  }

  async function readMutationPersistence(targetRef?: string): Promise<MutationPersistenceSnapshot> {
    const runtime = getMutationRuntime();
    if (!runtime) return { outbox: [], optimistic: [], recovery: [] };
    await runtime.start;
    const [outbox, displayed, optimistic, recovery, displayedRecovery] = await Promise.all([
      runtime.storage.listOutbox(targetRef),
      // A retargeted row's durable destination is the resumed ref while the
      // pane the user watches is the displayed one - the canceled strip
      // surfaces such rows under the displayed ref, so the persistence read
      // must load them too or the strip that names them never fills. Rows
      // the main read already returned (the destination ref's own rows)
      // win; the merge stays sorted by intentSequence like both reads.
      targetRef === undefined ? Promise.resolve([]) : runtime.storage.listOutboxDisplayedAt(targetRef),
      runtime.storage.listOptimistic(targetRef),
      runtime.storage.listRecovery(targetRef),
      // The recovery half of the displayed-ref merge: an edited retargeted
      // row's recovery is associated with the displayed session too, or the
      // tray the strip's own Edit opened loses the composition the moment
      // the displayed session reloads its durable projection.
      targetRef === undefined ? Promise.resolve([]) : runtime.storage.listRecoveryDisplayedAt(targetRef),
    ]);
    const seen = new Set(outbox.map((record) => record.clientMutationId));
    const merged = [...outbox];
    for (const record of displayed) {
      if (seen.has(record.clientMutationId)) continue;
      seen.add(record.clientMutationId);
      merged.push(record);
    }
    const seenRecovery = new Set(recovery.map((record) => record.clientMutationId));
    const mergedRecovery = [...recovery];
    for (const record of displayedRecovery) {
      if (seenRecovery.has(record.clientMutationId)) continue;
      seenRecovery.add(record.clientMutationId);
      mergedRecovery.push(record);
    }
    const bySequence = (left: { intentSequence: number }, right: { intentSequence: number }) =>
      left.intentSequence - right.intentSequence;
    merged.sort(bySequence);
    mergedRecovery.sort(bySequence);
    const inQueue = messagesInQueue(merged, mergedRecovery);
    const waiting = new Map(
      mergedRecovery
        .filter((record) => inQueue.has(record.clientMutationId))
        .map((record) => [record.clientMutationId, record]),
    );
    return {
      // A message that nobody may offer shows its words in the row of its cancel.
      outbox: merged.map((record) => {
        const message =
          record.method === "turn/cancelQueued" ? waiting.get(takenBackMessageId(effectiveWireId(record))) : undefined;
        return message
          ? { ...record, optimisticDisplay: { method: record.method, input: message.payload.input } }
          : record;
      }),
      optimistic,
      recovery: mergedRecovery.filter((record) => !waiting.has(record.clientMutationId)),
    };
  }

  // Waits until a queue cancel that asked for its message back is answered, held
  // by a Stop, or ended with its conversation. A message that may have run stays a
  // row for the person to look at.
  function takenBackMessage(ref: string, messageId: string): Promise<MutationRecoveryRecord | undefined> {
    return new Promise((resolve) => {
      const look = async () => {
        const { outbox, recovery } = await readMutationPersistence(ref);
        const message = recovery.find((record) => record.clientMutationId === messageId);
        const asking = outbox.filter((record) => record.state !== "canceled");
        if (!message && messagesInQueue(asking, []).has(messageId)) return;
        unsubscribe();
        resolve(message && !mayHaveRunInQueue(message) ? message : undefined);
      };
      // A read that fails leaves the answer to the next change.
      const lookQuietly = () => void look().catch(() => {});
      const unsubscribe = subscribeMutationPersistence(lookQuietly);
      lookQuietly();
    });
  }

  return {
    INDEXEDDB_UNAVAILABLE,
    subscribeUnsentMessages,
    noteUnsentMessage,
    subscribeRecordedElsewhere,
    publishRecordedElsewhere,
    latestReadSequence,
    announceRecorded,
    isCurrentMutationRuntime,
    discardSupersededInstanceCanceled,
    putThreadModels,
    clearRepairingIfUnowned,
    notifyMutationPersistence,
    currentDispatchClient,
    dropUnpinnedModel,
    refreshMutationPins,
    refreshMutationPinAfterRemoval,
    scheduleMutationDispatch,
    wakeForegroundDuringRecovery,
    notifyReadyForMutationDispatch,
    transientRefusalRetryPending,
    handleDiscoveredMutations,
    getMutationRuntime,
    requireMutationRuntime,
    subscribeMutationPersistence,
    readMutationPersistence,
    takenBackMessage,
    reset() {
      clearDaemonlessResends();
      for (const cancelRetry of transientRefusalCancels.values()) cancelRetry();
      transientRefusalCancels.clear();
    },
  };
}
