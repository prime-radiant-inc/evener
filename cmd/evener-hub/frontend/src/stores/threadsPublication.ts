// Publishing accepted thread snapshots: the model indexes behind the store's
// two maps, held-snapshot merging and background pruning, and the publication
// of tracked and watched hydrations. This module never imports threads.ts at
// runtime; the store supplies itself, the pending reads and narrow callbacks.

import {
  type AnyNotification,
  type AppwireClientLike,
  type CurrentTranscriptAdmission,
  collectAuthoritativeMutationIds,
  itemIsIdentityOnly,
  notificationRoutingKey,
  SHUT_DOWN_STATUSES,
  type ThreadModel,
  type ThreadReadResponse,
  withDisplay,
} from "@evener/appwire-client";
import { transcriptMutationIds } from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import { normalizeItemToOutline } from "./bodyHydrator";
import { isEntryTranscriptBackgroundOnly } from "./entryTranscriptRoutes";
import {
  captureOutlineHistory,
  hasIdentityOnlyRows,
  hasOutlineSession,
  hydrateOmittedAskUser,
} from "./outlineTranscriptSync";
import { filterOverlayNotices } from "./overlayNotices";
import { shardedMap } from "./shardedMap";
import { canonicalThreadOwnerActive } from "./threadOwners";
import type { ThreadsStoreState } from "./threads";
import { appendFrameTime } from "./threadsErrors";
import type { HydrationOwnerKind, PendingThreadHydration } from "./threadsHydration";
import type { ReceivedTranscriptUpdate } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

type PublicationStore = StoreApi<ThreadsStoreState>;

export interface PublishThreadDeps {
  store: PublicationStore;
  pendingHydrations: Map<string, PendingThreadHydration>;
  retirePendingHydration: (
    ref: string,
    pending: PendingThreadHydration,
    pendingHydrations: Map<string, PendingThreadHydration>,
  ) => void;
  hydrationAttemptOwnsRef: (ref: string, pending: PendingThreadHydration, tracked: boolean) => boolean;
  adoptThreadSourceBootGeneration: (
    client: AppwireClientLike,
    ref: string,
    bootGeneration: string | undefined,
    heldBootGeneration: string | undefined,
  ) => void;
  putThreadModel: (ref: string, model: ThreadModel) => void;
  refreshTrackedThread: (client: AppwireClientLike, epoch: number, ref: string) => void;
  currentAdmissions: Map<string, CurrentTranscriptAdmission>;
  currentAppliedSequences: Map<string, number>;
  setCurrentThreadId: (ref: string, threadId: string) => void;
  settleCacheLifetimeAfterHydration: (ref: string) => void;
  invalidateGoalResponseFallback: (ref: string) => void;
  invalidateNotesResponseFallback: (ref: string) => void;
  settleOwnedHydration: (kind: HydrationOwnerKind, ref: string, model: ThreadModel) => void;
  foldNotification: (model: ThreadModel, n: AnyNotification, now: number) => { model: ThreadModel };
}

export interface PublishWatchedDeps {
  store: PublicationStore;
  pendingHydrations: Map<string, PendingThreadHydration>;
  retirePendingHydration: (
    ref: string,
    pending: PendingThreadHydration,
    pendingHydrations: Map<string, PendingThreadHydration>,
  ) => void;
  hydrationAttemptOwnsRef: (ref: string, pending: PendingThreadHydration, tracked: boolean) => boolean;
  adoptThreadSourceBootGeneration: (
    client: AppwireClientLike,
    ref: string,
    bootGeneration: string | undefined,
    heldBootGeneration: string | undefined,
  ) => void;
  storeWatchedModel: (ref: string, model: ThreadModel, includeTurns: boolean, generation: number) => void;
  settleOwnedHydration: (kind: HydrationOwnerKind, ref: string, model: ThreadModel) => void;
  refreshWatchedThread: (client: AppwireClientLike, epoch: number, ref: string) => void;
  foldNotification: (model: ThreadModel, n: AnyNotification, now: number) => { model: ThreadModel };
}

