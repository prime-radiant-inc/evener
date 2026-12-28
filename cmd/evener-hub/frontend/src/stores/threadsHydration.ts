// Reading a conversation snapshot: request parameters, held-snapshot choice,
// the response cut, pending-notification buffering, and the fences a read
// attempt publishes under. This module never imports threads.ts at runtime;
// the store supplies the snapshot, publication helpers and narrow callbacks.

import {
  type AnyNotification,
  type AppwireClientLike,
  acquireThreadSubscription,
  applyHistoryReadFailure,
  applyReadModel,
  applyReadResponse,
  comparePositions,
  DAEMONLESS_BOOT_GENERATION,
  ErrorTranscriptHistoryFailed,
  errorText,
  frontierFromCursor,
  historyFallback,
  hydrateThread,
  isOutlineUnsupportedError,
  isStaleCursorError,
  issueLatestWindowRead,
  isTranscriptHistoryFailedError,
  isTranscriptIndexRebuildingError,
  liveBootGeneration,
  notificationsPastRead,
  readDisposition,
  refreshHeldRows,
  resolvePendingEscalation,
  retiresBootGeneration,
  type SnapshotIdentity,
  type ThreadModel,
  type ThreadReadResponse,
  type ThreadSubscriptionLease,
  wireRejectionPayload,
  withHeldWaitingInput,
} from "@evener/appwire-client";
import { applyCacheGapRule } from "./cacheLifetime";
import { beginLocalOpening, isEntryTranscriptBackgroundOnly, settleLocalOpening } from "./entryTranscriptRoutes";
import {
  cachedModel,
  closeOutlineSession,
  commitOutlineRead,
  hasIdentityOnlyRows,
  hydrateOmittedAskUser,
  noteOutlineUnsupported,
  OUTLINE_ITEM_LIMIT,
  openCachedOutline,
  outlineBounds,
  outlineDeltaDiscarded,
  outlineProtocolEnabled,
  outlineReadParams,
  outlineReadsDisabled,
  outlineWriteFence,
  pausedOutlineSession,
  TRANSCRIPT_ITEM_PAGE_SIZE,
  waitForOutlineBase,
} from "./outlineTranscriptSync";
import { adoptSessionActivityBootGeneration } from "./sessionActivity";
import { backgroundHolds, canonicalThreadOwnerActive, foregroundHolds } from "./threadOwners";
import type { ThreadsStoreState } from "./threads";
import { encodedPayloadBytes } from "./transcriptPayloadBudget";
import type { ReceivedTranscriptUpdate } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

type HydrationStore = {
  getState(): ThreadsStoreState;
  setState(update: (state: ThreadsStoreState) => ThreadsStoreState | Partial<ThreadsStoreState>): void;
};

export interface HydrationPreviewEntry {
  count: number;
  token?: number;
  open?: ReturnType<typeof openCachedOutline>;
}

export interface HydrationReadDeps {
  store: HydrationStore;
  previewEntries: Map<string, HydrationPreviewEntry>;
  heldBackgroundOverlays: Map<string, ThreadModel["overlay"]>;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  pendingWatchedHydrations: Map<string, PendingThreadHydration>;
  threadReadSequences: Map<string, number>;
  clearHydrationDemands: Map<HydrationOwnerKind, Map<string, number>>;
  resolvedEscalationsByRef: Map<string, Set<string>>;
  threadReadsByRef: Map<string, { inFlight: number; confirmed: Set<string> }>;
  releasePendingBytes: (ref: string, bytes: number) => void;
  needsBackgroundBodyRefresh: (ref: string, model: ThreadModel | undefined) => boolean;
  isWriteSuppressed: (ref: string) => boolean;
  syncSubscription: (ref: string, client: AppwireClientLike) => ThreadSubscriptionLease | undefined;
  watchCounts: ReadonlyMap<string, number>;
  isConfirmedLive: (model: ThreadModel | undefined) => boolean;
  releaseHeldBackgroundOverlay: (ref: string) => void;
  hasDisplayableItems: (model: ThreadModel) => boolean;
  mergeCachedOutline: (
    current: ThreadModel,
    cached: ThreadModel,
    held: ThreadModel["overlay"] | undefined,
  ) => ThreadModel;
  putThreadModel: (ref: string, model: ThreadModel) => void;
  putWatchedThreadModel: (ref: string, model: ThreadModel) => void;
  hydrationOwnerGeneration: (kind: HydrationOwnerKind, ref: string) => number;
  openOwnedHydration: (kind: HydrationOwnerKind, ref: string) => void;
  markThreadDeletedIfFenced: (ref: string, err: unknown) => void;
  settleOwnedHydration: (kind: HydrationOwnerKind, ref: string, model: ThreadModel) => void;
  scheduleOwnedHydrationRetry: (kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration) => void;
}

