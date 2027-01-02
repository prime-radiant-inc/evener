// Thread lifecycle, watch, refresh, and older-history paging actions for the threads store.

import {
  type AppwireClientLike,
  ClientNotReadyError,
  comparePositions,
  historyFallback,
  isStaleCursorError,
  isTranscriptHistoryFailedError,
  mergeOlderItemPage,
  olderFrontierOf,
  olderPageBefore,
  refuseOlderCursor,
  type ThreadModel,
  withDisplay,
  withOlderFrontier,
} from "@evener/appwire-client";
import type { StoreApi } from "zustand/vanilla";
import { releaseSubagentRows } from "../panes/session/transcript/tools/subagentModuleStore";
import {
  advanceOlderPageGeneration,
  isEntryTranscriptBackgroundOnly,
  olderPageGeneration,
} from "./entryTranscriptRoutes";
import {
  hasOutlineSession,
  hubOutlineGap,
  localOutlineSession,
  type OlderPage,
  outlineHydratorFor,
  prefetchOlderOutlineChunk,
  readOlderPage,
  reclaimOutlineBodiesForBackground,
  takePrefetchedOlderPage,
} from "./outlineTranscriptSync";
import { filterOverlayNotices } from "./overlayNotices";
import { canonicalThreadOwnerActive, foregroundHolds, holdForeground, releaseForeground } from "./threadOwners";
import {
  acquireCacheLifetimeForeground,
  beginCanonicalThreadClaim,
  displayConfirmedLive,
  ensureCacheLease,
  needsClearLifetimeReconciliation,
  retirePendingSubscriptionAcquisition,
} from "./threadsClaims";
import type { HydrationRead, PendingThreadHydration, ThreadHydration } from "./threadsHydration";
import { olderItemsParams, savedFallbackPageParams } from "./threadsHydrationRead";
import {
  advanceEnsureGeneration,
  advanceWatchGeneration,
  beginOwnedHistoryHold,
  deleteWatchHydratedIncludeTurns,
  deleteWatchIncludeTurns,
  endOwnedHistoryHold,
  getEnsureGeneration,
  getInflightHydrates,
  getInflightWatchHydrates,
  getOwnedHydration,
  getPendingThreadHydration,
  getPendingWatchedHydration,
  getResidencyIfCreated,
  getTrackedHydrationCompletion,
  getWatchGeneration,
  getWatchHydratedIncludeTurns,
  getWatchIncludeTurns,
  getWatchRefCount,
  hasPendingThreadHydration,
  hydrationOwnerGeneration,
  registerHydrationSettlement,
  retireOwnedCanonicalThreadIfUnowned,
  retireOwnedHydration,
  retirePendingHydrationByRef,
  retireTrackedHydrationRegistration,
  setHeldBackgroundOverlay,
  setWatchIncludeTurns,
  setWatchRefCount,
  syncOwnedThreadSubscription,
  syncTranscriptResidencyOwners,
} from "./threadsHydrationState";
import { getMutationRuntime, getMutationStateGeneration } from "./threadsOutboxState";
import { hasPrunedIdentityRows, needsBackgroundBodyRefresh } from "./threadsPublication";
import { unwindStopCanceledRefresh } from "./threadsResync";
import type { MutationRuntime } from "./threadsSend";
import type { HydrationIntent, ThreadsStoreState } from "./threadsTypes";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export const REQUIRE_READY_TIMEOUT_MS = 15_000;