// A fresh foreground lifetime over a background-pruned display withholds that
// display's overlay until the durable outline restores its recorded bodies. The
// historical notice must never be the only content painted for an opening, so
// the pruned notice-only projection is held here across the cache lookup.
export const heldBackgroundOverlays = new Map<string, ThreadModel["overlay"]>();

// Returns notices withheld while a pruned display restored its recorded
// bodies. The restoring paint consumes the hold itself; this covers a lookup
// that was superseded or outpaced by the read.
export function releaseHeldBackgroundOverlay(
  store: PublicationStore,
  ref: string,
  putModel: (ref: string, model: ThreadModel) => void,
): void {
  const held = heldBackgroundOverlays.get(ref);
  if (held === undefined) return;
  heldBackgroundOverlays.delete(ref);
  const withheld = store.getState().threads.get(ref);
  if (withheld?.history === undefined) return;
  putModel(ref, withDisplay(withheld, withheld.history, { ...held, ...(withheld.overlay ?? {}) }));
}

type HeldHistoryItem = NonNullable<ThreadModel["history"]>["turns"][number]["items"][number];

function historyItemKey(item: HeldHistoryItem): string {
  return item.transcriptKey ?? item.id;
}

export function hasPrunedIdentityRows(model: ThreadModel | undefined): boolean {
  return hasIdentityOnlyRows(model);
}

export function hasDisplayableItems(model: ThreadModel): boolean {
  return model.turns.some((turn) => turn.items.length > 0);
}

function hasOmittedBodyRows(model: ThreadModel | undefined): boolean {
  return model?.history?.turns.some((turn) => turn.items.some((item) => item.bodyOmitted === true)) === true;
}

// A background-normalized display cannot act as a held-snapshot baseline: an
// empty delta from the source would leave its omitted bodies missing. An
// outline session keeps a complete slim outline, so only a pruned display or a
// legacy session's stripped bodies need a fresh window.
export function needsBackgroundBodyRefresh(ref: string, model: ThreadModel | undefined): boolean {
  if (hasPrunedIdentityRows(model)) return true;
  return !hasOutlineSession(ref) && hasOmittedBodyRows(model);
}

// A background session keeps a readable transcript resident. An outline
// session's capture already normalized its rows and reclaims heavy bodies when
// the tab leaves; a legacy session is normalized here so only heavy bodies
// move out of memory, keeping every summary, message and event kind.
export function normalizeBackgroundHistoryBodies(ref: string, model: ThreadModel): ThreadModel {
  if (hasOutlineSession(ref) || model.history === undefined) return model;
  let stripped = false;
  const history = {
    ...model.history,
    turns: model.history.turns.map((turn) => {
      let turnStripped = false;
      const items = turn.items.map((item) => {
        if (item.bodyOmitted === true) return item;
        const outline = normalizeItemToOutline(item);
        if (outline.bodyOmitted === true) turnStripped = true;
        return outline;
      });
      if (!turnStripped) return turn;
      stripped = true;
      return { ...turn, items };
    }),
  };
  if (!stripped) return model;
  return withDisplay(model, history, model.overlay ?? {});
}

/**
 * Completes a live projection from the durable outline. Identity-only rows from
 * background pruning take their cached outline (including stripped tool rows
 * whose text and output are empty) when the cached row is at least as new; live
 * history identity and newer live rows are preserved.
 */
export function mergeCachedOutline(
  current: ThreadModel,
  cached: ThreadModel,
  held: ThreadModel["overlay"] | undefined,
  isConfirmedLive: (model: ThreadModel | undefined) => boolean,
): ThreadModel {
  const cachedHistory = cached.history;
  if (cachedHistory === undefined) return current;
  // Durable notices paint first, then notices withheld during opening; live
  // models keep stream/preview/tool overlays solely from current.overlay.
  const cachedOverlay = isConfirmedLive(current) ? filterOverlayNotices(cached.overlay, true) : cached.overlay;
  const overlay = { ...(cachedOverlay ?? {}), ...(held ?? {}), ...(current.overlay ?? {}) };
  if (current.history === undefined) return withDisplay(cached, cachedHistory, overlay);
  const cachedItems = new Map<string, HeldHistoryItem>();
  for (const turn of cachedHistory.turns) {
    for (const item of turn.items) cachedItems.set(historyItemKey(item), item);
  }
  // The live projection owns turn order: it carries the chronological and
  // live-turn placement the pane is already anchored to. The durable rows only
  // supply outlines for the identity-only rows that projection holds.
  const turns = current.history.turns.map((turn) => ({
    ...turn,
    items: turn.items.map((item) => {
      if (!itemIsIdentityOnly(item)) return item;
      const row = cachedItems.get(historyItemKey(item));
      return row !== undefined && !itemIsIdentityOnly(row) && (row.version ?? 0) >= (item.version ?? 0) ? row : item;
    }),
  }));
  const history = {
    ...cachedHistory,
    ...current.history,
    turns,
    ...(cachedHistory.outlineComplete === undefined ? {} : { outlineComplete: cachedHistory.outlineComplete }),
    ...(cachedHistory.oldestOutlinePosition === undefined
      ? {}
      : { oldestOutlinePosition: cachedHistory.oldestOutlinePosition }),
  };
  return withDisplay({ ...current, history }, history, overlay);
}

