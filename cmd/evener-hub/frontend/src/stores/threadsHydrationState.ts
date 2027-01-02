// Module-private hydration, watch, identity-routing, and model-index state for
// the threads store. All collections stay private so no mutable Map/Set escapes
// the owning boundary.

import type { AppwireClientLike, CurrentTranscriptAdmission, ThreadModel } from "@evener/appwire-client";
import type { StoreApi } from "zustand/vanilla";
import { canonicalThreadOwnerActive, foregroundHolds, isMutationPinned, ownerGeneration } from "./threadOwners";
import {
  beginHistoryHold,
  dropCachedPreviewIfUnowned,
  dropCachedPreviews,
  endHistoryHold,
  hasLiveThreadOwner,
  invalidateCachedPreviewTokens,
  pinMutationRef,
  retireCanonicalThreadIfUnowned,
  syncCacheLifetimeForeground,
  syncThreadSubscription,
  unpinMutationRef,
} from "./threadsClaims";
import {
  collectPendingRefs,
  type HydrationOwnerKind,
  hydrationAttemptOwnsRef,
  type PendingThreadHydration,
  publishThreadRepairing,
  readThreadForgettingConfirmed,
  retirePendingHydration,
  withoutResolvedEscalations,
} from "./threadsHydration";
import { newThreadModelIndex, type ThreadModelIndex } from "./threadsPublication";
import type { HydrationIntent, OwnedHydration, PreviewEntry, ThreadsStoreState } from "./threadsTypes";
import type { TranscriptResidency } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

class InflightHydrations {
  readonly #entries = new Map<
    string,
    { promise: Promise<ThreadModel | null>; client: AppwireClientLike; epoch: number; includeTurns: boolean }
  >();

  get(ref: string): Promise<ThreadModel | null> | undefined {
    return this.#entries.get(ref)?.promise;
  }
  has(ref: string): boolean {
    return this.#entries.has(ref);
  }
  client(ref: string): AppwireClientLike | undefined {
    return this.#entries.get(ref)?.client;
  }
  epoch(ref: string): number | undefined {
    return this.#entries.get(ref)?.epoch;
  }
  includeTurns(ref: string): boolean {
    return this.#entries.get(ref)?.includeTurns ?? false;
  }
  start(
    ref: string,
    promise: Promise<ThreadModel | null>,
    client: AppwireClientLike,
    epoch: number,
    includeTurns = false,
  ): void {
    this.#entries.set(ref, { promise, client, epoch, includeTurns });
    void promise
      .finally(() => {
        if (this.#entries.get(ref)?.promise === promise) this.#entries.delete(ref);
      })
      .catch(() => {});
  }
  delete(ref: string): void {
    this.#entries.delete(ref);
  }
  clear(): void {
    this.#entries.clear();
  }
}

const cacheLifetimeHeld = new Map<string, boolean>();
const ensureGenerations = new Map<string, number>();
const previewEntries = new Map<string, PreviewEntry>();
const heldBackgroundOverlays = new Map<string, ThreadModel["overlay"]>();
const currentThreadIds = new Map<string, string>();
const currentRefsByThreadId = new Map<string, Set<string>>();
const currentAdmissions = new Map<string, CurrentTranscriptAdmission>();
const currentAppliedSequences = new Map<string, number>();
const trackedHydrationCompletions = new Map<string, Promise<void>>();
const trackedHydrationAttempts = new Map<string, number>();
const pendingThreadHydrations = new Map<string, PendingThreadHydration>();
const pendingWatchedHydrations = new Map<string, PendingThreadHydration>();
const ownedThreadHydrations = new Map<string, OwnedHydration>();
const ownedWatchedHydrations = new Map<string, OwnedHydration>();
const threadReadSequences = new Map<string, number>();
const clearHydrationDemands = new Map<HydrationOwnerKind, Map<string, number>>();
const resolvedEscalationsByRef = new Map<string, Set<string>>();
const threadReadsByRef = new Map<string, { inFlight: number; confirmed: Set<string> }>();
const watchRefCounts = new Map<string, number>();
const watchGenerations = new Map<string, number>();
const watchIncludeTurns = new Map<string, boolean>();
const watchHydratedIncludeTurns = new Map<string, boolean>();
const inflightHydrates = new InflightHydrations();
const inflightWatchHydrates = new InflightHydrations();
const threadsIndex: ThreadModelIndex = newThreadModelIndex();
const watchedThreadsIndex: ThreadModelIndex = newThreadModelIndex();

let residencyIfCreated: TranscriptResidency | undefined;

export function getResidencyIfCreated(): TranscriptResidency | undefined {
  return residencyIfCreated;
}

export function setResidencyIfCreated(residency: TranscriptResidency | undefined): void {
  residencyIfCreated = residency;
}

export function releaseResidencyPending(ref: string, bytes: number): void {
  residencyIfCreated?.releasePending(ref, bytes);
}

export function hydrationOwnerActive(kind: HydrationOwnerKind, ref: string): boolean {
  if (kind === "watched") return (watchRefCounts.get(ref) ?? 0) > 0;
  return canonicalThreadOwnerActive(ref);
}

export function hydrationOwnerGeneration(kind: HydrationOwnerKind, ref: string): number {
  return kind === "watched" ? (watchGenerations.get(ref) ?? 0) : ownerGeneration(ref);
}

function ownedHydrationsFor(kind: HydrationOwnerKind): Map<string, OwnedHydration> {
  return kind === "watched" ? ownedWatchedHydrations : ownedThreadHydrations;
}

export function openOwnedHydration(kind: HydrationOwnerKind, ref: string): OwnedHydration {
  const lifecycles = ownedHydrationsFor(kind);
  const generation = hydrationOwnerGeneration(kind, ref);
  const existing = lifecycles.get(ref);
  if (existing?.generation === generation) return existing;
  if (existing) retireOwnedHydration(kind, ref);
  let settle: (model: ThreadModel | null) => void = () => {};
  const firstHydration = new Promise<ThreadModel | null>((resolve) => {
    settle = resolve;
  });
  const owned: OwnedHydration = { generation, retryAttempt: 0, cancelRetry: null, firstHydration, settle };
  lifecycles.set(ref, owned);
  return owned;
}

function closeOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel | null): void {
  const lifecycles = ownedHydrationsFor(kind);
  const owned = lifecycles.get(ref);
  if (!owned) return;
  lifecycles.delete(ref);
  owned.cancelRetry?.();
  owned.cancelRetry = null;
  owned.settle(model);
}