export interface HydrationBeginDeps {
  ensureCacheLease: (ref: string) => void;
  putThreadModel: (ref: string, model: ThreadModel) => void;
  putWatchedThreadModel: (ref: string, model: ThreadModel) => void;
  normalizeBackgroundHistoryBodies: (ref: string, model: ThreadModel) => ThreadModel;
  mutationStateGenerations: ReadonlyMap<string, number>;
  pendingHydrations: Map<string, PendingThreadHydration>;
  threadReadSequences: Map<string, number>;
  trackedHydrationAttempts: Map<string, number>;
  retirePendingHydration: (
    ref: string,
    pending: PendingThreadHydration,
    pendingHydrations: Map<string, PendingThreadHydration>,
  ) => void;
}

// The identity a pending hydration accepts frames for. Both facts come from an
// authority, never from the stream: the routing is seeded from the published
// model when the read starts and re-seeded from the authoritative snapshot at
// the response cut, which is what lets a ref-less (threadId-only) frame after
// the cut be judged against the thread the snapshot actually named.
//
// threadId is therefore absent only before the cut of a hydration that had no
// published model to seed from - and in exactly that window there is no model
// at this ref for a ref-less frame to reach, and the cut discards whatever the
// buffer took anyway (pinned by "frames before the response cut leave no
// trace" in threads.test.ts). Learning an id from a buffered frame there is
// unobservable, which is why nothing does (kata j4b0).
export type PendingHydrationRouting = {
  ref: string;
  threadId?: string;
};
export type PendingTranscriptUpdate = ReceivedTranscriptUpdate;
export type PendingThreadHydration = {
  client: AppwireClientLike;
  epoch: number;
  // The ref's mutation-state generation when this read was issued. A
  // successful authoritative publication marks the read current only while
  // the generation still matches: a durable outbox change during the read
  // (a receipt, a refusal, a settle) outranks the snapshot it predates, so
  // discovery must read again.
  mutationGeneration: number;
  notifications: PendingTranscriptUpdate[];
  backgroundBytes: number;
  backgroundInvalidated?: boolean;
  routing: PendingHydrationRouting;
  // The tracked-hydration attempt that owns this pending entry (tracked
  // hydrations only): the per-ref sequence beginThreadHydration stamps from
  // trackedHydrationAttempts, which the Stop-cancellation unwind compares
  // against that map so only the ref's newest attempt may unwind.
  attempt?: number;
  // The model this hydration's latest-window read was issued against
  // (already carrying the bumped history.issuedGeneration - see
  // issuedGenerationFor), when the ref already held a v6 model. undefined for
  // a ref's very first read, or one whose held model predates v6: there is no
  // held history for issueLatestWindowRead/applyReadResponse to work from, so
  // the response goes through hydrateThread's plain-replace path instead.
  baseModel?: ThreadModel;
  // The request generation this hydration's thread/read carries
  // (ThreadReadParams.requestGeneration), echoed by the response and used to
  // discard a superseded ErrorTranscriptHistoryFailed rejection.
  requestGeneration?: number;
  // The per-ref read sequence history-requesting hydration reads stamp from
  // (threadReadSequences): pending-entry currency is per-kind, so only this
  // shared counter orders reads across the tracked and watched maps — an
  // older read of one kind cannot publish over a newer read of the other.
  // A lean watched read (no turns) neither advances it nor publishes a
  // repair-clearing verdict: it does not touch the transcript index, so it
  // has no cross-kind repair verdict to order.
  readSequence: number;
  repairingRetired?: boolean;
};
export type HydrationOwnerKind = "thread" | "watched";

// setThreadRepairing records the ref's latest latest-window read outcome for
// #4343's rebuilding status: true when the read answered the hub's
// transcriptIndexRebuilding discriminant, false when it answered anything
// else or succeeded. The rule is per-ref and per-read — the flag never
// outlives the read that set it — so the loading surface reading it stays
// honest through the whole repair-and-retry cycle, including the
// budget-exhausted transition to the history-failed diagnostic.
export function setThreadRepairing(store: HydrationStore, ref: string, repairing: boolean): void {
  store.setState((s) => {
    if (s.repairingRefs.has(ref) === repairing) return s;
    const next = new Set(s.repairingRefs);
    if (repairing) next.add(ref);
    else next.delete(ref);
    return { repairingRefs: next };
  });
}

// publishThreadRepairing is setThreadRepairing behind the same ownership fence
// publishThreadHydration and scheduleOwnedHydrationRetry use, plus what that
// fence cannot see across kinds: only the ref's CURRENT pending hydration,
// on the current client and ready epoch, whose read is the ref's newest of
// EITHER kind, may publish its repair outcome. A late resolution from an
// attempt a newer one superseded, from a lifetime its owner released (the
// releases retire its repair verdict or delete the pending entry), or from an
// older read of the other kind — still current in its own map — must not clear a flag a newer
// read set or recreate one a newer read already answered.
function publishThreadRepairing(
  store: HydrationStore,
  kind: HydrationOwnerKind,
  ref: string,
  pending: PendingThreadHydration,
  repairing: boolean,
  pendingThreadHydrations: Map<string, PendingThreadHydration>,
  pendingWatchedHydrations: Map<string, PendingThreadHydration>,
  threadReadSequences: Map<string, number>,
): void {
  const pendingHydrations = kind === "watched" ? pendingWatchedHydrations : pendingThreadHydrations;
  if (pending.repairingRetired) return;
  if (pendingHydrations.get(ref) !== pending) return;
  if (getWiredClient() !== pending.client || getReadyEpoch() !== pending.epoch) return;
  if ((threadReadSequences.get(ref) ?? 0) !== pending.readSequence) return;
  setThreadRepairing(store, ref, repairing);
}