export interface ThreadsLifecycleActionDeps {
  getStore(): StoreApi<ThreadsStoreState>;
  dropUnpinnedModel(ref: string): void;
  endResumeSwap(fromRef: string): void;
  hydrationPublish: {
    beginThreadHydration(
      ref: string,
      client: AppwireClientLike,
      model: ThreadModel | undefined,
      epoch: number,
    ): PendingThreadHydration;
    beginWatchedHydration(
      ref: string,
      client: AppwireClientLike,
      model: ThreadModel | undefined,
      epoch: number,
      includeTurns: boolean,
    ): PendingThreadHydration;
    publishAndReconcileThreadHydration(
      ref: string,
      pending: PendingThreadHydration,
      hydration: ThreadHydration,
      reopenOnlyClientMutationId?: string,
      intent?: HydrationIntent,
      onAuthoritativePublished?: (model: ThreadModel) => void,
      mutationStateGeneration?: number,
    ): Promise<ThreadModel | null>;
    publishWatchedHydration(
      ref: string,
      pending: PendingThreadHydration,
      model: ThreadModel,
      includeTurns: boolean,
      generation: number,
      sourceBootGeneration: string | undefined,
    ): ThreadModel | null;
  };
  models: {
    putThreadModel(ref: string, model: ThreadModel): void;
    removeThreadModel(ref: string): void;
    removeWatchedThreadModel(ref: string): void;
    clearThreadRepairingIfUnowned(ref: string): void;
    rearmRestartBlockingObligation(ref: string): void;
  };
  readThreadHydration(
    client: AppwireClientLike,
    ref: string,
    now: number,
    pending: PendingThreadHydration,
    read: HydrationRead,
  ): Promise<ThreadHydration>;
  refreshTrackedThread(
    client: AppwireClientLike,
    epoch: number,
    ref: string,
    targetedResync: boolean,
    opts?: {
      intent?: HydrationIntent;
      beforePublish?: () => void;
      renewsOlderCursor?: boolean;
      reportFailure?: boolean;
    },
  ): Promise<number | undefined>;
  requireClient(): AppwireClientLike;
  requireReadyClient(timeoutMs?: number): Promise<AppwireClientLike>;
  scheduleMutationDispatch(runtime: MutationRuntime, targetRefs: Iterable<string>): void;
}

export function createThreadLifecycleActions(
  deps: ThreadsLifecycleActionDeps,
): Pick<
  ThreadsStoreState,
  | "clearResumedIdentity"
  | "ensureThread"
  | "releaseThreadAndWait"
  | "releaseThread"
  | "watchThread"
  | "releaseWatchedThread"
  | "refreshThread"
  | "loadOlderTurns"
