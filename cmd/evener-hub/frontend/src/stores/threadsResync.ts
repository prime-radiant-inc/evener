// Notification routing, folding, refresh and readiness for the threads store.
// This module never imports threads.ts at runtime; the store supplies itself,
// its maps and narrow callbacks.

import {
  type AnyNotification,
  type AppwireClientLike,
  applyNotification,
  compareBootGeneration,
  liveBootGeneration,
  type ModelListResponse,
  notificationPreservesConversation,
  notificationRoutingKey,
  pruneBackgroundHistoryBodies,
  SHUT_DOWN_STATUSES,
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
import { shardedMap } from "./shardedMap";
import {
  backgroundHeldRefs,
  canonicalThreadOwnerActive,
  foregroundHolds,
  isMutationPinned,
  mutationPinnedRefs,
} from "./threadOwners";
import type { RecordedElsewhereChange, ThreadsStoreState } from "./threads";
import { appendFrameTime } from "./threadsErrors";
import type {
  HydrationBeginDeps,
  HydrationOwnerKind,
  HydrationRead,
  HydrationReadDeps,
  PendingThreadHydration,
  ThreadHydration,
} from "./threadsHydration";
import type { PublishWatchedDeps, ThreadModelIndex } from "./threadsPublication";
import type { MutationRuntime } from "./threadsSend";
import type { TranscriptResidency } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export type HydrationIntent = "foreground" | "background" | "final";

type NotificationThreadsTransition = {
  previous: ReadonlyMap<string, ThreadModel>;
  next: ReadonlyMap<string, ThreadModel>;
  changedRefs: readonly string[];
};

interface InflightHydrationsPort {
  start(
    ref: string,
    promise: Promise<ThreadModel | null>,
    client: AppwireClientLike,
    epoch: number,
    includeTurns?: boolean,
  ): void;
}

export interface ThreadResyncDeps {
  store: StoreApi<ThreadsStoreState>;
  acceptedCopyReplayRefs: Set<string>;
  activeStops: ReadonlyMap<string, unknown>;
  conversationSnapshots: WeakMap<ThreadModel, ThreadModel>;
  currentAppliedSequences: Map<string, number>;
  currentRefsByThreadId: Map<string, Set<string>>;
  daemonlessResends: Map<string, { pauseMs: number; dueAt: number }>;
  dispatchableMutationRefs: Set<string>;
  failedAcceptedCopyReplays: Map<string, { failures: number; retryAt: number }>;
  heldBackgroundOverlays: Map<string, ThreadModel["overlay"]>;
  inflightHydrates: InflightHydrationsPort;
  inflightWatchHydrates: InflightHydrationsPort;
  modelListsByHost: Map<string, { cached?: ModelListResponse; pending?: Promise<ModelListResponse> }>;
  mutationStateGenerations: Map<string, number>;
  pendingConsumedSettlements: Map<string, Set<string>>;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  pendingWatchedHydrations: Map<string, PendingThreadHydration>;
  threadsIndex: ThreadModelIndex;
  watchedThreadsIndex: ThreadModelIndex;
  trackedHydrationAttempts: Map<string, number>;
  watchGenerations: Map<string, number>;
  watchHydratedIncludeTurns: Map<string, boolean>;
  watchIncludeTurns: Map<string, boolean>;
  watchRefCounts: Map<string, number>;
  adoptThreadSourceBootGeneration: (
    client: AppwireClientLike,
    ref: string,
    bootGeneration: string | undefined,
    heldBootGeneration: string | undefined,
  ) => void;
  announceRecorded: (runtime: MutationRuntime, removed: readonly MutationRecord[]) => void;
  beginThreadHydration: (
    ref: string,
    client: AppwireClientLike,
    model: ThreadModel | undefined,
    epoch: number,
    deps: HydrationBeginDeps,
  ) => PendingThreadHydration;
  beginWatchedHydration: (
    ref: string,
    client: AppwireClientLike,
    model: ThreadModel | undefined,
    epoch: number,
    includeTurns: boolean,
    deps: HydrationBeginDeps,
  ) => PendingThreadHydration;
  collectPendingRefs: (
    pendingHydrations: Map<string, PendingThreadHydration>,
    kind: HydrationOwnerKind,
    n: AnyNotification,
    refs: Set<string>,
    targetedRefs: Set<string> | undefined,
    currentAppliedSequences: Map<string, number>,
    reservePending: (ref: string, bytes: number) => boolean,
    scheduleRetry: (kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration) => void,
  ) => void;
  consumedQueueRows: ReadonlyMap<string, unknown>;
  consumeQueueRows: (
    ref: string,
    previous: ThreadModel | undefined,
    consumed: readonly string[],
    nextQueue?: ThreadModel["queue"],
  ) => boolean;
  displayConfirmedLive: (model: ThreadModel | undefined) => boolean;
  getMutationRuntime: () => MutationRuntime | null;
  hydrationBeginDeps: (pendingHydrations: Map<string, PendingThreadHydration>) => HydrationBeginDeps;
  hydrationIntentFor: (ref: string) => HydrationIntent;
  hydrationReadDeps: () => HydrationReadDeps;
  invalidateGoalResponseFallback: (ref: string) => void;
  invalidateNotesResponseFallback: (ref: string) => void;
  invalidateResumeOnlyForReconnect: (model: ThreadModel) => ThreadModel;
  isCurrentMutationRuntime: (runtime: MutationRuntime | null) => runtime is MutationRuntime;
  isDiscardedReadResult: (pending: PendingThreadHydration, model: ThreadModel) => boolean;
  modelCatalogUpdatedHost: (n: AnyNotification) => string | undefined;
  normalizeBackgroundHistoryBodies: (ref: string, model: ThreadModel) => ThreadModel;
  noteMutationStateChange: (ref: string) => void;
  notificationRef: (n: AnyNotification) => string | undefined;
  pinMutationRef: (ref: string) => void;
  pruneConsumedQueueRows: (ref: string, model: ThreadModel | undefined) => void;
  publishAndReconcileThreadHydration: (
    ref: string,
    pending: PendingThreadHydration,
    hydration: ThreadHydration,
    reopenOnlyClientMutationId?: string,
    intent?: HydrationIntent,
    onAuthoritativePublished?: (model: ThreadModel) => void,
    mutationStateGeneration?: number,
  ) => Promise<ThreadModel | null>;
  publishRecordedElsewhere: (change: RecordedElsewhereChange) => void;
  publishWatchedDeps: () => PublishWatchedDeps;
  publishWatchedHydration: (
    ref: string,
    pending: PendingThreadHydration,
    model: ThreadModel,
    includeTurns: boolean,
    generation: number,
    sourceBootGeneration: string | undefined,
    deps: PublishWatchedDeps,
  ) => ThreadModel | null;
  readThreadHydration: (
    client: AppwireClientLike,
    ref: string,
    now: number,
    pending: PendingThreadHydration,
    read: HydrationRead,
    deps: HydrationReadDeps,
  ) => Promise<ThreadHydration>;
  refreshMutationPins: (runtime: MutationRuntime, targetRefs: Iterable<string>) => Promise<void>;
  registerHydrationSettlement: (ref: string, hydration: Promise<unknown>) => Promise<void>;
  reserveResidencyPending: (ref: string, bytes: number) => boolean;
  retirePendingHydration: (
    ref: string,
    pending: PendingThreadHydration,
    pendingHydrations: Map<string, PendingThreadHydration>,
  ) => void;
  retryFailedAcceptedCopyReplay: (runtime: MutationRuntime, ref: string, authoritative: boolean) => void;
  routeByNotificationKey: (
    map: ReadonlyMap<string, ThreadModel>,
    index: ThreadModelIndex,
    n: AnyNotification,
    skippedRefs: ReadonlySet<string> | undefined,
  ) => ThreadModel | ThreadModel[] | null;
  runAcceptedCopyReplay: (runtime: MutationRuntime, ref: string, statusOnly: boolean) => void;
  scheduleMutationDispatch: (runtime: MutationRuntime, targetRefs: Iterable<string>) => void;
  scheduleOwnedHydrationRetry: (kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration) => void;
  setBeforeStreamDelta: (state: ThreadsStoreState | undefined) => void;
  setDispatchReady: (client: AppwireClientLike, epoch: number) => void;
  setNotificationThreadsTransition: (transition: NotificationThreadsTransition | undefined) => void;
  settleConsumedFromModel: (runtime: MutationRuntime, ref: string, model: ThreadModel) => void;
  statusLeavesWaitUnread: (n: AnyNotification, before: ThreadModel, after: ThreadModel) => boolean;
  targetsPendingHydration: (n: AnyNotification, pending: PendingThreadHydration) => boolean;
  trackedThreadModel: (ref: string) => ThreadModel | undefined;
  transcriptResidency: () => TranscriptResidency;
  wakeForegroundDuringRecovery: (ref: string) => void;
}
// Pushes whose acceptance retires a response-derived local commit: the goal
// push retires setGoal's, the notes push retires setHumanNote's. The
// pending-hydration path (targeted sets below) and the steady-state path
// (the per-method blocks in handleNotification) must agree on exactly this
// set, so it lives here rather than inline in both.
function isFallbackInvalidatingPush(method: string): boolean {
  return method === "evener/goal/updated" || method === "evener/notes/updated";
}

// Shared empty pending-ref set: handleNotification's steady state (no
// hydration in flight) allocates nothing per frame.
const EMPTY_PENDING_REFS: ReadonlySet<string> = new Set();

// Fold one notification into matching models; real-pane updates also append
// the same timestamp to their liveness trace.
//
// Routing equivalence argument (why deps.routeByNotificationKey is the scan):
// notificationTargetsThread (protocol/reducer.ts) targets a model by
// params.ref first, else by params.threadId, and both are read off the
// frame's own params — method-agnostic, so the equivalence holds for EVERY
// notification, in the generated catalog or not, and no per-method gate or
// fallback scan is needed:
//   - ref present: exactly the model with model.ref === params.ref, which is
//     map.get(params.ref) (model.ref === map key, hydrateThread
//     construction). A ref matching no map entry means the scan would select
//     nothing.
//   - ref absent, threadId present: exactly the models with
//     model.threadId === params.threadId, which is byThreadId.get(threadId)
//     resolved through the map. The reducer never rewrites threadId (only
//     hydrateThread sets it), so the index is authoritative.
//   - both absent: notificationTargetsThread returns false for every model —
//     the scan is a guaranteed no-op, and deps.routeByNotificationKey's null
//     return produces the same result (no changedRefs, no frame-time writes).
// A reducer fold that produces a new model object keeps its ref/threadId
// (index-stability note above), so routing needs NO re-index here. For a
// ref-routed frame the router returns the single model directly (no wrapper
// array); changedRefs order differs from the scan's map-iteration order, but
// its only consumer (handleNotification's frameTimes loop) is
// order-insensitive, and applyToMap is module-private.
//
// The result names the entries the frame changed rather than a rewritten map.
// The caller applies them to the published map one entry at a time, so a frame
// that changes one model never copies the entries it did not touch.
function applyToMap(
  deps: ThreadResyncDeps,
  map: ReadonlyMap<string, ThreadModel>,
  index: ThreadModelIndex,
  n: AnyNotification,
  now: number,
  skippedRefs?: ReadonlySet<string>,
  previousModels: ReadonlyMap<string, ThreadModel> = map,
): {
  // The models this frame rewrote, keyed by ref, in fold order. Empty when the
  // frame changed nothing; the caller then publishes no new map at all. The
  // caller owns this bag and may project an entry before publishing it.
  updated: Map<string, ThreadModel>;
  changedRefs: string[];
  acceptedRefs: string[];
  // Refs whose thread/status/changed fold moved them OFF the shut-down set: the
  // merely-resumable window those refs' snapshots described has ended, so their
  // recovery obligation is the caller's to clear (see handleNotification).
  endedResumeOnlyRefs: string[];
} {
  const updates = new Map<string, ThreadModel>();
  const changedRefs: string[] = [];
  const acceptedRefs: string[] = [];
  const endedResumeOnlyRefs: string[] = [];
  const routed = deps.routeByNotificationKey(map, index, n, skippedRefs);
  if (!routed) return { updated: updates, changedRefs, acceptedRefs, endedResumeOnlyRefs };
  for (const model of Array.isArray(routed) ? routed : [routed]) {
    acceptedRefs.push(model.ref);
    const folded = foldCanonicalNotification(deps, model, n, now, previousModels.get(model.ref));
    if (folded.model === model) continue;
    updates.set(model.ref, folded.model);
    if (folded.endedResumeOnly) endedResumeOnlyRefs.push(model.ref);
    changedRefs.push(model.ref);
  }
  return { updated: updates, changedRefs, acceptedRefs, endedResumeOnlyRefs };
}

// applyThreadUpdates publishes `updates` over `map`, sharing every entry the
// frame did not rewrite. `project` may replace a rewritten model with the
// surface this map publishes for it. Returns null when there is nothing to
// publish, so a no-op frame keeps the published instance and its subscribers
// never run.
function applyThreadUpdates(
  map: ReadonlyMap<string, ThreadModel>,
  updates: ReadonlyMap<string, ThreadModel>,
  project?: (ref: string, model: ThreadModel) => ThreadModel,
): ReadonlyMap<string, ThreadModel> | null {
  if (updates.size === 0) return null;
  let next = shardedMap(map);
  for (const [ref, model] of updates) next = next.with(ref, project ? project(ref, model) : model);
  return next;
}

// A folded notification that moved a ref OFF the shut-down set ends the
// merely-resumable shape that ref's snapshot described: the resume the hub bit
// was stamped for has started, so the snapshot's resumeOnlyFoldable bit must
// not outlive the status that carried it. The bit is written ONLY by a snapshot
// hydration (reducer.ts's threadFields), while the thread/status/changed branch
// keeps ...model, so without this a stale bit would ride a live status. The
// predicate reads no status of its own, so this is where a bit whose shut-down
// snapshot has ended is cleared - the bit belongs to the snapshot, not to every
// later frame. The ref is reported so the caller clears the recovery obligation
// the same snapshot armed. Only the off-set direction counts: a fold onto the
// set (or within it) keeps the window, and the reverse transition is a shutdown,
// not a resume.
function settleResumeOnlyOffShutdown(
  deps: ThreadResyncDeps,
  previous: ThreadModel,
  updated: ThreadModel,
  endedRefs: string[],
): ThreadModel {
  if (!SHUT_DOWN_STATUSES.has(previous.status.type) || SHUT_DOWN_STATUSES.has(updated.status.type)) {
    return updated;
  }
  // Only a model that genuinely carried the snapshot's resume-only shape ends
  // here. A ref that was never resume-only - a restart-required daemon, an
  // unconfirmed force-stop exit, connection recovery - keeps both its bit
  // (already false) and its recovery obligation: an off-shut-down status fold
  // alone is not evidence the hub resumed it, so clearing that ref's fence
  // would admit mutations the hub still rejects.
  if (previous.resumeOnlyFoldable !== true) {
    return updated;
  }
  // A Stop this page started still owns the ref's obligation until its RPC
  // settles (the hub holds Stopping > 0, refusing even turn/start, for that
  // whole window), so the ref is not reported for the obligation clear. Its bit
  // still clears with the snapshot.
  if (!deps.activeStops.has(updated.ref)) endedRefs.push(updated.ref);
  return deps.invalidateResumeOnlyForReconnect(updated);
}

export function foldCanonicalNotification(
  deps: ThreadResyncDeps,
  model: ThreadModel,
  notification: AnyNotification,
  now: number,
  previous: ThreadModel = model,
): { model: ThreadModel; endedResumeOnly: boolean } {
  const endedRefs: string[] = [];
  const display = isEntryTranscriptBackgroundOnly(model.ref) ? "onRead" : "immediate";
  const folded = applyNotification(model, notification, now, display);
  const updated = settleResumeOnlyOffShutdown(deps, previous, folded, endedRefs);
  if (updated !== model && notificationPreservesConversation(notification.method, model, updated)) {
    deps.conversationSnapshots.set(updated, deps.conversationSnapshots.get(model) ?? model);
  }
  return { model: updated, endedResumeOnly: endedRefs.includes(model.ref) };
}

export function handleNotification(n: AnyNotification, deps: ThreadResyncDeps): void {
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
    if (client) void handleReady(deps, client, getReadyEpoch(), n.params.ref);
    return;
  }
  const updatedHost = deps.modelCatalogUpdatedHost(n);
  if (updatedHost !== undefined) deps.modelListsByHost.delete(updatedHost);
  const mutationIdentities = notificationMutationIdentities(n);
  const now = Date.now();
  const wiredClient = getWiredClient();
  const route = notificationRoutingKey(n);
  const previousThreads = deps.store.getState().threads;
  if (route) {
    const refs = "ref" in route ? [route.ref] : [...(deps.currentRefsByThreadId.get(route.threadId) ?? [])];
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
          deps.adoptThreadSourceBootGeneration(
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
    const refs = "ref" in route ? [route.ref] : [...(deps.currentRefsByThreadId.get(route.threadId) ?? [])];
    for (const ref of refs) {
      const pending = deps.pendingThreadHydrations.get(ref);
      if (pending && deps.targetsPendingHydration(n, pending)) continue;
      const sequence = (deps.currentAppliedSequences.get(ref) ?? 0) + 1;
      deps.currentAppliedSequences.set(ref, sequence);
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
  // Pending-hydration routing: deps.pendingThreadHydrations/deps.pendingWatchedHydrations
  // are intentionally left as plain map iterations (NOT indexed). They are
  // usually tiny — at most one entry per in-flight thread/read (bounded by
  // concurrent pane mounts and reconnect fan-out), not per tracked thread —
  // and deps.targetsPendingHydration's decision depends on the pending record's
  // own learned routing (ref/threadId), so an index would add maintenance
  // surface to every hydration begin/publish/release for no measurable win.
  // The hot path this store pays per delta is the threads/watchedThreads
  // fan-out, which IS indexed (see applyToMap).
  let pendingRefs: ReadonlySet<string> = EMPTY_PENDING_REFS;
  if (deps.pendingThreadHydrations.size > 0) {
    const refs = new Set<string>();
    deps.collectPendingRefs(
      deps.pendingThreadHydrations,
      "thread",
      n,
      refs,
      acceptedPendingRefs,
      deps.currentAppliedSequences,
      deps.reserveResidencyPending,
      deps.scheduleOwnedHydrationRetry,
    );
    if (refs.size > 0) pendingRefs = refs;
  }
  let pendingWatchedRefs: ReadonlySet<string> = EMPTY_PENDING_REFS;
  if (deps.pendingWatchedHydrations.size > 0) {
    const refs = new Set<string>();
    deps.collectPendingRefs(
      deps.pendingWatchedHydrations,
      "watched",
      n,
      refs,
      acceptedPendingRefs,
      deps.currentAppliedSequences,
      deps.reserveResidencyPending,
      deps.scheduleOwnedHydrationRetry,
    );
    if (refs.size > 0) pendingWatchedRefs = refs;
  }
  // Read after the frame was offered to the pending reads: one that cannot hold
  // it publishes what it held.
  const { threads, frameTimes, watchedThreads } = deps.store.getState();
  const {
    updated: threadUpdates,
    changedRefs: changedThreads,
    acceptedRefs: acceptedThreads,
    endedResumeOnlyRefs: endedThreadsResumeOnly,
  } = applyToMap(deps, threads, deps.threadsIndex, n, now, pendingRefs, previousThreads);
  const {
    updated: watchedUpdates,
    changedRefs: changedWatchedThreads,
    acceptedRefs: acceptedWatchedThreads,
    endedResumeOnlyRefs: endedWatchedResumeOnly,
  } = applyToMap(deps, watchedThreads, deps.watchedThreadsIndex, n, now, pendingWatchedRefs);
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
        ? deps.normalizeBackgroundHistoryBodies(ref, captured)
        : captured;
    // A fresh foreground lifetime is restoring this display from the durable
    // outline; frames that land during the lookup keep their live bodies but
    // must not publish the held notices.
    if (deps.heldBackgroundOverlays.has(ref)) {
      const held = deps.heldBackgroundOverlays.get(ref);
      if (held !== undefined) {
        let nextHeld = held;
        if (n.method === "overlay/reset") {
          nextHeld = Object.fromEntries(
            Object.entries(held).filter(([, entry]) => entry?.streamId !== n.params.streamId),
          );
        }
        const newNotices = filterOverlayNotices(displayed.overlay, true);
        if (Object.keys(newNotices).length > 0) nextHeld = { ...nextHeld, ...newNotices };
        if (nextHeld !== held) deps.heldBackgroundOverlays.set(ref, nextHeld);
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
    return deps.watchIncludeTurns.get(ref) ? captured : pruneBackgroundHistoryBodies(captured);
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
  const settlementRef = deps.notificationRef(n);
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
      frameEpoch !== undefined && settledModel?.history?.epoch !== undefined && frameEpoch < settledModel.history.epoch;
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
      const consumedFrom =
        previousThreads.get(settlementRef) ?? deps.store.getState().watchedThreads.get(settlementRef);
      // A frame behind the snapshot the client already holds cannot prove a
      // removal; only a forward revision moves the queue it describes.
      const frameQueue = n.params.queue.revision > (consumedFrom?.queue?.revision ?? -1) ? n.params.queue : undefined;
      const carried = deps.consumeQueueRows(settlementRef, consumedFrom, consumed, frameQueue);
      deps.noteMutationStateChange(settlementRef);
      deps.store.setState((state) => {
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
          const pending = deps.pendingConsumedSettlements.get(settlementRef) ?? new Set<string>();
          for (const id of consumed) pending.add(id);
          deps.pendingConsumedSettlements.set(settlementRef, pending);
        }
        const client = getWiredClient();
        if (client) {
          void refreshTrackedThread(deps, client, getReadyEpoch(), settlementRef, true, {
            intent: deps.hydrationIntentFor(settlementRef),
          });
          void refreshWatchedThread(deps, client, getReadyEpoch(), settlementRef, true);
        }
      }
    } else {
      let retireIds = mutationIdentities;
      let retainIds: string[] = [];
      if (!acceptedFrame && mutationIdentities.length > 0) {
        const transcriptIds = settledModel ? transcriptMutationIds(settledModel) : undefined;
        const queueIds = new Set(settledModel?.queue?.clientMutationIds ?? []);
        retireIds = transcriptIds ? mutationIdentities.filter((id) => transcriptIds.has(id)) : [];
        retainIds = transcriptIds ? mutationIdentities.filter((id) => queueIds.has(id) && !transcriptIds.has(id)) : [];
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
          deps.pendingConsumedSettlements.has(settlementRef) ||
          deps.consumedQueueRows.has(settlementRef))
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
  const invalidatedWatchedRefs = newlyInvalidatedHistoryRefs(watchedThreads, nextWatchedThreads, changedWatchedThreads);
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
    return before !== undefined && after !== undefined && deps.statusLeavesWaitUnread(n, before, after);
  });
  const toolSurfaceWatchedRefs = changedWatchedThreads.filter((ref) =>
    toolSurfaceChanged(watchedThreads.get(ref), nextWatchedThreads?.get(ref)),
  );
  const waitUnreadWatchedRefs = changedWatchedThreads.filter((ref) => {
    const before = watchedThreads.get(ref);
    const after = nextWatchedThreads?.get(ref);
    return before !== undefined && after !== undefined && deps.statusLeavesWaitUnread(n, before, after);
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
    deps.setNotificationThreadsTransition({
      previous: previousThreads,
      next: publishableThreads,
      changedRefs: publishableChangedThreads,
    });
  }
  if (n.method === "overlay/delta") deps.setBeforeStreamDelta(deps.store.getState());
  try {
    deps.store.setState(patch);
  } finally {
    deps.setBeforeStreamDelta(undefined);
    deps.setNotificationThreadsTransition(undefined);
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
    deps.store.setState((state) => {
      const restartBlockingObligations = new Map(state.restartBlockingObligations);
      for (const ref of endedRefs) restartBlockingObligations.delete(ref);
      return { restartBlockingObligations };
    });
  }

  const refreshThreadRefs = new Set([...invalidatedThreadRefs, ...toolSurfaceThreadRefs, ...waitUnreadRefs]);
  const refreshWatchedRefs = new Set([...invalidatedWatchedRefs, ...toolSurfaceWatchedRefs, ...waitUnreadWatchedRefs]);
  if (refreshThreadRefs.size > 0 || refreshWatchedRefs.size > 0) {
    const client = getWiredClient();
    const epoch = getReadyEpoch();
    if (client) {
      // Fire-and-forget, the same idiom the old direct resync handling used:
      // refreshTrackedThread/refreshWatchedThread own their own currency
      // checks (client/epoch/refCount), so a race with a release or a
      // reconnect that lands before this read resolves is already handled.
      for (const ref of refreshThreadRefs)
        void refreshTrackedThread(deps, client, epoch, ref, true, { intent: deps.hydrationIntentFor(ref) });
      for (const ref of refreshWatchedRefs) void refreshWatchedThread(deps, client, epoch, ref, true);
    }
  }
}

// Refs among `candidates` whose history.invalidatedAtGeneration is set in
// `next` and differs from what it was in `prev` - a fresh invalidation
// (first set, or re-armed at a newer signal; reducer.ts's classifySignal).
// Not every accepted notification invalidates, so this scans only the refs
// applyToMap actually changed, not the whole map.
function newlyInvalidatedHistoryRefs(
  prev: ReadonlyMap<string, ThreadModel>,
  next: ReadonlyMap<string, ThreadModel> | null,
  candidates: readonly string[],
): string[] {
  if (!next) return [];
  const refs: string[] = [];
  for (const ref of candidates) {
    const before = prev.get(ref)?.history?.invalidatedAtGeneration;
    const after = next.get(ref)?.history?.invalidatedAtGeneration;
    if (after !== undefined && after !== before) refs.push(ref);
  }
  return refs;
}

// The retry action for a real pane or a pinned outbox ref: one targeted
// authoritative refresh, then the same replay gate a resync opens — mutation
// replay stays closed until an authoritative read actually succeeds.
export async function retryTrackedHydration(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  deps: ThreadResyncDeps,
): Promise<void> {
  deps.dispatchableMutationRefs.delete(ref);
  await refreshTrackedThread(deps, client, epoch, ref, true, { intent: deps.hydrationIntentFor(ref) });
  const runtime = deps.getMutationRuntime();
  if (!runtime || getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
  if (deps.dispatchableMutationRefs.has(ref)) deps.scheduleMutationDispatch(runtime, [ref]);
}

export async function retryWatchedHydration(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  deps: ThreadResyncDeps,
): Promise<void> {
  await refreshWatchedThread(deps, client, epoch, ref, true);
}

// Both of a fenced refreshThread's fence evaluations owe the ref they cancel
// the same unwind: a Stop-canceled refresh must not leave standing what its
// session banked on the way - the dispatch gate the enqueue path or an
// earlier refresh opened, and the restart-blocking obligation a proven
// snapshot cleared - or the outbox's own later discovery scan would dispatch
// queued mutations on the strength of both despite the acknowledged Stop. The
// ref leaves the dispatchable set, and the obligation re-arms (the forceStop
// tail's own retention rule) until a fresh snapshot proves it can clear.
//
// But only the ref's NEWEST tracked-hydration attempt may unwind (the attempt
// is the caller's own deps.beginThreadHydration stamp): a superseded refresh
// published nothing to bank, and an overtaken one's banking belongs to the
// newer attempt's fresh proof, so a stale cancellation re-arming recovery
// here would clobber a resume that already succeeded - including closing the
// newer attempt's reconciliation out of its own clear, whose captured
// obligation symbol would no longer match. A refresh that never began
// (no attempt) banked nothing either and does not unwind.
export function unwindStopCanceledRefresh(ref: string, attempt: number | undefined, deps: ThreadResyncDeps): void {
  if (attempt === undefined || deps.trackedHydrationAttempts.get(ref) !== attempt) return;
  deps.dispatchableMutationRefs.delete(ref);
  deps.store.setState((state) => ({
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

export async function refreshTrackedThread(
  deps: ThreadResyncDeps,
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
    return refreshTrackedThreadNow(deps, client, epoch, ref, targetedResync, options);
  let attempt: number | undefined;
  const residency = deps.transcriptResidency();
  residency.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
  await residency.scheduleHydration(
    ref,
    intent === "background" ? "background" : "foreground",
    async (signal, scheduledIntent) => {
      attempt = await refreshTrackedThreadNow(
        deps,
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

export async function refreshTrackedThreadNow(
  deps: ThreadResyncDeps,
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
  if (deps.store.getState().deletedRefs.has(ref)) return undefined;
  const previous = deps.pendingThreadHydrations.get(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return undefined;
  const existing = deps.store.getState().threads.get(ref);
  const pending = deps.beginThreadHydration(
    ref,
    client,
    existing,
    epoch,
    deps.hydrationBeginDeps(deps.pendingThreadHydrations),
  );
  const retirePending = () => deps.retirePendingHydration(ref, pending, deps.pendingThreadHydrations);
  signal?.addEventListener("abort", retirePending, { once: true });
  const mutationStateGeneration = deps.mutationStateGenerations.get(ref) ?? 0;
  // No pre-check here: pending.client is this `client` and pending.epoch is this
  // `epoch`, so publishThreadHydration re-decides exactly the same thing one
  // frame later, and returning null from there reconciles nothing either. The
  // gate lives in one place.
  const hydration = deps
    .readThreadHydration(
      client,
      ref,
      Date.now(),
      pending,
      {
        kind: "thread",
        signal,
        renewsOlderCursor,
      },
      deps.hydrationReadDeps(),
    )
    .then((result) => {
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
        unwindStopCanceledRefresh(ref, pending.attempt, deps);
        throw error;
      }
      if (deps.isDiscardedReadResult(pending, result.model)) return pending.baseModel ?? null;
      return deps.publishAndReconcileThreadHydration(
        ref,
        pending,
        result,
        reopenOnlyClientMutationId,
        intent === "background" && foregroundHolds(ref) > 0 ? "foreground" : intent,
        options.onAuthoritativePublished,
        mutationStateGeneration,
      );
    });
  if (registerCompletion) deps.registerHydrationSettlement(ref, hydration);
  const hasPublishedModel = deps.displayConfirmedLive(deps.store.getState().threads.get(ref));
  // A failed targeted predecessor may already have removed `previous`.
  // Keep the newest targeted read adoptable by the still-active initial
  // caller until a sufficient model has actually published.
  const trackForActiveLifecycle =
    !hasPublishedModel &&
    (previous !== undefined || targetedResync || intent === "background" || options.adoptable === true);
  if (trackForActiveLifecycle) {
    deps.inflightHydrates.start(ref, hydration, client, epoch);
  }
  try {
    const model = await hydration;
    if (model && intent === "foreground" && isMutationPinned(ref)) {
      deps.dispatchableMutationRefs.add(ref);
      if (!targetedResync && client === getWiredClient() && epoch === getReadyEpoch())
        deps.wakeForegroundDuringRecovery(ref);
    }
  } catch (error) {
    if (reportFailure) throw error;
    // The stale model stays published. Convergence is the owned hydration
    // lifecycle's job now (deps.scheduleOwnedHydrationRetry, above).
  } finally {
    signal?.removeEventListener("abort", retirePending);
    deps.retirePendingHydration(ref, pending, deps.pendingThreadHydrations);
  }
  return pending.attempt;
}

// refreshWatchedThread is the watched-owner mirror of refreshTrackedThread.
export async function refreshWatchedThread(
  deps: ThreadResyncDeps,
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
): Promise<void> {
  if ((deps.watchRefCounts.get(ref) ?? 0) <= 0) return;
  const generation = deps.watchGenerations.get(ref) ?? 0;
  const previous = deps.pendingWatchedHydrations.get(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return;
  const includeTurns = deps.watchIncludeTurns.get(ref) ?? false;
  const pending = deps.beginWatchedHydration(
    ref,
    client,
    deps.store.getState().watchedThreads.get(ref),
    epoch,
    includeTurns,
    deps.hydrationBeginDeps(deps.pendingWatchedHydrations),
  );
  // Same as refreshTrackedThread: deps.publishWatchedHydration re-decides this.
  const hydration = deps
    .readThreadHydration(client, ref, Date.now(), pending, { kind: "watched", includeTurns }, deps.hydrationReadDeps())
    .then(({ model, sourceBootGeneration }) =>
      deps.isDiscardedReadResult(pending, model)
        ? (pending.baseModel ?? null)
        : deps.publishWatchedHydration(
            ref,
            pending,
            model,
            includeTurns,
            generation,
            sourceBootGeneration,
            deps.publishWatchedDeps(),
          ),
    );
  const hasPublishedModel = deps.store.getState().watchedThreads.has(ref);
  const hasSufficientPublishedModel =
    hasPublishedModel && (!includeTurns || (deps.watchHydratedIncludeTurns.get(ref) ?? false));
  // Rich watched callers need the same adoption path as open callers,
  // and a published lean model is not sufficient for includeTurns.
  const trackForActiveLifecycle =
    (previous !== undefined && !hasPublishedModel) || (targetedResync && !hasSufficientPublishedModel);
  if (trackForActiveLifecycle) {
    deps.inflightWatchHydrates.start(ref, hydration, client, epoch, includeTurns);
  }
  try {
    await hydration;
  } catch {
    // Same rationale as the real-pane path above.
  } finally {
    deps.retirePendingHydration(ref, pending, deps.pendingWatchedHydrations);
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
export async function handleReady(
  deps: ThreadResyncDeps,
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
  if (targetRef) deps.dispatchableMutationRefs.delete(targetRef);
  else deps.daemonlessResends.clear();
  const runtime = deps.getMutationRuntime();
  const discoveredPinnedRefs =
    runtime && !targetedResync
      ? runtime.start.then(() => runtime.storage.listTargetRefs()).catch(() => [] as string[])
      : Promise.resolve<string[]>([]);
  const refs = new Set<string>(
    targetRef
      ? [targetRef]
      : [...deps.pendingThreadHydrations.keys(), ...backgroundHeldRefs(), ...mutationPinnedRefs()],
  );
  if (!targetRef) {
    for (const [ref, model] of deps.store.getState().threads) {
      if (
        deps.displayConfirmedLive(model) ||
        (canonicalThreadOwnerActive(ref) && model.history?.failed !== undefined)
      ) {
        refs.add(ref);
      }
    }
  }
  // The count map is the watch-holder authority: it holds a ref whose first
  // read failed before publishing a model, with no pending attempt left.
  const watchRefs = targetRef ? new Set([targetRef]) : new Set(deps.watchRefCounts.keys());
  const authoritativePublishedRefs = options?.authoritativePublishedRefs ?? new Set<string>();
  const paceRef = (ref: string) => foregroundHolds(ref) === 0 && (!targetedResync || options?.paced === true);
  await Promise.all([
    ...Array.from(refs, (ref) =>
      refreshTrackedThread(deps, client, epoch, ref, targetedResync, {
        reopenOnlyClientMutationId: options?.reopenOnlyClientMutationId,
        intent: deps.hydrationIntentFor(ref),
        paced: paceRef(ref),
        onAuthoritativePublished: () => {
          authoritativePublishedRefs.add(ref);
        },
      }),
    ),
    ...Array.from(watchRefs, (ref) => refreshWatchedThread(deps, client, epoch, ref, targetedResync)),
  ]);

  if (
    !deps.isCurrentMutationRuntime(runtime) ||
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
    if (!deps.isCurrentMutationRuntime(runtime)) return;
    for (const ref of discovered) deps.pinMutationRef(ref);
    for (const ref of discovered) replayRefs.add(ref);
    if (getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
    await Promise.all(
      discovered
        .filter((ref) => !alreadyHydrated.has(ref))
        .map((ref) =>
          handleReady(deps, client, epoch, ref, {
            authoritativePublishedRefs,
            deferReplay: true,
            paced: true,
          }),
        ),
    );
    if (
      !deps.isCurrentMutationRuntime(runtime) ||
      getWiredClient() !== client ||
      getReadyEpoch() !== epoch ||
      client.state !== "ready"
    )
      return;
  }
  if (!targetedResync) {
    deps.setDispatchReady(client, epoch);
    await runtime.outbox.connectionReady();
    if (options?.replayAcceptedCopies) {
      for (const ref of replayRefs) {
        deps.failedAcceptedCopyReplays.delete(ref);
        if (authoritativePublishedRefs.has(ref)) {
          deps.acceptedCopyReplayRefs.add(ref);
          deps.runAcceptedCopyReplay(runtime, ref, false);
          continue;
        }
        // A saved session publishes no live mutation authority, so nothing there
        // proves a payload replay is safe (a peer's queue verb resumes a retired
        // daemon): ask the journal for its retained copies instead, naming each
        // copy's own threadId, and leave them when the hub cannot answer.
        deps.runAcceptedCopyReplay(runtime, ref, true);
      }
    }
  } else if (
    targetRef &&
    deps.dispatchableMutationRefs.has(targetRef) &&
    (options?.suppressTargetDispatch?.() ?? true)
  ) {
    deps.scheduleMutationDispatch(runtime, [targetRef]);
  }
  if (!targetedResync || !targetRef || options?.deferReplay === true) return;
  const authoritative = authoritativePublishedRefs.has(targetRef);
  if (authoritative && deps.acceptedCopyReplayRefs.has(targetRef)) {
    // One replay per ref per reconnect. Leaving the flag set made every later
    // targeted resync of this ref replay every accepted copy again, because an
    // empty authoritative set makes each of them eligible. The flag exists to
    // cover the reconnect, not to become a permanent re-send policy.
    deps.acceptedCopyReplayRefs.delete(targetRef);
    deps.runAcceptedCopyReplay(runtime, targetRef, false);
  } else {
    deps.retryFailedAcceptedCopyReplay(runtime, targetRef, authoritative);
  }
}
