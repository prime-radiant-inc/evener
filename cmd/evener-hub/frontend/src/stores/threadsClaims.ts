// Who still needs a thread ref and how its shared cache and subscription
// survive that ownership. threadOwners.ts holds the counters; this module
// holds the predicates, preview lifetime, shared subscription lease and cache
// lifetime bookkeeping that read them. This module never imports threads.ts at
// runtime; the store supplies itself and the narrow callbacks an operation
// needs.

import type { AppwireClientLike, ThreadModel, ThreadSubscriptionLease } from "@evener/appwire-client";
import { acquireThreadSubscription } from "@evener/appwire-client";
import type { CacheLifetime } from "./cacheLifetime";
import { observedCacheEpoch } from "./cacheLifetime";
import {
  closeOutlineSession,
  hasIdentityOnlyRows,
  hasTranscriptCachePort,
  outlineReadsDisabled,
} from "./outlineTranscriptSync";
import { shardedMap } from "./shardedMap";
import {
  bumpOwnerGeneration,
  canonicalThreadOwnerActive,
  hasFinalReleaseOwner,
  heldCountsAtStore,
  holdHistory,
  ownedOnlyByMutationPin,
  pinMutation,
  releaseHistory,
  unpinMutation,
} from "./threadOwners";
import type { ThreadsStoreState } from "./threadsTypes";
import { getWiredClient } from "./wiredClient";

/** The slice of the zustand store these helpers read and write. */
type ThreadsStore = {
  getState(): ThreadsStoreState;
  setState(update: (state: ThreadsStoreState) => ThreadsStoreState | Partial<ThreadsStoreState>): void;
};

interface PreviewEntry {
  count: number;
  token?: number;
}

type ThreadSubscriptions = Map<string, { client: AppwireClientLike; lease: ThreadSubscriptionLease }>;
const threadSubscriptions: ThreadSubscriptions = new Map();

export function beginCanonicalThreadClaim(ref: string, supersedePinnedOnly = false): void {
  if (canonicalThreadOwnerActive(ref) && !(supersedePinnedOnly && ownedOnlyByMutationPin(ref))) return;
  bumpOwnerGeneration(ref);
}

export function hasLiveThreadOwner(ref: string, watchCounts: ReadonlyMap<string, number>): boolean {
  return canonicalThreadOwnerActive(ref) || hasFinalReleaseOwner(ref) || (watchCounts.get(ref) ?? 0) > 0;
}

export function dropCachedPreviewIfUnowned(
  store: ThreadsStore,
  ref: string,
  watchCounts: ReadonlyMap<string, number>,
  removeIndex: (model: ThreadModel) => void,
): void {
  if (hasLiveThreadOwner(ref, watchCounts)) return;
  const model = store.getState().threads.get(ref);
  if (model !== undefined && displayConfirmedLive(model)) return;
  if (model !== undefined) {
    removeIndex(model);
    store.setState((s) => {
      if (!s.threads.has(ref)) return s;
      return { threads: shardedMap(s.threads).without(ref) };
    });
  }
  closeOutlineSession(ref);
}

export function invalidateCachedPreviewTokens<E extends { token?: number }>(previewEntries: Map<string, E>): void {
  for (const entry of previewEntries.values()) entry.token = undefined;
}

export function dropCachedPreviews<E extends PreviewEntry>(
  store: ThreadsStore,
  previewEntries: Map<string, E>,
  watchCounts: ReadonlyMap<string, number>,
  removeIndex: (model: ThreadModel) => void,
  refs?: readonly string[],
): void {
  const targets = refs === undefined ? [...previewEntries.keys()] : refs;
  for (const ref of targets) {
    const entry = previewEntries.get(ref);
    if (entry !== undefined) entry.token = undefined;
    dropCachedPreviewIfUnowned(store, ref, watchCounts, removeIndex);
  }
}

export function canPreviewCachedThread(
  store: ThreadsStore,
  ref: string,
  outlineWritesSuppressed: (ref: string) => boolean,
): boolean {
  const state = store.getState();
  const existing = state.threads.get(ref);
  return (
    (existing === undefined || hasIdentityOnlyRows(existing)) &&
    !state.deletedRefs.has(ref) &&
    !outlineWritesSuppressed(ref) &&
    !outlineReadsDisabled(ref) &&
    hasTranscriptCachePort()
  );
}