// --- Notification routing index ---------------------------------------------
//
// handleNotification fires for EVERY notification on the socket. During a
// streaming turn that is dozens of delta frames per second, and its old shape
// ran notificationTargetsThread over EVERY entry of threads/watchedThreads for
// EVERY frame — O(tracked threads) per token. notificationRoutingKey
// (protocol/reducer.ts) is the single source of the routing precedence: a
// frame targets models by its own params.ref first, else by its
// params.threadId, else nothing. The models a frame can target are therefore
// fully determined by the frame's own keys, and only threadId needs an index:
// the ref route is the map itself (model.ref === its map key — every model
// enters a map through hydrateThread(resp, ref, ...), see the put/remove
// helpers below, which are the only membership paths).
//
// byThreadId: threadId -> Set<ref>  (several models may share a threadId: the
// same thread watched lean in watchedThreads while pane-owned in threads, or
// distinct refs the daemon maps to one id). A threadId-routed frame resolves
// each ref back through the map at route time, so it always folds onto the
// live model — a stale model object cannot linger, only a stale ref could,
// and one ref per slot is exactly what the map's own key invariant already
// guarantees.
//
// Index stability — why model identity changes never desynchronize it:
// applyNotification, prependOlderTurns and resolvePendingEscalation all build
// their results with `...model`, and hydrateThread is the ONLY function that
// ever sets a model's ref/threadId (protocol/reducer.ts). A model's routing
// keys are therefore stable for its lifetime in a map, so the index only
// needs maintenance on membership changes (add/replace/remove) — a reducer
// fold that produces a new model object under the same keys costs ZERO index
// work. The put helpers' ref invariant is the loud failure mode: a future
// code path that somehow violated it throws there rather than silently
// mis-routing.
export type ThreadModelIndex = Map<string, Set<string>>;

function newThreadModelIndex(): ThreadModelIndex {
  return new Map();
}

// Record ref under model.threadId. `previous` is the model being replaced in
// the same map slot (or undefined for a pure add); a replace whose threadId
// moved is handled exactly — both memberships are updated.
function putThreadModelIndex(index: ThreadModelIndex, previous: ThreadModel | undefined, model: ThreadModel): void {
  if (previous && previous.threadId !== model.threadId) removeThreadModelIndex(index, previous);
  let refs = index.get(model.threadId);
  if (!refs) {
    refs = new Set();
    index.set(model.threadId, refs);
  }
  refs.add(model.ref);
}

export function removeThreadModelIndex(index: ThreadModelIndex, model: ThreadModel): void {
  const refs = index.get(model.threadId);
  if (!refs) return;
  refs.delete(model.ref);
  if (refs.size === 0) index.delete(model.threadId);
}