export interface ThreadHydration {
  model: ThreadModel;
  response: ThreadReadResponse;
  heldSnapshotLength?: number;
  fixtureNotifications: ReceivedTranscriptUpdate[];
  // The source identity this read names for the ref, already filtered through
  // `liveBootGeneration`: a `daemonless` success is saved-history provenance
  // and names no source. The publication gates below adopt it, so a superseded
  // attempt's late response cannot re-adopt the daemon a replacement resync
  // already retired.
  sourceBootGeneration?: string;
}

// The two hydration lifecycles read a ref the same way and differ in these
// explicit places. A tracked read (a pane or background owner) always asks for
// turns, may run under a background AbortSignal with its own subscription
// lease, starts from the entry route's cached-unverified fence, and records a
// history failure on the entry repository. A watched read asks for turns only
// when a watcher wants them (lean watches omit them until an expanded card
// asks), has no signal, and records a history failure on the watched model.
export type HydrationRead =
  | { kind: "thread"; signal?: AbortSignal; renewsOlderCursor?: boolean }
  | { kind: "watched"; includeTurns: boolean };

// heldSnapshot lets the server answer with HistoryChanges instead of a full
// re-read when nothing outside the client's window changed (spec "Reads":
// "Later completions of held items"). Sent whenever the request carries a
// held v6 model's identity - the server decides whether the read is
// daemon-served or daemonless; the client sends what it holds either way.
function threadReadParams(
  ref: string,
  client: AppwireClientLike,
  includeTurns: boolean,
  requestGeneration?: number,
  heldSnapshot?: SnapshotIdentity,
) {
  if (outlineProtocolEnabled(client) && !outlineReadsDisabled(ref))
    return outlineReadParams(ref, includeTurns, requestGeneration, heldSnapshot);
  return {
    includeTurns,
    itemsView: "full",
    itemLimit: TRANSCRIPT_ITEM_PAGE_SIZE,
    ...(requestGeneration !== undefined ? { requestGeneration } : {}),
    ...(heldSnapshot !== undefined && !outlineReadsDisabled(ref) ? { heldSnapshot } : {}),
  } as const;
}

// The heldSnapshot a pending hydration's thread/read carries: the base
// model's held history identity, when it has one with a recorded
// incarnation (a v6 model that has completed at least one latest-window
// read).
function heldSnapshotFor(baseModel: ThreadModel | undefined): SnapshotIdentity | undefined {
  const history = baseModel?.history;
  return history?.incarnation === undefined ? undefined : { incarnation: history.incarnation, length: history.length };
}

// A held snapshot whose length the kept update log no longer reaches (spec's
// "Below-floor update-log requests" follow-up) cannot be answered with the
// window alone - held items outside it may have changed with no way to tell
// - so the hub rejects it with TranscriptItemCursorStale rather than
// silently merging a bare window. shouldRetryWithoutHeldSnapshot, called
// from a thread/read catch block that already has `held` and `err` in
// scope, reports whether that is what happened and the caller should retry
// once with no held snapshot (for a full latest-window replacement). Both
// call sites inline that retry in their own nested try/catch (rather than
// wrapping transcript history recovery in the membership helper). The
// hydration owner retains all history and response-cut ordering authority.
function shouldRetryWithoutHeldSnapshot(held: SnapshotIdentity | undefined, err: unknown): boolean {
  return held !== undefined && isStaleCursorError(err);
}

export function adoptThreadSourceBootGeneration(
  client: AppwireClientLike,
  ref: string,
  bootGeneration: string | undefined,
  heldBootGeneration: string | undefined,
): void {
  if (retiresBootGeneration(heldBootGeneration, bootGeneration)) return;
  adoptSessionActivityBootGeneration(client, ref, bootGeneration);
}

export function hydrationAttemptOwnsRef(
  ref: string,
  pending: PendingThreadHydration,
  tracked: boolean,
  pendingThreadHydrations: Map<string, PendingThreadHydration>,
  pendingWatchedHydrations: Map<string, PendingThreadHydration>,
  threadReadSequences: Map<string, number>,
): boolean {
  if (pending.client !== getWiredClient() || pending.epoch !== getReadyEpoch()) return false;
  if ((threadReadSequences.get(ref) ?? 0) !== pending.readSequence) return false;
  if (!tracked) return pendingWatchedHydrations.get(ref) === pending;
  return pendingThreadHydrations.get(ref) === pending && canonicalThreadOwnerActive(ref);
}

