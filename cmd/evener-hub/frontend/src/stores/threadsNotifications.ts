// Live wire notification routing, folding, settlement triggers, and store
// publication transitions for the threads store. Owns conversationSnapshots and
// the transient transition markers used by synchronous subscribers.

import {
  type AnyNotification,
  type AppwireClientLike,
  compareBootGeneration,
  liveBootGeneration,
  type ModelListResponse,
  notificationRoutingKey,
  pruneBackgroundHistoryBodies,
  type ThreadModel,
  withDisplay,
} from "@evener/appwire-client";
import {
  notificationMutationIdentities,
  transcriptMutationIds,
  validConsumedClientMutationIds,
} from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import { isEntryTranscriptBackgroundOnly } from "./entryTranscriptRoutes";
import type { MutationRecord } from "./mutationOutbox";
import { captureOutlineHistory, captureOutlineOverlay } from "./outlineTranscriptSync";
import { filterOverlayNotices } from "./overlayNotices";
import { appendFrameTime } from "./threadsErrors";
import {
  adoptThreadSourceBootGeneration,
  collectPendingRefs,
  type HydrationOwnerKind,
  notificationRef,
  type PendingThreadHydration,
  targetsPendingHydration,
} from "./threadsHydration";
import {
  normalizeBackgroundHistoryBodies,
  routeByNotificationKey,
  statusLeavesWaitUnread,
  type ThreadModelIndex,
} from "./threadsPublication";
import {
  applyThreadUpdates,
  applyToMap,
  foldCanonicalNotification,
  isFallbackInvalidatingPush,
  newlyInvalidatedHistoryRefs,
} from "./threadsResync";
import type { MutationRuntime } from "./threadsSend";
import type { HydrationIntent, RecordedElsewhereChange, ThreadsStoreState } from "./threadsTypes";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

const EMPTY_PENDING_REFS: ReadonlySet<string> = new Set();