// routeByNotificationKey selects the models a frame targets: the single
// model for a ref-routed frame (no wrapper array), the model list for a
// threadId-routed frame, or null when the frame routes nowhere. Routing
// equivalence with the pre-index scan lives on applyToMap — one-line version:
// ref route = map.get(ref), threadId route = byThreadId.get(threadId)
// resolved through the map. `skippedRefs` mirrors the scan's own exclusion
// set (a pending hydration owns the ref for this frame).
export function routeByNotificationKey(
  map: ReadonlyMap<string, ThreadModel>,
  index: ThreadModelIndex,
  n: AnyNotification,
  skippedRefs: ReadonlySet<string> | undefined,
): ThreadModel | ThreadModel[] | null {
  const key = notificationRoutingKey(n);
  if (!key) return null;
  if ("ref" in key) {
    const model = map.get(key.ref);
    // model.ref === map key is the store's invariant (see the put helpers);
    // the check keeps this route exactly equivalent to the scan even for a
    // model that somehow violates it, instead of folding onto it.
    if (!model || model.ref !== key.ref) return null;
    return skippedRefs?.has(model.ref) ? null : model;
  }
  const refs = index.get(key.threadId);
  if (!refs) return null;
  const candidates: ThreadModel[] = [];
  for (const ref of refs) {
    if (skippedRefs?.has(ref)) continue;
    const model = map.get(ref);
    if (model) candidates.push(model);
  }
  return candidates.length > 0 ? candidates : null;
}

export const threadsIndex = newThreadModelIndex();
export const watchedThreadsIndex = newThreadModelIndex();

// The membership maintenance surface for threads/watchedThreads — the ONLY
// places a model enters or leaves either map, so no future mutation site can
// forget its index line. Each computes the next map at the call site and
// passes a plain patch to setState (matching the release paths' shape): a
// zustand updater must stay a pure compute-next-state function, not a home
// for module-level side effects an updater rerun would replay.
//
// putThreadModel is exported for the dev harness seeders
// (dev/surface-sections/composer.tsx, dev/overflowharness-entry.tsx), which
// seed fixture panes exactly the way production hydration publishes real
// ones — through the same membership path, index maintenance included, so
// dev-seeded models are routable by ref AND threadId like any other.
// assertModelRefMatchesKey guards BOTH membership paths — pure add and
// replace. The replace path used to be the only one that threw, but a pure
// add filed under a key its own ref contradicts breaks the same map key ===
// model.ref invariant every ref-routed frame's map.get (and the index) leans
// on, so it throws for the same reason: loudly, before it can mis-route.
function assertModelRefMatchesKey(
  ref: string,
  model: ThreadModel,
  watched: boolean,
  previous: ThreadModel | undefined,
): void {
  if (model.ref === ref) return;
  const mapName = watched ? "watched " : "";
  if (!previous) {
    throw new Error(
      `threads store: added ${mapName}model ref disagrees with map key (${ref} != ${model.ref}) — map key and model.ref must agree`,
    );
  }
  throw new Error(
    `threads store: replaced ${mapName}model ref moved (${previous.ref} -> ${model.ref}) — map key and model.ref must agree`,
  );
}

