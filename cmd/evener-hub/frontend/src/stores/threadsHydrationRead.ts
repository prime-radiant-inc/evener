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
import { displayConfirmedLive, syncThreadSubscription } from "./threadsClaims";
import {
  adoptThreadSourceBootGeneration,
  applyHydrationResponseCut,
  type HydrationOwnerKind,
  type HydrationRead,
  heldSnapshotFor,
  hydrationAttemptOwnsRef,
  isDiscardedReadResult,
  type PendingThreadHydration,
  publishThreadRepairing,
  readErrorBootGeneration,
  readThreadForgettingConfirmed,
  shouldRetryWithoutHeldSnapshot,
  type ThreadHydration,
  threadReadParams,
  withHeldBackRows,
  withoutResolvedEscalations,
} from "./threadsHydration";
import {
  hasDisplayableItems,
  hasPrunedIdentityRows,
  mergeCachedOutline,
  needsBackgroundBodyRefresh,
  releaseHeldBackgroundOverlay,
} from "./threadsPublication";
import type { MutationRuntime } from "./threadsSend";
import type { PreviewEntry, ThreadsStoreState } from "./threadsTypes";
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
  watchRefCounts: Map<string, number>;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  pendingWatchedHydrations: Map<string, PendingThreadHydration>;
  heldBackgroundOverlays: Map<string, ThreadModel["overlay"]>;
  previewEntries: Map<string, PreviewEntry>;
  threadReadSequences: Map<string, number>;
  clearHydrationDemands: Map<HydrationOwnerKind, Map<string, number>>;
  resolvedEscalationsByRef: Map<string, Set<string>>;
  threadReadsByRef: Map<string, { inFlight: number; confirmed: Set<string> }>;
  putThreadModel(ref: string, model: ThreadModel): void;
  putWatchedThreadModel(ref: string, model: ThreadModel): void;
  hydrationOwnerGeneration(kind: HydrationOwnerKind, ref: string): number;
  openOwnedHydration(kind: HydrationOwnerKind, ref: string): unknown;
  settleOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel): void;
  scheduleOwnedHydrationRetry(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void;
  releaseResidencyPending(ref: string, bytes: number): void;
  markCacheSessionsDeleted(refs: string[]): void;
  getMutationRuntime(): MutationRuntime | null;
  isCurrentMutationRuntime(runtime: MutationRuntime | null): runtime is MutationRuntime;
  noteMutationStateChange(ref: string): void;
  noteHandledMutation(clientMutationId: string): void;
  notifyMutationPersistence(targetRefs: Iterable<string>): void;
  refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void>;
}