export interface ThreadsNotificationsDeps {
  store: StoreApi<ThreadsStoreState>;
  activeStops: ReadonlyMap<string, unknown>;
  invalidateResumeOnlyForReconnect(model: ThreadModel): ThreadModel;
  modelCatalogUpdatedHost(n: AnyNotification): string | undefined;
  modelListsByHost: Map<string, { cached?: ModelListResponse; pending?: Promise<ModelListResponse> }>;
  currentRefsByThreadId: ReadonlyMap<string, Set<string>>;
  currentAppliedSequences: Map<string, number>;
  trackedThreadModel(ref: string): ThreadModel | undefined;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  pendingWatchedHydrations: Map<string, PendingThreadHydration>;
  threadsIndex: ThreadModelIndex;
  watchedThreadsIndex: ThreadModelIndex;
  heldBackgroundOverlays: Map<string, ThreadModel["overlay"]>;
  watchIncludeTurns: ReadonlyMap<string, boolean>;
  reserveResidencyPending(ref: string, bytes: number): boolean;
  scheduleOwnedHydrationRetry(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void;
  invalidateGoalResponseFallback(ref: string): void;
  invalidateNotesResponseFallback(ref: string): void;
  getMutationRuntime(): MutationRuntime | null;
  consumeQueueRows(
    ref: string,
    previous: ThreadModel | undefined,
    consumed: readonly string[],
    nextQueue?: ThreadModel["queue"],
  ): boolean;
  noteMutationStateChange(ref: string): void;
  pendingConsumedSettlements: Map<string, Set<string>>;
  consumedQueueRows: ReadonlyMap<string, unknown>;
  pruneConsumedQueueRows(ref: string, model: ThreadModel | undefined): void;
  settleConsumedFromModel(runtime: MutationRuntime, ref: string, model: ThreadModel): void;
  publishRecordedElsewhere(change: RecordedElsewhereChange): void;
  announceRecorded(runtime: MutationRuntime, removed: readonly MutationRecord[]): void;
  refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void>;
  handleReady(client: AppwireClientLike, epoch: number, ref?: string): Promise<void>;
  refreshTrackedThread(
    client: AppwireClientLike,
    epoch: number,
    ref: string,
    force?: boolean,
    opts?: { intent?: HydrationIntent },
  ): Promise<unknown>;
  refreshWatchedThread(client: AppwireClientLike, epoch: number, ref: string, force?: boolean): Promise<void>;
  hydrationIntentFor(ref: string): HydrationIntent;
}

export function createThreadsNotifications(deps: ThreadsNotificationsDeps) {
  const {
    store,
    activeStops,
    invalidateResumeOnlyForReconnect,
    modelListsByHost,
    currentRefsByThreadId,
    currentAppliedSequences,
    pendingThreadHydrations,
    pendingWatchedHydrations,
    threadsIndex,
    watchedThreadsIndex,
    heldBackgroundOverlays,
    watchIncludeTurns,
    pendingConsumedSettlements,
    consumedQueueRows,
  } = deps;

  // Keep one base per live model, never a chain of revisions.
  const conversationSnapshots = new WeakMap<ThreadModel, ThreadModel>();

  // The exact previous/next pair the notification currently being folded is
  // about to publish, and the refs its own fold rewrote. A subscriber that runs
  // inside that publication can name those refs instead of diffing the whole
  // map; every other write sees undefined and reconciles from its snapshots.
  let notificationThreadsTransition:
    | {
        previous: ReadonlyMap<string, ThreadModel>;
        next: ReadonlyMap<string, ThreadModel>;
        changedRefs: readonly string[];
      }
    | undefined;

  // A delta can update just a watched delegate. The exact pre-write state
  // distinguishes its publication from any nested write by a subscriber.
  let beforeStreamDelta: ThreadsStoreState | undefined;

  function foldNotificationForStore(
    model: ThreadModel,
    notification: AnyNotification,
    now: number,
    previous: ThreadModel = model,
  ): { model: ThreadModel; endedResumeOnly: boolean } {
    return foldCanonicalNotification(
      conversationSnapshots,
      activeStops,
      invalidateResumeOnlyForReconnect,
      model,
      notification,
      now,
      previous,
    );
  }

  function changedThreadRefs(state: ThreadsStoreState, previous: ThreadsStoreState): readonly string[] | undefined {
    const transition = notificationThreadsTransition;
    if (transition === undefined || state.threads !== transition.next || previous.threads !== transition.previous)
      return undefined;
    return transition.changedRefs;
  }

  function routedRefsFor(route: ReturnType<typeof notificationRoutingKey>): string[] {
    if (!route) return [];
    return "ref" in route ? [route.ref] : [...(currentRefsByThreadId.get(route.threadId) ?? [])];
  }

  // A live frame stamps the generation its own publisher booted under. Adoption
  // precedes this frame's own fold so a replacement's first frame retires the
  // daemon it replaced.
  function adoptNotificationBootGeneration(
    n: AnyNotification,
    refs: readonly string[],
    wiredClient: AppwireClientLike | null,
  ): void {
    if (!wiredClient) return;
    if (n.method !== "evener/delegate/updated" && n.method !== "history/updated" && n.method !== "overlay/upserted") {
      return;
    }
    const stamped = (n.params as { bootGeneration?: string }).bootGeneration;
    const live = liveBootGeneration(stamped);
    for (const ref of refs) {
      adoptThreadSourceBootGeneration(wiredClient, ref, live, deps.trackedThreadModel(ref)?.history?.bootGeneration);
    }
  }

  function advanceAppliedSequences(n: AnyNotification, refs: readonly string[]): void {
    for (const ref of refs) {
      const pending = pendingThreadHydrations.get(ref);
      if (pending && targetsPendingHydration(n, pending)) continue;
      currentAppliedSequences.set(ref, (currentAppliedSequences.get(ref) ?? 0) + 1);
    }
  }

  function collectPendingRefsFor(
    pendingMap: Map<string, PendingThreadHydration>,
    kind: HydrationOwnerKind,
    n: AnyNotification,
    acceptedPendingRefs: Set<string> | undefined,
  ): ReadonlySet<string> {
    if (pendingMap.size === 0) return EMPTY_PENDING_REFS;
    const refs = new Set<string>();
    collectPendingRefs(
      pendingMap,
      kind,
      n,
      refs,
      acceptedPendingRefs,
      currentAppliedSequences,
      deps.reserveResidencyPending,
      deps.scheduleOwnedHydrationRetry,
    );
    return refs.size > 0 ? refs : EMPTY_PENDING_REFS;
  }

  // A fresh foreground lifetime is restoring this display from the durable
  // outline; frames that land during the lookup keep their live bodies but
  // must not publish the held notices.
  function applyHeldBackgroundOverlay(ref: string, displayed: ThreadModel, n: AnyNotification): ThreadModel {
    const held = heldBackgroundOverlays.get(ref);
    if (held !== undefined) {
      let nextHeld = held;
      if (n.method === "overlay/reset") {
        nextHeld = Object.fromEntries(
          Object.entries(held).filter(([, entry]) => entry?.streamId !== n.params.streamId),
        );
      }
      const newNotices = filterOverlayNotices(displayed.overlay, true);
      if (Object.keys(newNotices).length > 0) nextHeld = { ...nextHeld, ...newNotices };
      if (nextHeld !== held) heldBackgroundOverlays.set(ref, nextHeld);
    }
    const overlay = filterOverlayNotices(displayed.overlay, false);
    return displayed.history === undefined
      ? { ...displayed, overlay }
      : withDisplay(displayed, displayed.history, overlay);
  }

  function transformLiveThreadUpdate(
    ref: string,
    model: ThreadModel,
    previous: ThreadModel | undefined,
    n: AnyNotification,
    liveHistory: boolean,
    liveOverlay: boolean,
    deltaKey: string | undefined,
  ): ThreadModel {
    const captured = liveHistory ? captureOutlineHistory(ref, model, previous, true) : model;
    if (liveOverlay) captureOutlineOverlay(ref, captured, previous?.overlay, deltaKey);
    const displayed =
      n.method !== "overlay/delta" && isEntryTranscriptBackgroundOnly(ref)
        ? normalizeBackgroundHistoryBodies(ref, captured)
        : captured;
    return heldBackgroundOverlays.has(ref) ? applyHeldBackgroundOverlay(ref, displayed, n) : displayed;
  }

  function invalidateFallbackRefs(
    n: AnyNotification,
    acceptedGoalRefs: Set<string>,
    acceptedNotesRefs: Set<string>,
    acceptedThreads: readonly string[],
    acceptedWatchedThreads: readonly string[],
  ): void {
    if (n.method === "evener/goal/updated") {
      for (const ref of acceptedThreads) acceptedGoalRefs.add(ref);
      for (const ref of acceptedWatchedThreads) acceptedGoalRefs.add(ref);
      for (const ref of acceptedGoalRefs) deps.invalidateGoalResponseFallback(ref);
    } else if (n.method === "evener/notes/updated") {
      for (const ref of acceptedThreads) acceptedNotesRefs.add(ref);
      for (const ref of acceptedWatchedThreads) acceptedNotesRefs.add(ref);
      for (const ref of acceptedNotesRefs) deps.invalidateNotesResponseFallback(ref);
    }
  }

  function isAcceptedHistoryFrame(
    n: AnyNotification,
    settlementRef: string,
    settledModel: ThreadModel | undefined,
    mutationIdentities: readonly string[],
    acceptedFrameRefs: ReadonlySet<string>,
  ): boolean {
    if (n.method !== "history/updated") return false;
    const heldHistory = settledModel?.history;
    const historyInvalid =
      heldHistory?.invalidatedAtGeneration !== undefined ||
      heldHistory?.awaited !== undefined ||
      heldHistory?.failed !== undefined;
    if (historyInvalid) return false;
    const frameEpoch = typeof n.params.epoch === "number" ? n.params.epoch : undefined;
    const staleEpoch = frameEpoch !== undefined && heldHistory?.epoch !== undefined && frameEpoch < heldHistory.epoch;
    if (staleEpoch) return false;
    // The shared history authority ignores an older-boot frame even at an equal
    // or higher epoch.
    const staleBoot =
      heldHistory !== undefined &&
      compareBootGeneration(heldHistory.bootGeneration, n.params.bootGeneration) === "ignore";
    if (staleBoot) return false;
    if (acceptedFrameRefs.has(settlementRef)) return true;
    return (n.params.items ?? []).some(
      (item) => "clientMutationId" in item && mutationIdentities.includes(String(item.clientMutationId)),
    );
  }

  function settleQueueChangedNotification(
    n: Extract<AnyNotification, { method: "thread/queueChanged" }>,
    settlementRef: string,
    previousThreads: ReadonlyMap<string, ThreadModel>,
    runtime: MutationRuntime | null,
  ): void {
    const consumed = validConsumedClientMutationIds(n.params.consumedClientMutationIds);
    const consumedFrom = previousThreads.get(settlementRef) ?? store.getState().watchedThreads.get(settlementRef);
    // A frame behind the snapshot the client already holds cannot prove a
    // removal; only a forward revision moves the queue it describes.
    const frameQueue = n.params.queue.revision > (consumedFrom?.queue?.revision ?? -1) ? n.params.queue : undefined;
    const carried = deps.consumeQueueRows(settlementRef, consumedFrom, consumed, frameQueue);
    deps.noteMutationStateChange(settlementRef);
    store.setState((state) => {
      if (!state.mutationSnapshotRefs.has(settlementRef)) return state;
      const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
      mutationSnapshotRefs.delete(settlementRef);
      return { mutationSnapshotRefs };
    });
    if (consumed.length === 0 && !carried) return;
    if (runtime && consumed.length > 0) {
      const pending = pendingConsumedSettlements.get(settlementRef) ?? new Set<string>();
      for (const id of consumed) pending.add(id);
      pendingConsumedSettlements.set(settlementRef, pending);
    }
    const client = getWiredClient();
    if (!client) return;
    const epoch = getReadyEpoch();
    void deps.refreshTrackedThread(client, epoch, settlementRef, true, {
      intent: deps.hydrationIntentFor(settlementRef),
    });
    void deps.refreshWatchedThread(client, epoch, settlementRef, true);
  }

  function reconcileNotificationIdentities(
    n: AnyNotification,
    settlementRef: string,
    settledModel: ThreadModel | undefined,
    mutationIdentities: readonly string[],
    acceptedFrame: boolean,
    withheld: boolean,
    runtime: MutationRuntime | null,
  ): void {
    if (!runtime) return;
    let retireIds = mutationIdentities;
    let retainIds: string[] = [];
    if (!acceptedFrame && mutationIdentities.length > 0) {
      const transcriptIds = settledModel ? transcriptMutationIds(settledModel) : undefined;
      const queueIds = new Set(settledModel?.queue?.clientMutationIds ?? []);
      retireIds = transcriptIds ? mutationIdentities.filter((id) => transcriptIds.has(id)) : [];
      retainIds = transcriptIds ? mutationIdentities.filter((id) => queueIds.has(id) && !transcriptIds.has(id)) : [];
    }
    if (withheld && acceptedFrame && n.method === "history/updated") {
      // A drain or promotion also speaks for the messages it took along.
      const recorded = (n.params.items ?? []).filter((item) => item.clientMutationId);
      const inputIds = recorded.flatMap((item) => item.conversationInputIds ?? []);
      retireIds = [...new Set([...retireIds, ...inputIds.map((id) => id.replace(/^client:/, ""))])];
    }
    if (retireIds.length > 0) {
      if (withheld) {
        deps.publishRecordedElsewhere({ kind: "recorded", ref: settlementRef, clientMutationIds: retireIds });
      }
      void runtime.dispatcher
        .reconcileIdentities(retireIds)
        .then((removed) => {
          deps.announceRecorded(runtime, removed);
          return deps.refreshMutationPins(runtime, [settlementRef]);
        })
        .catch(() => {
          // A later snapshot or receipt retries the same identity settlement.
        });
    }
    if (retainIds.length > 0) {
      void runtime.dispatcher
        .reconcileIdentities(retainIds, { retainDisplayCopy: true })
        .then(() => deps.refreshMutationPins(runtime, [settlementRef]))
        .catch(() => {
          // A later snapshot or receipt retries the same identity settlement.
        });
    }
    if (acceptedFrame && settledModel && !withheld) {
      deps.settleConsumedFromModel(runtime, settlementRef, settledModel);
    }
    // A cancellation announces itself as provenance, never as a consumed queue
    // frame, so this is where its retained copy has to settle.
    if (
      settledModel &&
      !withheld &&
      n.method === "thread/conversation-provenance/changed" &&
      (settledModel.conversationProvenance?.retiredInputs.length ||
        pendingConsumedSettlements.has(settlementRef) ||
        consumedQueueRows.has(settlementRef))
    ) {
      deps.pruneConsumedQueueRows(settlementRef, settledModel);
      deps.settleConsumedFromModel(runtime, settlementRef, settledModel);
    }
  }

  function settleNotificationMutations(
    n: AnyNotification,
    mutationIdentities: readonly string[],
    acceptedFrameRefs: ReadonlySet<string>,
    previousThreads: ReadonlyMap<string, ThreadModel>,
    threads: ReadonlyMap<string, ThreadModel>,
    watchedThreads: ReadonlyMap<string, ThreadModel>,
    nextThreads: ReadonlyMap<string, ThreadModel> | undefined,
    nextWatchedThreads: ReadonlyMap<string, ThreadModel> | undefined,
    pendingRefs: ReadonlySet<string>,
    pendingWatchedRefs: ReadonlySet<string>,
  ): void {
    const settlementRef = notificationRef(n);
    const shouldSettle =
      mutationIdentities.length > 0 ||
      n.method === "thread/queueChanged" ||
      n.method === "thread/conversation-provenance/changed";
    if (!shouldSettle || !settlementRef) return;
    const runtime = deps.getMutationRuntime();
    if (n.method === "thread/queueChanged") {
      settleQueueChangedNotification(n, settlementRef, previousThreads, runtime);
      return;
    }
    const settledModel =
      nextThreads?.get(settlementRef) ??
      nextWatchedThreads?.get(settlementRef) ??
      threads.get(settlementRef) ??
      watchedThreads.get(settlementRef);
    const acceptedFrame = isAcceptedHistoryFrame(n, settlementRef, settledModel, mutationIdentities, acceptedFrameRefs);
    const withheld = (threads.has(settlementRef) ? pendingRefs : pendingWatchedRefs).has(settlementRef);
    reconcileNotificationIdentities(
      n,
      settlementRef,
      settledModel,
      mutationIdentities,
      acceptedFrame,
      withheld,
      runtime,
    );
  }

  function toolSurfaceChanged(
    n: AnyNotification,
    before: ThreadModel | undefined,
    after: ThreadModel | undefined,
  ): boolean {
    if (!before || !after) return false;
    if (n.method === "evener/goal/updated") return Boolean(before.goal) !== Boolean(after.goal);
    if (n.method === "thread/model/changed") {
      return before.modelProvider !== after.modelProvider || before.model !== after.model;
    }
    return false;
  }

  function collectRefreshRefs(
    n: AnyNotification,
    beforeMap: ReadonlyMap<string, ThreadModel>,
    afterMap: ReadonlyMap<string, ThreadModel> | undefined,
    changedRefs: readonly string[],
    surfaceBeforeMap: ReadonlyMap<string, ThreadModel> = beforeMap,
  ): Set<string> {
    const refreshRefs = new Set(newlyInvalidatedHistoryRefs(beforeMap, afterMap, changedRefs));
    for (const ref of changedRefs) {
      const after = afterMap?.get(ref);
      if (toolSurfaceChanged(n, surfaceBeforeMap.get(ref), after)) refreshRefs.add(ref);
      const before = beforeMap.get(ref);
      if (before !== undefined && after !== undefined && statusLeavesWaitUnread(n, before, after)) {
        refreshRefs.add(ref);
      }
    }
    return refreshRefs;
  }

  function clearEndedResumeOnlyObligations(endedRefs: ReadonlySet<string>): void {
    if (endedRefs.size === 0) return;
    store.setState((state) => {
      const restartBlockingObligations = new Map(state.restartBlockingObligations);
      for (const ref of endedRefs) restartBlockingObligations.delete(ref);
      return { restartBlockingObligations };
    });
  }

  function triggerRefreshReads(refreshThreadRefs: ReadonlySet<string>, refreshWatchedRefs: ReadonlySet<string>): void {
    if (refreshThreadRefs.size === 0 && refreshWatchedRefs.size === 0) return;
    const client = getWiredClient();
    if (!client) return;
    const epoch = getReadyEpoch();
    for (const ref of refreshThreadRefs) {
      void deps.refreshTrackedThread(client, epoch, ref, true, { intent: deps.hydrationIntentFor(ref) });
    }
    for (const ref of refreshWatchedRefs) {
      void deps.refreshWatchedThread(client, epoch, ref, true);
    }
  }

  function handleNotification(n: AnyNotification): void {
    if (n.method === "evener/thread/resync") {
      // Short-circuits before the generic fold so the invalidation trigger
      // below never double-issues a second read for the resynced ref.
      const client = getWiredClient();
      if (client) void deps.handleReady(client, getReadyEpoch(), n.params.ref);
      return;
    }
    const updatedHost = deps.modelCatalogUpdatedHost(n);
    if (updatedHost !== undefined) modelListsByHost.delete(updatedHost);
    const mutationIdentities = notificationMutationIdentities(n);
    const now = Date.now();
    const wiredClient = getWiredClient();
    const refs = routedRefsFor(notificationRoutingKey(n));
    const previousThreads = store.getState().threads;
    if (refs.length > 0) {
      adoptNotificationBootGeneration(n, refs, wiredClient);
      advanceAppliedSequences(n, refs);
    }

    const acceptedGoalRefs = new Set<string>();
    const acceptedNotesRefs = new Set<string>();
    const acceptedPendingRefs = isFallbackInvalidatingPush(n.method)
      ? n.method === "evener/goal/updated"
        ? acceptedGoalRefs
        : acceptedNotesRefs
      : undefined;
    const pendingRefs = collectPendingRefsFor(pendingThreadHydrations, "thread", n, acceptedPendingRefs);
    const pendingWatchedRefs = collectPendingRefsFor(pendingWatchedHydrations, "watched", n, acceptedPendingRefs);

    // Read after the frame was offered to the pending reads: one that cannot
    // hold it publishes what it held.
    const { threads, frameTimes, watchedThreads } = store.getState();
    const threadResult = applyToMap(
      routeByNotificationKey,
      foldNotificationForStore,
      threads,
      threadsIndex,
      n,
      now,
      pendingRefs,
      previousThreads,
    );
    const watchedResult = applyToMap(
      routeByNotificationKey,
      foldNotificationForStore,
      watchedThreads,
      watchedThreadsIndex,
      n,
      now,
      pendingWatchedRefs,
    );

    const liveHistory = n.method === "history/updated";
    const deltaKey = n.method === "overlay/delta" ? n.params.key : undefined;
    const liveOverlay =
      n.method === "overlay/upserted" ||
      n.method === "overlay/delta" ||
      n.method === "overlay/reset" ||
      n.method === "overlay/end";
    const nextThreads = applyThreadUpdates(threads, threadResult.updated, (ref, model) =>
      transformLiveThreadUpdate(ref, model, threads.get(ref), n, liveHistory, liveOverlay, deltaKey),
    );
    const nextWatchedThreads = applyThreadUpdates(watchedThreads, watchedResult.updated, (ref, model) => {
      const captured = liveHistory ? captureOutlineHistory(ref, model, watchedThreads.get(ref), true) : model;
      if (liveOverlay) captureOutlineOverlay(ref, captured, watchedThreads.get(ref)?.overlay, deltaKey);
      return watchIncludeTurns.get(ref) ? captured : pruneBackgroundHistoryBodies(captured);
    });

    invalidateFallbackRefs(
      n,
      acceptedGoalRefs,
      acceptedNotesRefs,
      threadResult.acceptedRefs,
      watchedResult.acceptedRefs,
    );
    const acceptedFrameRefs = new Set(threadResult.changedRefs);
    settleNotificationMutations(
      n,
      mutationIdentities,
      acceptedFrameRefs,
      previousThreads,
      threads,
      watchedThreads,
      nextThreads,
      nextWatchedThreads,
      pendingRefs,
      pendingWatchedRefs,
    );
    if (!nextThreads && !nextWatchedThreads && acceptedFrameRefs.size === 0) return;

    const patch: Partial<ThreadsStoreState> = {};
    if (nextThreads) patch.threads = nextThreads;
    if (nextThreads || acceptedFrameRefs.size > 0) {
      const nextFrameTimes = new Map(frameTimes);
      for (const ref of acceptedFrameRefs) nextFrameTimes.set(ref, appendFrameTime(frameTimes.get(ref) ?? [], now));
      patch.frameTimes = nextFrameTimes;
    }
    if (nextWatchedThreads) patch.watchedThreads = nextWatchedThreads;
    if (nextThreads) {
      notificationThreadsTransition = {
        previous: previousThreads,
        next: nextThreads,
        changedRefs: threadResult.changedRefs,
      };
    }
    if (n.method === "overlay/delta") beforeStreamDelta = store.getState();
    try {
      store.setState(patch);
    } finally {
      beforeStreamDelta = undefined;
      notificationThreadsTransition = undefined;
    }

    clearEndedResumeOnlyObligations(
      new Set([...threadResult.endedResumeOnlyRefs, ...watchedResult.endedResumeOnlyRefs]),
    );
    const refreshThreadRefs = collectRefreshRefs(n, threads, nextThreads, threadResult.changedRefs, previousThreads);
    const refreshWatchedRefs = collectRefreshRefs(n, watchedThreads, nextWatchedThreads, watchedResult.changedRefs);
    triggerRefreshReads(refreshThreadRefs, refreshWatchedRefs);
  }

  return {
    conversationSnapshots,
    foldNotificationForStore,
    changedThreadRefs,
    handleNotification,
    get beforeStreamDelta() {
      return beforeStreamDelta;
    },
  };
}