// putThreadModels is the dual-map variant the combined actions use: the SAME
// model (or its two per-map resolutions) lands in threads and watchedThreads
// through ONE setState, so a synchronous subscriber between the two halves
// of the update — the split the sequential putThreadModel +
// putWatchedThreadModel pair introduced — cannot observe threads updated
// while watchedThreads still holds the stale model. `threadModel`/
// `watchedModel` are the models to file (the caller computes them first:
// hydrateThread for clearThread, resolvePendingEscalation for
// resolveEscalation); pass undefined for either to leave that map untouched,
// matching the old single-setState patch shape exactly. Both routing indexes
// are maintained in the same step, and both put helpers' ref invariant is
// re-checked here (the same assertModelRefMatchesKey) rather than trusted.
export function putThreadModels(
  store: PublicationStore,
  ref: string,
  threadModel: ThreadModel | undefined,
  watchedModel: ThreadModel | undefined,
  discardSuperseded: (targetRef: string, supersededThreadId: string) => void,
): void {
  const state = store.getState();
  const previousThread = state.threads.get(ref);
  const previousWatched = state.watchedThreads.get(ref);
  if (threadModel) assertModelRefMatchesKey(ref, threadModel, false, previousThread);
  if (watchedModel) assertModelRefMatchesKey(ref, watchedModel, true, previousWatched);

  const patch: Partial<ThreadsStoreState> = {};
  if (threadModel) {
    putThreadModelIndex(threadsIndex, previousThread, threadModel);
    patch.threads = shardedMap(state.threads).with(ref, threadModel);
  }
  if (watchedModel) {
    putThreadModelIndex(watchedThreadsIndex, previousWatched, watchedModel);
    patch.watchedThreads = shardedMap(state.watchedThreads).with(ref, watchedModel);
  }
  if (!threadModel && !watchedModel) return;
  store.setState(patch);
  // stop-cancellation-outbox §6, the cross-tab half: a published model whose
  // thread id differs from the one it replaces is a clear that landed
  // somewhere else - another tab dispatched it, and its response and
  // best-effort removal never reach this tab. The publication is the one clear
  // signal every tab observes on its own (the BroadcastChannel wakeup is a
  // timing hint, never an authority), so whichever tab sees the transition
  // completes the removal, scoped to the instance the transition provably
  // replaced: the current instance's canceled rows keep their explicit-Retry
  // contract.
  const supersededInstances = new Set<string>();
  // The comparison is the fused identity the fence uses (instanceId ??
  // threadId), never threadId alone: a replacement can rotate the instance
  // while retaining the thread id, and RoboRev's fresh review caught exactly
  // that rotation passing a threadId-only check.
  const supersededThreadInstance = threadInstanceID(previousThread);
  const supersededWatchedInstance = threadInstanceID(previousWatched);
  if (
    threadModel &&
    supersededThreadInstance !== undefined &&
    supersededThreadInstance !== threadInstanceID(threadModel)
  )
    supersededInstances.add(supersededThreadInstance);
  if (
    watchedModel &&
    supersededWatchedInstance !== undefined &&
    supersededWatchedInstance !== threadInstanceID(watchedModel)
  )
    supersededInstances.add(supersededWatchedInstance);
  for (const instanceThreadId of supersededInstances) discardSuperseded(ref, instanceThreadId);
}

export function threadInstanceID(model: ThreadModel | undefined): string | undefined {
  return model?.instanceId ?? model?.threadId;
}

function preserveLiveActiveTurn(snapshot: ThreadModel, live: ThreadModel | undefined): ThreadModel {
  const activeTurnId = snapshot.activeTurnId;
  if (
    activeTurnId === undefined ||
    live?.threadId !== snapshot.threadId ||
    threadInstanceID(live) !== threadInstanceID(snapshot) ||
    live?.activeTurnId !== activeTurnId ||
    snapshot.turns.some((turn) => turn.id === activeTurnId)
  )
    return snapshot;
  const liveTurn = live.turns.find((turn) => turn.id === activeTurnId);
  if (!liveTurn) return snapshot;
  return { ...snapshot, turns: [...snapshot.turns, liveTurn] };
}

function replayHydrationNotifications(
  model: ThreadModel,
  notifications: ReceivedTranscriptUpdate[],
  foldNotification: (model: ThreadModel, n: AnyNotification, now: number) => { model: ThreadModel },
): { model: ThreadModel; appliedAt: number[]; waitUnread: boolean } {
  let hydrated = model;
  const appliedAt: number[] = [];
  let waitUnread = false;
  for (const update of notifications) {
    const folded = foldNotification(hydrated, update.notification, update.now);
    const updated = folded.model;
    if (updated === hydrated) continue;
    if (statusLeavesWaitUnread(update.notification, hydrated, updated)) waitUnread = true;
    hydrated = updated;
    appliedAt.push(update.now);
  }
  return { model: hydrated, appliedAt, waitUnread };
}

// An older daemon's status frame carries no askPending, so the fold keeps the
// flags of the last read. They are out of date once the session starts to
// wait, or leaves a wait the model still shows; only a read says which
// question waits, or that none does. Counting changes of status alone keeps
// this to one read per change: neither a restated status nor the read itself
// is one. A session that shut down answered nothing, so its flags stand.
export function statusLeavesWaitUnread(n: AnyNotification, before: ThreadModel, after: ThreadModel): boolean {
  return (
    n.method === "thread/status/changed" &&
    n.params.askPending === undefined &&
    before.status.type !== after.status.type &&
    !SHUT_DOWN_STATUSES.has(after.status.type) &&
    (after.status.type === "awaiting" || after.askPending || after.awaitingAnswer)
  );
}