function readErrorBootGeneration(err: unknown): string | undefined {
  const attested =
    wireRejectionPayload(err, ErrorTranscriptHistoryFailed, "absenceAttested", (value) => value === true) === true;
  return wireRejectionPayload(err, ErrorTranscriptHistoryFailed, "bootGeneration", (value) => {
    if (typeof value !== "string") return undefined;
    if (value === DAEMONLESS_BOOT_GENERATION && !attested) return undefined;
    return value;
  });
}

export async function readThreadHydration(
  client: AppwireClientLike,
  ref: string,
  now: number,
  pending: PendingThreadHydration,
  read: HydrationRead,
  deps: HydrationReadDeps,
): Promise<ThreadHydration> {
  const tracked = read.kind === "thread";
  const signal = tracked ? read.signal : undefined;
  const includeTurns = tracked || read.includeTurns;
  // Ownership without this attempt's pending marker: the commit re-checks it
  // after a deferred lookup, when the attempt may already be retired.
  const ownsRef = (): boolean => (tracked ? canonicalThreadOwnerActive(ref) : (deps.watchCounts.get(ref) ?? 0) > 0);
  const stillOwned = (): boolean =>
    pending.client === getWiredClient() &&
    pending.epoch === getReadyEpoch() &&
    (tracked
      ? deps.pendingThreadHydrations.get(ref) === pending
      : deps.pendingWatchedHydrations.get(ref) === pending) &&
    ownsRef();
  let response: ThreadReadResponse;
  // A cached display is never a source baseline: the outline open below either
  // produces a fence-verified held snapshot or nothing at all.
  // A tracked refresh over a pruned or background-normalized display keeps its
  // base model for a terminal-failure diagnostic but must not continue that
  // history.
  const refreshDiscardsBase = tracked && deps.needsBackgroundBodyRefresh(ref, pending.baseModel);
  const invalidated = pending.baseModel?.history?.invalidatedAtGeneration;
  let discardHeldHistory =
    refreshDiscardsBase || (invalidated !== undefined && (pending.requestGeneration ?? 0) <= invalidated);
  const unconfirmedPreview = pending.baseModel !== undefined && !deps.isConfirmedLive(pending.baseModel);
  if (unconfirmedPreview && (!outlineProtocolEnabled(client) || outlineReadsDisabled(ref))) {
    discardHeldHistory = true;
    closeOutlineSession(ref);
  }
  const ownerLease = deps.syncSubscription(ref, client);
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
    deps.releaseHeldBackgroundOverlay(ref);
  };
  const applyCachedOpen = (opened: Awaited<ReturnType<typeof openCachedOutline>>): void => {
    openedOutline = opened;
    const cached = opened?.model;
    if (!opened || cached === undefined || !stillOwned()) return;
    const state = deps.store.getState();
    if (state.deletedRefs.has(ref) || deps.isWriteSuppressed(ref)) return;
    const current = state.threads.get(ref);
    if (current !== displayedPreview) return;
    if (hasIdentityOnlyRows(cached)) {
      // A poisoned row is not a baseline: an empty delta would preserve its
      // holes. Keep its session and fence so this read's commit replaces the
      // bad row, and its model only as the terminal-failure base.
      poisonedOutline = true;
      discardHeldHistory = true;
      if (pending.baseModel === undefined) pending.baseModel = cached;
      if (!deps.hasDisplayableItems(cached)) return;
    }
    let restored = cached;
    if (current !== undefined && !unconfirmedPreview) {
      if (!hasIdentityOnlyRows(current)) return;
      const currentIncarnation = current.history?.incarnation;
      const cachedIncarnation = cached.history?.incarnation;
      if (
        currentIncarnation !== undefined &&
        cachedIncarnation !== undefined &&
        currentIncarnation !== cachedIncarnation
      ) {
        return;
      }
      const heldOverlay = deps.heldBackgroundOverlays.get(ref);
      deps.heldBackgroundOverlays.delete(ref);
      restored = deps.mergeCachedOutline(current, cached, heldOverlay);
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
    } else if (!outlineReadsDisabled(ref) && !deps.isWriteSuppressed(ref)) {
      const entry = tracked ? deps.previewEntries.get(ref) : undefined;
      const preview = entry?.token === undefined ? undefined : entry.open;
      if (entry) {
        entry.token = undefined;
        entry.open = undefined;
        if (!entry.count) deps.previewEntries.delete(ref);
      }
      if (tracked && ownsRef()) openingToken = beginLocalOpening(ref);
      displayedPreview = deps.store.getState().threads.get(ref);
      const canPreviewLate = () =>
        tracked &&
        waitingForAnswer &&
        !signal?.aborted &&
        displayedPreview === undefined &&
        pending.baseModel === undefined &&
        !deps.store.getState().threads.has(ref) &&
        hydrationAttemptOwnsRef(
          ref,
          pending,
          tracked,
          deps.pendingThreadHydrations,
          deps.pendingWatchedHydrations,
          deps.threadReadSequences,
        ) &&
        !outlineReadsDisabled(ref);
      const stillValid = () =>
        (choosingBase ? stillOwned() : canPreviewLate()) &&
        !deps.store.getState().deletedRefs.has(ref) &&
        !deps.isWriteSuppressed(ref);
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
              if (!late?.model || !stillValid() || !deps.hasDisplayableItems(late.model)) return;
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
  const canIssue = () => !signal?.aborted && stillOwned() && !deps.store.getState().deletedRefs.has(ref);
  let params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, held);
  try {
    if (!canIssue()) {
      // Clear retires a lookup synchronously and re-arms it at commit or abort.
      // Keep its mounted waiters on that owner rather than issuing a retry.
      if (
        deps.clearHydrationDemands.get(read.kind)?.get(ref) === deps.hydrationOwnerGeneration(read.kind, ref) &&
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
        deps.resolvedEscalationsByRef,
        deps.threadReadsByRef,
        deps.pendingThreadHydrations,
        deps.pendingWatchedHydrations,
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
        deps.resolvedEscalationsByRef,
        deps.threadReadsByRef,
        deps.pendingThreadHydrations,
        deps.pendingWatchedHydrations,
      );
      discardHeldHistory = true;
    }
  } catch (err) {
    if (signal?.aborted) throw err;
    // thread/read is answered from the daemon's in-memory snapshot, so a
    // rejection here is a transport failure, not a slow file read and not a
    // lost claim. Ask this ref's owner generation to read again.
    deps.markThreadDeletedIfFenced(ref, err);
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
        deps.store,
        read.kind,
        ref,
        pending,
        isTranscriptIndexRebuildingError(err),
        deps.pendingThreadHydrations,
        deps.pendingWatchedHydrations,
        deps.threadReadSequences,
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
      const state = deps.store.getState();
      if (
        hydrationAttemptOwnsRef(
          ref,
          pending,
          tracked,
          deps.pendingThreadHydrations,
          deps.pendingWatchedHydrations,
          deps.threadReadSequences,
        ) &&
        !state.deletedRefs.has(ref) &&
        !deps.isWriteSuppressed(ref)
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
        deps.pendingThreadHydrations,
        deps.pendingWatchedHydrations,
        deps.threadReadSequences,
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
      const pendingHydrations = tracked ? deps.pendingThreadHydrations : deps.pendingWatchedHydrations;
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
    params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, heldSnapshotFor(pending.baseModel));
    response = await readThreadForgettingConfirmed(
      ref,
      ownerLease,
      params,
      deps.resolvedEscalationsByRef,
      deps.threadReadsByRef,
      deps.pendingThreadHydrations,
      deps.pendingWatchedHydrations,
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
      deps.resolvedEscalationsByRef,
      deps.threadReadsByRef,
      deps.pendingThreadHydrations,
      deps.pendingWatchedHydrations,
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
      deps.store,
      read.kind,
      ref,
      pending,
      false,
      deps.pendingThreadHydrations,
      deps.pendingWatchedHydrations,
      deps.threadReadSequences,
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
    (!discardHeldHistory || preserveFallback) && (!paintedPreview || response.deltaOnly) && base?.history !== undefined
      ? tracked && !preserveFallback
        ? applyCacheGapRule(
            ref,
            base,
            response,
            now,
            deps.store.getState().cacheLifetimes.get(ref),
            deps.store.getState().threads.get(ref),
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
  const cutModel = withoutResolvedEscalations(ref, pending, model, deps.resolvedEscalationsByRef);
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
      stillValid: () => ownsRef() && !deps.store.getState().deletedRefs.has(ref) && !deps.isWriteSuppressed(ref),
    });
  }
  applyHydrationResponseCut(pending, ref, cutModel, deps.releasePendingBytes);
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

function forgetConfirmedEscalations(
  ref: string,
  resolvedEscalationsByRef: Map<string, Set<string>>,
  threadReadsByRef: Map<string, { inFlight: number; confirmed: Set<string> }>,
  pendingThreadHydrations: Map<string, PendingThreadHydration>,
  pendingWatchedHydrations: Map<string, PendingThreadHydration>,
): void {
  const reads = threadReadsByRef.get(ref);
  if (!reads || reads.inFlight > 0 || pendingThreadHydrations.has(ref) || pendingWatchedHydrations.has(ref)) return;
  for (const escalationId of reads.confirmed) resolvedEscalationsByRef.get(ref)?.delete(escalationId);
  threadReadsByRef.delete(ref);
}

function readThreadForgettingConfirmed(
  ref: string,
  lease: ThreadSubscriptionLease,
  params: Parameters<ThreadSubscriptionLease["read"]>[0],
  resolvedEscalationsByRef: Map<string, Set<string>>,
  threadReadsByRef: Map<string, { inFlight: number; confirmed: Set<string> }>,
  pendingThreadHydrations: Map<string, PendingThreadHydration>,
  pendingWatchedHydrations: Map<string, PendingThreadHydration>,
): ReturnType<ThreadSubscriptionLease["read"]> {
  const resolvedAtIssue = [...(resolvedEscalationsByRef.get(ref) ?? [])];
  const reads = threadReadsByRef.get(ref) ?? { inFlight: 0, confirmed: new Set<string>() };
  threadReadsByRef.set(ref, reads);
  reads.inFlight += 1;
  const settle = () => {
    reads.inFlight -= 1;
    forgetConfirmedEscalations(
      ref,
      resolvedEscalationsByRef,
      threadReadsByRef,
      pendingThreadHydrations,
      pendingWatchedHydrations,
    );
  };
  return lease.read(params).then(
    (response) => {
      const evener = response.thread.evener;
      const advertised = evener?.pendingEscalations ?? [];
      if (evener?.mutationStateAuthoritative === true) {
        const advertisedIds = new Set(advertised.map((e) => e.escalationId));
        for (const escalationId of resolvedAtIssue)
          if (!advertisedIds.has(escalationId)) reads.confirmed.add(escalationId);
      }
      const resolved = resolvedEscalationsByRef.get(ref);
      const kept = resolved ? advertised.filter((e) => !resolved.has(e.escalationId)) : advertised;
      settle();
      if (!evener || kept.length === advertised.length) return response;
      return { ...response, thread: { ...response.thread, evener: { ...evener, pendingEscalations: kept } } };
    },
    (error) => {
      settle();
      throw error;
    },
  );
}

function withoutResolvedEscalations(
  ref: string,
  pending: PendingThreadHydration,
  model: ThreadModel,
  resolvedEscalationsByRef: Map<string, Set<string>>,
): ThreadModel {
  // A discarded response is the base model itself (isDiscardedReadResult).
  if (model === pending.baseModel) return model;
  let kept = model;
  for (const escalationId of resolvedEscalationsByRef.get(ref) ?? []) {
    kept = resolvePendingEscalation(kept, escalationId);
  }
  return kept;
}

function applyHydrationResponseCut(
  pending: PendingThreadHydration,
  ref: string,
  model: ThreadModel,
  releasePendingBytes: (ref: string, bytes: number) => void,
): void {
  // What the source sent before the response is represented by this model,
  // except a resolved escalation (see withoutResolvedEscalations). A hub that
  // forwards the read can deliver later notifications ahead of the response:
  // those stay. Notifications delivered after the response enter the buffer
  // later, and all of them remain ordered for replay.
  const later = new Set(
    notificationsPastRead(
      model,
      pending.notifications.map((update) => update.notification),
    ),
  );
  pending.notifications = pending.notifications.filter((update) => later.has(update.notification));
  const laterBytes = pending.notifications.reduce((bytes, update) => bytes + update.bytes, 0);
  releasePendingHydrationBytes(ref, pending, laterBytes, releasePendingBytes);
  pending.routing = pendingHydrationRouting(ref, model);
}

// An answer of whole rows names only its window, so an update held back for it
// is the only word on a held row outside that window. An outline answer names
// every change since the held snapshot, or replaces the window.
function withHeldBackRows(model: ThreadModel, ref: string, pending: PendingThreadHydration): ThreadModel {
  if (outlineProtocolEnabled(pending.client) && !outlineReadsDisabled(ref)) return model;
  return refreshHeldRows(
    model,
    pending.notifications.map((update) => update.notification),
  );
}

// The page's own model takes the rows of a read that ends without an answer. An
// offscreen conversation keeps no bodies, as with a live update.
export function shownWithHeldBackRows(
  model: ThreadModel,
  ref: string,
  pending: PendingThreadHydration,
  normalizeBackgroundHistoryBodies: (ref: string, model: ThreadModel) => ThreadModel,
): ThreadModel {
  const refreshed = withHeldBackRows(model, ref, pending);
  return refreshed !== model && isEntryTranscriptBackgroundOnly(ref)
    ? normalizeBackgroundHistoryBodies(ref, refreshed)
    : refreshed;
}

function releasePendingHydrationBytes(
  ref: string,
  pending: PendingThreadHydration,
  keep: number,
  releasePendingBytes: (ref: string, bytes: number) => void,
): void {
  const released = pending.backgroundBytes - keep;
  if (released <= 0) return;
  releasePendingBytes(ref, released);
  pending.backgroundBytes = keep;
}

export type PendingHydrationRetirementForTests = (retirement: {
  ref: string;
  retainedNotificationCount: number;
  hadBaseModel: boolean;
  notificationCount: number;
  hasBaseModel: boolean;
}) => void;

let pendingHydrationRetirementForTests: PendingHydrationRetirementForTests | undefined;

export function setPendingHydrationRetirementObserver(
  observer: PendingHydrationRetirementForTests | undefined,
): () => void {
  const previous = pendingHydrationRetirementForTests;
  pendingHydrationRetirementForTests = observer;
  return () => {
    pendingHydrationRetirementForTests = previous;
  };
}

export function retirePendingHydration(
  ref: string,
  pending: PendingThreadHydration,
  pendingHydrations: Map<string, PendingThreadHydration>,
  releasePendingBytes: (ref: string, bytes: number) => void,
  resolvedEscalationsByRef: Map<string, Set<string>>,
  threadReadsByRef: Map<string, { inFlight: number; confirmed: Set<string> }>,
  pendingThreadHydrations: Map<string, PendingThreadHydration>,
  pendingWatchedHydrations: Map<string, PendingThreadHydration>,
): void {
  const isCurrent = pendingHydrations.get(ref) === pending;
  if (!isCurrent && pending.backgroundBytes <= 0 && pending.notifications.length === 0 && !pending.baseModel) return;
  const retainedNotificationCount = pending.notifications.length;
  const hadBaseModel = pending.baseModel !== undefined;
  pending.notifications = [];
  pending.baseModel = undefined;
  releasePendingHydrationBytes(ref, pending, 0, releasePendingBytes);
  if (isCurrent) pendingHydrations.delete(ref);
  forgetConfirmedEscalations(
    ref,
    resolvedEscalationsByRef,
    threadReadsByRef,
    pendingThreadHydrations,
    pendingWatchedHydrations,
  );
  pendingHydrationRetirementForTests?.({
    ref,
    retainedNotificationCount,
    hadBaseModel,
    notificationCount: pending.notifications.length,
    hasBaseModel: pending.baseModel !== undefined,
  });
}

// Buffering is decided by IDENTITY alone, the same rule applyToMap follows for
// live delivery: where a frame lands inside a model is the reducer's call, not
// this buffer's. turn/completed used to additionally need the routing's active
// turn to match, and the cost was the same as it was in the live router — a
// no-active-turn announcement carries a synthetic turn that is never anyone's
// active turn, so the gate dropped it, and a frame this buffer refuses is
// dropped outright: handleNotification also withholds it from the stale
// published model while the hydration is pending.
export function notificationRef(n: AnyNotification): string | undefined {
  const params = n.params as { ref?: unknown };
  return typeof params.ref === "string" ? params.ref : undefined;
}

function notificationThreadId(n: AnyNotification): string | undefined {
  const params = n.params as { threadId?: unknown };
  return typeof params.threadId === "string" ? params.threadId : undefined;
}

export function targetsPendingHydration(n: AnyNotification, pending: PendingThreadHydration): boolean {
  const routing = pending.routing;
  const ref = notificationRef(n);
  const threadId = notificationThreadId(n);
  if (ref !== undefined) {
    if (ref !== routing.ref) return false;
    if (n.method === "evener/jobs/treeUpdated") return true;
    // A ref-targeted frame is authoritative for the requested subscription,
    // but once that subscription has also taught us its thread id, a
    // contradictory id is a different thread and must not enter this buffer.
    if (threadId !== undefined && routing.threadId !== undefined && threadId !== routing.threadId) return false;
    return true;
  }
  return threadId !== undefined && threadId === routing.threadId;
}

function pendingHydrationRouting(ref: string, model: ThreadModel | undefined): PendingHydrationRouting {
  return { ref, threadId: model?.threadId };
}

// Collects the refs a notification must skip in applyToMap because a pending
// hydration owns them for this frame — either the frame targets the pending
// record's own routing (so it is buffered for replay onto the eventual
// snapshot) or it is a contradictory ref-targeted frame: it belongs to this
// subscription's identity space, but its thread identity is unsafe to replay
// onto the stale model, so it is dropped. Only called when the pending map is
// non-empty (handleNotification guards), so the steady state allocates
// nothing for this.
export function collectPendingRefs(
  pendingHydrations: Map<string, PendingThreadHydration>,
  kind: HydrationOwnerKind,
  n: AnyNotification,
  refs: Set<string>,
  targetedRefs: Set<string> | undefined,
  currentAppliedSequences: Map<string, number>,
  reservePending: (ref: string, bytes: number) => boolean,
  scheduleRetry: (kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration) => void,
): void {
  const ref = notificationRef(n);
  for (const [pendingRef, pending] of pendingHydrations) {
    if (targetsPendingHydration(n, pending)) {
      bufferPendingNotification(pendingRef, pending, n, kind, currentAppliedSequences, reservePending, scheduleRetry);
      // Admission may retire this read. It no longer retains the frame or
      // owns a future publication, so it must not withhold the store fold.
      if (pendingHydrations.get(pendingRef) !== pending) continue;
      refs.add(pendingRef);
      targetedRefs?.add(pendingRef);
    } else if (ref === pendingRef) {
      refs.add(pendingRef);
    }
  }
}

// Records a new latest-window read against a v6 model's held history
// (issueLatestWindowRead), synchronously - before the request goes out - so
// two reads issued back to back (a targeted resync racing an initial read,
// say) get strictly increasing generations and the held model reflects the
// newer one immediately. A model with no history (not yet v6, or the ref's
// very first read) gets no generation: applyReadResponse has nothing to
// discard against, and hydrateThread's plain-replace path is what applies
// its response.
function issuedGenerationFor(model: ThreadModel | undefined): {
  baseModel: ThreadModel | undefined;
  requestGeneration: number | undefined;
} {
  if (!model?.history) return { baseModel: model, requestGeneration: undefined };
  const { model: bumped, requestGeneration } = issueLatestWindowRead(model);
  return { baseModel: bumped, requestGeneration };
}

// applyReadResponse (reducer.ts) discarded a hydration's response - it
// answered a request generation a later one already superseded (readDisposition
// "discard") - by returning the base model itself. The held model already
// reflects the newer read; publishing this response, or reconciling mutations
// against it, would overwrite that with older state.
export function isDiscardedReadResult(pending: PendingThreadHydration, model: ThreadModel): boolean {
  return pending.baseModel !== undefined && model === pending.baseModel;
}

export function beginThreadHydration(
  ref: string,
  client: AppwireClientLike,
  model: ThreadModel | undefined,
  epoch: number,
  deps: HydrationBeginDeps,
): PendingThreadHydration {
  // Restored mutations hydrate pinned refs without an ensureThread claim.
  // Capture their lifetime before any base publishes or read starts, so a
  // clear during hydration suppresses them through their final release too.
  deps.ensureCacheLease(ref);
  const attempt = (deps.trackedHydrationAttempts.get(ref) ?? 0) + 1;
  deps.trackedHydrationAttempts.set(ref, attempt);
  const previousPending = deps.pendingHydrations.get(ref);
  const held =
    model && previousPending
      ? shownWithHeldBackRows(model, ref, previousPending, deps.normalizeBackgroundHistoryBodies)
      : model;
  if (previousPending) deps.retirePendingHydration(ref, previousPending, deps.pendingHydrations);
  const readSequence = (deps.threadReadSequences.get(ref) ?? 0) + 1;
  deps.threadReadSequences.set(ref, readSequence);
  const { baseModel, requestGeneration } = issuedGenerationFor(held);
  if (baseModel && baseModel !== model) deps.putThreadModel(ref, baseModel);
  const pending = {
    client,
    epoch,
    mutationGeneration: deps.mutationStateGenerations.get(ref) ?? 0,
    notifications: [],
    backgroundBytes: 0,
    routing: pendingHydrationRouting(ref, baseModel ?? model),
    attempt,
    baseModel,
    requestGeneration,
    readSequence,
  };
  deps.pendingHydrations.set(ref, pending);
  return pending;
}

export function beginWatchedHydration(
  ref: string,
  client: AppwireClientLike,
  model: ThreadModel | undefined,
  epoch: number,
  includeTurns: boolean,
  deps: HydrationBeginDeps,
): PendingThreadHydration {
  const previousPending = deps.pendingHydrations.get(ref);
  const held =
    model && previousPending
      ? shownWithHeldBackRows(model, ref, previousPending, deps.normalizeBackgroundHistoryBodies)
      : model;
  if (previousPending) deps.retirePendingHydration(ref, previousPending, deps.pendingHydrations);
  // Only a history-requesting read orders the repair-status sequence: a
  // lean watch the hub can answer without touching the transcript index
  // must not advance the shared counter out from under a tracked read's
  // still-pending publication — the fence would drop the tracked read's
  // own verdict. The lean read carries the current value instead, which
  // satisfies the fence for the one verdict it did observe itself: its
  // catch-path rebuilding answer.
  let readSequence: number;
  if (includeTurns) {
    readSequence = (deps.threadReadSequences.get(ref) ?? 0) + 1;
    deps.threadReadSequences.set(ref, readSequence);
  } else {
    readSequence = deps.threadReadSequences.get(ref) ?? 0;
  }
  const { baseModel, requestGeneration } = issuedGenerationFor(held);
  if (baseModel && baseModel !== model) deps.putWatchedThreadModel(ref, baseModel);
  const pending = {
    client,
    epoch,
    mutationGeneration: deps.mutationStateGenerations.get(ref) ?? 0,
    notifications: [],
    backgroundBytes: 0,
    routing: pendingHydrationRouting(ref, baseModel ?? model),
    baseModel,
    requestGeneration,
    readSequence,
  };
  deps.pendingHydrations.set(ref, pending);
  return pending;
}

function bufferPendingNotification(
  ref: string,
  pending: PendingThreadHydration,
  notification: AnyNotification,
  kind: HydrationOwnerKind,
  currentAppliedSequences: Map<string, number>,
  reservePending: (ref: string, bytes: number) => boolean,
  scheduleRetry: (kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration) => void,
): void {
  const sequence = (currentAppliedSequences.get(ref) ?? 0) + 1;
  const update: PendingTranscriptUpdate = {
    sequence,
    now: Date.now(),
    notification,
    bytes: encodedPayloadBytes(notification),
  };
  if (backgroundHolds(ref) > 0) {
    if (!reservePending(ref, update.bytes)) {
      // The claim cannot retain the frame: arm paced replacement while the
      // pending claim still exists. This never frees the issued request's slot
      // before it settles.
      scheduleRetry(kind, ref, pending);
      return;
    }
    pending.backgroundBytes += update.bytes;
  }
  currentAppliedSequences.set(ref, sequence);
  pending.notifications.push(update);
}