> {
  const inflightHydrates = getInflightHydrates();
  const inflightWatchHydrates = getInflightWatchHydrates();
  const syncOwners = (ref: string) => syncTranscriptResidencyOwners(deps.getStore(), ref);
  return {
    clearResumedIdentity(ref) {
      // The pane followed the identity: its follow effect calls this, so this is
      // where a mid-swap Stop registration ends (see resumeSwapTargets). The user
      // is now on the resumed ref, and a Stop there names it directly.
      deps.endResumeSwap(ref);
      deps.getStore().setState((state) => {
        if (!state.resumedIdentities.has(ref)) return {};
        const resumedIdentities = new Map(state.resumedIdentities);
        resumedIdentities.delete(ref);
        return { resumedIdentities };
      });
    },
    async ensureThread(ref) {
      let client = deps.requireClient();
      const count = foregroundHolds(ref);
      if (count === 0) {
        advanceEnsureGeneration(ref);
        beginCanonicalThreadClaim(ref, true);
        // A pinned model keeps its lifetime after the last pane releases it.
        ensureCacheLease(deps.getStore(), ref);
      }
      const generation = getEnsureGeneration(ref);
      holdForeground(ref);
      syncOwners(ref);
      if (count === 0) acquireCacheLifetimeForeground(deps.getStore(), ref);
      syncOwnedThreadSubscription(ref, client);
      // Already hydrated: no re-read. The exception is a clear-suppressed ref
      // whose new explicit foreground lifetime owes an authoritative hydration
      // even while its stale display model is still resident.
      const displayed = deps.getStore().getState().threads.get(ref);
      if (displayed !== undefined && !needsClearLifetimeReconciliation(deps.getStore(), ref)) {
        // Another mounted reader already owns the live bodies, so this claim
        // joins its display instead of arming a second hydration. A fresh
        // foreground lifetime over a cache-backed display still owes a
        // confirming read: the model may be a background-pruned projection, and
        // the load seam below reconciles it with the durable outline. An
        // ordinary live model is its own display and needs no re-read, but a
        // cache-painted model carries no live status and cannot answer
        // live-only session fields such as skills.
        if (count > 0) return;
        // A live-confirmed model needs no re-read unless a background pass
        // stripped its recorded bodies (an outline peer's identity rows, or a
        // legacy peer's omitted heavy bodies).
        if (displayConfirmedLive(displayed) && !needsBackgroundBodyRefresh(ref, displayed)) {
          // A retained display can still owe a queued reconnect read.
          getResidencyIfCreated()?.promoteQueuedHydration(ref);
          return;
        }
      }
      // A fresh foreground lifetime over a background-pruned projection holds
      // that projection's notices back until the durable rows restore the
      // recorded bodies or the online grace expires.
      if (
        displayed !== undefined &&
        count === 0 &&
        hasOutlineSession(ref) &&
        hasPrunedIdentityRows(displayed) &&
        !needsClearLifetimeReconciliation(deps.getStore(), ref) &&
        !inflightHydrates.has(ref) &&
        client.state === "ready"
      ) {
        setHeldBackgroundOverlay(ref, filterOverlayNotices(displayed.overlay, true));
        const stripped = filterOverlayNotices(displayed.overlay, false);
        const shown =
          displayed.history === undefined
            ? { ...displayed, overlay: stripped }
            : withDisplay(displayed, displayed.history, stripped);
        deps.models.putThreadModel(ref, shown);
      } else if (displayed === undefined || !displayConfirmedLive(displayed)) {
        // Yield one microtask before issuing a cold wire read so a same-tick
        // claim handoff (such as a pane's layout-committed readView superseding
        // its initial mount effect) retires without sending a duplicate read.
        await Promise.resolve();
        if (getEnsureGeneration(ref) !== generation || foregroundHolds(ref) <= 0) return;
      }

      const claimEpoch = getReadyEpoch();

      // The claim's hydration epoch, observed when the pane claimed the ref.
      // A ready transition during the claim's own read meets the same
      // contract as before the seam: handleReady refreshes the pending
      // hydration, and the re-arm loop below replaces an attempt whose
      // publish was refused. A held model arms at the current epoch, since a
      // ready pass has already gone by and nothing would replace a stale
      // arming that serves it. The creator alone chooses the base and publishes,
      // and a joiner sees the shell (threads.has) or the hydration
      // (inflightHydrates) and joins that instead.
      const currentBeforeRead = needsClearLifetimeReconciliation(deps.getStore(), ref)
        ? undefined
        : deps.getStore().getState().threads.get(ref);
      let cachedBase: ThreadModel | undefined = currentBeforeRead;

      const startHydration = (
        hydrationClient: AppwireClientLike,
        hydrationEpoch: number,
      ): Promise<ThreadModel | null> => {
        const storeModel = needsClearLifetimeReconciliation(deps.getStore(), ref)
          ? undefined
          : deps.getStore().getState().threads.get(ref);
        const pending = deps.hydrationPublish.beginThreadHydration(
          ref,
          hydrationClient,
          cachedBase ?? storeModel,
          hydrationEpoch,
        );
        const mutationStateGeneration = getMutationStateGeneration(ref);
        const hydration = deps
          .readThreadHydration(hydrationClient, ref, Date.now(), pending, { kind: "thread" })
          .then(async (result) => {
            const model = await deps.hydrationPublish.publishAndReconcileThreadHydration(
              ref,
              pending,
              result,
              undefined,
              undefined,
              undefined,
              mutationStateGeneration,
            );
            // A message queued while this read was in flight found the ref not
            // yet dispatchable, so its enqueue discovery left it waiting.
            // Reconciliation has now opened the gate; deliver it here rather
            // than on the outbox's next periodic scan.
            const runtime = getMutationRuntime();
            if (model && runtime) deps.scheduleMutationDispatch(runtime, [ref]);
            return model;
          })
          .finally(() => {
            retirePendingHydrationByRef("thread", ref, pending);
          });
        // .finally() re-throws inflight's own rejection on ITS OWN returned
        // promise — a separate object from `inflight` — so without a catch
        // here a failed hydrate becomes an unhandled rejection on top of the
        // one every caller already observes via `await inflight` below.
        // The pane's initial claim settles the same registration a tracked
        // refresh does: a pane that closes while the claim is pending and
        // reopens over the shell the background lease preserves observes the
        // claim's settlement from its own pending open instead of riding the
        // backstop. Replacement ownership is unchanged (the identity check and
        // displacement below), and the claim's own post-hydration re-open
        // excludes this registration from its wait (see exceptRegistration), so
        // the certification still promotes rather than self-certifying.
        registerHydrationSettlement(ref, hydration);
        inflightHydrates.start(ref, hydration, hydrationClient, hydrationEpoch);
        return hydration;
      };

      // A cold or cache-preview foreground claim adopts compatible queued
      // recovery work instead of issuing a second read after that queued task
      // frees a slot. Clear reconciliation needs its own authoritative base,
      // and a confirmed model still needing its bodies is refreshed by the
      // foreground read below; both retire an unstarted queued task instead.
      if (needsClearLifetimeReconciliation(deps.getStore(), ref)) {
        if (!inflightHydrates.has(ref)) getResidencyIfCreated()?.removed(ref);
      } else if (displayed === undefined || !displayConfirmedLive(displayed)) {
        getResidencyIfCreated()?.promoteQueuedHydration(ref);
      } else if (!inflightHydrates.has(ref)) {
        getResidencyIfCreated()?.removed(ref);
      }
      let inflight = inflightHydrates.get(ref);
      if (!inflight) inflight = startHydration(client, cachedBase !== undefined ? getReadyEpoch() : claimEpoch);
      cachedBase = undefined; // the claim's arming consumed the shell; every re-arm reads the current model
      try {
        for (;;) {
          const inflightClient = inflightHydrates.client(ref) ?? client;
          const inflightEpoch = inflightHydrates.epoch(ref) ?? getReadyEpoch();
          try {
            const model = await inflight;
            if (model) {
              return;
            }
          } catch (err) {
            const replacement = inflightHydrates.get(ref);
            const lifecycleActive = getEnsureGeneration(ref) === generation && foregroundHolds(ref) > 0;
            if (lifecycleActive && replacement && replacement !== inflight) {
              inflight = replacement;
              continue;
            }
            if (lifecycleActive && displayConfirmedLive(deps.getStore().getState().threads.get(ref))) return;
            // Release is terminal even when the failed read belongs to an old
            // connection. A reconnect cannot re-arm a pane that no longer exists.
            if (!lifecycleActive) return;
            // Durable deletion is the other terminal: return the result of the
            // lifecycle scheduleOwnedHydrationRetry already retired (see the
            // `deletedRefs` field doc) instead of re-arming another read.
            if (deps.getStore().getState().deletedRefs.has(ref)) return;
            if (getWiredClient() !== inflightClient || getReadyEpoch() !== inflightEpoch) {
              if (displayConfirmedLive(deps.getStore().getState().threads.get(ref))) return;
              // requireReadyClient re-reads the CURRENT client on the way out,
              // so a client captured before the wait is never stamped onto a
              // hydration that outlived it. Same shape as the re-arm below and
              // as both of watchThread's.
              client = await deps.requireReadyClient();
              if (getEnsureGeneration(ref) !== generation || foregroundHolds(ref) <= 0) return;
              inflight = inflightHydrates.get(ref) ?? startHydration(client, getReadyEpoch());
              continue;
            }
            // A terminal history failure published onto a cached model keeps the
            // mounted claim and readable cache on this ready epoch without
            // auto-retrying; the next ready pass refreshes the still-owned model.
            if (
              isTranscriptHistoryFailedError(err) &&
              deps.getStore().getState().threads.get(ref)?.history?.failed !== undefined
            ) {
              return;
            }
            // Same client, same ready epoch: the read failed in transport, not
            // because this pane lost the ref. The failed attempt owns one
            // scheduled retry for this owner generation, and every concurrent
            // owner waits on that one lifecycle rather than reading again here.
            const owned = getOwnedHydration("thread", ref);
            if (owned?.generation !== hydrationOwnerGeneration("thread", ref)) throw err;
            const settled = await owned.firstHydration;
            if (settled?.history?.failed !== undefined) return;
            // Fall through to the shared re-arm below: it returns when the claim
            // is gone or a model published, and otherwise rejoins the newest
            // attempt on the current client.
          }

          if (foregroundHolds(ref) <= 0) return;
          if (displayConfirmedLive(deps.getStore().getState().threads.get(ref))) return;
          if (deps.getStore().getState().deletedRefs.has(ref)) return;

          client = await deps.requireReadyClient();
          if (foregroundHolds(ref) <= 0) return;
          // Recheck after the possibly-long ready wait: a deletion fence can
          // land while this loop is waiting out a reconnect, and a ref known
          // deleted must not start another read on becoming ready.
          if (deps.getStore().getState().deletedRefs.has(ref)) return;
          inflight = inflightHydrates.get(ref);
          if (!inflight) inflight = startHydration(client, getReadyEpoch());
        }
      } catch (err) {
        // This call's own claim (the increment above) never landed: undo it
        // via the same releaseThread() a caller would otherwise use, so a
        // caller that retries ensureThread() after a failure and then
        // releases exactly once (the normal mount/retry/unmount lifecycle)
        // doesn't strand a phantom refcount that keeps a never-hydrated ref
        // "tracked" forever (scanned by handleNotification on every
        // notification, with no pane left to ever release it). Reusing
        // releaseThread() rather than hand-rolling the decrement also means
        // its own <=0 guard already makes this safe if a concurrent
        // releaseThread() consumed this exact claim first.
        if (getEnsureGeneration(ref) === generation && foregroundHolds(ref) > 0) {
          deps.getStore().getState().releaseThread(ref);
        }
        throw err;
      }
    },
    async releaseThreadAndWait(ref) {
      deps.getStore().getState().releaseThread(ref);
    },
    releaseThread(ref) {
      const count = foregroundHolds(ref);
      if (count <= 0) return; // never tracked, or already released
      releaseForeground(ref);
      syncOwners(ref);
      if (count > 1) return;
      // Other holders keep the subscription alive, and a lease released just
      // below cannot be retired through, so mark the released pane's pending
      // acquisition before the store drops its own hold. A reopened pane then
      // issues its own read instead of adopting an answer it never asked for
      // and cannot fence against its own model.
      if (hasPendingThreadHydration(ref)) retirePendingSubscriptionAcquisition(ref);
      syncOwnedThreadSubscription(ref);
      releaseSubagentRows(ref);
      if (canonicalThreadOwnerActive(ref)) {
        // Final visible departure keeps completed outline rows with the
        // background owner (useThreadClaim.handoff.test.tsx) while reclaiming
        // evictable hydrated bodies and flushing any debounced live write.
        if (isEntryTranscriptBackgroundOnly(ref)) reclaimOutlineBodiesForBackground(ref);
        return;
      }
      // Release is terminal for this owner generation: cancel its scheduled
      // retry and wake anything still awaiting its first model.
      retireOwnedCanonicalThreadIfUnowned(ref, deps.models.clearThreadRepairingIfUnowned);
      // A pending read belongs to this released pane lifecycle. Retire it
      // before a new ensureThread(ref) can claim the same ref; the old promise's
      // identity-guarded finally blocks must not remove a newer hydration.
      inflightHydrates.delete(ref);
      retireTrackedHydrationRegistration(ref);
      const pending = getPendingThreadHydration(ref);
      if (pending) retirePendingHydrationByRef("thread", ref, pending);
      // The Stop generation is the one per-ref structure release must NOT tear
      // down: it is the only cancellation evidence fences captured elsewhere
      // read, and those fences have no registered lifetime to prune against.
      // Retention is what lets a fence captured before a Stop keep firing after
      // the ref's last holder lets go (see the map's own comment above).
      // A watched lifecycle may still hold this ref (watchRefCounts), and its
      // model stays; only the pane's own tracking goes. Unsubscribe the wire
      // subscription when this was the last holder of either kind, so the hub
      // stops relaying a thread nobody renders and its relay can idle out.

      // frameTimes is dropped in lockstep — an untracked ref has no business
      // holding onto a liveness trace a future ensureThread() of the same ref
      // should start fresh, the same way it re-reads a fresh model.
      deps.models.removeThreadModel(ref);
      // With the last tracked holder gone, the repair flag follows unless a
      // watched lifecycle still holds the ref.
      deps.models.clearThreadRepairingIfUnowned(ref);
    },
    // watchThread is the transcript/tools stream's own sanctioned addition:
    // an additive, leaner (includeTurns:false) subscription to a child
    // thread for a delegate card's live view, refcounted
    // independently of ensureThread's own counter and stored in watchedThreads.
    async watchThread(ref, opts) {
      let client = deps.requireClient();
      const wantTurns = opts?.includeTurns ?? false;
      if (getWatchRefCount(ref) === 0) {
        advanceWatchGeneration(ref);
      }
      const generation = getWatchGeneration(ref);
      setWatchRefCount(ref, getWatchRefCount(ref) + 1);
      syncOwnedThreadSubscription(ref, client);
      // Monotonic per-ref turns flag: once any watcher wants turns, keep them
      // for every watcher until the last release (yd16 §4.2).
      const hadTurns = getWatchIncludeTurns(ref);
      const needTurns = hadTurns || wantTurns;
      setWatchIncludeTurns(ref, needTurns);
      const tracked = deps.getStore().getState().watchedThreads.has(ref);
      // Upgrading: this ref is already tracked lean but this caller wants turns.
      // A fresh rich re-read is required because the .has(ref)/inflight-dedup
      // short-circuits below (which exist only to share ONE read across
      // concurrent first-mounts) would otherwise return the already-hydrated
      // lean model, which has no turns.
      const upgrading = tracked && wantTurns && !hadTurns;
      if (tracked && !upgrading) return; // already hydrated at the level we need

      const startHydration = (hydrationClient: AppwireClientLike): Promise<ThreadModel | null> => {
        const hydrationEpoch = getReadyEpoch();
        const pending = deps.hydrationPublish.beginWatchedHydration(
          ref,
          hydrationClient,
          deps.getStore().getState().watchedThreads.get(ref),
          hydrationEpoch,
          needTurns,
        );
        const hydration = deps
          .readThreadHydration(hydrationClient, ref, Date.now(), pending, {
            kind: "watched",
            includeTurns: needTurns,
          })
          .then(({ model, sourceBootGeneration }) =>
            deps.hydrationPublish.publishWatchedHydration(
              ref,
              pending,
              model,
              needTurns,
              generation,
              sourceBootGeneration,
            ),
          )
          .finally(() => {
            retirePendingHydrationByRef("watched", ref, pending);
          });
        inflightWatchHydrates.start(ref, hydration, hydrationClient, hydrationEpoch, needTurns);
        return hydration;
      };

      let inflight = inflightWatchHydrates.get(ref);
      const inflightHasTurns = inflightWatchHydrates.includeTurns(ref);
      // A rich caller cannot share a lean request already in flight: the
      // response would be structurally missing the turns it requested. A
      // lean caller may share a rich request because the richer snapshot is
      // sufficient for both callers.
      if (!inflight || (needTurns && !inflightHasTurns)) inflight = startHydration(client);

      for (;;) {
        const inflightClient = inflightWatchHydrates.client(ref) ?? client;
        const inflightEpoch = inflightWatchHydrates.epoch(ref) ?? getReadyEpoch();
        try {
          const model = await inflight;
          if (model) return;
        } catch (err) {
          const replacement = inflightWatchHydrates.get(ref);
          const lifecycleActive = getWatchRefCount(ref) > 0 && getWatchGeneration(ref) === generation;
          if (lifecycleActive && replacement && replacement !== inflight) {
            inflight = replacement;
            continue;
          }
          const hydrated = deps.getStore().getState().watchedThreads.get(ref);
          if (lifecycleActive && hydrated && (!needTurns || getWatchHydratedIncludeTurns(ref))) return;
          // Durable deletion is terminal for this watcher (see the `deletedRefs`
          // field doc), and it is checked here - before the client/epoch branch
          // below, exactly as ensureThread does - so a fenced rejection that
          // coincides with a rewire returns instead of starting another read
          // against a ref already known deleted.
          if (deps.getStore().getState().deletedRefs.has(ref)) return;
          if (getWiredClient() !== inflightClient || getReadyEpoch() !== inflightEpoch) {
            if (getWatchRefCount(ref) <= 0 || getWatchGeneration(ref) !== generation) return;
            if (hydrated && (!needTurns || getWatchHydratedIncludeTurns(ref))) return;
            client = await deps.requireReadyClient();
            inflight = inflightWatchHydrates.get(ref) ?? startHydration(client);
            continue;
          }
          // Release is terminal for this watcher generation, same as above.
          if (!lifecycleActive) return;
          // Same client, same ready epoch: the watcher still owns this ref, so
          // its own lifecycle reads again. Same contract as ensureThread above.
          const owned = getOwnedHydration("watched", ref);
          if (owned?.generation !== generation) throw err;
          await owned.firstHydration;
          // Fall through to the shared re-arm below, which re-checks the
          // rich/lean requirement a published model has to satisfy.
        }

        if (getWatchRefCount(ref) <= 0 || getWatchGeneration(ref) !== generation) return;
        const hydrated = deps.getStore().getState().watchedThreads.get(ref);
        if (hydrated && (!needTurns || getWatchHydratedIncludeTurns(ref))) return;
        if (deps.getStore().getState().deletedRefs.has(ref)) return;

        client = await deps.requireReadyClient();
        // Recheck after the possibly-long ready wait: a deletion fence can land
        // while this loop waits out a reconnect, and a ref known deleted must
        // not start another read on becoming ready.
        if (deps.getStore().getState().deletedRefs.has(ref)) return;
        inflight = inflightWatchHydrates.get(ref);
        const currentInflightHasTurns = inflightWatchHydrates.includeTurns(ref);
        if (!inflight || (needTurns && !currentInflightHasTurns)) inflight = startHydration(client);
      }
    },
    releaseWatchedThread(ref) {
      const count = getWatchRefCount(ref);
      if (count <= 0) return; // never tracked, or already released
      if (count > 1) {
        setWatchRefCount(ref, count - 1);
        return;
      }
      setWatchRefCount(ref, 0);
      syncOwnedThreadSubscription(ref);
      retireOwnedHydration("watched", ref);
      advanceWatchGeneration(ref);
      // A retired lifecycle must not lend its pending hydrate to a new watcher.
      // The old promise may still settle, but its generation check prevents it
      // from publishing into the new lifecycle.
      inflightWatchHydrates.delete(ref);
      const pending = getPendingWatchedHydration(ref);
      if (pending) retirePendingHydrationByRef("watched", ref, pending);
      // Drop the monotonic turns flag with the last watcher so a future watch of
      // the same ref starts lean again (yd16 §4.2).
      deleteWatchIncludeTurns(ref);
      deleteWatchHydratedIncludeTurns(ref);
      // The open-pane lifecycle may still hold this ref; only when it is gone
      // too does the wire subscription have no remaining holder.

      deps.models.removeWatchedThreadModel(ref);
      // With the last watcher gone, the repair flag follows unless a tracked
      // pane still holds the ref.
      deps.models.clearThreadRepairingIfUnowned(ref);
    },
    async refreshThread(ref, beforePublish): Promise<void> {
      const deadline = Date.now() + REQUIRE_READY_TIMEOUT_MS;
      let client: AppwireClientLike;
      do {
        const remaining = deadline - Date.now();
        if (remaining <= 0) {
          throw new ClientNotReadyError("threads store: timed out waiting for a ready client");
        }
        await deps.requireReadyClient(remaining);
        client = deps.requireClient();
      } while (client.state !== "ready");
      const attempt = await deps.refreshTrackedThread(client, getReadyEpoch(), ref, true, {
        reportFailure: true,
        beforePublish,
      });
      // beforePublish was evaluated before publication, but reconciliation above
      // runs asynchronously after it. A Stop acknowledged in that window must
      // cancel the dispatch this refresh earned too, exactly as handleReady's
      // targeted tail rechecks its own fence at the scheduling point. The
      // rejection lands only after publication, so what the refresh earned on
      // the way is unwound with it: publication opened the ref's dispatch gate
      // and reconciliation may have cleared its recovery-blocked obligation,
      // and a later outbox discovery would dispatch queued mutations on the
      // strength of both if the fence left them banked.
      try {
        beforePublish?.();
      } catch (error) {
        // Stop canceled this refresh, so its earned dispatchability goes with
        // it: close the gate and re-arm recovery (the forceStop tail's own
        // retention rule) until a fresh snapshot proves it can clear - but only
        // while this refresh is still the ref's newest hydration attempt. An
        // overtaken refresh's cancellation is its caller's honest rejection,
        // while the newer attempt's fresh proof owns the ref now; unwinding
        // here would re-arm recovery over it, closing the newer attempt's
        // reconciliation out of its own clear.
        unwindStopCanceledRefresh(ref, attempt, deps.models.rearmRestartBlockingObligation);
        throw error;
      }
      const runtime = getMutationRuntime();
      if (runtime) deps.scheduleMutationDispatch(runtime, [ref]);
    },
    async loadOlderTurns(ref, afterRefusal = false) {
      beginOwnedHistoryHold(ref, syncOwners);
      try {
        // A shell's cursor belongs to whichever window the reconcile settles on;
        // paging below a shell the gap rule is about to replace races that
        // replacement (spec, "Scroll-back"). Scroll-back waits for the read.
        if (deps.getStore().getState().cacheLifetimes.get(ref)?.shell) return;
        // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
        // failing with AppwireClient's synchronous "cannot call ... while
        // reconnecting" rejection - see requireReadyClient's own comment.
        await deps.requireReadyClient();
        await getTrackedHydrationCompletion(ref);
        const client = await deps.requireReadyClient();
        const capturedEpoch = getReadyEpoch();
        const model = deps.getStore().getState().threads.get(ref);
        if (!model) return;
        const capturedRef = model.ref;
        const capturedCursor = model.olderCursor;
        const capturedFrontier = model.olderFrontier;
        const gap = hubOutlineGap(ref, model);
        const capturedHydrations = deps.getStore().getState().hydrations.get(ref) ?? 0;
        const capturedPageGeneration = olderPageGeneration(ref);
        // The same ownership/epoch/generation guard the server path uses, applied
        // before any local publication and before issuing a reconciliation.
        const stillOwned = (): boolean => {
          const current = deps.getStore().getState().threads.get(ref);
          return (
            current !== undefined &&
            getWiredClient() === client &&
            getReadyEpoch() === capturedEpoch &&
            current.ref === capturedRef &&
            current.olderCursor === capturedCursor &&
            current.olderFrontier === capturedFrontier &&
            comparePositions(hubOutlineGap(ref, current)?.before, gap?.before) === 0 &&
            (deps.getStore().getState().hydrations.get(ref) ?? 0) === capturedHydrations &&
            olderPageGeneration(ref) === capturedPageGeneration &&
            !hasPendingThreadHydration(ref) &&
            !deps.getStore().getState().deletedRefs.has(ref)
          );
        };
        if (!stillOwned()) return;
        // Never manufacture a wire cursor from a display-only boundary.
        if (!capturedCursor && !gap) return;
        const savedPageRequest = savedFallbackPageParams(model, ref, gap?.before);
        const local = localOutlineSession(ref);
        // A renewed cursor stands above the held rows. Rows held in memory end at
        // the model's edge, and a durable range at its own.
        const held = local && model.olderRebase ? local.oldest : local ? undefined : olderPageBefore(model);
        const rebase = model.capabilities?.pageBefore ? held : undefined;
        const publish = (next: ThreadModel) => {
          advanceOlderPageGeneration(ref, capturedPageGeneration);
          deps.models.putThreadModel(ref, next);
          const nextCursor = deps.getStore().getState().threads.get(ref)?.olderCursor;
          if (nextCursor !== undefined && outlineHydratorFor(ref) !== undefined) {
            void prefetchOlderOutlineChunk(ref, nextCursor).catch(() => {
              // A missed prefetch is only a slower next page, never a lost one.
            });
          }
        };
        // A memory-only page can be older than the latest authoritative read.
        // If the model rejects it, ask for the range again under that read.
        if (!local && capturedCursor && !gap && !savedPageRequest && !rebase) {
          const prefetched = takePrefetchedOlderPage(ref, capturedCursor);
          if (prefetched) {
            const merged = mergeOlderItemPage(model, prefetched);
            if (merged !== model) {
              publish(merged);
              return;
            }
          }
        }
        let page: OlderPage | undefined;
        try {
          const params = savedPageRequest ?? olderItemsParams(ref, capturedCursor, client, gap?.before ?? rebase);
          page = await readOlderPage(client, params, stillOwned);
        } catch (error) {
          if (isStaleCursorError(error)) {
            if (!stillOwned()) return;
            const refused = deps.getStore().getState().threads.get(ref);
            if (refused && capturedCursor && !savedPageRequest)
              deps.models.putThreadModel(ref, refuseOlderCursor(refused));
            if (afterRefusal) return;
            await deps.refreshTrackedThread(client, capturedEpoch, capturedRef, true, { renewsOlderCursor: true });
            // The demand goes on from the read's cursor, if the read brought one.
            const reread = deps.getStore().getState().threads.get(ref);
            if (reread?.olderCursor && olderFrontierOf(reread) !== "unknown")
              await deps.getStore().getState().loadOlderTurns(ref, true);
            return;
          }
          throw error;
        }
        // A concurrent releaseThread() may have dropped this ref while the page
        // was in flight; don't resurrect it. Re-read (rather than reusing
        // `model`) so a live notification that arrived during the await isn't
        // clobbered by prepending onto a stale snapshot.
        if (!page || !stillOwned()) return;
        const resp = page.response;
        // Saved and gap pages extend the display without writing the cache.
        if (gap || savedPageRequest || historyFallback(resp)) {
          const current = deps.getStore().getState().threads.get(ref);
          if (!current) return;
          const merged = mergeOlderItemPage(current, resp);
          // A short page can still leave a gap between the saved prefix and the tail.
          if (gap && !resp.nextCursor && merged !== current && merged.history?.invalidatedAtGeneration === undefined)
            gap.session.gapFilled = true;
          advanceOlderPageGeneration(ref, capturedPageGeneration);
          deps.models.putThreadModel(ref, merged);
          return;
        }
        // The hub page borders the durable range, not necessarily the live tail.
        // Once stored, only the requesting reader walks across that boundary.
        const outcome = local && (await page.stash);
        const current = deps.getStore().getState().threads.get(ref);
        if (!current || !stillOwned() || (local && localOutlineSession(ref) !== local)) return;
        if (local && outcome !== "applied") {
          // An unchanged cursor keeps the pager's demand alive. Reuse a page
          // refused by storage, but fetch again if its authority was rejected.
          if (outcome === "skipped" && capturedCursor)
            local.prefetchedOlder.set(capturedCursor, { response: resp, requested: true });
          return;
        }
        publish(local ? withOlderFrontier(current, resp.nextCursor) : mergeOlderItemPage(current, resp));
      } finally {
        await endOwnedHistoryHold(ref, syncOwners, deps.models.clearThreadRepairingIfUnowned, deps.dropUnpinnedModel);
      }
    },
  };
}
