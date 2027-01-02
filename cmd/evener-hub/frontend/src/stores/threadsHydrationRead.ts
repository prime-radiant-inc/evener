// Hydration read pipeline, outline cache lookup/preview, error classification,
// saved-fallback/older-page parameter builders, and stop/delete mutation
// cleanup helpers for the threads store.

import {
  type AnyNotification,
  type AppwireClientLike,
  acquireThreadSubscription,
  applyHistoryReadFailure,
  applyReadModel,
  applyReadResponse,
  comparePositions,
  errorText,
  frontierFromCursor,
  historyFallback,
  hydrateThread,
  isOutlineUnsupportedError,
  isTranscriptHistoryFailedError,
  isTranscriptIndexRebuildingError,
  LOCAL_HOST,
  liveBootGeneration,
  mutationErrorData,
  oldestConnectedPosition,
  readDisposition,
  type ThreadItemPosition,
  type ThreadModel,
  type ThreadReadResponse,
  withHeldWaitingInput,
} from "@evener/appwire-client";
import type { StoreApi } from "zustand/vanilla";
import { releaseSubagentRows } from "../panes/session/transcript/tools/subagentModuleStore";
import { applyCacheGapRule } from "./cacheLifetime";
import { beginLocalOpening, settleLocalOpening } from "./entryTranscriptRoutes";
import {
  cachedModel,
  closeOutlineSession,
  commitOutlineRead,
  hydrateOmittedAskUser,
  noteOutlineUnsupported,
  OUTLINE_ITEM_LIMIT,
  openCachedOutline,
  outlineBounds,
  outlineDeltaDiscarded,
  outlineProtocolEnabled,
  outlineReadsDisabled,
  outlineWriteFence,
  pausedOutlineSession,
  TRANSCRIPT_ITEM_PAGE_SIZE,
  waitForOutlineBase,
} from "./outlineTranscriptSync";
import { canonicalThreadOwnerActive, foregroundHolds } from "./threadOwners";
import { displayConfirmedLive } from "./threadsClaims";
import {
  adoptThreadSourceBootGeneration,
  applyHydrationResponseCut,
  type HydrationOwnerKind,
  type HydrationRead,
  heldSnapshotFor,
  isDiscardedReadResult,
  type PendingThreadHydration,
  readErrorBootGeneration,
  shouldRetryWithoutHeldSnapshot,
  type ThreadHydration,
  threadReadParams,
  withHeldBackRows,
} from "./threadsHydration";
import {
  deleteHeldBackgroundOverlay,
  deletePreviewEntry,
  getClearHydrationDemand,
  getHeldBackgroundOverlay,
  getPendingThreadHydration,
  getPendingWatchedHydration,
  getPreviewEntry,
  getWatchRefCount,
  hydrationOwnerGeneration,
  openOwnedHydration,
  ownedHydrationAttemptOwnsRef,
  publishOwnedThreadRepairing,
  readOwnedThreadForgettingConfirmed,
  releaseResidencyPending,
  settleOwnedHydration,
  stripResolvedEscalations,
  syncOwnedThreadSubscription,
} from "./threadsHydrationState";
import { getMutationRuntime, noteHandledMutation, noteMutationStateChange } from "./threadsOutboxState";
import {
  hasDisplayableItems,
  hasPrunedIdentityRows,
  mergeCachedOutline,
  needsBackgroundBodyRefresh,
  releaseHeldBackgroundOverlay,
} from "./threadsPublication";
import type { MutationRuntime } from "./threadsSend";
import type { ThreadsStoreState } from "./threadsTypes";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export function modelCatalogUpdatedHost(n: AnyNotification): string | undefined {
  if (n.method === "evener/auth/updated") return LOCAL_HOST;
  if (n.method === "evener/host/notification" && n.params.method === "evener/auth/updated") return n.params.host;
  return undefined;
}