export function retireCanonicalThreadIfUnowned<E extends { count: number }>(
  ref: string,
  previewEntries: Map<string, E>,
  retireHydration: (ref: string) => void,
  clearRepairing: (ref: string) => void,
): void {
  if (canonicalThreadOwnerActive(ref)) return;
  if (previewEntries.get(ref)?.count === 0) previewEntries.delete(ref);
  retireHydration(ref);
  clearRepairing(ref);
}

export function beginHistoryHold(
  ref: string,
  watchCounts: ReadonlyMap<string, number>,
  syncOwners: (ref: string) => void,
): void {
  beginCanonicalThreadClaim(ref);
  holdHistory(ref);
  syncOwners(ref);
  syncThreadSubscription(ref, watchCounts);
}

export async function endHistoryHold(
  ref: string,
  previewEntries: Map<string, { count: number }>,
  watchCounts: ReadonlyMap<string, number>,
  syncOwners: (ref: string) => void,
  retireHydration: (ref: string) => void,
  clearRepairing: (ref: string) => void,
  dropUnpinned: (ref: string) => void,
): Promise<void> {
  if (releaseHistory(ref) > 0) return;
  syncOwners(ref);
  retireCanonicalThreadIfUnowned(ref, previewEntries, retireHydration, clearRepairing);
  syncThreadSubscription(ref, watchCounts);
  if (!canonicalThreadOwnerActive(ref)) dropUnpinned(ref);
}

// Pane, watch and durable outbox holders share one local lease. Activity views
// hold their own leases on the same routing ref and actual client identity.
export function syncThreadSubscription(
  ref: string,
  watchCounts: ReadonlyMap<string, number>,
  client: AppwireClientLike | null | undefined = getWiredClient(),
): ThreadSubscriptionLease | undefined {
  const previous = threadSubscriptions.get(ref);
  const held = hasLiveThreadOwner(ref, watchCounts);
  if (previous && (!held || previous.client !== client)) {
    previous.lease.release();
    threadSubscriptions.delete(ref);
  }
  if (!held) {
    closeOutlineSession(ref);
    return;
  }
  if (!client) return;
  const existing = threadSubscriptions.get(ref);
  if (existing) return existing.lease;
  const lease = acquireThreadSubscription(client, ref);
  threadSubscriptions.set(ref, { client, lease });
  return lease;
}

export function releaseThreadSubscriptions(): void {
  for (const { lease } of threadSubscriptions.values()) lease.release();
  threadSubscriptions.clear();
}

export function retirePendingSubscriptionAcquisition(ref: string): void {
  threadSubscriptions.get(ref)?.lease.retirePendingAcquisition();
}

export function pinMutationRef(
  ref: string,
  watchCounts: ReadonlyMap<string, number>,
  syncOwners: (ref: string) => void,
): void {
  beginCanonicalThreadClaim(ref);
  pinMutation(ref);
  syncOwners(ref);
  syncThreadSubscription(ref, watchCounts);
}

export function unpinMutationRef(
  ref: string,
  previewEntries: Map<string, { count: number }>,
  watchCounts: ReadonlyMap<string, number>,
  syncOwners: (ref: string) => void,
  retireHydration: (ref: string) => void,
  clearRepairing: (ref: string) => void,
): void {
  unpinMutation(ref);
  syncOwners(ref);
  retireCanonicalThreadIfUnowned(ref, previewEntries, retireHydration, clearRepairing);
  syncThreadSubscription(ref, watchCounts);
}

export function ensureCacheLease(store: ThreadsStore, ref: string): void {
  store.setState((state) =>
    state.cacheLifetimes.get(ref)?.leaseEpoch !== undefined
      ? state
      : {
          cacheLifetimes: new Map(state.cacheLifetimes).set(ref, {
            ...state.cacheLifetimes.get(ref),
            leaseEpoch: observedCacheEpoch() ?? 0,
          }),
        },
  );
}

