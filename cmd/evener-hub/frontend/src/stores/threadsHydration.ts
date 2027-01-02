// Reading a conversation snapshot: request parameters, held-snapshot choice,
// the response cut, pending-notification buffering, and the fences a read
// attempt publishes under. The store begins each attempt and runs the read.

import {
  type AnyNotification,
  type AppwireClientLike,
  DAEMONLESS_BOOT_GENERATION,
  ErrorTranscriptHistoryFailed,
  isStaleCursorError,
  issueLatestWindowRead,
  notificationsPastRead,
  refreshHeldRows,
  resolvePendingEscalation,
  retiresBootGeneration,
  type SnapshotIdentity,
  type ThreadModel,
  type ThreadReadResponse,
  type ThreadSubscriptionLease,
  wireRejectionPayload,
} from "@evener/appwire-client";
import { isEntryTranscriptBackgroundOnly } from "./entryTranscriptRoutes";
import {
  outlineProtocolEnabled,
  outlineReadParams,
  outlineReadsDisabled,
  TRANSCRIPT_ITEM_PAGE_SIZE,
} from "./outlineTranscriptSync";
import { adoptSessionActivityBootGeneration } from "./sessionActivity";
import { backgroundHolds, canonicalThreadOwnerActive } from "./threadOwners";
import type { ThreadsStoreState } from "./threadsTypes";
import { encodedPayloadBytes } from "./transcriptPayloadBudget";
import type { ReceivedTranscriptUpdate } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

type HydrationStore = {
  getState(): ThreadsStoreState;
  setState(update: (state: ThreadsStoreState) => ThreadsStoreState | Partial<ThreadsStoreState>): void;
};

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
export function publishThreadRepairing(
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
export function threadReadParams(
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
export function heldSnapshotFor(baseModel: ThreadModel | undefined): SnapshotIdentity | undefined {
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
export function shouldRetryWithoutHeldSnapshot(held: SnapshotIdentity | undefined, err: unknown): boolean {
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

export function readErrorBootGeneration(err: unknown): string | undefined {
  const attested =
    wireRejectionPayload(err, ErrorTranscriptHistoryFailed, "absenceAttested", (value) => value === true) === true;
  return wireRejectionPayload(err, ErrorTranscriptHistoryFailed, "bootGeneration", (value) => {
    if (typeof value !== "string") return undefined;
    if (value === DAEMONLESS_BOOT_GENERATION && !attested) return undefined;
    return value;
  });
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

export function readThreadForgettingConfirmed(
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

export function withoutResolvedEscalations(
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

export function applyHydrationResponseCut(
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
export function withHeldBackRows(model: ThreadModel, ref: string, pending: PendingThreadHydration): ThreadModel {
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

export function pendingHydrationRouting(ref: string, model: ThreadModel | undefined): PendingHydrationRouting {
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
export function issuedGenerationFor(model: ThreadModel | undefined): {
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