// A pending Clear fences storage immediately. Retire displayed pages only
// when the Clear commits, even if a pane renders during the transaction.
export function outlineWritesSuppressed(
  store: StoreApi<ThreadsStoreState>,
  ref: string,
  access: "display" | "storage" = "storage",
): boolean {
  const state = store.getState();
  return (
    (access === "storage" && state.clearInFlight !== undefined) || state.cacheLifetimes.get(ref)?.suppressed === true
  );
}

// While the model serves a saved fallback, its live cursor names a different
// projection: paging with it would be rejected as stale. The saved view pages
// cursor-free from the oldest held row instead, and the live continuation is
// left untouched for recovery.
export function savedFallbackPageParams(
  model: ThreadModel,
  ref: string,
  gapBefore?: ThreadItemPosition,
): { ref: string; itemsView: "full"; itemLimit: number; before: ThreadItemPosition } | undefined {
  if (!historyFallback(model.servingFacts)) return undefined;
  const before = gapBefore ?? oldestConnectedPosition(model);
  if (before === undefined) return undefined;
  return { ref, itemsView: "full", itemLimit: TRANSCRIPT_ITEM_PAGE_SIZE, before };
}

export function olderItemsParams(
  ref: string,
  cursor: string | undefined,
  client: AppwireClientLike,
  before?: ThreadItemPosition,
) {
  const edge = { ref, ...(cursor ? { cursor } : {}), ...(before ? { before } : {}) };
  if (outlineProtocolEnabled(client) && !outlineReadsDisabled(ref)) {
    return { ...edge, itemsView: "outline", itemLimit: OUTLINE_ITEM_LIMIT } as const;
  }
  return { ...edge, itemsView: "full", itemLimit: TRANSCRIPT_ITEM_PAGE_SIZE } as const;
}