export function settleOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel): void {
  closeOwnedHydration(kind, ref, model);
}

export function retireOwnedHydration(kind: HydrationOwnerKind, ref: string): void {
  closeOwnedHydration(kind, ref, null);
}

export function retireAllOwnedHydrations(): void {
  for (const ref of [...ownedThreadHydrations.keys()]) retireOwnedHydration("thread", ref);
  for (const ref of [...ownedWatchedHydrations.keys()]) retireOwnedHydration("watched", ref);
}

export function retireCanonicalHydrationOwnership(ref: string): void {
  retireOwnedHydration("thread", ref);
  const pending = pendingThreadHydrations.get(ref);
  if (pending) pending.repairingRetired = true;
}

export function isHydrationStillLive(kind: HydrationOwnerKind, ref: string, owned: OwnedHydration): boolean {
  return ownedHydrationsFor(kind).get(ref) === owned;
}

export function getThreadsIndex(): ThreadModelIndex {
  return threadsIndex;
}

export function getWatchedThreadsIndex(): ThreadModelIndex {
  return watchedThreadsIndex;
}

export function getInflightHydrates(): InflightHydrations {
  return inflightHydrates;
}

export function getInflightWatchHydrates(): InflightHydrations {
  return inflightWatchHydrates;
}

export function hydrationIntentFor(ref: string): HydrationIntent {
  return foregroundHolds(ref) > 0 || isMutationPinned(ref) ? "foreground" : "background";
}

export function dispatchReplayGateOpen(ref: string): boolean {
  const pending = pendingThreadHydrations.get(ref);
  return pending?.client !== getWiredClient() || pending.epoch !== getReadyEpoch();
}

export function isCacheLifetimeHeld(ref: string): boolean {
  return cacheLifetimeHeld.get(ref) === true;
}

export function setCacheLifetimeHeld(ref: string, held: boolean): void {
  cacheLifetimeHeld.set(ref, held);
}