export function createThreadsHydrationRead(deps: ThreadsHydrationReadDeps) {
  const {
    store,
    watchRefCounts,
    pendingThreadHydrations,
    pendingWatchedHydrations,
    heldBackgroundOverlays,
    previewEntries,
    threadReadSequences,
    clearHydrationDemands,
    resolvedEscalationsByRef,
    threadReadsByRef,
  } = deps;

  const isOutlineSuppressed = (ref: string, access: "display" | "storage" = "storage") =>
    outlineWritesSuppressed(store, ref, access);

  // The removal half of a canceled row's lifecycle
  // (docs/design/stop-cancellation-outbox.md §6): when the thread is cleared or
  // the hub proves it deleted, its canceled rows leave with it. Best-effort —
  // a storage failure keeps the rows visible for an explicit Retry, and the
  // next clear/delete retries the removal.
  function discardCanceledMutations(targetRef: string): Promise<void> {
    const runtime = deps.getMutationRuntime();
    if (!runtime) return Promise.resolve();
    return runtime.storage
      .discardCanceled(targetRef)
      .then(() => {
        if (!deps.isCurrentMutationRuntime(runtime)) return;
        // Rows left the outbox: in-flight reads for the ref are stale, whether or
        // not any of their ids was registered here.
        deps.noteMutationStateChange(targetRef);
        // Every successful discard notifies, a zero count included: zero says
        // what THIS tab's write removed, never what another tab may have
        // removed from under this tab's cached projection - and the notify is
        // what refreshes that projection. The pin refresh follows for the same
        // reason: the discard may have removed the ref's last durable row, and
        // a stale pin keeps releaseThread from dropping the model.
        deps.notifyMutationPersistence([targetRef]);
        // Fired, not awaited - the clear's publication must not wait on it -
        // but its rejection stays inside this best-effort envelope: the reads
        // it performs can fail (a timeout, a VersionError, a retired
        // connection) after the discard already committed.
        void deps.refreshMutationPins(runtime, [targetRef]).catch(() => {});
      })
      .catch(() => {});
  }

  // The cancellation write every Stop path makes before its stop action
  // (stop-cancellation-outbox §4): forceStop/shutdown carry no interrupt
  // record, so this standalone write is their cancel moment. A failure of a
  // real store's write throws, aborting the stop before the daemon is touched.
  // No store at all (IndexedDB unavailable to this tab) is different: there
  // are no durable rows to cancel and this tab can neither resurrect nor
  // reopen any, so the rule has nothing to protect and the stop proceeds.
  async function cancelUnattemptedMutations(ref: string): Promise<void> {
    const runtime = deps.getMutationRuntime();
    if (!runtime) return;
    await runtime.start;
    const canceled = await runtime.storage.cancelUnattempted(ref);
    // Rows were canceled in the outbox: in-flight reads for the ref are stale,
    // whether or not their ids were registered here.
    deps.noteMutationStateChange(ref);
    // The write named the ids it canceled, so they are provably undelivered no
    // more: leaving them would fail a later send closed for a row that never
    // reached the daemon. Only a cancel path that cannot name its rows may leave
    // them for the next successful read.
    for (const clientMutationId of canceled) deps.noteHandledMutation(clientMutationId);
    // Notify on every successful write, zero canceled rows included: zero is
    // exactly what this tab sees when a sibling tab's Stop already canceled the
    // rows, and cancelUnattempted is a raw storage write — it announces nothing
    // over the BroadcastChannel and schedules no discovery — so this notify is
    // the only thing that refreshes this tab's projection and pins now rather
    // than at the next discovery scan. The discard paths carry the same
    // zero-included rule.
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

  async function readThreadHydration(
    client: AppwireClientLike,
    ref: string,
    now: number,
    pending: PendingThreadHydration,
    read: HydrationRead,
  ): Promise<ThreadHydration> {
    const tracked = read.kind === "thread";
    const signal = tracked ? read.signal : undefined;
    const includeTurns = tracked || read.includeTurns;
    // Ownership without this attempt's pending marker: the commit re-checks it
    // after a deferred lookup, when the attempt may already be retired.
    const ownsRef = (): boolean => (tracked ? canonicalThreadOwnerActive(ref) : (watchRefCounts.get(ref) ?? 0) > 0);
    const stillOwned = (): boolean =>
      pending.client === getWiredClient() &&
      pending.epoch === getReadyEpoch() &&
      (tracked ? pendingThreadHydrations.get(ref) === pending : pendingWatchedHydrations.get(ref) === pending) &&
      ownsRef();
    let response: ThreadReadResponse;
    // A cached display is never a source baseline: the outline open below either
    // produces a fence-verified held snapshot or nothing at all.
    // A tracked refresh over a pruned or background-normalized display keeps its
    // base model for a terminal-failure diagnostic but must not continue that
    // history.
    const refreshDiscardsBase = tracked && needsBackgroundBodyRefresh(ref, pending.baseModel);
    const invalidated = pending.baseModel?.history?.invalidatedAtGeneration;
    let discardHeldHistory =
      refreshDiscardsBase || (invalidated !== undefined && (pending.requestGeneration ?? 0) <= invalidated);
    const unconfirmedPreview = pending.baseModel !== undefined && !displayConfirmedLive(pending.baseModel);
    if (unconfirmedPreview && (!outlineProtocolEnabled(client) || outlineReadsDisabled(ref))) {
      discardHeldHistory = true;
      closeOutlineSession(ref);
    }
    const ownerLease = syncThreadSubscription(ref, watchRefCounts, client);
    if (!ownerLease) throw new Error("Thread hydration has no subscription holder");
    // A background attempt gets its own lease so retirement can invalidate a
    // read deferred behind another membership transition without dropping the
    // canonical owner that still protects the final-release cut.
    const lease = signal ? acquireThreadSubscription(client, ref) : ownerLease;
    const releaseLease = () => lease.release();
    signal?.addEventListener("abort", releaseLease, { once: true });
    let held = discardHeldHistory || unconfirmedPreview ? undefined : heldSnapshotFor(pending.baseModel);
    // A hub answers an outline read that names what the client holds with the
    // changes alone, which carry no older cursor. The read that follows a refused
    // cursor names nothing, and so brings a window with a cursor of this hub. A
    // legacy full view always carries both.
    let renewsOlderCursor =
      tracked &&
      read.renewsOlderCursor === true &&
      held !== undefined &&
      invalidated === undefined &&
      outlineProtocolEnabled(client) &&
      !outlineReadsDisabled(ref);
    if (renewsOlderCursor) held = undefined;
    let poisonedOutline = false;
    let choosingBase = true;
    let waitingForAnswer = true;
    let openedOutline: Awaited<ReturnType<typeof openCachedOutline>>;
    let paintedPreview: ThreadModel | undefined;
    let timedOutPreview: ThreadModel | undefined;
    let cachedOpen: Promise<Awaited<ReturnType<typeof openCachedOutline>>> | undefined;
    // The pane holds paging and opening placement while a tracked cached open
    // runs: the rows it paints have no bodies yet, and geometry cannot tell that
    // first paint from a settled empty turn. A background open gates nothing.
    let openingToken: number | undefined;
    const settleOpening = (): void => {
      if (openingToken === undefined) return;
      settleLocalOpening(ref, openingToken);
      openingToken = undefined;
      releaseHeldBackgroundOverlay(store, ref, heldBackgroundOverlays, deps.putThreadModel);
    };
    const applyCachedOpen = (opened: Awaited<ReturnType<typeof openCachedOutline>>): void => {
      openedOutline = opened;
      const cached = opened?.model;
      if (!opened || cached === undefined || !stillOwned()) return;
      const state = store.getState();
      if (state.deletedRefs.has(ref) || isOutlineSuppressed(ref)) return;
      const current = state.threads.get(ref);
      if (current !== displayedPreview) return;
      if (hasPrunedIdentityRows(cached)) {
        // A poisoned row is not a baseline: an empty delta would preserve its
        // holes. Keep its session and fence so this read's commit replaces the
        // bad row, and its model only as the terminal-failure base.
        poisonedOutline = true;
        discardHeldHistory = true;
        if (pending.baseModel === undefined) pending.baseModel = cached;
        if (!hasDisplayableItems(cached)) return;
      }
      let restored = cached;
      if (current !== undefined && !unconfirmedPreview) {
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
        const heldOverlay = heldBackgroundOverlays.get(ref);
        heldBackgroundOverlays.delete(ref);
        restored = mergeCachedOutline(current, cached, heldOverlay, displayConfirmedLive);
      }
      if (tracked) deps.putThreadModel(ref, restored);
      else deps.putWatchedThreadModel(ref, restored);
      if (!discardHeldHistory && (pending.baseModel === undefined || unconfirmedPreview)) {
        pending.baseModel = restored;
        paintedPreview = restored;
        held = opened.heldSnapshot;
      }
      hydrateOmittedAskUser(ref, restored);
    };
    let displayedPreview: ThreadModel | undefined;
    if (outlineProtocolEnabled(client) && includeTurns) {
      const repair = pausedOutlineSession(ref);
      if (repair && !renewsOlderCursor) {
        // Replay the failed batch from the last committed cut the display still holds.
        // A hub that cannot page by position reaches the rows a trim left to the
        // disk copy only from the cursor of a full window.
        const { first } = outlineBounds(pending.baseModel?.history?.turns ?? []);
        const trimmed = comparePositions(repair.oldest, first) < 0;
        held =
          (!trimmed || pending.baseModel?.capabilities?.pageBefore) &&
          repair.cacheWritten &&
          held?.incarnation === repair.incarnation &&
          held.length >= repair.cacheSnapshotLength
            ? { incarnation: repair.incarnation, length: repair.cacheSnapshotLength }
            : undefined;
      }
      if (repair || held || renewsOlderCursor) {
        cachedOpen = outlineWriteFence(ref);
      } else if (!outlineReadsDisabled(ref) && !isOutlineSuppressed(ref)) {
        const entry = tracked ? previewEntries.get(ref) : undefined;
        const preview = entry?.token === undefined ? undefined : entry.open;
        if (entry) {
          entry.token = undefined;
          entry.open = undefined;
          if (!entry.count) previewEntries.delete(ref);
        }
        if (tracked && ownsRef()) openingToken = beginLocalOpening(ref);
        displayedPreview = store.getState().threads.get(ref);
        const canPreviewLate = () =>
          tracked &&
          waitingForAnswer &&
          !signal?.aborted &&
          displayedPreview === undefined &&
          pending.baseModel === undefined &&
          !store.getState().threads.has(ref) &&
          hydrationAttemptOwnsRef(
            ref,
            pending,
            tracked,
            pendingThreadHydrations,
            pendingWatchedHydrations,
            threadReadSequences,
          ) &&
          !outlineReadsDisabled(ref);
        const stillValid = () =>
          (choosingBase ? stillOwned() : canPreviewLate()) &&
          !store.getState().deletedRefs.has(ref) &&
          !isOutlineSuppressed(ref);
        cachedOpen = openCachedOutline(client, ref, {
          preview,
          readerOpened: foregroundHolds(ref) > 0,
          stillValid,
          ...(tracked ? {} : { windowLimit: OUTLINE_ITEM_LIMIT }),
        });
        const opened = await waitForOutlineBase(cachedOpen);
        if (opened === "timeout") {
          if (preview && unconfirmedPreview && !discardHeldHistory) {
            timedOutPreview = pending.baseModel;
          } else if (canPreviewLate()) {
            // The wire base is fixed. A verified late hit can still fill a blank
            // pane until the source answers, without authorizing a delta.
            void cachedOpen
              .catch(() => undefined)
              .then((late) => {
                if (!late?.model || !stillValid() || !hasDisplayableItems(late.model)) return;
                timedOutPreview = late.model;
                deps.putThreadModel(ref, late.model);
                hydrateOmittedAskUser(ref, late.model);
              });
          }
        } else applyCachedOpen(opened);
        choosingBase = false;
        settleOpening();
      }
      if (unconfirmedPreview && !held) discardHeldHistory = true;
    }
    const canIssue = () => !signal?.aborted && stillOwned() && !store.getState().deletedRefs.has(ref);
    let params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, held);
    try {
      if (!canIssue()) {
        // Clear retires a lookup synchronously and re-arms it at commit or abort.
        // Keep its mounted waiters on that owner rather than issuing a retry.
        if (
          clearHydrationDemands.get(read.kind)?.get(ref) === deps.hydrationOwnerGeneration(read.kind, ref) &&
          ownsRef()
        ) {
          deps.openOwnedHydration(read.kind, ref);
        }
        throw new Error("Thread hydration attempt was retired");
      }
      try {
        response = await readThreadForgettingConfirmed(
          ref,
          lease,
          params,
          resolvedEscalationsByRef,
          threadReadsByRef,
          pendingThreadHydrations,
          pendingWatchedHydrations,
        );
      } catch (err) {
        if (signal?.aborted) throw err;
        const outlineUnsupported = isOutlineUnsupportedError(err);
        if (!outlineUnsupported && !shouldRetryWithoutHeldSnapshot(held, err)) throw err;
        // Logical retirement removes this operation before its issued request's
        // physical slot settles. Its still-live signal cannot authorize a retry.
        if (!canIssue()) throw err;
        // The serving peer cannot answer an outline view. Stay in the legacy
        // full view for this ref, in this and every later read.
        if (outlineUnsupported) noteOutlineUnsupported(ref);
        params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, undefined);
        response = await readThreadForgettingConfirmed(
          ref,
          lease,
          params,
          resolvedEscalationsByRef,
          threadReadsByRef,
          pendingThreadHydrations,
          pendingWatchedHydrations,
        );
        discardHeldHistory = true;
      }
    } catch (err) {
      if (signal?.aborted) throw err;
      // thread/read is answered from the daemon's in-memory snapshot, so a
      // rejection here is a transport failure, not a slow file read and not a
      // lost claim. Ask this ref's owner generation to read again.
      markThreadDeletedIfFenced(ref, err);
      // #4343: a typed "index rebuilding" answer is a retryable state — record
      // it for the loading surface (set on this code, cleared by any other
      // outcome of this attempt's read, the success path below included; the
      // publishThreadRepairing fence drops a superseded attempt's late say).
      // A lean watched read publishes only an explicit rebuilding answer it
      // received itself: its ordinary rejection says nothing about the
      // transcript index, so it must not replace a tracked read's repair status
      // (the rejection-side twin of the success gate below).
      if (includeTurns || isTranscriptIndexRebuildingError(err)) {
        publishThreadRepairing(
          store,
          read.kind,
          ref,
          pending,
          isTranscriptIndexRebuildingError(err),
          pendingThreadHydrations,
          pendingWatchedHydrations,
          threadReadSequences,
        );
      }
      // A structured "history failed" response is not a transport hiccup: the
      // spec says the client shows one visible diagnostic and waits for a later
      // read to succeed, never auto-retrying in a loop. Applied only against
      // this hydration's own base model (superseded generations are ignored by
      // applyHistoryReadFailure itself).
      // A cold read has no wire baseline. Its terminal diagnostic belongs on the
      // preview this reader can actually see, including a late cache hit.
      if (isTranscriptHistoryFailedError(err) && pending.baseModel === undefined && cachedOpen !== undefined) {
        const late = await cachedOpen.catch(() => undefined);
        const state = store.getState();
        if (
          hydrationAttemptOwnsRef(
            ref,
            pending,
            tracked,
            pendingThreadHydrations,
            pendingWatchedHydrations,
            threadReadSequences,
          ) &&
          !state.deletedRefs.has(ref) &&
          !isOutlineSuppressed(ref)
        ) {
          pending.baseModel ??= (tracked ? state.threads : state.watchedThreads).get(ref);
          if (!pending.baseModel && late?.cached) pending.baseModel = cachedModel(late.cached, now);
        }
      }
      if (isTranscriptHistoryFailedError(err) && pending.baseModel) {
        const ownsAttempt = hydrationAttemptOwnsRef(
          ref,
          pending,
          tracked,
          pendingThreadHydrations,
          pendingWatchedHydrations,
          threadReadSequences,
        );
        // A rejection from a superseded attempt may change no activity: the
        // replacement's resync already adopted the source now serving the ref,
        // and this read's own token names the daemon it was issued against.
        if (ownsAttempt) {
          adoptThreadSourceBootGeneration(
            client,
            ref,
            readErrorBootGeneration(err),
            pending.baseModel.history?.bootGeneration,
          );
        }
        const failedModel = applyHistoryReadFailure(pending.baseModel, errorText(err), pending.requestGeneration ?? 0);
        if (!tracked) {
          deps.putWatchedThreadModel(ref, failedModel);
        } else {
          deps.putThreadModel(ref, failedModel);
        }
        const pendingHydrations = tracked ? pendingThreadHydrations : pendingWatchedHydrations;
        if (
          pending.client === getWiredClient() &&
          pending.epoch === getReadyEpoch() &&
          pendingHydrations.get(ref) === pending &&
          failedModel.history?.failed !== undefined
        ) {
          deps.settleOwnedHydration(read.kind, ref, failedModel);
        }
      } else {
        deps.scheduleOwnedHydrationRetry(read.kind, ref, pending);
      }
      throw err;
    } finally {
      waitingForAnswer = false;
      signal?.removeEventListener("abort", releaseLease);
      if (lease !== ownerLease) lease.release();
      settleOpening();
    }
    // A window of a record that grew cannot tell which held rows outside it
    // changed. The changes come first, over the rows on screen; the cursor stays
    // refused, so the demand that is left asks for it again.
    const heldHistory = pending.baseModel?.history;
    if (
      renewsOlderCursor &&
      heldHistory !== undefined &&
      !historyFallback(response) &&
      readDisposition(heldHistory, response) === "merge" &&
      (response.snapshot?.length ?? 0) > heldHistory.length
    ) {
      if (!canIssue()) throw new Error("Thread hydration attempt was retired");
      renewsOlderCursor = false;
      params = threadReadParams(
        ref,
        client,
        includeTurns,
        pending.requestGeneration,
        heldSnapshotFor(pending.baseModel),
      );
      response = await readThreadForgettingConfirmed(
        ref,
        ownerLease,
        params,
        resolvedEscalationsByRef,
        threadReadsByRef,
        pendingThreadHydrations,
        pendingWatchedHydrations,
      );
    }
    // A delta that no longer answers the history this client holds is a stale
    // reply, not a page. Re-read without a held snapshot so the session is
    // resynchronized instead of staying behind the source.
    if (outlineProtocolEnabled(client) && outlineDeltaDiscarded(pending.baseModel?.history, response)) {
      if (!canIssue()) throw new Error("Thread hydration attempt was retired");
      params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, undefined);
      response = await readThreadForgettingConfirmed(
        ref,
        ownerLease,
        params,
        resolvedEscalationsByRef,
        threadReadsByRef,
        pendingThreadHydrations,
        pendingWatchedHydrations,
      );
      discardHeldHistory = true;
    }
    if (signal?.aborted) throw new Error("Thread hydration attempt was retired");
    // The read succeeded: any repairing status from this attempt's earlier
    // read is over — a superseded attempt leaves the newer one's say standing.
    // Only a history-requesting read observed the index: a lean watch the hub
    // can answer without touching it saw nothing about the repair, so its
    // success must not clear a status a tracked read owns.
    if (includeTurns)
      publishThreadRepairing(
        store,
        read.kind,
        ref,
        pending,
        false,
        pendingThreadHydrations,
        pendingWatchedHydrations,
        threadReadSequences,
      );
    // A retry that dropped the held snapshot asked for, and must be treated
    // as, a full latest-window replacement: applyReadResponse would still
    // merge it (same incarnation/epoch, length >= held's), leaving every held
    // item outside the fresh window exactly as stale as it was -- precisely
    // the items TranscriptItemCursorStale exists to protect, since the window
    // alone cannot answer for them. hydrateThread discards the held history
    // instead, matching the hub's intent.
    // The hub only sets OlderCursor/Snapshot inside IncludeTurns, so a lean
    // watched read never asked for history: its absent cursor is not a
    // source-named end of older history (#5585).
    const frontier = includeTurns ? frontierFromCursor(response) : "unknown";
    // A pending fence cannot authorize a held snapshot, but a compatible saved
    // fallback still adds to the intact rows already on screen.
    const previewIncarnation = timedOutPreview?.history?.incarnation;
    const preserveFallback =
      historyFallback(response) &&
      (poisonedOutline ||
        refreshDiscardsBase ||
        (previewIncarnation !== undefined && previewIncarnation === response.snapshot?.incarnation));
    if (pending.baseModel) pending.baseModel = withHeldBackRows(pending.baseModel, ref, pending);
    const base = pending.baseModel ?? (preserveFallback ? timedOutPreview : undefined);
    const model =
      (!discardHeldHistory || preserveFallback) &&
      (!paintedPreview || response.deltaOnly) &&
      base?.history !== undefined
        ? tracked && !preserveFallback
          ? applyCacheGapRule(
              ref,
              base,
              response,
              now,
              store.getState().cacheLifetimes.get(ref),
              store.getState().threads.get(ref),
            )
          : applyReadResponse(base, response, now, frontier)
        : withHeldWaitingInput(hydrateThread(response, ref, now, frontier), base);
    // The response cut retires the buffered input its snapshot contains
    // (applyHydrationResponseCut). The entry repository also
    // receives this input, but only comparable versions may supersede the read:
    // recorded item/turn versions can preserve newer content outside its window,
    // and a higher queue revision can supersede its queue. Missing overlay slots
    // can be enriched under recorded coverage, never replacing response-owned
    // overlay slots or replaying their already-represented deltas.
    const fixtureNotifications = pending.notifications.slice();
    const cutModel = withoutResolvedEscalations(ref, pending, model, resolvedEscalationsByRef);
    const heldSnapshotLength = params.heldSnapshot?.length;
    if (outlineProtocolEnabled(client) && stillOwned() && !isDiscardedReadResult(pending, cutModel)) {
      // A superseded reply must not replace the cache or retire a reader's page.
      // Check the attempt now: a successful publication can retire it before
      // the durable write gets its fence, while the ref still has an owner.
      void commitOutlineRead({
        client,
        ref,
        model: cutModel,
        response,
        heldSnapshotLength,
        renewsOlderCursor: renewsOlderCursor && !discardHeldHistory,
        ...(openedOutline?.fence === undefined ? {} : { fence: openedOutline.fence }),
        ...(cachedOpen === undefined ? {} : { pendingOpen: cachedOpen.catch(() => undefined) }),
        ...(openedOutline?.session === undefined
          ? {}
          : { cachedKey: openedOutline.session.cacheKey, requestedRefs: openedOutline.session.requestedRefs }),
        stillValid: () => ownsRef() && !store.getState().deletedRefs.has(ref) && !isOutlineSuppressed(ref),
      });
    }
    applyHydrationResponseCut(pending, ref, cutModel, deps.releaseResidencyPending);
    // The read names the source that served it, and a `daemonless` answer names
    // none (saved-history provenance, not proof the daemon exited). Adopting it
    // is the publication gates' call, not this attempt's: only an attempt that
    // still owns the ref may change its activity, or a superseded initial read
    // returning after a replacement resync would re-adopt the departed daemon
    // and retire the replacement's holds.
    const sourceBootGeneration = liveBootGeneration(response.bootGeneration);
    return {
      model:
        !discardHeldHistory &&
        paintedPreview?.history &&
        readDisposition(paintedPreview.history, response) === "merge" &&
        (historyFallback(response) || response.snapshot?.length === paintedPreview.history.length)
          ? applyReadModel(paintedPreview, cutModel, response.changes)
          : cutModel,
      response,
      heldSnapshotLength,
      fixtureNotifications,
      sourceBootGeneration,
    };
  }

  return {
    readThreadHydration,
    discardCanceledMutations,
    cancelUnattemptedMutations,
  };
}