export interface ThreadsHydrationReadDeps {
  store: StoreApi<ThreadsStoreState>;
  putThreadModel(ref: string, model: ThreadModel): void;
  putWatchedThreadModel(ref: string, model: ThreadModel): void;
  scheduleOwnedHydrationRetry(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void;
  markCacheSessionsDeleted(refs: string[]): void;
  notifyMutationPersistence(targetRefs: Iterable<string>): void;
  refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void>;
}

export function createThreadsHydrationRead(deps: ThreadsHydrationReadDeps) {
  const { store } = deps;
  const isCurrentMutationRuntime = (runtime: MutationRuntime | null): runtime is MutationRuntime =>
    runtime?.active === true && getMutationRuntime() === runtime;

  const isOutlineSuppressed = (ref: string, access: "display" | "storage" = "storage") =>
    outlineWritesSuppressed(store, ref, access);

  // The removal half of a canceled row's lifecycle
  // (docs/design/stop-cancellation-outbox.md §6): when the thread is cleared or
  // the hub proves it deleted, its canceled rows leave with it. Best-effort —
  // a storage failure keeps the rows visible for an explicit Retry, and the
  // next clear/delete retries the removal.
  function discardCanceledMutations(targetRef: string): Promise<void> {
    const runtime = getMutationRuntime();
    if (!runtime) return Promise.resolve();
    return runtime.storage
      .discardCanceled(targetRef)
      .then(() => {
        if (!isCurrentMutationRuntime(runtime)) return;
        noteMutationStateChange(targetRef);
        deps.notifyMutationPersistence([targetRef]);
        void deps.refreshMutationPins(runtime, [targetRef]).catch(() => {});
      })
      .catch(() => {});
  }

  async function cancelUnattemptedMutations(ref: string): Promise<void> {
    const runtime = getMutationRuntime();
    if (!runtime) return;
    await runtime.start;
    const canceled = await runtime.storage.cancelUnattempted(ref);
    noteMutationStateChange(ref);
    for (const clientMutationId of canceled) noteHandledMutation(clientMutationId);
    deps.notifyMutationPersistence([ref]);
  }

  // The one place a rejection is checked for the hub's durable deletion fence
  // (data.mutationOutcome === "targetDeleted" - cmd/evener-hub/app_sources.go's
  // deletionFenceError) and recorded into `deletedRefs`, which Session.tsx
  // reads to tell a genuinely gone ref apart from one merely slow to hydrate.
  // The fence never clears, so this rejection is terminal for the ref's
  // hydration lifecycle: scheduleOwnedHydrationRetry below reads the flag this
  // sets and retires the lifecycle (settling any owner awaiting a first model
  // and cancelling its retry) instead of arming another read, and
  // ensureThread/watchThread's loops return on it. Recording the flag here is
  // what lets all three paths agree on one terminal deleted state. The cache
  // work the fence owes (spec, "The write seam") is delegated, never
  // duplicated: markCacheSessionsDeleted is exactly the effect set a
  // read-proven deletion owes the cache — join deletedRefs, cancel the
  // pending write, delete the record, propagate — and its idempotence IS the
  // retry contract: a later firing retries the delete a storage fault
  // aborted, instead of this hook growing a second copy of those lines.
  function markThreadDeletedIfFenced(ref: string, err: unknown): void {
    if (mutationErrorData(err)?.mutationOutcome !== "targetDeleted") return;
    releaseSubagentRows(ref);
    void discardCanceledMutations(ref);
    deps.markCacheSessionsDeleted([ref]);
  }

  type HydrationReadContext = {
    client: AppwireClientLike;
    ref: string;
    now: number;
    pending: PendingThreadHydration;
    read: HydrationRead;
    tracked: boolean;
    signal: AbortSignal | undefined;
    includeTurns: boolean;
    refreshDiscardsBase: boolean;
    unconfirmedPreview: boolean;
    discardHeldHistory: boolean;
    held: ReturnType<typeof heldSnapshotFor>;
    renewsOlderCursor: boolean;
    poisonedOutline: boolean;
    choosingBase: boolean;
    waitingForAnswer: boolean;
    openedOutline: Awaited<ReturnType<typeof openCachedOutline>>;
    paintedPreview: ThreadModel | undefined;
    timedOutPreview: ThreadModel | undefined;
    displayedPreview: ThreadModel | undefined;
    cachedOpen: Promise<Awaited<ReturnType<typeof openCachedOutline>>> | undefined;
    openingToken: number | undefined;
    ownsRef(): boolean;
    stillOwned(): boolean;
    canIssue(): boolean;
    settleOpening(): void;
  };

  function prepareHydrationReadContext(
    client: AppwireClientLike,
    ref: string,
    now: number,
    pending: PendingThreadHydration,
    read: HydrationRead,
  ): HydrationReadContext {
    const tracked = read.kind === "thread";
    const signal = tracked ? read.signal : undefined;
    const includeTurns = tracked || read.includeTurns;
    const ownsRef = (): boolean => (tracked ? canonicalThreadOwnerActive(ref) : getWatchRefCount(ref) > 0);
    const stillOwned = (): boolean =>
      pending.client === getWiredClient() &&
      pending.epoch === getReadyEpoch() &&
      (tracked ? getPendingThreadHydration(ref) === pending : getPendingWatchedHydration(ref) === pending) &&
      ownsRef();
    const canIssue = (): boolean => !signal?.aborted && stillOwned() && !store.getState().deletedRefs.has(ref);
    const refreshDiscardsBase = tracked && needsBackgroundBodyRefresh(ref, pending.baseModel);
    const invalidated = pending.baseModel?.history?.invalidatedAtGeneration;
    let discardHeldHistory =
      refreshDiscardsBase || (invalidated !== undefined && (pending.requestGeneration ?? 0) <= invalidated);
    const unconfirmedPreview = pending.baseModel !== undefined && !displayConfirmedLive(pending.baseModel);
    if (unconfirmedPreview && (!outlineProtocolEnabled(client) || outlineReadsDisabled(ref))) {
      discardHeldHistory = true;
      closeOutlineSession(ref);
    }
    let held = discardHeldHistory || unconfirmedPreview ? undefined : heldSnapshotFor(pending.baseModel);
    const renewsOlderCursor =
      tracked &&
      read.renewsOlderCursor === true &&
      held !== undefined &&
      invalidated === undefined &&
      outlineProtocolEnabled(client) &&
      !outlineReadsDisabled(ref);
    if (renewsOlderCursor) held = undefined;

    const ctx: HydrationReadContext = {
      client,
      ref,
      now,
      pending,
      read,
      tracked,
      signal,
      includeTurns,
      refreshDiscardsBase,
      unconfirmedPreview,
      discardHeldHistory,
      held,
      renewsOlderCursor,
      poisonedOutline: false,
      choosingBase: true,
      waitingForAnswer: true,
      openedOutline: undefined,
      paintedPreview: undefined,
      timedOutPreview: undefined,
      displayedPreview: undefined,
      cachedOpen: undefined,
      openingToken: undefined,
      ownsRef,
      stillOwned,
      canIssue,
      settleOpening: () => {
        if (ctx.openingToken === undefined) return;
        settleLocalOpening(ref, ctx.openingToken);
        ctx.openingToken = undefined;
        const heldOverlay = getHeldBackgroundOverlay(ref);
        if (heldOverlay !== undefined) {
          const single = new Map([[ref, heldOverlay]]);
          releaseHeldBackgroundOverlay(store, ref, single, deps.putThreadModel);
          deleteHeldBackgroundOverlay(ref);
        }
      },
    };
    return ctx;
  }

  function applyOpenedOutline(ctx: HydrationReadContext, opened: Awaited<ReturnType<typeof openCachedOutline>>): void {
    ctx.openedOutline = opened;
    const cached = opened?.model;
    if (!opened || cached === undefined || !ctx.stillOwned()) return;
    const state = store.getState();
    if (state.deletedRefs.has(ctx.ref) || isOutlineSuppressed(ctx.ref)) return;
    const current = state.threads.get(ctx.ref);
    if (current !== ctx.displayedPreview) return;
    if (hasPrunedIdentityRows(cached)) {
      ctx.poisonedOutline = true;
      ctx.discardHeldHistory = true;
      if (ctx.pending.baseModel === undefined) ctx.pending.baseModel = cached;
      if (!hasDisplayableItems(cached)) return;
    }
    let restored = cached;
    if (current !== undefined && !ctx.unconfirmedPreview) {
      if (!hasPrunedIdentityRows(current)) return;
      const currentIncarnation = current.history?.incarnation;
      const cachedIncarnation = cached.history?.incarnation;
      if (
        currentIncarnation !== undefined &&
        cachedIncarnation !== undefined &&
        currentIncarnation !== cachedIncarnation
      ) {
        return;
      }
      const heldOverlay = getHeldBackgroundOverlay(ctx.ref);
      deleteHeldBackgroundOverlay(ctx.ref);
      restored = mergeCachedOutline(current, cached, heldOverlay, displayConfirmedLive);
    }
    if (ctx.tracked) deps.putThreadModel(ctx.ref, restored);
    else deps.putWatchedThreadModel(ctx.ref, restored);
    if (!ctx.discardHeldHistory && (ctx.pending.baseModel === undefined || ctx.unconfirmedPreview)) {
      ctx.pending.baseModel = restored;
      ctx.paintedPreview = restored;
      ctx.held = opened.heldSnapshot;
    }
    hydrateOmittedAskUser(ctx.ref, restored);
  }

  function takePreviewEntry(ref: string): Promise<Awaited<ReturnType<typeof openCachedOutline>>> | undefined {
    const entry = getPreviewEntry(ref);
    const preview = entry?.token === undefined ? undefined : entry.open;
    if (entry) {
      entry.token = undefined;
      entry.open = undefined;
      if (!entry.count) deletePreviewEntry(ref);
    }
    return preview;
  }

  function applyPausedOutlineRepair(
    ctx: HydrationReadContext,
    repair: NonNullable<ReturnType<typeof pausedOutlineSession>>,
  ): void {
    if (ctx.renewsOlderCursor) return;
    const { first } = outlineBounds(ctx.pending.baseModel?.history?.turns ?? []);
    const trimmed = comparePositions(repair.oldest, first) < 0;
    const canReuse =
      (!trimmed || Boolean(ctx.pending.baseModel?.capabilities?.pageBefore)) &&
      repair.cacheWritten &&
      ctx.held?.incarnation === repair.incarnation &&
      ctx.held.length >= repair.cacheSnapshotLength;
    ctx.held = canReuse ? { incarnation: repair.incarnation, length: repair.cacheSnapshotLength } : undefined;
  }

  async function openOutlineCacheWithPreview(ctx: HydrationReadContext): Promise<void> {
    const preview = ctx.tracked ? takePreviewEntry(ctx.ref) : undefined;
    if (ctx.tracked && ctx.ownsRef()) ctx.openingToken = beginLocalOpening(ctx.ref);
    ctx.displayedPreview = store.getState().threads.get(ctx.ref);
    const canPreviewLate = () =>
      ctx.tracked &&
      ctx.waitingForAnswer &&
      !ctx.signal?.aborted &&
      ctx.displayedPreview === undefined &&
      ctx.pending.baseModel === undefined &&
      !store.getState().threads.has(ctx.ref) &&
      ownedHydrationAttemptOwnsRef(ctx.ref, ctx.pending, ctx.tracked) &&
      !outlineReadsDisabled(ctx.ref);
    const stillValid = () =>
      (ctx.choosingBase ? ctx.stillOwned() : canPreviewLate()) &&
      !store.getState().deletedRefs.has(ctx.ref) &&
      !isOutlineSuppressed(ctx.ref);
    ctx.cachedOpen = openCachedOutline(ctx.client, ctx.ref, {
      preview,
      readerOpened: foregroundHolds(ctx.ref) > 0,
      stillValid,
      ...(ctx.tracked ? {} : { windowLimit: OUTLINE_ITEM_LIMIT }),
    });
    const opened = await waitForOutlineBase(ctx.cachedOpen);
    if (opened === "timeout") {
      if (preview && ctx.unconfirmedPreview && !ctx.discardHeldHistory) {
        ctx.timedOutPreview = ctx.pending.baseModel;
      } else if (canPreviewLate()) {
        void ctx.cachedOpen
          .catch(() => undefined)
          .then((late) => {
            if (!late?.model || !stillValid() || !hasDisplayableItems(late.model)) return;
            ctx.timedOutPreview = late.model;
            deps.putThreadModel(ctx.ref, late.model);
            hydrateOmittedAskUser(ctx.ref, late.model);
          });
      }
    } else {
      applyOpenedOutline(ctx, opened);
    }
    ctx.choosingBase = false;
    ctx.settleOpening();
  }

  async function resolveCachedOutlineBase(ctx: HydrationReadContext): Promise<void> {
    if (!outlineProtocolEnabled(ctx.client) || !ctx.includeTurns) return;
    const repair = pausedOutlineSession(ctx.ref);
    if (repair) applyPausedOutlineRepair(ctx, repair);
    if (repair || ctx.held || ctx.renewsOlderCursor) {
      ctx.cachedOpen = outlineWriteFence(ctx.ref);
    } else if (!outlineReadsDisabled(ctx.ref) && !isOutlineSuppressed(ctx.ref)) {
      await openOutlineCacheWithPreview(ctx);
    }
    if (ctx.unconfirmedPreview && !ctx.held) ctx.discardHeldHistory = true;
  }

  async function executeThreadReadWithFallback(
    ctx: HydrationReadContext,
    lease: ReturnType<typeof acquireThreadSubscription>,
    params: ReturnType<typeof threadReadParams>,
  ): Promise<{ response: ThreadReadResponse; params: ReturnType<typeof threadReadParams> }> {
    try {
      const response = await readOwnedThreadForgettingConfirmed(ctx.ref, lease, params);
      return { response, params };
    } catch (err) {
      if (ctx.signal?.aborted) throw err;
      const outlineUnsupported = isOutlineUnsupportedError(err);
      if (!outlineUnsupported && !shouldRetryWithoutHeldSnapshot(ctx.held, err)) throw err;
      if (!ctx.canIssue()) throw err;
      if (outlineUnsupported) noteOutlineUnsupported(ctx.ref);
      const retryParams = threadReadParams(
        ctx.ref,
        ctx.client,
        ctx.includeTurns,
        ctx.pending.requestGeneration,
        undefined,
      );
      const response = await readOwnedThreadForgettingConfirmed(ctx.ref, lease, retryParams);
      ctx.discardHeldHistory = true;
      return { response, params: retryParams };
    }
  }

  async function handleHistoryReadFailure(ctx: HydrationReadContext, err: unknown): Promise<void> {
    if (ctx.pending.baseModel === undefined && ctx.cachedOpen !== undefined) {
      const late = await ctx.cachedOpen.catch(() => undefined);
      const state = store.getState();
      if (
        ownedHydrationAttemptOwnsRef(ctx.ref, ctx.pending, ctx.tracked) &&
        !state.deletedRefs.has(ctx.ref) &&
        !isOutlineSuppressed(ctx.ref)
      ) {
        ctx.pending.baseModel ??= (ctx.tracked ? state.threads : state.watchedThreads).get(ctx.ref);
        if (!ctx.pending.baseModel && late?.cached) ctx.pending.baseModel = cachedModel(late.cached, ctx.now);
      }
    }
    if (!ctx.pending.baseModel) {
      deps.scheduleOwnedHydrationRetry(ctx.read.kind, ctx.ref, ctx.pending);
      return;
    }
    const ownsAttempt = ownedHydrationAttemptOwnsRef(ctx.ref, ctx.pending, ctx.tracked);
    if (ownsAttempt) {
      adoptThreadSourceBootGeneration(
        ctx.client,
        ctx.ref,
        readErrorBootGeneration(err),
        ctx.pending.baseModel.history?.bootGeneration,
      );
    }
    const failedModel = applyHistoryReadFailure(
      ctx.pending.baseModel,
      errorText(err),
      ctx.pending.requestGeneration ?? 0,
    );
    if (ctx.tracked) deps.putThreadModel(ctx.ref, failedModel);
    else deps.putWatchedThreadModel(ctx.ref, failedModel);
    const currentPending = ctx.tracked ? getPendingThreadHydration(ctx.ref) : getPendingWatchedHydration(ctx.ref);
    if (
      ctx.pending.client === getWiredClient() &&
      ctx.pending.epoch === getReadyEpoch() &&
      currentPending === ctx.pending &&
      failedModel.history?.failed !== undefined
    ) {
      settleOwnedHydration(ctx.read.kind, ctx.ref, failedModel);
    }
  }

  async function handleThreadReadError(ctx: HydrationReadContext, err: unknown): Promise<void> {
    if (ctx.signal?.aborted) return;
    markThreadDeletedIfFenced(ctx.ref, err);
    if (ctx.includeTurns || isTranscriptIndexRebuildingError(err)) {
      publishOwnedThreadRepairing(store, ctx.read.kind, ctx.ref, ctx.pending, isTranscriptIndexRebuildingError(err));
    }
    if (isTranscriptHistoryFailedError(err)) {
      await handleHistoryReadFailure(ctx, err);
      return;
    }
    deps.scheduleOwnedHydrationRetry(ctx.read.kind, ctx.ref, ctx.pending);
  }

  async function refreshStaleHydrationResponse(
    ctx: HydrationReadContext,
    ownerLease: ReturnType<typeof acquireThreadSubscription>,
    initialResponse: ThreadReadResponse,
    initialParams: ReturnType<typeof threadReadParams>,
  ): Promise<{ response: ThreadReadResponse; params: ReturnType<typeof threadReadParams> }> {
    let response = initialResponse;
    let params = initialParams;
    const heldHistory = ctx.pending.baseModel?.history;
    if (
      ctx.renewsOlderCursor &&
      heldHistory !== undefined &&
      !historyFallback(response) &&
      readDisposition(heldHistory, response) === "merge" &&
      (response.snapshot?.length ?? 0) > heldHistory.length
    ) {
      if (!ctx.canIssue()) throw new Error("Thread hydration attempt was retired");
      ctx.renewsOlderCursor = false;
      params = threadReadParams(
        ctx.ref,
        ctx.client,
        ctx.includeTurns,
        ctx.pending.requestGeneration,
        heldSnapshotFor(ctx.pending.baseModel),
      );
      response = await readOwnedThreadForgettingConfirmed(ctx.ref, ownerLease, params);
    }
    if (outlineProtocolEnabled(ctx.client) && outlineDeltaDiscarded(ctx.pending.baseModel?.history, response)) {
      if (!ctx.canIssue()) throw new Error("Thread hydration attempt was retired");
      params = threadReadParams(ctx.ref, ctx.client, ctx.includeTurns, ctx.pending.requestGeneration, undefined);
      response = await readOwnedThreadForgettingConfirmed(ctx.ref, ownerLease, params);
      ctx.discardHeldHistory = true;
    }
    return { response, params };
  }

  function buildHydrationResult(
    ctx: HydrationReadContext,
    response: ThreadReadResponse,
    params: ReturnType<typeof threadReadParams>,
  ): ThreadHydration {
    const frontier = ctx.includeTurns ? frontierFromCursor(response) : "unknown";
    const previewIncarnation = ctx.timedOutPreview?.history?.incarnation;
    const preserveFallback =
      historyFallback(response) &&
      (ctx.poisonedOutline ||
        ctx.refreshDiscardsBase ||
        (previewIncarnation !== undefined && previewIncarnation === response.snapshot?.incarnation));
    if (ctx.pending.baseModel) ctx.pending.baseModel = withHeldBackRows(ctx.pending.baseModel, ctx.ref, ctx.pending);
    const base = ctx.pending.baseModel ?? (preserveFallback ? ctx.timedOutPreview : undefined);
    const shouldMerge = (!ctx.discardHeldHistory || preserveFallback) && (!ctx.paintedPreview || response.deltaOnly);
    const model =
      shouldMerge && base?.history !== undefined
        ? ctx.tracked && !preserveFallback
          ? applyCacheGapRule(
              ctx.ref,
              base,
              response,
              ctx.now,
              store.getState().cacheLifetimes.get(ctx.ref),
              store.getState().threads.get(ctx.ref),
            )
          : applyReadResponse(base, response, ctx.now, frontier)
        : withHeldWaitingInput(hydrateThread(response, ctx.ref, ctx.now, frontier), base);
    const fixtureNotifications = ctx.pending.notifications.slice();
    const cutModel = stripResolvedEscalations(ctx.ref, ctx.pending, model);
    const heldSnapshotLength = params.heldSnapshot?.length;
    if (outlineProtocolEnabled(ctx.client) && ctx.stillOwned() && !isDiscardedReadResult(ctx.pending, cutModel)) {
      void commitOutlineRead({
        client: ctx.client,
        ref: ctx.ref,
        model: cutModel,
        response,
        heldSnapshotLength,
        renewsOlderCursor: ctx.renewsOlderCursor && !ctx.discardHeldHistory,
        ...(ctx.openedOutline?.fence === undefined ? {} : { fence: ctx.openedOutline.fence }),
        ...(ctx.cachedOpen === undefined ? {} : { pendingOpen: ctx.cachedOpen.catch(() => undefined) }),
        ...(ctx.openedOutline?.session === undefined
          ? {}
          : { cachedKey: ctx.openedOutline.session.cacheKey, requestedRefs: ctx.openedOutline.session.requestedRefs }),
        stillValid: () => ctx.ownsRef() && !store.getState().deletedRefs.has(ctx.ref) && !isOutlineSuppressed(ctx.ref),
      });
    }
    applyHydrationResponseCut(ctx.pending, ctx.ref, cutModel, releaseResidencyPending);
    const sourceBootGeneration = liveBootGeneration(response.bootGeneration);
    const mergePreview =
      !ctx.discardHeldHistory &&
      ctx.paintedPreview?.history !== undefined &&
      readDisposition(ctx.paintedPreview.history, response) === "merge" &&
      (historyFallback(response) || response.snapshot?.length === ctx.paintedPreview.history.length);
    return {
      model:
        mergePreview && ctx.paintedPreview ? applyReadModel(ctx.paintedPreview, cutModel, response.changes) : cutModel,
      response,
      heldSnapshotLength,
      fixtureNotifications,
      sourceBootGeneration,
    };
  }

  async function readThreadHydration(
    client: AppwireClientLike,
    ref: string,
    now: number,
    pending: PendingThreadHydration,
    read: HydrationRead,
  ): Promise<ThreadHydration> {
    const ctx = prepareHydrationReadContext(client, ref, now, pending, read);
    const ownerLease = syncOwnedThreadSubscription(ref, client);
    if (!ownerLease) throw new Error("Thread hydration has no subscription holder");
    // A background attempt gets its own lease so retirement can invalidate a
    // read deferred behind another membership transition without dropping the
    // canonical owner that still protects the final-release cut.
    const lease = ctx.signal ? acquireThreadSubscription(client, ref) : ownerLease;
    const releaseLease = () => lease.release();
    ctx.signal?.addEventListener("abort", releaseLease, { once: true });

    let response: ThreadReadResponse;
    let params: ReturnType<typeof threadReadParams>;
    if (outlineProtocolEnabled(client) && ctx.includeTurns) {
      await resolveCachedOutlineBase(ctx);
    }
    params = threadReadParams(ref, client, ctx.includeTurns, pending.requestGeneration, ctx.held);
    try {
      if (!ctx.canIssue()) {
        if (getClearHydrationDemand(read.kind, ref) === hydrationOwnerGeneration(read.kind, ref) && ctx.ownsRef()) {
          openOwnedHydration(read.kind, ref);
        }
        throw new Error("Thread hydration attempt was retired");
      }
      ({ response, params } = await executeThreadReadWithFallback(ctx, lease, params));
    } catch (err) {
      await handleThreadReadError(ctx, err);
      throw err;
    } finally {
      ctx.waitingForAnswer = false;
      ctx.signal?.removeEventListener("abort", releaseLease);
      if (lease !== ownerLease) lease.release();
      ctx.settleOpening();
    }

    if (ctx.renewsOlderCursor || outlineProtocolEnabled(client)) {
      ({ response, params } = await refreshStaleHydrationResponse(ctx, ownerLease, response, params));
    }
    if (ctx.signal?.aborted) throw new Error("Thread hydration attempt was retired");
    if (ctx.includeTurns) {
      publishOwnedThreadRepairing(store, read.kind, ref, pending, false);
    }
    return buildHydrationResult(ctx, response, params);
  }

  return {
    readThreadHydration,
    discardCanceledMutations,
    cancelUnattemptedMutations,
  };
}