export function deleteCacheLifetimeHeld(ref: string): void {
  cacheLifetimeHeld.delete(ref);
}

export function getEnsureGeneration(ref: string): number {
  return ensureGenerations.get(ref) ?? 0;
}

export function advanceEnsureGeneration(ref: string): number {
  const next = (ensureGenerations.get(ref) ?? 0) + 1;
  ensureGenerations.set(ref, next);
  return next;
}

export function getPreviewEntry(ref: string): PreviewEntry | undefined {
  return previewEntries.get(ref);
}

export function setPreviewEntry(ref: string, entry: PreviewEntry): void {
  previewEntries.set(ref, entry);
}

export function deletePreviewEntry(ref: string): void {
  previewEntries.delete(ref);
}

export function hasHeldBackgroundOverlay(ref: string): boolean {
  return heldBackgroundOverlays.has(ref);
}

export function getHeldBackgroundOverlay(ref: string): ThreadModel["overlay"] | undefined {
  return heldBackgroundOverlays.get(ref);
}

export function setHeldBackgroundOverlay(ref: string, overlay: ThreadModel["overlay"]): void {
  heldBackgroundOverlays.set(ref, overlay);
}

export function deleteHeldBackgroundOverlay(ref: string): void {
  heldBackgroundOverlays.delete(ref);
}

export function setCurrentThreadId(ref: string, threadId: string): void {
  const previous = currentThreadIds.get(ref);
  if (previous === threadId) return;
  if (previous !== undefined) {
    const refs = currentRefsByThreadId.get(previous);
    refs?.delete(ref);
    if (refs?.size === 0) currentRefsByThreadId.delete(previous);
  }
  currentThreadIds.set(ref, threadId);
  let refs = currentRefsByThreadId.get(threadId);
  if (!refs) {
    refs = new Set();
    currentRefsByThreadId.set(threadId, refs);
  }
  refs.add(ref);
}

export function refsForThreadId(threadId: string): string[] {
  return [...(currentRefsByThreadId.get(threadId) ?? [])];
}

export function getCurrentAdmission(ref: string): CurrentTranscriptAdmission | undefined {
  return currentAdmissions.get(ref);
}

export function setCurrentAdmission(ref: string, admission: CurrentTranscriptAdmission): void {
  currentAdmissions.set(ref, admission);
}

export function getCurrentAppliedSequence(ref: string): number {
  return currentAppliedSequences.get(ref) ?? 0;
}

export function advanceCurrentAppliedSequence(ref: string): number {
  const next = (currentAppliedSequences.get(ref) ?? 0) + 1;
  currentAppliedSequences.set(ref, next);
  return next;
}

export function getTrackedHydrationCompletion(ref: string): Promise<void> | undefined {
  return trackedHydrationCompletions.get(ref);
}

export function setTrackedHydrationCompletion(ref: string, completion: Promise<void>): void {
  trackedHydrationCompletions.set(ref, completion);
}

export function deleteTrackedHydrationCompletion(ref: string): void {
  trackedHydrationCompletions.delete(ref);
}

function settleHydrationRegistration(ref: string, completion: Promise<void>): void {
  if (trackedHydrationCompletions.get(ref) !== completion) return;
  trackedHydrationCompletions.delete(ref);
}

export function registerHydrationSettlement(ref: string, hydration: Promise<unknown>): Promise<void> {
  const completion = hydration.then(
    () => undefined,
    () => undefined,
  );
  trackedHydrationCompletions.set(ref, completion);
  void completion.then(
    () => settleHydrationRegistration(ref, completion),
    () => settleHydrationRegistration(ref, completion),
  );
  return completion;
}

export function retireTrackedHydrationRegistration(ref: string): void {
  trackedHydrationCompletions.delete(ref);
}

export function getTrackedHydrationAttempt(ref: string): number {
  return trackedHydrationAttempts.get(ref) ?? 0;
}

export function advanceTrackedHydrationAttempt(ref: string): number {
  const next = (trackedHydrationAttempts.get(ref) ?? 0) + 1;
  trackedHydrationAttempts.set(ref, next);
  return next;
}