// The outline cache takes a read at the read's own cut. Rows replayed onto it
// are written like any live update, or the next one would advance the saved
// snapshot past them.
function cacheReplayedHistory(ref: string, read: ThreadModel, replayed: ThreadModel): void {
  if (replayed.history !== read.history) captureOutlineHistory(ref, replayed, read, true);
}

// The clientMutationIds a published model holds. A delta read names only the
// rows that changed, so the rows held before it are still present even though
// the response does not repeat them.
export function heldTranscriptMutationIds(model: ThreadModel | undefined): Set<string> {
  return transcriptMutationIds(model, model?.history?.turns);
}

// The mutation identities a tracked hydration's response proves present. A
// delta response proves nothing about rows it did not repeat, so the held
// identities join it; a full read's own set stands alone.
export function authoritativeMutationIds(response: ThreadReadResponse, published: ThreadModel): Set<string> {
  const ids = collectAuthoritativeMutationIds(response);
  if (response.deltaOnly === true) {
    for (const id of heldTranscriptMutationIds(published)) ids.add(id);
  }
  return ids;
}

// A snapshot may publish only for the client and ready generation that own
// its hydration. Retired connections cannot overwrite replacement state.
export function publishThreadHydration(
  ref: string,
  pending: PendingThreadHydration,
  model: ThreadModel,
  sourceBootGeneration: string | undefined,
  deps: PublishThreadDeps,
): ThreadModel | null {
  if (deps.pendingHydrations.get(ref) !== pending) return null;
  if (getReadyEpoch() !== pending.epoch || getWiredClient() !== pending.client) return null;
  if (pending.backgroundInvalidated) {
    deps.retirePendingHydration(ref, pending, deps.pendingHydrations);
    return null;
  }
  if (!canonicalThreadOwnerActive(ref)) {
    deps.retirePendingHydration(ref, pending, deps.pendingHydrations);
    return null;
  }
  // A deletion that landed while this read was on the wire is terminal: the
  // response may not republish the ref or its cache rows.
  if (deps.store.getState().deletedRefs.has(ref)) {
    deps.retirePendingHydration(ref, pending, deps.pendingHydrations);
    return null;
  }
  // The attempt that owns the ref is the only one whose read may name the
  // source serving it. Adopted HERE, past every ownership check above and
  // before the model this read built is published, so a replaced daemon's
  // held rows leave in the same step the replacement's history lands - and a
  // superseded read's late response, which returned null above, adopts
  // nothing and retires nothing.
  if (deps.hydrationAttemptOwnsRef(ref, pending, true)) {
    deps.adoptThreadSourceBootGeneration(
      pending.client,
      ref,
      sourceBootGeneration,
      pending.baseModel?.history?.bootGeneration,
    );
  }

  const live = deps.store.getState().threads.get(ref);
  const read = preserveLiveActiveTurn(model, live);
  const {
    model: hydrated,
    appliedAt,
    waitUnread,
  } = replayHydrationNotifications(read, pending.notifications, deps.foldNotification);
  cacheReplayedHistory(ref, read, hydrated);
  // Normalize recorded items into outline rows and remember resident bodies
  // before background pruning strips them, matching the live-frame path so
  // captureOutlineHistory never composes display rows from a pruned model.
  const captured = captureOutlineHistory(ref, hydrated);
  const outlineModel = isEntryTranscriptBackgroundOnly(ref)
    ? normalizeBackgroundHistoryBodies(ref, captured)
    : captured;
  // A frame buffered across this read's cut can invalidate the history it
  // replayed onto. The store's ordinary fold does not see a pending ref's
  // frames, so this publish is the one place that reacts: publish the
  // invalidated display, then issue the replacement read.
  const replayInvalidated =
    hydrated.history?.invalidatedAtGeneration !== undefined &&
    hydrated.history.invalidatedAtGeneration !== live?.history?.invalidatedAtGeneration;
  deps.retirePendingHydration(ref, pending, deps.pendingHydrations);
  if (replayInvalidated) {
    deps.putThreadModel(ref, outlineModel);
    deps.refreshTrackedThread(pending.client, pending.epoch, ref);
    return null;
  }
  deps.currentAdmissions.set(ref, {
    capabilities: hydrated.capabilities,
    capabilitySource: hydrated.capabilitySource,
    instanceId: hydrated.instanceId,
    ...(hydrated.harness === undefined ? {} : { harness: hydrated.harness }),
    resumeRequired: hydrated.resumeRequired,
    resumeOnlyFoldable: hydrated.resumeOnlyFoldable,
  });
  deps.currentAppliedSequences.set(ref, deps.currentAppliedSequences.get(ref) ?? 0);
  deps.putThreadModel(ref, outlineModel);
  deps.setCurrentThreadId(ref, outlineModel.threadId);
  hydrateOmittedAskUser(ref, outlineModel);
  // The first authoritative publish ends the cached-shell window: the flag
  // and the gap rule's anchor live only from the shell's arming until this
  // read's publish (spec, "The load seam"); the lease outlives
  // the window — until the ref's final release — for the clear's suppression
  // (Task 10).
  deps.settleCacheLifetimeAfterHydration(ref);
  deps.invalidateGoalResponseFallback(ref);
  deps.invalidateNotesResponseFallback(ref);
  deps.store.setState((s) => {
    const hydrations = new Map(s.hydrations);
    hydrations.set(ref, (hydrations.get(ref) ?? 0) + 1);
    if (appliedAt.length === 0) return { hydrations };
    const nextFrameTimes = new Map(s.frameTimes);
    let times = nextFrameTimes.get(ref) ?? [];
    for (const now of appliedAt) times = appendFrameTime(times, now);
    nextFrameTimes.set(ref, times);
    return { frameTimes: nextFrameTimes, hydrations };
  });
  deps.settleOwnedHydration("thread", ref, outlineModel);
  // The live fold sees none of the frames replayed here, so their read starts
  // from this publication.
  if (waitUnread) deps.refreshTrackedThread(pending.client, pending.epoch, ref);
  return outlineModel;
}

