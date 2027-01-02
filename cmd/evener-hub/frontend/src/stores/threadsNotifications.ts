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

  function handleNotification(n: AnyNotification): void {
    if (n.method === "evener/thread/resync") {
      // A resync always re-reads the named ref, legacy and v6 threads alike:
      // legacy has no history.invalidatedAtGeneration for the generic
      // invalidation trigger below to notice, and a v6 model's re-read
      // naturally replaces (rather than merges) on this response, since a
      // resync's epoch/bootGeneration is newer by construction - readDisposition
      // takes that from the response's own identity, with no separate
      // invalidation step needed. Short-circuits before the generic fold so the
      // invalidation trigger below never double-issues a second read for it.
      const client = getWiredClient();
      if (client) void deps.handleReady(client, getReadyEpoch(), n.params.ref);
      return;
    }
    const updatedHost = deps.modelCatalogUpdatedHost(n);
    if (updatedHost !== undefined) modelListsByHost.delete(updatedHost);
    const mutationIdentities = notificationMutationIdentities(n);
    const now = Date.now();
    const wiredClient = getWiredClient();
    const route = notificationRoutingKey(n);
    const previousThreads = store.getState().threads;
    if (route) {
      const refs = "ref" in route ? [route.ref] : [...(currentRefsByThreadId.get(route.threadId) ?? [])];
      // A live frame stamps the generation its own publisher booted under. Every
      // activity store this tab holds for the routed refs adopts it, and adopts
      // nothing from a frame naming no owner (an older peer, or a hub-synthesized
      // notice). Adoption precedes this frame's own fold: a replacement's first
      // frame is what retires the daemon it replaced. A `history/updated` from the
      // hub's saved fallback carries `daemonless`, which is provenance for the
      // recorded history rather than a claim the daemon exited.
      if (n.method === "evener/delegate/updated" || n.method === "history/updated" || n.method === "overlay/upserted") {
        const stamped = (n.params as { bootGeneration?: string }).bootGeneration;
        const live = liveBootGeneration(stamped);
        if (wiredClient) {
          for (const ref of refs) {
            adoptThreadSourceBootGeneration(
              wiredClient,
              ref,
              live,
              deps.trackedThreadModel(ref)?.history?.bootGeneration,
            );
          }
        }
      }
    }
    if (route) {
      const refs = "ref" in route ? [route.ref] : [...(currentRefsByThreadId.get(route.threadId) ?? [])];
      for (const ref of refs) {
        const pending = pendingThreadHydrations.get(ref);
        if (pending && targetsPendingHydration(n, pending)) continue;
        const sequence = (currentAppliedSequences.get(ref) ?? 0) + 1;
        currentAppliedSequences.set(ref, sequence);
      }
    }
    // Accepted fallback-invalidating refs, one set per family: goal pushes
    // invalidate the goal fallback, notes pushes the notes fallback. A push never invalidates another family's
    // fallback (a urls/updated carries no note state, so it must not retire
    // a setHumanNote response commit).
    const acceptedGoalRefs = new Set<string>();
    const acceptedNotesRefs = new Set<string>();
    let acceptedPendingRefs: Set<string> | undefined;
    if (isFallbackInvalidatingPush(n.method)) {
      acceptedPendingRefs = n.method === "evener/goal/updated" ? acceptedGoalRefs : acceptedNotesRefs;
    }
    // Pending-hydration routing: pendingThreadHydrations/pendingWatchedHydrations
    // are intentionally left as plain map iterations (NOT indexed). They are
    // usually tiny — at most one entry per in-flight thread/read (bounded by
    // concurrent pane mounts and reconnect fan-out), not per tracked thread —
    // and targetsPendingHydration's decision depends on the pending record's
    // own learned routing (ref/threadId), so an index would add maintenance
    // surface to every hydration begin/publish/release for no measurable win.
    // The hot path this store pays per delta is the threads/watchedThreads
    // fan-out, which IS indexed (see applyToMap).
    let pendingRefs: ReadonlySet<string> = EMPTY_PENDING_REFS;
    if (pendingThreadHydrations.size > 0) {
      const refs = new Set<string>();
      collectPendingRefs(
        pendingThreadHydrations,
        "thread",
        n,
        refs,
        acceptedPendingRefs,
        currentAppliedSequences,
        deps.reserveResidencyPending,
        deps.scheduleOwnedHydrationRetry,
      );
      if (refs.size > 0) pendingRefs = refs;
    }
    let pendingWatchedRefs: ReadonlySet<string> = EMPTY_PENDING_REFS;
    if (pendingWatchedHydrations.size > 0) {
      const refs = new Set<string>();
      collectPendingRefs(
        pendingWatchedHydrations,
        "watched",
        n,
        refs,
        acceptedPendingRefs,
        currentAppliedSequences,
        deps.reserveResidencyPending,
        deps.scheduleOwnedHydrationRetry,
      );
      if (refs.size > 0) pendingWatchedRefs = refs;
    }
    // Read after the frame was offered to the pending reads: one that cannot hold
    // it publishes what it held.
    const { threads, frameTimes, watchedThreads } = store.getState();
    const {
      updated: threadUpdates,
      changedRefs: changedThreads,
      acceptedRefs: acceptedThreads,
      endedResumeOnlyRefs: endedThreadsResumeOnly,
    } = applyToMap(
      routeByNotificationKey,
      foldNotificationForStore,
      threads,
      threadsIndex,
      n,
      now,
      pendingRefs,
      previousThreads,
    );
    const {
      updated: watchedUpdates,
      changedRefs: changedWatchedThreads,
      acceptedRefs: acceptedWatchedThreads,
      endedResumeOnlyRefs: endedWatchedResumeOnly,
    } = applyToMap(
      routeByNotificationKey,
      foldNotificationForStore,
      watchedThreads,
      watchedThreadsIndex,
      n,
      now,
      pendingWatchedRefs,
    );
    // The background-only projection belongs to the entry the frame rewrote, so
    // it is folded into that entry as it is published rather than into a second
    // whole-map pass.
    const liveHistory = n.method === "history/updated";
    const deltaKey = n.method === "overlay/delta" ? n.params.key : undefined;
    const liveOverlay =
      n.method === "overlay/upserted" ||
      n.method === "overlay/delta" ||
      n.method === "overlay/reset" ||
      n.method === "overlay/end";
    // The hydrator and the queued live write need the frame's complete bodies;
    // the background-only display prunes them only after the capture has taken
    // its copy.
    const nextThreads = applyThreadUpdates(threads, threadUpdates, (ref, model) => {
      const captured = liveHistory ? captureOutlineHistory(ref, model, threads.get(ref), true) : model;
      if (liveOverlay) captureOutlineOverlay(ref, captured, threads.get(ref)?.overlay, deltaKey);
      const displayed =
        n.method !== "overlay/delta" && isEntryTranscriptBackgroundOnly(ref)
          ? normalizeBackgroundHistoryBodies(ref, captured)
          : captured;
      // A fresh foreground lifetime is restoring this display from the durable
      // outline; frames that land during the lookup keep their live bodies but
      // must not publish the held notices.
      if (heldBackgroundOverlays.has(ref)) {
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
      return displayed;
    });
    const nextWatchedThreads = applyThreadUpdates(watchedThreads, watchedUpdates, (ref, model) => {
      const captured = liveHistory ? captureOutlineHistory(ref, model, watchedThreads.get(ref), true) : model;
      if (liveOverlay) captureOutlineOverlay(ref, captured, watchedThreads.get(ref)?.overlay, deltaKey);
      return watchIncludeTurns.get(ref) ? captured : pruneBackgroundHistoryBodies(captured);
    });
    const publishableThreads = nextThreads;
    const publishableChangedThreads = changedThreads;
    const publishableEndedResumeOnly = endedThreadsResumeOnly;
    if (n.method === "evener/goal/updated") {
      for (const ref of acceptedThreads) acceptedGoalRefs.add(ref);
      for (const ref of acceptedWatchedThreads) acceptedGoalRefs.add(ref);
      for (const ref of acceptedGoalRefs) deps.invalidateGoalResponseFallback(ref);
    }
    if (n.method === "evener/notes/updated") {
      for (const ref of acceptedThreads) acceptedNotesRefs.add(ref);
      for (const ref of acceptedWatchedThreads) acceptedNotesRefs.add(ref);
      for (const ref of acceptedNotesRefs) deps.invalidateNotesResponseFallback(ref);
    }
    const acceptedFrameRefs = new Set(publishableChangedThreads);

    // Settle a durable mutation only once the accepted model proves where its
    // message went: a recorded transcript item, a queue row, or a later
    // authoritative snapshot that no longer names it. A history frame this
    // client ignored or invalidated must not delete the only pending row. A
    // consumed queue id is banked on its queue frame and settled by the next
    // accepted snapshot, never by the frame itself.
    const settlementRef = notificationRef(n);
    // A provenance change carries no mutation identity and no queue frame, but
    // it is the only announcement a cancellation makes, so it has to reach the
    // settlement below.
    if (
      (mutationIdentities.length > 0 ||
        n.method === "thread/queueChanged" ||
        n.method === "thread/conversation-provenance/changed") &&
      settlementRef
    ) {
      const settledModel =
        publishableThreads?.get(settlementRef) ??
        nextWatchedThreads?.get(settlementRef) ??
        nextThreads?.get(settlementRef) ??
        threads.get(settlementRef) ??
        watchedThreads.get(settlementRef);
      const consumed =
        n.method === "thread/queueChanged" ? validConsumedClientMutationIds(n.params.consumedClientMutationIds) : [];
      // An accepted history frame proves the identities it names applied, even
      // when the projected model has not exposed the item yet. Only an ignored
      // or invalidated frame must leave the pending copy alone.
      const historyInvalid =
        settledModel?.history?.invalidatedAtGeneration !== undefined ||
        settledModel?.history?.awaited !== undefined ||
        settledModel?.history?.failed !== undefined;
      const frameEpoch =
        n.method === "history/updated" && typeof n.params.epoch === "number" ? n.params.epoch : undefined;
      const staleEpoch =
        frameEpoch !== undefined &&
        settledModel?.history?.epoch !== undefined &&
        frameEpoch < settledModel.history.epoch;
      // The shared history authority (reducer.ts's classifySignal) ignores an
      // older-boot frame even at an equal or higher epoch, so the frame's items
      // never enter the model. The fallback here must agree: a frame from a
      // boot this history already replaced names identities it cannot prove.
      const heldHistory = settledModel?.history;
      const staleBoot =
        n.method === "history/updated" &&
        heldHistory !== undefined &&
        compareBootGeneration(heldHistory.bootGeneration, n.params.bootGeneration) === "ignore";
      const frameNamesIdentity =
        n.method === "history/updated" &&
        !staleEpoch &&
        !staleBoot &&
        (n.params.items ?? []).some(
          (item) => "clientMutationId" in item && mutationIdentities.includes(String(item.clientMutationId)),
        );
      // A stale frame may still restamp lastFrameAt, which makes it "changed"
      // in the store without applying any of its identities. Only a frame the
      // history state machine accepted proves where a mutation went.
      const acceptedFrame =
        n.method === "history/updated" &&
        !historyInvalid &&
        ((acceptedFrameRefs.has(settlementRef) && !staleEpoch && !staleBoot) || frameNamesIdentity);
      // A read that is still out holds the frame back from `settledModel`, which
      // then cannot tell where a consumed message went.
      const withheld = (threads.has(settlementRef) ? pendingRefs : pendingWatchedRefs).has(settlementRef);
      const runtime = deps.getMutationRuntime();
      if (n.method === "thread/queueChanged") {
        // A queue frame proves the transition, not that the replacement is
        // visible. Keep the display copy and ask its hydration owner for the
        // authoritative snapshot that names the message it became.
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
        // A frame that named no consumed ids still needs the refresh when the
        // carry found a vanished entry: the replacement that proves it landed
        // comes from the authoritative read, not from this frame.
        if (consumed.length > 0 || carried) {
          if (runtime && consumed.length > 0) {
            const pending = pendingConsumedSettlements.get(settlementRef) ?? new Set<string>();
            for (const id of consumed) pending.add(id);
            pendingConsumedSettlements.set(settlementRef, pending);
          }
          const client = getWiredClient();
          if (client) {
            void deps.refreshTrackedThread(client, getReadyEpoch(), settlementRef, true, {
              intent: deps.hydrationIntentFor(settlementRef),
            });
            void deps.refreshWatchedThread(client, getReadyEpoch(), settlementRef, true);
          }
        }
      } else {
        let retireIds = mutationIdentities;
        let retainIds: string[] = [];
        if (!acceptedFrame && mutationIdentities.length > 0) {
          const transcriptIds = settledModel ? transcriptMutationIds(settledModel) : undefined;
          const queueIds = new Set(settledModel?.queue?.clientMutationIds ?? []);
          retireIds = transcriptIds ? mutationIdentities.filter((id) => transcriptIds.has(id)) : [];
          retainIds = transcriptIds
            ? mutationIdentities.filter((id) => queueIds.has(id) && !transcriptIds.has(id))
            : [];
        }
        if (withheld && acceptedFrame) {
          // A drain or promotion also speaks for the messages it took along.
          const recorded = (n.params.items ?? []).filter((item) => item.clientMutationId);
          const inputIds = recorded.flatMap((item) => item.conversationInputIds ?? []);
          retireIds = [...new Set([...retireIds, ...inputIds.map((id) => id.replace(/^client:/, ""))])];
        }
        if (runtime && retireIds.length > 0) {
          // The rows leave storage now, so their messages stay in sight as kept
          // rows until the model names them.
          if (withheld)
            deps.publishRecordedElsewhere({ kind: "recorded", ref: settlementRef, clientMutationIds: retireIds });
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
        if (runtime && retainIds.length > 0) {
          void runtime.dispatcher
            .reconcileIdentities(retainIds, { retainDisplayCopy: true })
            .then(() => deps.refreshMutationPins(runtime, [settlementRef]))
            .catch(() => {
              // A later snapshot or receipt retries the same identity settlement.
            });
        }
        if (runtime && acceptedFrame && settledModel && !withheld) {
          deps.settleConsumedFromModel(runtime, settlementRef, settledModel);
        }
        // A cancellation announces itself as provenance, never as a consumed
        // queue frame, so this is where its retained copy has to settle. The
        // build's own authority gates the answer: a stale snapshot proves
        // nothing about an input that is still waiting.
        if (
          runtime &&
          settledModel &&
          !withheld &&
          n.method === "thread/conversation-provenance/changed" &&
          (settledModel.conversationProvenance?.retiredInputs.length ||
            pendingConsumedSettlements.has(settlementRef) ||
            consumedQueueRows.has(settlementRef))
        ) {
          // The registry is the carried row's only home. A cancellation arrives
          // here and nowhere else, so it must prune directly rather than wait
          // for a read that may never come.
          deps.pruneConsumedQueueRows(settlementRef, settledModel);
          deps.settleConsumedFromModel(runtime, settlementRef, settledModel);
        }
      }
    }
    if (!nextThreads && !nextWatchedThreads && acceptedFrameRefs.size === 0) return;

    // history.invalidatedAtGeneration becoming set - or moving to a newer
    // signal, on re-invalidation - is the store's cue to issue a fresh
    // latest-window read (task-15-report.md's store contract). It covers
    // evener/thread/resync, and equally a history/updated or backfill page that
    // names another boot generation, a newer epoch, or an unseen incarnation
    // (reducer.ts's classifySignal): the reducer marks the thread invalid,
    // whatever notification carried the signal, and this is the one place that
    // reacts to it, so a re-read is never missed nor duplicated per method.
    const invalidatedThreadRefs = newlyInvalidatedHistoryRefs(threads, publishableThreads, publishableChangedThreads);
    const invalidatedWatchedRefs = newlyInvalidatedHistoryRefs(
      watchedThreads,
      nextWatchedThreads,
      changedWatchedThreads,
    );
    const toolSurfaceChanged = (before: ThreadModel | undefined, after: ThreadModel | undefined): boolean => {
      if (!before || !after) return false;
      if (n.method === "evener/goal/updated") return Boolean(before.goal) !== Boolean(after.goal);
      if (n.method === "thread/model/changed") {
        return before.modelProvider !== after.modelProvider || before.model !== after.model;
      }
      return false;
    };
    const toolSurfaceThreadRefs = changedThreads.filter((ref) =>
      toolSurfaceChanged(previousThreads.get(ref), publishableThreads?.get(ref)),
    );
    const waitUnreadRefs = changedThreads.filter((ref) => {
      const before = previousThreads.get(ref);
      const after = publishableThreads?.get(ref);
      return before !== undefined && after !== undefined && statusLeavesWaitUnread(n, before, after);
    });
    const toolSurfaceWatchedRefs = changedWatchedThreads.filter((ref) =>
      toolSurfaceChanged(watchedThreads.get(ref), nextWatchedThreads?.get(ref)),
    );
    const waitUnreadWatchedRefs = changedWatchedThreads.filter((ref) => {
      const before = watchedThreads.get(ref);
      const after = nextWatchedThreads?.get(ref);
      return before !== undefined && after !== undefined && statusLeavesWaitUnread(n, before, after);
    });

    const patch: Partial<ThreadsStoreState> = {};
    if (publishableThreads) {
      patch.threads = publishableThreads;
    }
    if (publishableThreads || acceptedFrameRefs.size > 0) {
      const nextFrameTimes = new Map(frameTimes);
      for (const ref of acceptedFrameRefs) nextFrameTimes.set(ref, appendFrameTime(frameTimes.get(ref) ?? [], now));
      patch.frameTimes = nextFrameTimes;
    }
    if (nextWatchedThreads) {
      patch.watchedThreads = nextWatchedThreads;
    }
    if (publishableThreads) {
      notificationThreadsTransition = {
        previous: previousThreads,
        next: publishableThreads,
        changedRefs: publishableChangedThreads,
      };
    }
    if (n.method === "overlay/delta") beforeStreamDelta = store.getState();
    try {
      store.setState(patch);
    } finally {
      beforeStreamDelta = undefined;
      notificationThreadsTransition = undefined;
    }
    // Every accepted model was accounted before the synchronous subscriber call.

    // A status frame that moved a ref off the shut-down set ends the
    // merely-resumable window: the recovery obligation the same shut-down
    // snapshot armed is stale now, and leaving it armed would fence a session the
    // hub has resumed (stillFenced keeps Send and Queue off until a fresh read
    // clears it). Clear it here, in the same step the model's stale
    // resumeOnlyFoldable bit was cleared, so the composer routes normally. The
    // fold withholds a ref a Stop this page started still owns (see
    // settleResumeOnlyOffShutdown), so every reported ref is this clear's to make.
    if (publishableEndedResumeOnly.length > 0 || endedWatchedResumeOnly.length > 0) {
      const endedRefs = new Set([...publishableEndedResumeOnly, ...endedWatchedResumeOnly]);
      store.setState((state) => {
        const restartBlockingObligations = new Map(state.restartBlockingObligations);
        for (const ref of endedRefs) restartBlockingObligations.delete(ref);
        return { restartBlockingObligations };
      });
    }

    const refreshThreadRefs = new Set([...invalidatedThreadRefs, ...toolSurfaceThreadRefs, ...waitUnreadRefs]);
    const refreshWatchedRefs = new Set([
      ...invalidatedWatchedRefs,
      ...toolSurfaceWatchedRefs,
      ...waitUnreadWatchedRefs,
    ]);
    if (refreshThreadRefs.size > 0 || refreshWatchedRefs.size > 0) {
      const client = getWiredClient();
      const epoch = getReadyEpoch();
      if (client) {
        // Fire-and-forget, the same idiom the old direct resync handling used:
        // refreshTrackedThread/refreshWatchedThread own their own currency
        // checks (client/epoch/refCount), so a race with a release or a
        // reconnect that lands before this read resolves is already handled.
        for (const ref of refreshThreadRefs)
          void deps.refreshTrackedThread(client, epoch, ref, true, { intent: deps.hydrationIntentFor(ref) });
        for (const ref of refreshWatchedRefs) void deps.refreshWatchedThread(client, epoch, ref, true);
      }
    }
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
