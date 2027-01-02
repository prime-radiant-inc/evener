// Transcript cache previews, cross-tab cache epoch/deletion/clear handling,
// outline cache hooks, and background transcript residency management for the
// threads store. The store owns shared maps and module-load registration order.

import {
  type AppwireClientLike,
  comparePositions,
  historyFallback,
  type ThreadModel,
  withDisplay,
  withOlderFrontier,
  withoutEphemeralFlushRows,
} from "@evener/appwire-client";
import type { StoreApi } from "zustand/vanilla";
import { backgroundTranscriptOptions } from "./backgroundTranscriptOptions";
import {
  type CacheChannelMessage,
  observeCacheEpoch,
  observedCacheEpoch,
  postCacheChannelMessage,
  suppressCacheLifetimesBefore,
} from "./cacheLifetime";
import { beginLocalOpening, isEntryTranscriptBackgroundOnly, settleLocalOpening } from "./entryTranscriptRoutes";
import {
  clearOutlineCache,
  countOutlineCache,
  deleteOutlineCacheRefs,
  hydrateOmittedAskUser,
  limitOutlineTurns,
  OUTLINE_ITEM_LIMIT,
  openCachedOutline,
  outlineBounds,
  reclaimOutlineBodiesForBackground,
  setOutlineCommitListener,
  setOutlineRepairRequester,
  setOutlineWriteSuppressionReader,
  subscribeOutlineCacheWrites,
  TRANSCRIPT_ITEM_PAGE_SIZE,
} from "./outlineTranscriptSync";
import { canonicalThreadOwnerActive, heldCountsAtStore } from "./threadOwners";
import { canPreviewCachedThread, displayConfirmedLive } from "./threadsClaims";
import { outlineWritesSuppressed as outlineWritesSuppressedForStore } from "./threadsHydrationRead";
import {
  clearAllHydrationDemands,
  deletePreviewEntry,
  dropOwnedCachedPreviewIfUnowned,
  dropOwnedCachedPreviews,
  getPreviewEntry,
  getResidencyIfCreated,
  getThreadsIndex,
  getWatchIncludeTurns,
  getWatchRefCount,
  hasOwnedLiveThreadOwner,
  hydrationOwnerActive,
  hydrationOwnerGeneration,
  invalidateOwnedPreviewTokens,
  pendingHydrationEntries,
  retirePendingHydrationByRef,
  setClearHydrationDemand,
  setPreviewEntry,
  setResidencyIfCreated,
  syncOwnedCacheLifetimeForeground,
} from "./threadsHydrationState";
import {
  hasDisplayableItems,
  hasPrunedIdentityRows,
  mergeCachedOutline,
  removeThreadModelIndex,
} from "./threadsPublication";
import type { PreviewEntry, ThreadsStoreState } from "./threadsTypes";
import { createTranscriptResidency, type TranscriptResidency } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export interface ThreadsCacheDeps {
  store: StoreApi<ThreadsStoreState>;
  putThreadModel(ref: string, model: ThreadModel): void;
  putThreadModels(ref: string, thread: ThreadModel | undefined, watched: ThreadModel | undefined): void;
  requireReadyClient(): Promise<AppwireClientLike>;
  retryTrackedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void>;
  retryWatchedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void>;
  refreshTrackedThread(
    client: AppwireClientLike,
    epoch: number,
    ref: string,
    force?: boolean,
    opts?: { intent?: "foreground" | "background" | "final" },
  ): Promise<unknown>;
  refreshTrackedThreadNow(
    client: AppwireClientLike,
    epoch: number,
    ref: string,
    force?: boolean,
    opts?: { intent?: "foreground" | "background" | "final" },
    signal?: AbortSignal,
  ): Promise<unknown>;
  refreshWatchedThread(client: AppwireClientLike, epoch: number, ref: string, force?: boolean): Promise<void>;
}