export function publishWatchedHydration(
  ref: string,
  pending: PendingThreadHydration,
  model: ThreadModel,
  includeTurns: boolean,
  generation: number,
  sourceBootGeneration: string | undefined,
  deps: PublishWatchedDeps,
): ThreadModel | null {
  // Same ready-generation gate as publishThreadHydration, for the same reason.
  // No owner check beside it: unlike a pinned thread ref, a watched ref cannot
  // outlive its claim while holding a pending entry — releaseWatchedThread is
  // the only decrementer and deletes the pending entry in the same block, and
  // the generation only advances while the count is zero, i.e. while no pending
  // entry exists. storeWatchedModel re-decides both a call later regardless.
  if (deps.pendingHydrations.get(ref) !== pending) return null;
  if (getReadyEpoch() !== pending.epoch) return null;
  // Same gate on the adoption, for the same reason as publishThreadHydration:
  // a watched read superseded by a newer one may not name the source.
  //
  // A watched attempt and a tracked attempt hold separate pending entries, so
  // the entry check above does not prove this read is the ref's newest. A late
  // watched read from the daemon a tracked read has already replaced would
  // otherwise adopt that older generation back and retire the replacement's
  // hold - which nothing corrects, because an unchanged hold emits no update of
  // its own. `hydrationAttemptOwnsRef` spans both maps through `readSequence`,
  // so a tracked read issued since does retire this attempt's say.
  if (deps.hydrationAttemptOwnsRef(ref, pending, false)) {
    deps.adoptThreadSourceBootGeneration(
      pending.client,
      ref,
      sourceBootGeneration,
      pending.baseModel?.history?.bootGeneration,
    );
  }

  const live = deps.store.getState().watchedThreads.get(ref);
  const read = preserveLiveActiveTurn(model, live);
  const replayed = replayHydrationNotifications(read, pending.notifications, deps.foldNotification);
  cacheReplayedHistory(ref, read, replayed.model);
  deps.retirePendingHydration(ref, pending, deps.pendingHydrations);
  deps.storeWatchedModel(ref, replayed.model, includeTurns, generation);
  deps.settleOwnedHydration("watched", ref, replayed.model);
  if (replayed.waitUnread && getWiredClient() === pending.client) {
    deps.refreshWatchedThread(pending.client, pending.epoch, ref);
  }
  return replayed.model;
}