export function getPendingHydration(kind: HydrationOwnerKind, ref: string): PendingThreadHydration | undefined {
  return (kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations).get(ref);
}

export function setPendingHydration(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void {
  (kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations).set(ref, pending);
}

export function deletePendingHydration(kind: HydrationOwnerKind, ref: string): void {
  (kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations).delete(ref);
}

export function hasPendingHydrations(kind: HydrationOwnerKind): boolean {
  return (kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations).size > 0;
}

export function pendingHydrationEntries(kind: HydrationOwnerKind): [string, PendingThreadHydration][] {
  return [...(kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations).entries()];
}

export function getOwnedHydration(kind: HydrationOwnerKind, ref: string): OwnedHydration | undefined {
  return (kind === "thread" ? ownedThreadHydrations : ownedWatchedHydrations).get(ref);
}

export function setOwnedHydration(kind: HydrationOwnerKind, ref: string, owned: OwnedHydration): void {
  (kind === "thread" ? ownedThreadHydrations : ownedWatchedHydrations).set(ref, owned);
}

export function deleteOwnedHydration(kind: HydrationOwnerKind, ref: string): void {
  (kind === "thread" ? ownedThreadHydrations : ownedWatchedHydrations).delete(ref);
}

export function hasOwnedHydration(kind: HydrationOwnerKind, ref: string): boolean {
  return (kind === "thread" ? ownedThreadHydrations : ownedWatchedHydrations).has(ref);
}

export function ownedHydrationEntries(kind: HydrationOwnerKind): [string, OwnedHydration][] {
  return [...(kind === "thread" ? ownedThreadHydrations : ownedWatchedHydrations).entries()];
}

export function getThreadReadSequence(ref: string): number {
  return threadReadSequences.get(ref) ?? 0;
}

export function advanceThreadReadSequence(ref: string): number {
  const next = (threadReadSequences.get(ref) ?? 0) + 1;
  threadReadSequences.set(ref, next);
  return next;
}

export function getClearHydrationDemand(kind: HydrationOwnerKind, ref: string): number | undefined {
  return clearHydrationDemands.get(kind)?.get(ref);
}

export function setClearHydrationDemand(kind: HydrationOwnerKind, ref: string, generation: number): void {
  let demands = clearHydrationDemands.get(kind);
  if (!demands) {
    demands = new Map();
    clearHydrationDemands.set(kind, demands);
  }
  demands.set(ref, generation);
}

export function deleteClearHydrationDemand(kind: HydrationOwnerKind, ref: string): void {
  const demands = clearHydrationDemands.get(kind);
  if (!demands) return;
  demands.delete(ref);
  if (demands.size === 0) clearHydrationDemands.delete(kind);
}

export function clearHydrationDemandEntries(kind: HydrationOwnerKind): [string, number][] {
  const demands = clearHydrationDemands.get(kind);
  return demands ? [...demands.entries()] : [];
}

export function clearAllHydrationDemands(): [HydrationOwnerKind, [string, number][]][] {
  const snapshot: [HydrationOwnerKind, [string, number][]][] = [];
  for (const [kind, demands] of clearHydrationDemands) snapshot.push([kind, [...demands.entries()]]);
  clearHydrationDemands.clear();
  return snapshot;
}

export function pendingHydrationMap(kind: HydrationOwnerKind): Map<string, PendingThreadHydration> {
  return kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations;
}

export function retirePendingHydrationByRef(
  kind: HydrationOwnerKind,
  ref: string,
  pending: PendingThreadHydration,
): void {
  retirePendingHydration(
    ref,
    pending,
    pendingHydrationMap(kind),
    releaseResidencyPending,
    resolvedEscalationsByRef,
    threadReadsByRef,
    pendingThreadHydrations,
    pendingWatchedHydrations,
  );
}

export function ownedHydrationAttemptOwnsRef(ref: string, pending: PendingThreadHydration, tracked: boolean): boolean {
  return hydrationAttemptOwnsRef(
    ref,
    pending,
    tracked,
    pendingThreadHydrations,
    pendingWatchedHydrations,
    threadReadSequences,
  );
}

export function publishOwnedThreadRepairing(
  store: StoreApi<ThreadsStoreState>,
  kind: HydrationOwnerKind,
  ref: string,
  pending: PendingThreadHydration,
  repairing: boolean,
): void {
  publishThreadRepairing(
    store,
    kind,
    ref,
    pending,
    repairing,
    pendingThreadHydrations,
    pendingWatchedHydrations,
    threadReadSequences,
  );
}

export function readOwnedThreadForgettingConfirmed(
  ref: string,
  lease: Parameters<typeof readThreadForgettingConfirmed>[1],
  params: Parameters<typeof readThreadForgettingConfirmed>[2],
) {
  return readThreadForgettingConfirmed(
    ref,
    lease,
    params,
    resolvedEscalationsByRef,
    threadReadsByRef,
    pendingThreadHydrations,
    pendingWatchedHydrations,
  );
}

export function stripResolvedEscalations(
  ref: string,
  pending: PendingThreadHydration,
  model: ThreadModel,
): ThreadModel {
  return withoutResolvedEscalations(ref, pending, model, resolvedEscalationsByRef);
}

export function collectOwnedPendingRefs(
  kind: HydrationOwnerKind,
  n: Parameters<typeof collectPendingRefs>[2],
  acceptedPendingRefs: Set<string> | undefined,
  reservePending: (ref: string, bytes: number) => boolean,
  onRetry: (kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration) => void,
): ReadonlySet<string> {
  const pendingMap = pendingHydrationMap(kind);
  if (pendingMap.size === 0) return EMPTY_PENDING_REFS;
  const refs = new Set<string>();
  collectPendingRefs(pendingMap, kind, n, refs, acceptedPendingRefs, currentAppliedSequences, reservePending, onRetry);
  return refs.size > 0 ? refs : EMPTY_PENDING_REFS;
}

const EMPTY_PENDING_REFS: ReadonlySet<string> = new Set();

export function dropOwnedCachedPreviewIfUnowned(
  store: StoreApi<ThreadsStoreState>,
  ref: string,
  removeIndex: (model: ThreadModel) => void,
): void {
  dropCachedPreviewIfUnowned(store, ref, watchRefCounts, removeIndex);
}

export function resolvedEscalationsFor(ref: string): Set<string> {
  let resolved = resolvedEscalationsByRef.get(ref);
  if (!resolved) {
    resolved = new Set();
    resolvedEscalationsByRef.set(ref, resolved);
  }
  return resolved;
}

export function getThreadReads(ref: string): { inFlight: number; confirmed: Set<string> } | undefined {
  return threadReadsByRef.get(ref);
}

export function ensureThreadReads(ref: string): { inFlight: number; confirmed: Set<string> } {
  let entry = threadReadsByRef.get(ref);
  if (!entry) {
    entry = { inFlight: 0, confirmed: new Set() };
    threadReadsByRef.set(ref, entry);
  }
  return entry;
}

export function getWatchRefCount(ref: string): number {
  return watchRefCounts.get(ref) ?? 0;
}

export function setWatchRefCount(ref: string, count: number): void {
  if (count <= 0) watchRefCounts.delete(ref);
  else watchRefCounts.set(ref, count);
}

export function watchRefEntries(): [string, number][] {
  return [...watchRefCounts.entries()];
}

export function getWatchGeneration(ref: string): number {
  return watchGenerations.get(ref) ?? 0;
}

export function advanceWatchGeneration(ref: string): number {
  const next = (watchGenerations.get(ref) ?? 0) + 1;
  watchGenerations.set(ref, next);
  return next;
}

export function getWatchIncludeTurns(ref: string): boolean {
  return watchIncludeTurns.get(ref) === true;
}

export function setWatchIncludeTurns(ref: string, includeTurns: boolean): void {
  watchIncludeTurns.set(ref, includeTurns);
}

export function deleteWatchIncludeTurns(ref: string): void {
  watchIncludeTurns.delete(ref);
}

export function getWatchHydratedIncludeTurns(ref: string): boolean {
  return watchHydratedIncludeTurns.get(ref) === true;
}

export function setWatchHydratedIncludeTurns(ref: string, includeTurns: boolean): void {
  watchHydratedIncludeTurns.set(ref, includeTurns);
}

export function deleteWatchHydratedIncludeTurns(ref: string): void {
  watchHydratedIncludeTurns.delete(ref);
}

export function pinThreadMutationRef(ref: string, syncOwners: (ref: string) => void): void {
  pinMutationRef(ref, watchRefCounts, syncOwners);
}

export function unpinThreadMutationRef(
  ref: string,
  syncOwners: (ref: string) => void,
  clearRepairing: (ref: string) => void,
): void {
  unpinMutationRef(ref, previewEntries, watchRefCounts, syncOwners, retireCanonicalHydrationOwnership, clearRepairing);
}

export function syncOwnedThreadSubscription(ref: string, client?: AppwireClientLike | null) {
  return syncThreadSubscription(ref, watchRefCounts, client);
}

export function beginOwnedHistoryHold(ref: string, syncOwners: (ref: string) => void): void {
  beginHistoryHold(ref, watchRefCounts, syncOwners);
}

export function endOwnedHistoryHold(
  ref: string,
  syncOwners: (ref: string) => void,
  clearRepairing: (ref: string) => void,
  dropUnpinned: (ref: string) => void,
): Promise<void> {
  return endHistoryHold(
    ref,
    previewEntries,
    watchRefCounts,
    syncOwners,
    retireCanonicalHydrationOwnership,
    clearRepairing,
    dropUnpinned,
  );
}

export function retireOwnedCanonicalThreadIfUnowned(ref: string, clearRepairing: (ref: string) => void): void {
  retireCanonicalThreadIfUnowned(ref, previewEntries, retireCanonicalHydrationOwnership, clearRepairing);
}

export function hasOwnedLiveThreadOwner(ref: string): boolean {
  return hasLiveThreadOwner(ref, watchRefCounts);
}

export function syncOwnedCacheLifetimeForeground(store: StoreApi<ThreadsStoreState>, ref: string): void {
  syncCacheLifetimeForeground(store, ref, cacheLifetimeHeld);
}

export function syncTranscriptResidencyOwners(store: StoreApi<ThreadsStoreState>, ref: string): void {
  residencyIfCreated?.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
  syncCacheLifetimeForeground(store, ref, cacheLifetimeHeld);
}

export function dropOwnedCachedPreviews(
  store: StoreApi<ThreadsStoreState>,
  removeIndex: (model: ThreadModel) => void,
  refs?: readonly string[],
): void {
  dropCachedPreviews(store, previewEntries, watchRefCounts, removeIndex, refs);
}

export function invalidateOwnedPreviewTokens(): void {
  invalidateCachedPreviewTokens(previewEntries);
}

export function hasPendingThreadHydration(ref: string): boolean {
  return pendingThreadHydrations.has(ref);
}

export function getPendingThreadHydration(ref: string): PendingThreadHydration | undefined {
  return pendingThreadHydrations.get(ref);
}

export function getPendingWatchedHydration(ref: string): PendingThreadHydration | undefined {
  return pendingWatchedHydrations.get(ref);
}

export function hasTrackedHydrationCompletion(ref: string): boolean {
  return trackedHydrationCompletions.has(ref);
}

export function resetHydrationStateForTests(): void {
  residencyIfCreated?.dispose();
  residencyIfCreated = undefined;
  currentAdmissions.clear();
  currentAppliedSequences.clear();
  currentThreadIds.clear();
  currentRefsByThreadId.clear();
  cacheLifetimeHeld.clear();
  for (const [ref, generation] of ensureGenerations) ensureGenerations.set(ref, generation + 1);
  previewEntries.clear();
  heldBackgroundOverlays.clear();
  inflightHydrates.clear();
  inflightWatchHydrates.clear();
  trackedHydrationCompletions.clear();
  trackedHydrationAttempts.clear();
  pendingThreadHydrations.clear();
  pendingWatchedHydrations.clear();
  ownedThreadHydrations.clear();
  ownedWatchedHydrations.clear();
  threadReadSequences.clear();
  clearHydrationDemands.clear();
  resolvedEscalationsByRef.clear();
  threadReadsByRef.clear();
  watchRefCounts.clear();
  watchGenerations.clear();
  watchIncludeTurns.clear();
  watchHydratedIncludeTurns.clear();
  threadsIndex.clear();
  watchedThreadsIndex.clear();
}