export function createThreadsCache(deps: ThreadsCacheDeps) {
  const { store } = deps;
  const outlineWritesSuppressed = (ref: string, access: "display" | "storage" = "storage") =>
    outlineWritesSuppressedForStore(store, ref, access);
  const removeFromIndex = (model: ThreadModel) => removeThreadModelIndex(getThreadsIndex(), model);

  async function previewCachedThread(ref: string): Promise<void> {
    const existing = getPreviewEntry(ref);
    if (existing !== undefined) {
      existing.count += 1;
      return;
    }
    const entry: PreviewEntry = { count: 1 };
    setPreviewEntry(ref, entry);
    if (!canPreviewCachedThread(store, ref, outlineWritesSuppressed)) return;
    const openingToken = beginLocalOpening(ref);
    entry.token = openingToken;
    const stillValid = (): boolean =>
      getPreviewEntry(ref) === entry &&
      entry.token === openingToken &&
      canPreviewCachedThread(store, ref, outlineWritesSuppressed);
    try {
      entry.open = openCachedOutline(undefined, ref, { readerOpened: true, stillValid });
      const opened = await entry.open;
      if (opened?.model === undefined || !stillValid()) return;
      // A poisoned cache with no displayable rows left is not a preview: painting
      // it would show a blank pane until the authoritative read answers.
      if (hasPrunedIdentityRows(opened.model) && !hasDisplayableItems(opened.model)) return;
      const current = store.getState().threads.get(ref);
      if (current === undefined) {
        deps.putThreadModel(ref, opened.model);
        hydrateOmittedAskUser(ref, opened.model);
        return;
      }
      const sameIncarnation =
        current.history?.incarnation === undefined ||
        opened.model.history?.incarnation === undefined ||
        current.history.incarnation === opened.model.history.incarnation;
      if (!sameIncarnation) return;
      const restored = mergeCachedOutline(current, opened.model, undefined, displayConfirmedLive);
      deps.putThreadModel(ref, restored);
      hydrateOmittedAskUser(ref, restored);
    } finally {
      settleLocalOpening(ref, openingToken);
    }
  }

  function releaseCachedThreadPreview(ref: string): void {
    const entry = getPreviewEntry(ref);
    if (entry === undefined) return;
    if (entry.count > 1) {
      entry.count -= 1;
      return;
    }
    if (entry.open && canonicalThreadOwnerActive(ref)) entry.count = 0;
    else deletePreviewEntry(ref);
    if (hasOwnedLiveThreadOwner(ref)) {
      if (isEntryTranscriptBackgroundOnly(ref)) reclaimOutlineBodiesForBackground(ref);
      return;
    }
    dropOwnedCachedPreviewIfUnowned(store, ref, removeFromIndex);
  }

  function onCacheEpochObserved(observed: number): void {
    if (!observeCacheEpoch(observed)) return;
    dropOwnedCachedPreviews(store, removeFromIndex);
    store.setState((s) => ({
      cacheLifetimes: suppressCacheLifetimesBefore(s.cacheLifetimes, observed, heldCountsAtStore),
    }));
  }

  function deleteCachedRefs(refs: string[]): void {
    dropOwnedCachedPreviews(store, removeFromIndex, refs);
    void deleteOutlineCacheRefs(refs).catch(() => {
      // Durable storage is best-effort; the outbox owns no cache obligation.
    });
  }

  function onCacheChannelMessage(message: CacheChannelMessage): void {
    if (message.kind === "deletion") {
      // Two things, not one, in one step (spec): arm the suppression and heal
      // the storage. The heal cannot be lost: IndexedDB serializes this delete
      // transaction after any in-flight write's, so it always runs after the
      // record it must remove.
      store.setState((s) => {
        const cacheLifetimes = new Map(s.cacheLifetimes);
        for (const ref of message.refs) cacheLifetimes.set(ref, { ...cacheLifetimes.get(ref), suppressed: true });
        return { cacheLifetimes };
      });
      deleteCachedRefs(message.refs);
    } else {
      onCacheEpochObserved(message.epoch); // Task 10's clear arm: the same backstop the aborted write uses
    }
  }

  /** The deletion response's cache hook (spec, "The write seam"): keyed on the
   * response, not the caller — any deletion response that reports removed
   * thread ids reaches here through markDeletedSessionCaches, whichever
   * action produced it (session delete from the Rail or the chrome menu,
   * project delete). Joins deletedRefs (the immediate arm), cancels each
   * pending write, deletes each record, and propagates one message per action. */
  function markCacheSessionsDeleted(refs: string[]): void {
    if (refs.length === 0) return;
    store.setState((s) => {
      const deletedRefs = new Set(s.deletedRefs);
      for (const ref of refs) deletedRefs.add(ref);
      return { deletedRefs };
    });
    const residency = getResidencyIfCreated();
    for (const ref of refs) {
      residency?.revoke(ref, "deleted");
    }
    deleteCachedRefs(refs);
    postCacheChannelMessage({ kind: "deletion", refs });
  }

  function reconcileClearInput(): void {
    if (store.getState().clearInFlight !== undefined) return;
    const demands = clearAllHydrationDemands();
    const client = getWiredClient();
    for (const [kind, refs] of demands) {
      for (const [ref, generation] of refs) {
        if (
          generation !== hydrationOwnerGeneration(kind, ref) ||
          !hydrationOwnerActive(kind, ref) ||
          store.getState().deletedRefs.has(ref) ||
          client?.state !== "ready"
        )
          continue;
        // Ordinary refresh preserves publication fences and the held cache
        // lifetime's suppression. Reconnect owns a non-ready client.
        const retry = kind === "watched" ? deps.retryWatchedHydration : deps.retryTrackedHydration;
        void retry(client, getReadyEpoch(), ref).catch(() => {});
      }
    }
  }

  /** Clear cached session content (spec, "The clear-cached-sessions setting").
   * Synchronous in-memory step first — the only order that works, since
   * in-memory timer state cannot commit transactionally — then one
   * read-write transaction. The in-flight arm lives in clearInFlight, never
   * in the lifetimes: the write gate refuses open leases below the armed
   * epoch, the commit suppresses exactly those lifetimes, and the
   * abort drops the marker without touching their suppression at all — so an
   * abort is incapable of disarming another source's suppression (a sibling
   * deletion message, the aborted-write backstop) that arrived mid-flight.
   * The broadcast is commit-gated: a sibling never arms suppression for a
   * clear that did not happen. A clear that never reaches a definite commit
   * reverts its own in-memory effects — an earlier committed clear's
   * suppression stands — so open refs resume caching at their next
   * publication. */
  async function clearCachedSessions(): Promise<{ committed: boolean }> {
    const armed = Math.max(observedCacheEpoch() ?? 0, store.getState().clearInFlight ?? 0) + 1;
    store.setState({ clearInFlight: armed });
    // Synchronous logical retirement, before the transaction resolves: a
    // pre-Clear hydration must not publish into the same-tab clear window. Issued
    // reads keep their capacity charge; only their claim to publish is retired.
    for (const kind of ["thread", "watched"] as const) {
      for (const [ref, pending] of pendingHydrationEntries(kind)) {
        setClearHydrationDemand(kind, ref, hydrationOwnerGeneration(kind, ref));
        retirePendingHydrationByRef(kind, ref, pending);
      }
    }
    getResidencyIfCreated()?.retireClaims();
    invalidateOwnedPreviewTokens();
    const result = await clearOutlineCache();
    if (!result.committed) {
      store.setState((s) => (s.clearInFlight === armed ? { clearInFlight: undefined } : s));
      getResidencyIfCreated()?.releaseClearClaim();
      reconcileClearInput();
      return { committed: false };
    }
    onCacheEpochObserved(result.epoch);
    getResidencyIfCreated()?.clear(result.epoch);
    // Every open lease whose captured epoch predates the committed epoch: the
    // same set the marker refused during the flight, re-derived at commit so a
    // lease captured mid-flight is covered too.
    store.setState((s) => {
      const cacheLifetimes = suppressCacheLifetimesBefore(s.cacheLifetimes, result.epoch, heldCountsAtStore);
      return s.clearInFlight === armed ? { cacheLifetimes, clearInFlight: undefined } : { cacheLifetimes };
    });
    postCacheChannelMessage({ kind: "clear", epoch: result.epoch });
    reconcileClearInput();
    return { committed: true };
  }

  /** The settings row's reader (spec, "The clear-cached-sessions setting"):
   * the entry cache's session count. The failure discipline holds: undefined
   * means unavailable (a failed open or transaction), never a throw and never a
   * zero that would let the row claim a remedy ran. */
  async function countCachedSessions(): Promise<number | undefined> {
    return countOutlineCache();
  }

  /** Same-tab committed writes invalidate a mounted settings row immediately.
   * Sibling writes still use its existing per-render count. */
  function subscribeCacheWrites(listener: () => void): () => void {
    return subscribeOutlineCacheWrites(listener);
  }

  function transcriptResidency(): TranscriptResidency {
    const existing = getResidencyIfCreated();
    if (existing) return existing;
    const created = createTranscriptResidency(
      {
        hydrate: async (ref, intent, signal) => {
          if (signal.aborted) return;
          const client = await deps.requireReadyClient();
          if (signal.aborted || !canonicalThreadOwnerActive(ref)) return;
          const epoch = getReadyEpoch();
          await deps.refreshTrackedThreadNow(client, epoch, ref, false, { intent }, signal);
        },
      },
      backgroundTranscriptOptions(),
    );
    setResidencyIfCreated(created);
    return created;
  }

  function syncTranscriptResidencyOwners(ref: string): void {
    getResidencyIfCreated()?.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
    syncOwnedCacheLifetimeForeground(store, ref);
  }

  function installOutlineCacheHooks(): void {
    setOutlineWriteSuppressionReader(outlineWritesSuppressed);
    setOutlineCommitListener((session, coveredCursor) => {
      const { ref, storedAuthority, olderCursor, oldest, outlineComplete, pending } = session;
      const state = store.getState();
      const current = state.threads.get(ref);
      const trim = (model: ThreadModel | undefined, limit: number) => {
        const history = model?.history;
        if (
          !model ||
          !history ||
          history.incarnation !== storedAuthority.incarnation ||
          history.length < storedAuthority.snapshotLength ||
          history.epoch !== storedAuthority.epoch ||
          history.bootGeneration !== storedAuthority.bootGeneration
        )
          return;
        const saved = historyFallback(model.servingFacts);
        const readLength = history.readLength ?? history.length;
        // A wider disk window and a prefetch both cover the read's older edge.
        // A live append changes the tail, but doesn't supersede that read.
        const advanced =
          !saved &&
          coveredCursor !== undefined &&
          model.olderCursor === coveredCursor &&
          coveredCursor !== olderCursor &&
          readLength <= storedAuthority.snapshotLength &&
          (outlineComplete || olderCursor !== undefined)
            ? withOlderFrontier(model, olderCursor)
            : undefined;
        if (history.length !== storedAuthority.snapshotLength || pending.items.size || pending.turns.size)
          return advanced;
        // The saved prefix has no copy on disk for a reader to page back to.
        const turns = limitOutlineTurns(history.turns, limit, "newest", saved ? oldest : undefined);
        if (model === current && readLength === session.untrimmedReadLength) {
          session.untrimmedReadLength = undefined;
          if (turns !== history.turns) session.tailTrims.set(history.turns, turns);
        }
        // A committed batch need not name every row this trim drops: another tab
        // can save a row first, and this tab's own write of it is then refused.
        // Readers joined to the tail take its rows before it rolls past them.
        if (model === current && turns !== history.turns && session.readers.size) {
          const recorded = withoutEphemeralFlushRows(history.turns);
          const items = recorded.flatMap((turn) => turn.items);
          for (const reader of session.readers) reader({ items, turns: recorded });
        }
        if (turns !== history.turns) {
          // Memory can reach past the disk range. Paging resumes where disk ends.
          const { first } = outlineBounds(history.turns);
          const past = !saved && first && oldest && comparePositions(first, oldest) < 0;
          const base = past && (outlineComplete || olderCursor) ? withOlderFrontier(model, olderCursor) : model;
          return withDisplay(advanced ?? base, { ...history, turns }, model.overlay ?? {});
        }
        return advanced;
      };
      const thread = trim(current, TRANSCRIPT_ITEM_PAGE_SIZE);
      const watched = trim(
        state.watchedThreads.get(ref),
        getWatchIncludeTurns(ref) ? OUTLINE_ITEM_LIMIT : TRANSCRIPT_ITEM_PAGE_SIZE,
      );
      if (thread || watched) deps.putThreadModels(ref, thread, watched);
    });
    setOutlineRepairRequester((client, ref) => {
      if (client.state !== "ready") return;
      const epoch = getReadyEpoch();
      const repair = canonicalThreadOwnerActive(ref)
        ? deps.refreshTrackedThread(client, epoch, ref, true, { intent: "background" })
        : getWatchRefCount(ref) > 0 && getWatchIncludeTurns(ref)
          ? deps.refreshWatchedThread(client, epoch, ref, true)
          : undefined;
      void repair?.catch(() => {
        // The next authoritative read retries the repair.
      });
    });
  }

  return {
    previewCachedThread,
    releaseCachedThreadPreview,
    onCacheChannelMessage,
    markCacheSessionsDeleted,
    deleteCachedRefs,
    clearCachedSessions,
    countCachedSessions,
    subscribeCacheWrites,
    transcriptResidency,
    syncTranscriptResidencyOwners,
    installOutlineCacheHooks,
  };
}