// The store-level mirror of the residency's clear lifetime record, driven from
// the same owner-change call sites (syncTranscriptResidencyOwners). Once the
// pre-clear holders release, the next explicit foreground acquisition is fresh;
// background churn and reconnect never make one.
export function syncCacheLifetimeForeground(
  store: ThreadsStore,
  ref: string,
  cacheLifetimeHeld: Map<string, boolean>,
): void {
  const nowHeld = heldCountsAtStore(ref);
  const wasHeld = cacheLifetimeHeld.get(ref) ?? false;
  cacheLifetimeHeld.set(ref, nowHeld);
  if (wasHeld === nowHeld) return;
  const lifetime = store.getState().cacheLifetimes.get(ref);
  if (!lifetime?.clearSuppressed) return;
  if (wasHeld && !nowHeld) {
    // The last pre-clear holder released: a later acquisition may be fresh.
    if (lifetime.suppressionHoldsPreClearHolders) {
      store.setState((state) => {
        const current = state.cacheLifetimes.get(ref);
        if (!current?.suppressionHoldsPreClearHolders) return state;
        const cacheLifetimes = new Map(state.cacheLifetimes);
        cacheLifetimes.set(ref, { ...current, suppressionHoldsPreClearHolders: undefined });
        return { cacheLifetimes };
      });
    }
  }
}

// Retention alone grants no permission: automatic outbox pins and history
// work can hold a ref after Clear without starting a writable cache lifetime.
export function acquireCacheLifetimeForeground(store: ThreadsStore, ref: string): void {
  store.setState((state) => {
    const current = state.cacheLifetimes.get(ref);
    if (!current?.clearSuppressed || current.suppressionHoldsPreClearHolders) return state;
    if (current.freshForegroundLifetime) return state;
    const cacheLifetimes = new Map(state.cacheLifetimes);
    cacheLifetimes.set(ref, { ...current, freshForegroundLifetime: true });
    return { cacheLifetimes };
  });
}

// An authoritative hydration ends the cached-shell window. A clear suppression
// is lifted only for a qualifying fresh explicit foreground lifetime; otherwise
// the suppression stands (deletion suppression is never lifted here because it
// carries no clearSuppressed marker).
export function settleCacheLifetimeAfterHydration(store: ThreadsStore, ref: string): void {
  store.setState((state) => {
    const lifetime = state.cacheLifetimes.get(ref);
    if (lifetime?.clearSuppressed && lifetime.freshForegroundLifetime && heldCountsAtStore(ref)) {
      const cacheLifetimes = new Map(state.cacheLifetimes);
      cacheLifetimes.set(ref, { leaseEpoch: observedCacheEpoch() ?? 0 });
      return { cacheLifetimes };
    }
    const cacheLifetimes = releaseCacheShell(state.cacheLifetimes, ref);
    return cacheLifetimes === state.cacheLifetimes ? state : { cacheLifetimes };
  });
}

// A clear-suppressed ref whose pre-clear holders have released and whose new
// explicit foreground lifetime has begun: it must reconcile authoritatively
// even if a resident display model still exists. The ordinary healthy resident
// path is untouched (no clear suppression, no fresh lifetime).
export function needsClearLifetimeReconciliation(store: ThreadsStore, ref: string): boolean {
  const lifetime = store.getState().cacheLifetimes.get(ref);
  return lifetime?.clearSuppressed === true && lifetime.freshForegroundLifetime === true && heldCountsAtStore(ref);
}

// A model assembled from the durable cache carries no live status yet
// (transcriptCache.ts's threadModelFromCache writes the empty type); every
// model confirmed by a read or a status frame carries a real one. The
// difference decides whether a display still owes the source a confirming
// read: the cache cannot answer live-only session fields such as skills and
// capabilities.
export function displayConfirmedLive(model: ThreadModel | undefined): boolean {
  return model !== undefined && model.status.type !== "";
}

// Final release removes every part of the lifetime, but only after the
// release flush has checked the still-armed shell/suppression gates.
export function releaseCacheLifetime(lifetimes: Map<string, CacheLifetime>, ref: string): Map<string, CacheLifetime> {
  const next = new Map(lifetimes);
  next.delete(ref);
  return next;
}

// An authoritative publish ends verification, not ownership. Keep even epoch
// zero and suppression without a lease; neither may disappear with the shell.
export function releaseCacheShell(lifetimes: Map<string, CacheLifetime>, ref: string): Map<string, CacheLifetime> {
  const lifetime = lifetimes.get(ref);
  if (!lifetime?.shell && lifetime?.anchor === undefined) return lifetimes;
  if (lifetime.leaseEpoch === undefined && !lifetime.suppressed) return releaseCacheLifetime(lifetimes, ref);
  return new Map(lifetimes).set(ref, { leaseEpoch: lifetime.leaseEpoch, suppressed: lifetime.suppressed });
}
