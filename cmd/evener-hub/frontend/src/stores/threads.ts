// threads.ts tracks the ThreadModel for every ref currently open in a pane,
// refcounted across panes sharing the same ref, and routes live wire
// notifications into the reducer for whichever tracked model(s) they target.
// It rides the single AppwireClientLike connection.ts wires via
// connectionStore.getState().connect(client) — this store has no
// connect() of its own — and reactively re-attaches its onNotification/onReady
// handlers to whatever client connectionStore currently holds, via a
// connectionStore.subscribe() wired at module load (see rewireClient).

import type {
  AppwireClientLike,
  CurrentTranscriptAdmission,
  MethodName,
  MethodTypes,
  ModelListResponse,
  ThreadModel,
} from "@evener/appwire-client";
import {
  ClientNotReadyError,
  invalidateHistory,
  pruneBackgroundHistoryBodies,
  retireThreadSubscriptions,
  UnansweredForks,
  wireThreadSubscriptions,
} from "@evener/appwire-client";
import { canRemoveQueuedMessage } from "@evener/appwire-client/state/mutation";
import { useEffect, useMemo, useSyncExternalStore } from "react";
import { useStore } from "zustand";
import { useShallow } from "zustand/react/shallow";
import { createStore } from "zustand/vanilla";
import type { BodyHydrator } from "./bodyHydrator";
import { attachCacheChannel, resetCacheLifetimeForTests } from "./cacheLifetime";
import { connectedClientPort, connectionStore } from "./connection";
import { installEntryRouteHost, resetEntryTranscriptRoutesForTests } from "./entryTranscriptRoutes";
import { resetHumanNoteDrafts } from "./humanNoteDrafts";
import type { MutationOutboxOptions, MutationOutboxRecord } from "./mutationOutbox";
import type { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import {
  outlineHydratorFor,
  resetOutlineTranscriptSyncForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import { createReadyGenerationCallback } from "./readyGenerationCallback";
import { ShardedMap, shardedMap } from "./shardedMap";
import { resetTasksPanelStoreForTests } from "./tasksPanel";
import {
  backgroundHeldRefs,
  backgroundLeaseSequence,
  canonicalThreadOwnerActive,
  clearFinalReleaseOwner,
  foregroundHolds,
  holdBackground,
  isFinalReleaseOwner,
  isMutationPinned,
  mutationPinnedRefs,
  nextBackgroundLeaseSequence,
  ownerGeneration,
  releaseBackground,
  resetThreadOwnersForTests,
  setFinalReleaseOwner,
} from "./threadOwners";
import { createThreadsCache } from "./threadsCache";
import {
  beginCanonicalThreadClaim,
  displayConfirmedLive,
  pinMutationRef,
  releaseCacheLifetime,
  releaseThreadSubscriptions,
  retireCanonicalThreadIfUnowned,
  syncThreadSubscription,
} from "./threadsClaims";
import { createConsumedQueue, tellsSessionState } from "./threadsConsumedQueue";
import { mapConflict } from "./threadsErrors";
import {
  type HydrationOwnerKind,
  isDiscardedReadResult,
  type PendingHydrationRetirementForTests,
  type PendingThreadHydration,
  setPendingHydrationRetirementObserver,
  setThreadRepairing,
  shownWithHeldBackRows,
} from "./threadsHydration";
import { createThreadsHydrationPublish } from "./threadsHydrationPublish";
import {
  createThreadsHydrationRead,
  modelCatalogUpdatedHost,
  olderItemsParams,
  outlineWritesSuppressed as outlineWritesSuppressedForStore,
  savedFallbackPageParams,
} from "./threadsHydrationRead";
import { createThreadsNotifications } from "./threadsNotifications";
import {
  newThreadModelIndex,
  normalizeBackgroundHistoryBodies,
  putThreadModels as putThreadModelsInPeer,
  removeThreadModelIndex,
} from "./threadsPublication";
import { retryFailedAcceptedCopyReplay, runAcceptedCopyReplay, unwindStopCanceledRefresh } from "./threadsResync";
import {
  type MutationRuntime,
  type OutboxWriteDeps,
  trackedThreadModel as trackedThreadModelInPeer,
} from "./threadsSend";
import type {
  BackgroundThreadLease,
  HydrationIntent,
  MutationPersistenceListener,
  OwnedHydration,
  PreviewEntry,
  RecordedElsewhereListener,
  ThreadsStoreState,
  UnsentMessageListener,
} from "./threadsTypes";
import type { ReceivedTranscriptUpdate, TranscriptResidency, TranscriptResidencySnapshot } from "./transcriptResidency";
import {
  advanceReadyEpoch,
  getReadyEpoch,
  getWiredClient,
  resetWiredClientForTests,
  setWiredClient,
  watchReadyGenerationRetirement,
} from "./wiredClient";

export { modelCatalogUpdatedHost } from "./threadsHydrationRead";
export type {
  BackgroundThreadLease,
  ComposerMutationRoute,
  DirectSendAdmission,
  ForkFromTurnOptions,
  InputAttachment,
  MutationPersistenceSnapshot,
  PromoteDisplayInput,
  RecordedElsewhereChange,
  ThreadsStoreState,
} from "./threadsTypes";

import { createThreadControlActions } from "./threadsControlActions";
import { createThreadsEnqueue } from "./threadsEnqueue";
import { createThreadLifecycleActions } from "./threadsLifecycleActions";
import { createThreadsOutboxRuntime } from "./threadsOutboxRuntime";
import { createThreadsRecovery } from "./threadsRecovery";
import { createThreadsResumeStop } from "./threadsResumeStop";

const cacheLifetimeHeld = new Map<string, boolean>();
// A generation changes whenever the last real pane releases and a new pane
// claims the ref. An ensure that fails after its pane lifecycle was retired
// must not roll back a replacement lifecycle's claim.
const ensureGenerations = new Map<string, number>();
// Pre-ready cache previews are refcounted independently of foreground holds so
// a pane mounted before readiness paints cached rows without owning the thread.
const previewEntries = new Map<string, PreviewEntry>();
// A fresh foreground lifetime over a background-pruned display withholds that
// display's overlay until the durable outline restores its recorded bodies. The
// historical notice must never be the only content painted for an opening, so
// the pruned notice-only projection is held here across the cache lookup.
const heldBackgroundOverlays = new Map<string, ThreadModel["overlay"]>();
// A generation changes at every local goal request and every accepted goal
// authority (a matching notification or full hydration). A request response may
// publish its derived local state only while its generation is still current, so
// neither a later request nor accepted authoritative state that arrived during
// the await can be overwritten by that delayed response. This is independent of
// producer age: an older producer that sends no goal notification leaves the
// request generation current and keeps the existing immediate local commit
// behavior.
const goalUpdateGenerations = new Map<string, number>();

function invalidateGoalResponseFallback(ref: string): void {
  goalUpdateGenerations.set(ref, (goalUpdateGenerations.get(ref) ?? 0) + 1);
}

function retireCanonicalHydrationOwnership(ref: string): void {
  retireOwnedHydration("thread", ref);
  // The final cache drain retains the model, subscription and pending payload,
  // not the departed owner's repair verdict. Fence that verdict separately so
  // even a reacquisition cannot let this read publish a late repairing status.
  const pending = pendingThreadHydrations.get(ref);
  if (pending) pending.repairingRetired = true;
}

function hydrationIntentFor(ref: string): HydrationIntent {
  return foregroundHolds(ref) > 0 || isMutationPinned(ref) ? "foreground" : "background";
}
// A generation changes at every local human-note request and every accepted
// notes authority (a matching evener/notes/updated or full hydration). Same
// contract as goalUpdateGenerations above: a notes/human/set response may
// publish its derived local state only while its generation is still current,
// so neither a later request nor accepted authoritative state that arrived
// during the await can be overwritten by that delayed response. Per-verb,
// not shared with urls: the two verbs write disjoint fields (humanNote vs
// sessionUrls), and a urls/updated push carries no note state — sharing one
// generation would drop a note commit on an unrelated URL removal.
// Durable ordering survives hydration: an older retry must not displace a
// newer queued note even when both share the current authority generation.
const notesLatestIntentSequences = new Map<string, number>();
const notesUpdateGenerations = new Map<string, number>();

function invalidateNotesResponseFallback(ref: string): void {
  notesUpdateGenerations.set(ref, (notesUpdateGenerations.get(ref) ?? 0) + 1);
}
// A ref's in-flight hydration read with the client and ready epoch it was
// issued under, so a waiter can tell a failure on the current connection from
// one that outlived it. includeTurns is meaningful for watched reads only: a
// rich caller cannot share a lean read in flight, a lean caller may share a
// rich one.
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
  // The entry leaves when its own read settles, unless a newer read has
  // replaced it since.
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
const inflightHydrates = new InflightHydrations();

const currentThreadIds = new Map<string, string>();
const currentRefsByThreadId = new Map<string, Set<string>>();
function setCurrentThreadId(ref: string, threadId: string): void {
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

let residencyIfCreated: TranscriptResidency | undefined;
const currentAdmissions = new Map<string, CurrentTranscriptAdmission>();

const trackedHydrationCompletions = new Map<string, Promise<void>>();

function registerHydrationCompletion(ref: string, completion: Promise<void>): void {
  trackedHydrationCompletions.set(ref, completion);
  void completion.then(
    () => settleHydrationRegistration(ref, completion),
    () => settleHydrationRegistration(ref, completion),
  );
}

// A tracked read publishes its own settlement in trackedHydrationCompletions
// so waiting consumers await its convergence. Hydration registrations displace
// each other: the newer attempt owns the ref's convergence.
function registerHydrationSettlement(ref: string, hydration: Promise<unknown>): Promise<void> {
  const completion = hydration.then(
    () => undefined,
    () => undefined,
  );
  registerHydrationCompletion(ref, completion);
  return completion;
}

// The map holds only pending registrations: an entry leaves through this
// settle or through a release retiring the lifecycle the pending read
// belonged to, so absence means settled-or-released. A displaced registration
// never deletes the newer entry that displaced it.
function settleHydrationRegistration(ref: string, completion: Promise<void>): void {
  if (trackedHydrationCompletions.get(ref) !== completion) return;
  trackedHydrationCompletions.delete(ref);
}

// Deliberate retirement of the ref's current tracked settlement registration,
// for a lifetime that just ended: the registration's source read can no longer
// publish, so a reacquired background lease must issue a fresh read instead of
// awaiting it. The dead read's own late resolution stays inert because the
// identity check above no longer matches the map it left.
function retireTrackedHydrationRegistration(ref: string): void {
  trackedHydrationCompletions.delete(ref);
}

// A thread/read subscribes before it returns its snapshot. Notifications can
// therefore arrive in the gap between the source subscription and snapshot
// response. Keep the newest hydration's notifications out of the old model,
// then fold them onto the returned snapshot before publishing it.
const pendingThreadHydrations = new Map<string, PendingThreadHydration>();
// The per-ref read sequence history-requesting reads stamp their pendings
// from: each map keeps its own current entry, so pending-entry currency alone
// cannot order a tracked read against a watched one. Monotonic per ref, and
// advanced only by reads that request history — a lean watched read carries
// the current value instead, so it cannot fence out a tracked read's repair
// verdict.
const threadReadSequences = new Map<string, number>();
// Tracked-hydration attempts: one monotonically increasing counter per ref,
// stamped onto each tracked pending and never reset. This is the currency the
// Stop-cancellation unwind requires: only the ref's NEWEST attempt may unwind
// the dispatch gate and recovery obligation, because only it can still speak
// for the state a Stop would cancel. A superseded refresh published nothing
// (publishThreadHydration refuses it), and an overtaken one's banking belongs
// to the newer attempt's fresh proof now, so a stale cancellation re-arming
// recovery would clobber a resume that already succeeded.
const trackedHydrationAttempts = new Map<string, number>();
const pendingMutationReconciliations = new Map<string, Promise<void>>();
const pendingWatchedHydrations = new Map<string, PendingThreadHydration>();
// Clear retires response ownership, not the mounted owner's need for a read.
const clearHydrationDemands = new Map<HydrationOwnerKind, Map<string, number>>();
// This process-local token scopes current checkpoints to this browser instance.
// It is deliberately regenerated on reload and never persisted as identity.
const currentAppliedSequences = new Map<string, number>();
// Escalations this client resolved, per ref. A resolved escalation never
// returns, but the resolving client learns of it by its own acknowledgment,
// which the daemon's snapshot cut does not order: a read issued before the
// resolve, or one that starts while the approved tool is still rerunning, can
// carry the escalation. Every model this client builds from a read drops these.
const resolvedEscalationsByRef = new Map<string, Set<string>>();

function resolvedEscalationsFor(ref: string): Set<string> {
  let resolved = resolvedEscalationsByRef.get(ref);
  if (!resolved) {
    resolved = new Set();
    resolvedEscalationsByRef.set(ref, resolved);
  }
  return resolved;
}

// A live read issued after an escalation was resolved that no longer advertises
// it shows the daemon is done with it (it is dropped when the approved tool's
// rerun finishes), so that id can never come back and is forgotten. Ids resolved
// after the read was issued are kept: the read says nothing of them. Saved
// history is not a live snapshot and confirms nothing.
//
// Reads are answered out of order and adopted after they return, so a confirmed
// id is forgotten only while no read for the ref is in flight and no hydration
// is still adopting a response; each response is also stripped of resolved ids
// on arrival. The Set is trimmed in place; the transcript repository holds this
// same Set.
const threadReadsByRef = new Map<string, { inFlight: number; confirmed: Set<string> }>();

const threadsIndex = newThreadModelIndex();
const watchedThreadsIndex = newThreadModelIndex();

export function putThreadModel(ref: string, model: ThreadModel): void {
  putThreadModels(ref, model, undefined);
}

function putWatchedThreadModel(ref: string, model: ThreadModel): void {
  putThreadModels(ref, undefined, model);
}

function putThreadModels(
  ref: string,
  threadModel: ThreadModel | undefined,
  watchedModel: ThreadModel | undefined,
): void {
  putThreadModelsInPeer(
    threadsStore,
    threadsIndex,
    watchedThreadsIndex,
    ref,
    threadModel,
    watchedModel,
    discardSupersededInstanceCanceled,
  );
}

function trackedThreadModel(ref: string): ThreadModel | undefined {
  return trackedThreadModelInPeer(threadsStore, ref);
}

// The observing half of §6's cross-tab removal. Observation only: a model
// publication must never be what first mints the mutation runtime (its startup
// scan would then run on the next hydration instead of the first send). The
// no-runtime return below is unreachable in a connected tab: the ready flow
// mints the runtime (rewireClient's direct handleReady call, whose opening
// getMutationRuntime) before any publication that could observe a replacement
// instance completes, and a tab without IndexedDB never mints one but also has
// no durable rows to remove - so the rows this guard could skip are exactly
// none (pinned by the earliest-publication test in threads.test.ts).
function discardSupersededInstanceCanceled(targetRef: string, supersededThreadId: string): void {
  const runtime = mutationRuntime;
  if (!runtime) return;
  void runtime.storage
    .discardCanceledOfInstance(targetRef, supersededThreadId)
    .then(() => {
      if (!isCurrentMutationRuntime(runtime)) return;
      // Rows left the outbox: in-flight reads for the ref are stale.
      noteMutationStateChange(targetRef);
      // Every successful cleanup notifies AND refreshes pins, zero included -
      // the local discard path's own rule. Zero says what THIS tab's write
      // removed, never what another tab removed from under this tab's cached
      // projection or in-memory pin: zero is exactly what another tab's
      // identical cleanup leaves this one, and that other tab's removal may
      // have taken the ref's last durable row without this tab observing it.
      // The notify refreshes the projection; the pin refresh lets a later
      // releaseThread drop a model whose rows are already gone - a stale pin
      // keeps it pinned, and the cleared model leaks. The pin-only variant,
      // never the full refresh: a removal-triggered cleanup has authority
      // over the pin and none over dispatchability - a full refresh can read
      // the stores empty while an enqueue is mid-chain and de-arm a dispatch
      // the chain already scheduled (the supersede-discard listener's rule).
      notifyMutationPersistence([targetRef]);
      void refreshMutationPinAfterRemoval(runtime, targetRef).catch(() => {});
    })
    .catch(() => {});
}

function removeThreadModel(ref: string): void {
  cacheLifetimeHeld.delete(ref);
  const removed = threadsStore.getState().threads.get(ref);
  if (removed) removeThreadModelIndex(threadsIndex, removed);
  // The shell-only cache metadata leaves with the model: the fields' whole
  // meaning is "this ref's CURRENT model is an unverified cached shell", so a
  // final release must not leave a ref named with no model behind (Tasks 6/7
  // read them). The clear's suppression and the lease that armed it end with
  // the same final release (spec, "The clear-cached-sessions setting"):
  // premature suppression decays with the final release of each open ref,
  // so the next open of the same ref starts with no lease and no
  // suppression. Even a verified or suppression-only lifetime leaves here.
  threadsStore.setState((s) => {
    if (!s.cacheLifetimes.has(ref)) return s;
    return { cacheLifetimes: releaseCacheLifetime(s.cacheLifetimes, ref) };
  });
  threadsStore.setState((s) => {
    if (!s.threads.has(ref) && !s.frameTimes.has(ref) && !s.deletedRefs.has(ref)) return s;
    const nextThreads = shardedMap(s.threads).without(ref);
    const nextFrameTimes = new Map(s.frameTimes);
    nextFrameTimes.delete(ref);
    const nextDeletedRefs = new Set(s.deletedRefs);
    nextDeletedRefs.delete(ref);
    return {
      threads: nextThreads,
      frameTimes: nextFrameTimes,
      deletedRefs: nextDeletedRefs,
    };
  });
}

function removeWatchedThreadModel(ref: string): void {
  const removed = threadsStore.getState().watchedThreads.get(ref);
  if (removed) removeThreadModelIndex(watchedThreadsIndex, removed);
  threadsStore.setState((s) => {
    if (!s.watchedThreads.has(ref)) return s;
    return { watchedThreads: shardedMap(s.watchedThreads).without(ref) };
  });
}

// One owned hydration lifecycle per (ref, owner kind, owner generation). It
// exists only while that owner still needs a first authoritative model and the
// newest attempt has failed: the attempt that failed schedules exactly one
// retry through it, and every owner of that generation awaits the one
// firstHydration promise instead of racing its own read.
//
// Backoff paces those retries and nothing else. Release, client identity, ready
// epoch, and owner generation are the correctness fences, and they are all
// enforced by one mechanism: each of them retires this record, and retiring a
// record cancels the retry it holds (closeOwnedHydration).
const ownedThreadHydrations = new Map<string, OwnedHydration>();
const ownedWatchedHydrations = new Map<string, OwnedHydration>();

let unwireNotification: (() => void) | null = null;
let unwireReady: (() => void) | null = null;

// This store's own guard: keybindings.ts and transcriptDisplay.ts wire the
// same connectionStore client through their own instances, so the three never
// contend over one shared registration slot.
const readyGenerationCallback = createReadyGenerationCallback();
let dispatchReadyClient: AppwireClientLike | null = null;
let dispatchReadyEpoch = -1;
const dispatchableMutationRefs = new Set<string>();
// Per ref, the clientMutationIds of that ref's durably committed rows this tab
// has not yet proven handled. The fallback's ordering guard asks exactly one
// question - does this ref have a committed row that has not been delivered? -
// and this map answers it with the rows themselves rather than a boolean that
// has to be guessed at. Deliberately NOT the mutation pins: that is a
// retention pin, and a canceled row (which leaves only on an explicit Retry or
// the thread going away) keeps a ref pinned with nothing left to deliver.
//   - a commit whose row is not born-canceled adds that row's id (every writer
//     can name its row: the send funnel from the record, the recovery writes
//     from the record they create or the id they reopen);
//   - a settle that proves delivery (settleReceipt / settleApplied) removes it;
//   - a successful read replaces the ref's ids with the non-canceled rows it
//     observed - also how a persisted row this tab never committed (a reload,
//     another tab) enters the set;
//   - a cancel path that cannot name its rows leaves them until that next
//     successful read;
//   - a failed read changes nothing: guessing "nothing is undelivered" while
//     storage is unreadable is precisely the reorder this guard exists to
//     prevent.
const undeliveredMutationIds = new Map<string, Set<string>>();
// Whether the guard's question is answered yes for a ref, for the places that
// want a bool (the fallback admission, disarmQuiescedMutationArm).
function hasUndeliveredMutation(ref: string): boolean {
  return (undeliveredMutationIds.get(ref)?.size ?? 0) > 0;
}
function noteUndeliveredMutation(ref: string, clientMutationId: string): void {
  const ids = undeliveredMutationIds.get(ref) ?? new Set<string>();
  ids.add(clientMutationId);
  undeliveredMutationIds.set(ref, ids);
}
// A proven delivery, from the two settle writes (see the runtime's storage
// wiring). This is what clears a settled row - no read required, so a settle
// whose clearing refresh fails cannot leave the guard armed forever. Only the
// id removal lives here; the read invalidation is separate and unconditional
// (see noteMutationStateChange), because a settle for a row this tab never
// registered still changed the ref's outbox.
function noteHandledMutation(clientMutationId: string): void {
  for (const [ref, ids] of undeliveredMutationIds) {
    if (!ids.delete(clientMutationId)) continue;
    if (ids.size === 0) undeliveredMutationIds.delete(ref);
  }
}
// A successful read is the authoritative snapshot of the ref: its ids are
// exactly the rows that read observed as non-canceled work.
function replaceUndeliveredMutations(ref: string, clientMutationIds: Iterable<string>): void {
  const ids = new Set(clientMutationIds);
  if (ids.size === 0) undeliveredMutationIds.delete(ref);
  else undeliveredMutationIds.set(ref, ids);
}
// The rule, in one place: ANY change to a ref's durable outbox state advances
// that ref's generation of read invalidation, so a read that began before the
// change discards its snapshot instead of restoring what the change resolved
// (or dropping what it added). Whoever performs the change names the ref: a
// commit, a settle (the storage reports the settled record's own ref), a cancel
// or a removal. A read's own reconciliation does not advance: reads are what
// the generation is compared against, and advancing there would let a newer
// read's snapshot be discarded by an older one.
const mutationStateGenerations = new Map<string, number>();
function noteMutationStateChange(ref: string): void {
  // The last journal ask did not cover a copy accepted since.
  acceptedCopyReplayKeys.delete(ref);
  mutationStateGenerations.set(ref, (mutationStateGenerations.get(ref) ?? 0) + 1);
}
// The mutation-state generation a ref's last authoritative read covered.
// Discovery keeps a ref with a retained accepted display copy discoverable
// for as long as the message waits, so without this marker every two-second
// pass would re-transfer the transcript for state the client already holds.
// A generation change (any durable outbox change, including a refusal whose
// reply only a read carries) or live outbox work opens the gate again; only
// once a read has run since the latest change does the poll stop.
const discoveryReadGenerations = new Map<string, number>();
function discoveryReadIsCurrent(ref: string): boolean {
  return discoveryReadGenerations.get(ref) === (mutationStateGenerations.get(ref) ?? 0);
}
// Per-ref count of durable enqueues whose write is still in flight (from the
// click until enqueueDurableMutation settles). dispatchableMutationRefs cannot
// serve this: a background pin refresh clears a ref's arm when the outbox reads
// empty, which it does while another enqueue's write is still uncommitted, so an
// arm is not proof that a concurrent enqueue is outstanding. This count is that
// proof, and only the fallback's ordering guard reads it.
const inflightDurableEnqueues = new Map<string, number>();

let mutationRuntime: MutationRuntime | null = null;
let mutationStorageForTests: MutationOutboxIndexedDB | null = null;
let createMutationBroadcastChannelForTests: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined;

const mutationPersistenceListeners = new Set<MutationPersistenceListener>();
const unsentMessageListeners = new Set<UnsentMessageListener>();
const recordedElsewhereListeners = new Set<RecordedElsewhereListener>();

// The reactive form of retryBlockedForTarget for a component rendering a
// row's Retry affordance: subscribes to exactly that function's inputs (the
// target's status type, its mutation authority, its restart obligation, its
// storage-blocked fence) and nothing else, so a row re-renders precisely
// when its own verdict flips.
export function useRetryBlockedForTarget(targetRef: string): boolean {
  const statusType = useThreadsStore((s) => s.threads.get(targetRef)?.status.type);
  const hasMutationAuthority = useThreadsStore((s) => s.mutationAuthorityRefs.has(targetRef));
  const restartObligated = useThreadsStore((s) => s.restartBlockingObligations.has(targetRef));
  const storageBlocked = useThreadsStore((s) => s.mutationReconciliationStorageBlocked.has(targetRef));
  return retryBlockedBySnapshot(statusType, hasMutationAuthority, restartObligated) || storageBlocked;
}

export function useEditableQueuedMutationEntries(ref: string): MutationOutboxRecord[] {
  const projection = recovery.queuedMutationProjection;
  if (!projection) throw new Error("Queued mutation projection is not installed");
  const outbox = useSyncExternalStore(projection.subscribe, projection.getOutbox, projection.getOutbox);
  useEffect(() => {
    void projection.refresh(ref);
  }, [ref]);
  // Include removable controls so the strip can offer Remove without Edit,
  // and match a retargeted resend's displayed ref: the row targets the
  // destination a peer retargeted to while the pane that authored it stays
  // its displayedRef (records.ts' own field contract), so the author keeps
  // seeing the waiting row - the same association canceledEntries,
  // recoveryEntries and the blocked message rows already carry. Presentation
  // ownership only; submission routing reads the pending projection, never
  // this selector.
  return useMemo(
    () =>
      [...outbox.values()].filter(
        (record) => (record.targetRef === ref || record.displayedRef === ref) && canRemoveQueuedMessage(record),
      ),
    [outbox, ref],
  );
}

export function setMutationStorageForTests(storage: MutationOutboxIndexedDB): void {
  if (mutationRuntime) throw new Error("setMutationStorageForTests must run before the mutation runtime starts");
  mutationStorageForTests = storage;
}

// Each host owns its provider instances. Removing its slot also detaches
// outstanding requests: they can still answer their callers, but cannot
// populate the next slot after credentials change or the store resets.
const modelListsByHost = new Map<string, { cached?: ModelListResponse; pending?: Promise<ModelListResponse> }>();

// watchThread's own refcount/inflight bookkeeping - independent of
// refCounts/inflightHydrates above, so a watch and a real pane on the
// same ref never share (or fight over) one counter.
const watchRefCounts = new Map<string, number>();
const inflightWatchHydrates = new InflightHydrations();
// A generation changes whenever the last watcher releases. Late responses
// from that retired lifetime must not populate a new one.
const watchGenerations = new Map<string, number>();
// Per-ref "does any watcher want turns" flag (yd16 §4.2). Monotonic across a
// ref's watch lifetime: set true the first time any watchThread call asks for
// turns, never flipped back to false while watched, cleared only when the last
// watcher releases. Drives both the includeTurns read param and the
// lean-then-rich upgrade re-read in watchThread.
const watchIncludeTurns = new Map<string, boolean>();
// Whether the model currently in watchedThreads came from a rich read. This
// prevents a slower lean read from replacing a rich model that won the race,
// while still allowing a lean read to populate the store if its rich sibling
// was released before either response arrived.
const watchHydratedIncludeTurns = new Map<string, boolean>();

// The repair flag never outlives its owners: the release that drops the ref's
// last holder of either kind clears it, because no read that could answer it
// honestly is still in flight — this release already fenced the pending
// entry a late read would need to publish one — and no owner remains to
// re-open the ref. A remaining holder of the other kind keeps the flag: their
// pane or card still renders the same in-flight repair.
function clearThreadRepairingIfUnowned(ref: string): void {
  if (canonicalThreadOwnerActive(ref)) return;
  if ((watchRefCounts.get(ref) ?? 0) > 0) return;
  setThreadRepairing(threadsStore, ref, false);
}

// A pending Clear fences storage immediately. Retire displayed pages only
// when the Clear commits, even if a pane renders during the transaction.
function outlineWritesSuppressed(ref: string, access: "display" | "storage" = "storage"): boolean {
  return outlineWritesSuppressedForStore(threadsStore, ref, access);
}

// The pending-turns projection's synchronous view of a ref's durable outbox,
// published by pendingTurnsStore.ts at its own module load. Deliberately NOT

export function observePendingHydrationRetirementsForTests(
  observer: PendingHydrationRetirementForTests | undefined,
): () => void {
  return setPendingHydrationRetirementObserver(observer);
}

// Test-only: the mutation runtime's outbox broadcasts its cross-tab wakeups on
// the channel this factory returns, so a store test can install a recording
// channel and assert a retire that removed rows announced to sibling tabs.
export function installMutationBroadcastChannelForTests(
  create: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined,
): () => void {
  const previous = createMutationBroadcastChannelForTests;
  createMutationBroadcastChannelForTests = create;
  return () => {
    createMutationBroadcastChannelForTests = previous;
  };
}

function storeWatchedModel(ref: string, model: ThreadModel, includeTurns: boolean, generation: number): void {
  if ((watchRefCounts.get(ref) ?? 0) <= 0) return;
  if ((watchGenerations.get(ref) ?? 0) !== generation) return;

  // A late lean reconnect snapshot cannot downgrade a rich snapshot that
  // already won an upgrade race in this same watch lifetime.
  const hydratedRich = watchHydratedIncludeTurns.get(ref) ?? false;
  if (!includeTurns && hydratedRich) return;
  watchHydratedIncludeTurns.set(ref, hydratedRich || includeTurns);
  invalidateGoalResponseFallback(ref);
  invalidateNotesResponseFallback(ref);
  putWatchedThreadModel(ref, !includeTurns ? pruneBackgroundHistoryBodies(model) : model);
}

function ownedHydrationsFor(kind: HydrationOwnerKind): Map<string, OwnedHydration> {
  return kind === "watched" ? ownedWatchedHydrations : ownedThreadHydrations;
}

// A ref is owned while a pane holds a claim, a watcher holds a claim, or a
// durable mutation record pins it. Ownership is what makes convergence this
// store's job at all; with none left there is nothing to converge for.
function hydrationOwnerActive(kind: HydrationOwnerKind, ref: string): boolean {
  if (kind === "watched") return (watchRefCounts.get(ref) ?? 0) > 0;
  return canonicalThreadOwnerActive(ref);
}

function hydrationOwnerGeneration(kind: HydrationOwnerKind, ref: string): number {
  return kind === "watched" ? (watchGenerations.get(ref) ?? 0) : ownerGeneration(ref);
}

function openOwnedHydration(kind: HydrationOwnerKind, ref: string): OwnedHydration {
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

// Retirement is total, and it is the only fence the retry path needs. Closing a
// lifecycle removes its record AND cancels its scheduled callback in the same
// step, so a retired lifecycle cannot reach the wire: the production scheduler
// is clearTimeout, and a fired callback that somehow outruns its cancel finds
// its own record gone from the map and returns. Every state change that would
// invalidate a pending retry — client swap, ready-epoch bump, released claim,
// dropped pin, superseded owner generation — runs through here first, which is
// why none of them needs its own check inside the callback. Do not re-add one.
function closeOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel | null): void {
  const lifecycles = ownedHydrationsFor(kind);
  const owned = lifecycles.get(ref);
  if (!owned) return;
  lifecycles.delete(ref);
  owned.cancelRetry?.();
  owned.cancelRetry = null;
  owned.settle(model);
}

// A published authoritative model retires the lifecycle that was waiting for
// one, whichever attempt produced it — this owner's own retry, a reconnect, or
// a targeted resync. Settling at the single publish point (rather than on the
// retry's own promise) is what keeps an owner from waiting on a lifecycle some
// other attempt already satisfied, and resets the retry attempt with it.
function settleOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel): void {
  closeOwnedHydration(kind, ref, model);
}

function retireOwnedHydration(kind: HydrationOwnerKind, ref: string): void {
  closeOwnedHydration(kind, ref, null);
}

// A new client or a new ready epoch owns convergence for every ref: cancel the
// retries the retired generation scheduled and wake its owners so they re-arm
// against the current one.
function retireAllOwnedHydrations(): void {
  for (const ref of [...ownedThreadHydrations.keys()]) retireOwnedHydration("thread", ref);
  for (const ref of [...ownedWatchedHydrations.keys()]) retireOwnedHydration("watched", ref);
}

// scheduleOwnedHydrationRetry is the self-heal itself: the attempt that just
// failed in transport asks its owner generation to read again. At most one
// retry is outstanding per lifecycle — concurrent owners share it — and only
// while this attempt is still the newest one on the current client and ready
// epoch. A newer client, a newer ready generation, and a released claim each
// own convergence themselves, so none of them gets a retry from here.
//
// Every check below decides whether a retry is worth ARMING. Nothing re-checks
// them when it fires, because arming is guarded by a lifecycle record and
// retiring that record cancels the retry with it (closeOwnedHydration).
function scheduleOwnedHydrationRetry(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void {
  const pendingHydrations = kind === "watched" ? pendingWatchedHydrations : pendingThreadHydrations;
  // A rejection removes only this attempt's own response-cut buffer, and it
  // removes it now rather than a microtask later: the retry scheduled below
  // must be able to see that no attempt is in flight for this ref. A newer
  // attempt already owns the entry, so leave that one — and its retry — alone.
  if (pendingHydrations.get(ref) !== pending) return;
  // The retry may answer with whole rows, which name no older change.
  const { threads, watchedThreads } = threadsStore.getState();
  const shown = (kind === "watched" ? watchedThreads : threads).get(ref);
  const kept = shown && shownWithHeldBackRows(shown, ref, pending, normalizeBackgroundHistoryBodies);
  if (kept && kept !== shown) (kind === "watched" ? putWatchedThreadModel : putThreadModel)(ref, kept);
  retirePendingHydration(ref, pending, pendingHydrations);
  // A durably deleted target is terminal (see the `deletedRefs` field doc):
  // retire the lifecycle — cancelling its retry and settling any owner — and
  // arm nothing. markThreadDeletedIfFenced recorded the flag on the way here.
  if (threadsStore.getState().deletedRefs.has(ref)) {
    retireOwnedHydration(kind, ref);
    return;
  }
  const client = pending.client;
  const epoch = pending.epoch;
  if (getWiredClient() !== client || getReadyEpoch() !== epoch) return;
  if (!hydrationOwnerActive(kind, ref)) return;
  const owned = openOwnedHydration(kind, ref);
  if (owned.cancelRetry) return;
  // Not ready is not this lifecycle's to pace: that client generation's next
  // ready trigger re-reads what it tracks and retires this record either way.
  if (client.state !== "ready") return;
  owned.retryAttempt += 1;
  owned.cancelRetry = resumeStop.hydrationRetryScheduler(owned.retryAttempt, () => {
    // The whole fire-time fence: this callback belongs to one lifecycle record,
    // and it acts only while that record is still the live one for this ref.
    // See closeOwnedHydration for why nothing else has to be re-checked here.
    if (ownedHydrationsFor(kind).get(ref) !== owned) return;
    owned.cancelRetry = null;
    // Another attempt reached the wire while this retry waited; it owns the
    // next outcome, including scheduling the retry after it. Retirement says
    // nothing about a concurrent attempt, so this one is its own check.
    if (pendingHydrations.has(ref)) return;
    const retried =
      kind === "watched" ? retryWatchedHydration(client, epoch, ref) : retryTrackedHydration(client, epoch, ref);
    void retried.catch(() => {
      // A failed retry schedules the next one through this same path.
    });
  });
}

// The retry action for a real pane or a pinned outbox ref: one targeted
// authoritative refresh, then the same replay gate a resync opens — mutation
// replay stays closed until an authoritative read actually succeeds.
async function retryTrackedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void> {
  dispatchableMutationRefs.delete(ref);
  await refreshTrackedThread(client, epoch, ref, true, { intent: hydrationIntentFor(ref) });
  const runtime = getMutationRuntime();
  if (!runtime || getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
  if (dispatchableMutationRefs.has(ref)) scheduleMutationDispatch(runtime, [ref]);
}

async function retryWatchedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void> {
  await refreshWatchedThread(client, epoch, ref, true);
}

function outboxWriteDeps(): OutboxWriteDeps {
  return {
    noteMutationStateChange,
    noteUndeliveredMutation,
    inflightDurableEnqueues,
  };
}

function deleteDispatchableRef(ref: string): void {
  dispatchableMutationRefs.delete(ref);
}

function rearmRestartBlockingObligation(ref: string): void {
  threadsStore.setState((state) => ({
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

async function refreshTrackedThread(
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
    return refreshTrackedThreadNow(client, epoch, ref, targetedResync, options);
  let attempt: number | undefined;
  const residency = transcriptResidency();
  residency.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
  await residency.scheduleHydration(
    ref,
    intent === "background" ? "background" : "foreground",
    async (signal, scheduledIntent) => {
      attempt = await refreshTrackedThreadNow(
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

async function refreshTrackedThreadNow(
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
  if (threadsStore.getState().deletedRefs.has(ref)) return undefined;
  const previous = pendingThreadHydrations.get(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return undefined;
  const existing = threadsStore.getState().threads.get(ref);
  const pending = beginThreadHydration(ref, client, existing, epoch);
  const retirePending = () => retirePendingHydration(ref, pending, pendingThreadHydrations);
  signal?.addEventListener("abort", retirePending, { once: true });
  const mutationStateGeneration = mutationStateGenerations.get(ref) ?? 0;
  // No pre-check here: pending.client is this `client` and pending.epoch is this
  // `epoch`, so publishThreadHydration re-decides exactly the same thing one
  // frame later, and returning null from there reconciles nothing either. The
  // gate lives in one place.
  const hydration = readThreadHydration(client, ref, Date.now(), pending, {
    kind: "thread",
    signal,
    renewsOlderCursor,
  }).then((result) => {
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
      unwindStopCanceledRefresh(
        ref,
        pending.attempt,
        trackedHydrationAttempts,
        dispatchableMutationRefs,
        rearmRestartBlockingObligation,
      );
      throw error;
    }
    if (isDiscardedReadResult(pending, result.model)) return pending.baseModel ?? null;
    return publishAndReconcileThreadHydration(
      ref,
      pending,
      result,
      reopenOnlyClientMutationId,
      intent === "background" && foregroundHolds(ref) > 0 ? "foreground" : intent,
      options.onAuthoritativePublished,
      mutationStateGeneration,
    );
  });
  if (registerCompletion) registerHydrationSettlement(ref, hydration);
  const hasPublishedModel = displayConfirmedLive(threadsStore.getState().threads.get(ref));
  // A failed targeted predecessor may already have removed `previous`.
  // Keep the newest targeted read adoptable by the still-active initial
  // caller until a sufficient model has actually published.
  const trackForActiveLifecycle =
    !hasPublishedModel &&
    (previous !== undefined || targetedResync || intent === "background" || options.adoptable === true);
  if (trackForActiveLifecycle) {
    inflightHydrates.start(ref, hydration, client, epoch);
  }
  try {
    const model = await hydration;
    if (model && intent === "foreground" && isMutationPinned(ref)) {
      dispatchableMutationRefs.add(ref);
      if (!targetedResync && client === getWiredClient() && epoch === getReadyEpoch())
        wakeForegroundDuringRecovery(ref);
    }
  } catch (error) {
    if (reportFailure) throw error;
    // The stale model stays published. Convergence is the owned hydration
    // lifecycle's job now (scheduleOwnedHydrationRetry, above).
  } finally {
    signal?.removeEventListener("abort", retirePending);
    retirePendingHydration(ref, pending, pendingThreadHydrations);
  }
  return pending.attempt;
}

// refreshWatchedThread is the watched-owner mirror of refreshTrackedThread.
async function refreshWatchedThread(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
): Promise<void> {
  if ((watchRefCounts.get(ref) ?? 0) <= 0) return;
  const generation = watchGenerations.get(ref) ?? 0;
  const previous = pendingWatchedHydrations.get(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return;
  const includeTurns = watchIncludeTurns.get(ref) ?? false;
  const pending = beginWatchedHydration(
    ref,
    client,
    threadsStore.getState().watchedThreads.get(ref),
    epoch,
    includeTurns,
  );
  // Same as refreshTrackedThread: publishWatchedHydration re-decides this.
  const hydration = readThreadHydration(client, ref, Date.now(), pending, { kind: "watched", includeTurns }).then(
    ({ model, sourceBootGeneration }) =>
      isDiscardedReadResult(pending, model)
        ? (pending.baseModel ?? null)
        : publishWatchedHydration(ref, pending, model, includeTurns, generation, sourceBootGeneration),
  );
  const hasPublishedModel = threadsStore.getState().watchedThreads.has(ref);
  const hasSufficientPublishedModel =
    hasPublishedModel && (!includeTurns || (watchHydratedIncludeTurns.get(ref) ?? false));
  // Rich watched callers need the same adoption path as open callers,
  // and a published lean model is not sufficient for includeTurns.
  const trackForActiveLifecycle =
    (previous !== undefined && !hasPublishedModel) || (targetedResync && !hasSufficientPublishedModel);
  if (trackForActiveLifecycle) {
    inflightWatchHydrates.start(ref, hydration, client, epoch, includeTurns);
  }
  try {
    await hydration;
  } catch {
    // Same rationale as the real-pane path above.
  } finally {
    retirePendingHydration(ref, pending, pendingWatchedHydrations);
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
async function handleReady(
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
  if (targetRef) dispatchableMutationRefs.delete(targetRef);
  else daemonlessResends.clear();
  const runtime = getMutationRuntime();
  const discoveredPinnedRefs =
    runtime && !targetedResync
      ? runtime.start.then(() => runtime.storage.listTargetRefs()).catch(() => [] as string[])
      : Promise.resolve<string[]>([]);
  const refs = new Set<string>(
    targetRef ? [targetRef] : [...pendingThreadHydrations.keys(), ...backgroundHeldRefs(), ...mutationPinnedRefs()],
  );
  if (!targetRef) {
    for (const [ref, model] of threadsStore.getState().threads) {
      if (displayConfirmedLive(model) || (canonicalThreadOwnerActive(ref) && model.history?.failed !== undefined)) {
        refs.add(ref);
      }
    }
  }
  // The count map is the watch-holder authority: it holds a ref whose first
  // read failed before publishing a model, with no pending attempt left.
  const watchRefs = targetRef ? new Set([targetRef]) : new Set(watchRefCounts.keys());
  const authoritativePublishedRefs = options?.authoritativePublishedRefs ?? new Set<string>();
  const paceRef = (ref: string) => foregroundHolds(ref) === 0 && (!targetedResync || options?.paced === true);
  await Promise.all([
    ...Array.from(refs, (ref) =>
      refreshTrackedThread(client, epoch, ref, targetedResync, {
        reopenOnlyClientMutationId: options?.reopenOnlyClientMutationId,
        intent: hydrationIntentFor(ref),
        paced: paceRef(ref),
        onAuthoritativePublished: () => {
          authoritativePublishedRefs.add(ref);
        },
      }),
    ),
    ...Array.from(watchRefs, (ref) => refreshWatchedThread(client, epoch, ref, targetedResync)),
  ]);

  if (
    !isCurrentMutationRuntime(runtime) ||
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
    if (!isCurrentMutationRuntime(runtime)) return;
    for (const ref of discovered) pinMutationRef(ref, watchRefCounts, syncTranscriptResidencyOwners);
    for (const ref of discovered) replayRefs.add(ref);
    if (getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
    await Promise.all(
      discovered
        .filter((ref) => !alreadyHydrated.has(ref))
        .map((ref) =>
          handleReady(client, epoch, ref, {
            authoritativePublishedRefs,
            deferReplay: true,
            paced: true,
          }),
        ),
    );
    if (
      !isCurrentMutationRuntime(runtime) ||
      getWiredClient() !== client ||
      getReadyEpoch() !== epoch ||
      client.state !== "ready"
    )
      return;
  }
  if (!targetedResync) {
    dispatchReadyClient = client;
    dispatchReadyEpoch = epoch;
    await runtime.outbox.connectionReady();
    if (options?.replayAcceptedCopies) {
      for (const ref of replayRefs) {
        failedAcceptedCopyReplays.delete(ref);
        if (authoritativePublishedRefs.has(ref)) {
          acceptedCopyReplayRefs.add(ref);
          runAcceptedCopyReplay(runtime, ref, false, failedAcceptedCopyReplays, isCurrentMutationRuntime);
          continue;
        }
        // A saved session publishes no live mutation authority, so nothing there
        // proves a payload replay is safe (a peer's queue verb resumes a retired
        // daemon): ask the journal for its retained copies instead, naming each
        // copy's own threadId, and leave them when the hub cannot answer.
        runAcceptedCopyReplay(runtime, ref, true, failedAcceptedCopyReplays, isCurrentMutationRuntime);
      }
    }
  } else if (targetRef && dispatchableMutationRefs.has(targetRef) && (options?.suppressTargetDispatch?.() ?? true)) {
    scheduleMutationDispatch(runtime, [targetRef]);
  }
  if (!targetedResync || !targetRef || options?.deferReplay === true) return;
  const authoritative = authoritativePublishedRefs.has(targetRef);
  if (authoritative && acceptedCopyReplayRefs.has(targetRef)) {
    // One replay per ref per reconnect. Leaving the flag set made every later
    // targeted resync of this ref replay every accepted copy again, because an
    // empty authoritative set makes each of them eligible. The flag exists to
    // cover the reconnect, not to become a permanent re-send policy.
    acceptedCopyReplayRefs.delete(targetRef);
    runAcceptedCopyReplay(runtime, targetRef, false, failedAcceptedCopyReplays, isCurrentMutationRuntime);
  } else {
    retryFailedAcceptedCopyReplay(
      runtime,
      targetRef,
      authoritative,
      failedAcceptedCopyReplays,
      isCurrentMutationRuntime,
    );
  }
}

// A replay that failed resolved nothing, and a healthy ref may see no other
// read that asks, so the ref keeps its claim to one until a replay succeeds.
// Discovery scans and resyncs retry it, at a distance that widens with each
// failure: a hub can refuse the same copy for as long as it waits.
const failedAcceptedCopyReplays = new Map<string, { failures: number; retryAt: number }>();

// rewireClient is the single place this store's onNotification/onReady
// handlers move to a new client. It is idempotent (a no-op once `client` is
// already the wired one) and is triggered two ways:
//   - reactively, by the connectionStore.subscribe() call below, the moment
//     connectionStore's own client reference changes — this is what fixes
//     the bug this whole describe block in threads.test.ts is named after:
//     a manual retry (shell/ConnectionBanner.tsx) that swaps in a fresh
//     AppwireClient used to leave this store's handlers attached to the now-
//     dead client until some pane happened to call an action, silently
//     starving every already-open pane of live deltas in the meantime.
//   - defensively, from requireClient() below, for the (never exercised in
//     practice, since this module's own top-level subscribe() call below
//     runs at import time, before any action can possibly run) case where
//     an action reaches requireClient() before that subscription has taken
//     effect.
// teardownWiring retires the current connection generation: its handlers are
// unsubscribed and its generation-scoped bookkeeping (epochs, wire
// subscriptions, owned hydrations, dispatch state) is cleared. rewireClient
// calls it before wiring the next client; detachClient calls it when
// connectionStore drops its client entirely. Both leave wiredClient not yet
// updated by the caller, so a stale firing between the two calls still sees
// the outgoing client's identity (never a half-swapped one).
function teardownWiring(): void {
  const outgoingClient = getWiredClient();
  const epoch = advanceReadyEpoch();
  residencyIfCreated?.connection(epoch, false);
  threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
  // Old leases belong to the outgoing client. The next hydration joins the
  // replacement client's membership without affecting activity owners.
  releaseThreadSubscriptions();
  // The subscription registry belongs to the outgoing connection too: retire
  // its handlers rather than letting them fire for a client this store no
  // longer holds.
  if (outgoingClient) retireThreadSubscriptions(outgoingClient);
  retireAllOwnedHydrations();
  dispatchReadyClient = null;
  dispatchReadyEpoch = -1;
  dispatchableMutationRefs.clear();
  // A carried row describes a queue transition this connection observed. The
  // next connection re-learns it from its own frames rather than inheriting a
  // row whose retirement evidence it never saw.
  consumedQueueRows.clear();
  unwireNotification?.();
  unwireNotification = null;
  unwireReady?.();
  unwireReady = null;
}

function rewireClient(client: AppwireClientLike): void {
  if (client === getWiredClient()) return;
  teardownWiring();
  setWiredClient(client);
  // Wire the shared subscription registry here, at connection time, so its
  // notification handler is registered once per connection instead of on the
  // first store action that happens to acquire a thread subscription.
  wireThreadSubscriptions(client);
  unwireNotification = client.onNotification(handleNotification);
  unwireReady = client.onReady(
    readyGenerationCallback(client, getWiredClient, () => {
      const epoch = advanceReadyEpoch();
      const replayAcceptedCopies = consumedQueue.replayAcceptedCopiesOnReady;
      consumedQueue.replayAcceptedCopiesOnReady = false;
      residencyIfCreated?.connection(epoch, true);
      threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
      // onReady is the SAME client reconnecting: its old connection's
      // subscriptions are server-side gone too, even though the client object
      // survives. handleReady re-subscribes the still-tracked refs.

      retireAllOwnedHydrations();
      dispatchReadyClient = null;
      dispatchReadyEpoch = -1;
      dispatchableMutationRefs.clear();
      invalidateHeldHistoriesForReconnect();
      void handleReady(client, getReadyEpoch(), undefined, { replayAcceptedCopies });
    }),
  );
  // onReady only fires on a FUTURE transition into "ready" (AppwireClient/
  // FakeClient both dispatch it from within setState/emitStateChange) — it
  // does NOT fire retroactively for a client that is already ready by the
  // time we subscribe. A manual retry's fresh client is typically already
  // ready at this point (ConnectionBanner awaits the new client's own
  // connect() before ever handing it to connectionStore.connect()), so
  // without this, swapping to an already-ready client would never
  // re-subscribe/re-hydrate this store's tracked refs at all.
  if (client.state === "ready") {
    const replayAcceptedCopies = consumedQueue.replayAcceptedCopiesOnReady;
    consumedQueue.replayAcceptedCopiesOnReady = false;
    residencyIfCreated?.connection(getReadyEpoch(), true);
    invalidateHeldHistoriesForReconnect();
    void handleReady(client, getReadyEpoch(), undefined, { replayAcceptedCopies });
  }
}

// detachClient tears the wiring down when connectionStore loses its client
// (state.client === null — a disconnect or reset). Without it wiredClient
// keeps pointing at the last client and its onNotification/onReady handlers
// stay registered, so a detached client that later reaches "ready" still
// passes readyGenerationCallback's currentClient() guard (which reads
// wiredClient) and runs handleReady for a connection this store no longer
// holds (issue #1749).
function detachClient(): void {
  teardownWiring();
  setWiredClient(null);
}

// A new connection (a reconnect, or a swapped-in client that is already
// ready) cannot be trusted to tell a live merge from a replace by identity
// alone: the daemon it lands on can report the very same boot generation,
// epoch and incarnation the client already held, even though entries were
// missed over the gap (task-15-report.md's "Live-merge gap" concern). Every
// v6 model this store still holds is therefore marked invalid before the
// reconnect's re-read goes out, so that read always replaces whole history
// rather than merging by version. A no-op the first time a client ever
// connects: nothing is tracked yet.
//
// The same connection change also invalidates the resumeOnlyFoldable bit: it
// is the PREVIOUS connection's answer (applyThreadResumeRequirement stamped it
// on a snapshot that connection produced), and the hub's connection-recovery
// fence can refuse a folded turn/start on the new connection. Clearing it here
// - the store's single connection-generation hook - is what keeps a send from
// folding from a bit the current connection has not re-stamped; a fresh read
// on the current connection restores folding.
function invalidateHeldHistoriesForReconnect(): void {
  const { threads, watchedThreads } = threadsStore.getState();
  for (const [ref, model] of threads) {
    if (!displayConfirmedLive(model)) continue;
    const next = invalidateResumeOnlyForReconnect(model.history ? invalidateHistory(model) : model);
    if (next !== model) putThreadModel(ref, next);
  }
  for (const [ref, model] of watchedThreads) {
    const next = invalidateResumeOnlyForReconnect(model.history ? invalidateHistory(model) : model);
    if (next !== model) putWatchedThreadModel(ref, next);
  }
}

// Clears the retained resumeOnlyFoldable bit: the outgoing connection's answer
// on a reconnect, and the shut-down snapshot a status fold ended. A model with
// an absent or already-false bit is returned in place, so neither caller writes
// for the sessions that were not foldable.
function invalidateResumeOnlyForReconnect(model: ThreadModel): ThreadModel {
  return model.resumeOnlyFoldable === true ? { ...model, resumeOnlyFoldable: false } : model;
}

// requireClient reads the client connection.ts wired via
// connectionStore.getState().connect(client) — threads.ts has no
// connect() of its own in the locked interface, so it rides connection.ts's
// single wiring point. The one thing that is threads-specific is the
// defensive rewireClient() call (see above), so it takes only the shared
// resolver and routes every client read through this rewire-aware wrapper -
// nothing here hands out a bare port whose request/onNotification would
// silently skip the rewire.
const { requireClient: resolveCurrentClient } = connectedClientPort("threads");
function requireClient(): AppwireClientLike {
  const client = resolveCurrentClient();
  rewireClient(client);
  return client;
}

// Fork requests whose answer never came, for the life of this page. Pressing
// the same fork again asks for the session the hub may already have made.
const unansweredForks = new UnansweredForks();

async function requestMappingConflict<M extends MethodName>(
  method: M,
  params: MethodTypes[M]["params"],
): Promise<MethodTypes[M]["result"]> {
  const client = requireClient();
  try {
    return await client.request(method, params);
  } catch (err) {
    throw mapConflict(err);
  }
}

// waitForReadyOrRewire resolves once EITHER `client` itself fires its own
// onReady (the common case: the SAME client's automatic reconnect backoff
// lands) OR connectionStore's wired client identity changes out from under
// it (the rarer case: a manual retry - shell/ConnectionBanner.tsx - swaps in
// a genuinely different client while this one is still waiting), or rejects
// once `timeoutMs` elapses with neither. Always cleans up both subscriptions
// and the timer on whichever path settles first.
//
// Subscribes fresh to THIS client's own onReady on every call rather than
// sharing one module-level promise across callers: a single shared promise
// that only ever resolves once per client would need active re-arming every
// time the client leaves "ready" again, and a client that starts out ready
// (the common case - ConnectionBanner's manual retry awaits connect() before
// handing the client to connectionStore.connect()) gives that re-arming
// nothing to trigger off of. A fresh per-call subscription needs no such
// bookkeeping and is correct for every reconnect, not just the first.
function waitForReadyOrRewire(client: AppwireClientLike, timeoutMs: number): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      cleanup();
      reject(new ClientNotReadyError(`threads store: timed out waiting for a ready client after ${timeoutMs}ms`));
    }, timeoutMs);
    const unwireReady = client.onReady(() => {
      cleanup();
      resolve();
    });
    const unsubscribeSwap = connectionStore.subscribe((state) => {
      if (state.client && state.client !== client) {
        cleanup();
        resolve();
      }
    });
    function cleanup(): void {
      clearTimeout(timer);
      unwireReady();
      unsubscribeSwap();
    }
  });
}

// requireReadyClient waits out a reconnect rather than failing the caller
// with AppwireClient's synchronous "cannot call ... while reconnecting"
// rejection - the wait-and-retry shape that used to be hand-duplicated four
// times across ensureThread/watchThread's retry loops below, extracted once
// here and reused by both those call sites and the read-only actions
// (listJobs, listTasks, jobOutput, listModels, loadOlderTurns) that gate on
// it directly.
//
// Issue #195's RCA: transport-level queuing (in client.ts) was rejected as
// unsafe - a queued call retried blind across a reconnect could double-fire
// a non-idempotent mutation whose first attempt the server may already be
// executing. Read-only calls carry no such risk, so instead of queuing at
// the transport, callers that can safely blind-retry wait HERE for the
// client to become ready (or be rewired to one that already is), then issue
// one direct request() against a client already confirmed ready. Mutations
// (setModel, rename, compact, ..., and the outbox's own
// enqueueMutationIntent gate) deliberately do NOT call this - they keep
// AppwireClient's synchronous rejection, so a caller retrying a mutation
// whose first attempt may already be executing server-side can never have
// both attempts land. A composer message pressed while the client is away
// does not wait here either: its first attempt waits in the outbox (see
// waitsForConnection). The one mutation that does wait here is
// enqueueMutationIntent's storage-failure fallback send
// (dispatchMutationDirectly): it reuses ONE clientMutationId across its
// attempts, so the daemon dedups a replay and the double-land reason above
// does not hold.
//
// Loops rather than waiting once: a rewire mid-wait can land on a client
// that is ALSO not yet ready (a fresh client still mid-handshake), so this
// re-arms the wait on whatever client is current until one is actually
// ready or the shared deadline (not reset per iteration) elapses. Always
// returns the CURRENT client (a fresh requireClient() read) once ready,
// never one read before the wait.
//
// Bounded by timeoutMs so a genuinely-down hub cannot hang a caller forever:
// on timeout, throws ClientNotReadyError (protocol/errors.ts) rather than
// AppwireClient's own rejection text, so a caller can tell "gave up after
// waiting" apart from "rejected immediately" - and so friendlyErrorMessage/
// errorKind (protocol/errors.ts) still classify it as hub-unreachable for a
// caller that wants the same friendly message either way (see
// stores/activitySummary.ts's refreshRoot).
const REQUIRE_READY_TIMEOUT_MS = 15_000;

async function requireReadyClient(timeoutMs = REQUIRE_READY_TIMEOUT_MS): Promise<AppwireClientLike> {
  const deadline = Date.now() + timeoutMs;
  let client = requireClient();
  while (client.state !== "ready") {
    const remaining = deadline - Date.now();
    if (remaining <= 0) {
      throw new ClientNotReadyError(`threads store: timed out waiting for a ready client after ${timeoutMs}ms`);
    }
    await waitForReadyOrRewire(client, remaining);
    client = requireClient();
  }
  return client;
}

function replaceThread(
  models: ReadonlyMap<string, ThreadModel>,
  ref: string,
  update: (model: ThreadModel) => ThreadModel,
): ReadonlyMap<string, ThreadModel> {
  const current = models.get(ref);
  if (!current) return models;
  return shardedMap(models).with(ref, update(current));
}

const lifecycleActions = createThreadLifecycleActions({
  getStore: () => threadsStore,
  REQUIRE_READY_TIMEOUT_MS,
  cacheLifetimeHeld,
  dispatchableMutationRefs,
  ensureGenerations,
  heldBackgroundOverlays,
  inflightHydrates,
  inflightWatchHydrates,
  mutationStateGenerations,
  ownedThreadHydrations,
  ownedWatchedHydrations,
  pendingThreadHydrations,
  pendingWatchedHydrations,
  previewEntries,
  threadReadSequences,
  trackedHydrationAttempts,
  trackedHydrationCompletions,
  watchGenerations,
  watchHydratedIncludeTurns,
  watchIncludeTurns,
  watchRefCounts,
  getResidencyIfCreated: () => residencyIfCreated,
  beginThreadHydration: (...a) => beginThreadHydration(...a),
  beginWatchedHydration: (...a) => beginWatchedHydration(...a),
  clearThreadRepairingIfUnowned,
  dropUnpinnedModel: (...a) => dropUnpinnedModel(...a),
  endResumeSwap: (fromRef) => endResumeSwap(fromRef),
  getMutationRuntime: (...a) => getMutationRuntime(...a),
  hydrationIntentFor,
  hydrationOwnerGeneration,
  olderItemsParams,
  openOwnedHydration,
  outlineWritesSuppressed,
  publishAndReconcileThreadHydration: (...a) => publishAndReconcileThreadHydration(...a),
  publishWatchedHydration: (...a) => publishWatchedHydration(...a),
  putThreadModel,
  readThreadHydration: (...a) => readThreadHydration(...a),
  rearmRestartBlockingObligation,
  refreshMutationPins: (...a) => refreshMutationPins(...a),
  refreshTrackedThread,
  refreshTrackedThreadNow,
  registerHydrationCompletion,
  registerHydrationSettlement,
  removeThreadModel,
  removeWatchedThreadModel,
  requireClient,
  requireReadyClient,
  retireCanonicalHydrationOwnership,
  retireOwnedHydration,
  retirePendingHydration: (...a) => retirePendingHydration(...a),
  retireTrackedHydrationRegistration,
  retryTrackedHydration,
  savedFallbackPageParams,
  scheduleMutationDispatch: (runtime, targetRefs) => scheduleMutationDispatch(runtime, targetRefs),
  settleOwnedHydration,
  syncTranscriptResidencyOwners: (...a) => syncTranscriptResidencyOwners(...a),
  trackedThreadModel,
});

const controlActions = createThreadControlActions({
  getStore: () => threadsStore,
  dispatchableMutationRefs,
  goalUpdateGenerations,
  modelListsByHost,
  notesLatestIntentSequences,
  notesUpdateGenerations,
  resolvedEscalationsFor,
  unansweredForks,
  watchRefCounts,
  armShutdownDispatchGate: (...a) => armShutdownDispatchGate(...a),
  beginSharedSubmission: (...a) => beginSharedSubmission(...a),
  beginStop: (...a) => beginStop(...a),
  cancelPendingUserIntents: (...a) => cancelPendingUserIntents(...a),
  cancelResumeSwapTarget: (toRef) => cancelResumeSwapTarget(toRef),
  cancelUnattemptedMutations: (...a) => cancelUnattemptedMutations(...a),
  discardCanceledMutations: (...a) => discardCanceledMutations(...a),
  endSharedSubmission: (...a) => endSharedSubmission(...a),
  endStop: (...a) => endStop(...a),
  enqueueCommittedMutation: (...a) => enqueueCommittedMutation(...a),
  enqueueMutation: (...a) => enqueueMutation(...a),
  enqueueMutationIntent: (...a) => enqueueMutationIntent(...a),
  getMutationRuntime: (...a) => getMutationRuntime(...a),
  handleNotification: (n) => handleNotification(n),
  markStopping: (...a) => markStopping(...a),
  noteMutationStateChange,
  noteUnsentMessage: (...a) => noteUnsentMessage(...a),
  notifyMutationPersistence: (...a) => notifyMutationPersistence(...a),
  putThreadModels,
  refreshMutationPinAfterRemoval: (...a) => refreshMutationPinAfterRemoval(...a),
  refreshMutationPins: (...a) => refreshMutationPins(...a),
  refreshWatchedThread,
  replaceThread,
  requestMappingConflict,
  requireClient,
  requireMutationRuntime: (...a) => requireMutationRuntime(...a),
  requireReadyClient,
  resumeFencedForSend: (...a) => resumeFencedForSend(...a),
  resumeSwapTargetFor: (ref) => resumeSwapTargetFor(ref),
  retryPendingInputNow: (...a) => retryPendingInputNow(...a),
  scheduleMutationDispatch: (...a) => scheduleMutationDispatch(...a),
  sendMutationIntent: (...a) => sendMutationIntent(...a),
  syncTranscriptResidencyOwners: (...a) => syncTranscriptResidencyOwners(...a),
  takenBackMessage: (...a) => takenBackMessage(...a),
  trackedThreadModel,
});

export const threadsStore = createStore<ThreadsStoreState>(() => ({
  threads: ShardedMap.empty(),
  mutationWriteStalled: false,
  mutationReconciliationFailures: new Set(),
  mutationReconciliationStorageBlocked: new Set(),
  restartBlockingObligations: new Map(),
  mutationAuthorityRefs: new Set(),
  mutationSnapshotRefs: new Set(),
  transientRefusalPaces: new Map(),
  pendingProjectionLoadedRefs: new Set(),
  resumedIdentities: new Map(),
  resumeFailures: new Map(),
  stoppingRefs: new Set(),
  frameTimes: new Map(),
  hydrations: new Map(),
  localOpenings: new Map(),
  watchedThreads: ShardedMap.empty(),
  deletedRefs: new Set(),
  repairingRefs: new Set(),
  cacheLifetimes: new Map(),
  clearInFlight: undefined,
  ...lifecycleActions,
  ...controlActions,
}));

const resumeStop = createThreadsResumeStop({
  threadsStore,
  getMutationRuntime: () => mutationRuntime,
  dispatchableMutationRefs,
  inflightDurableEnqueues,
  watchRefCounts,
  cancelUnattemptedMutations: (...a) => cancelUnattemptedMutations(...a),
  deleteDispatchableRef,
  dispatchReplayGateOpen: (...a) => dispatchReplayGateOpen(...a),
  hasUndeliveredMutation,
  noteHandledMutation,
  noteMutationStateChange,
  noteUndeliveredMutation,
  notifyMutationPersistence: (...a) => notifyMutationPersistence(...a),
  notifyReadyForMutationDispatch: (...a) => notifyReadyForMutationDispatch(...a),
  scheduleMutationDispatch: (...a) => scheduleMutationDispatch(...a),
  syncTranscriptResidencyOwners: (...a) => syncTranscriptResidencyOwners(...a),
});

const outboxRuntime = createThreadsOutboxRuntime({
  threadsStore,
  getMutationRuntime: () => mutationRuntime,
  setMutationRuntime: (runtime) => {
    mutationRuntime = runtime;
  },
  mutationStorageForTests: () => mutationStorageForTests,
  createMutationBroadcastChannelForTests: () => createMutationBroadcastChannelForTests,
  dispatchReadyClient: () => dispatchReadyClient,
  dispatchReadyEpoch: () => dispatchReadyEpoch,
  backpressureRetryScheduler: () => resumeStop.backpressureRetryScheduler,
  residencyIfCreated: () => residencyIfCreated,
  cacheLifetimeHeld,
  dispatchableMutationRefs,
  failedAcceptedCopyReplays,
  inFlightResumes: resumeStop.inFlightResumes,
  inflightHydrates,
  mutationPersistenceListeners,
  unsentMessageListeners,
  recordedElsewhereListeners,
  mutationStateGenerations,
  notesLatestIntentSequences,
  notesUpdateGenerations,
  pendingMutationReconciliations,
  pendingThreadHydrations,
  pendingWatchedHydrations,
  previewEntries,
  shutdownDispatchGates: resumeStop.shutdownDispatchGates,
  threadReadSequences,
  threadsIndex,
  watchRefCounts,
  clearThreadRepairingIfUnowned,
  deleteCachedRefs: (...a) => deleteCachedRefs(...a),
  discardCanceledMutations: (...a) => discardCanceledMutations(...a),
  discardSupersededInstanceCanceled,
  discoveryReadIsCurrent,
  dispatchReplayGateOpen: (...a) => dispatchReplayGateOpen(...a),
  forgetConsumedQueueRows: (...a) => forgetConsumedQueueRows(...a),
  handleReady,
  invalidateGoalResponseFallback,
  noteHandledMutation,
  noteMutationStateChange,
  putThreadModels,
  replaceThread,
  replaceUndeliveredMutations,
  resumeOnlyDispatchable: (...a) => resumeOnlyDispatchable(...a),
  retireCanonicalHydrationOwnership,
  retireOwnedHydration,
  retirePendingHydration: (...a) => retirePendingHydration(...a),
  retireTrackedHydrationRegistration,
  retryTrackedHydration,
  retryWatchedHydration,
  syncTranscriptResidencyOwners: (...a) => syncTranscriptResidencyOwners(...a),
  trackedThreadModel,
});

const enqueue = createThreadsEnqueue({
  threadsStore,
  INDEXEDDB_UNAVAILABLE: outboxRuntime.INDEXEDDB_UNAVAILABLE,
  dispatchableMutationRefs,
  inflightDurableEnqueues,
  ownedThreadHydrations,
  pendingMutationReconciliations,
  pendingThreadHydrations,
  watchRefCounts,
  currentDispatchClient: outboxRuntime.currentDispatchClient,
  deleteDispatchableRef,
  getMutationRuntime: outboxRuntime.getMutationRuntime,
  hasUndeliveredMutation,
  noteMutationStateChange,
  noteUndeliveredMutation,
  notifyMutationPersistence: outboxRuntime.notifyMutationPersistence,
  requireClient,
  requireReadyClient,
  resumeFencedForSend: resumeStop.resumeFencedForSend,
  syncTranscriptResidencyOwners: (...a) => syncTranscriptResidencyOwners(...a),
  trackedThreadModel,
  wakeForegroundDuringRecovery: outboxRuntime.wakeForegroundDuringRecovery,
});

const recovery = createThreadsRecovery({
  threadsStore,
  dispatchReadyEpoch: () => dispatchReadyEpoch,
  pendingMutationReconciliations,
  pendingThreadHydrations,
  watchRefCounts,
  currentDispatchClient: outboxRuntime.currentDispatchClient,
  handleDiscoveredMutations: outboxRuntime.handleDiscoveredMutations,
  handleReady,
  isCurrentMutationRuntime: outboxRuntime.isCurrentMutationRuntime,
  noteHandledMutation,
  noteMutationStateChange,
  noteUnsentMessage: outboxRuntime.noteUnsentMessage,
  notifyMutationPersistence: outboxRuntime.notifyMutationPersistence,
  outboxWriteDeps,
  requireMutationRuntime: outboxRuntime.requireMutationRuntime,
  resumeFencedForSend: resumeStop.resumeFencedForSend,
  sendResumesModel: enqueue.sendResumesModel,
  syncTranscriptResidencyOwners: (...a) => syncTranscriptResidencyOwners(...a),
  trackedThreadModel,
});

const {
  daemonlessResends,
  subscribeUnsentMessages,
  noteUnsentMessage,
  subscribeRecordedElsewhere,
  publishRecordedElsewhere,
  latestReadSequence,
  announceRecorded,
  isCurrentMutationRuntime,
  notifyMutationPersistence,
  dropUnpinnedModel,
  refreshMutationPins,
  refreshMutationPinAfterRemoval,
  scheduleMutationDispatch,
  wakeForegroundDuringRecovery,
  notifyReadyForMutationDispatch,
  transientRefusalRetryPending,
  getMutationRuntime,
  requireMutationRuntime,
  subscribeMutationPersistence,
  readMutationPersistence,
  takenBackMessage,
} = outboxRuntime;
const {
  installHydrationRetrySchedulerForTests,
  installBackpressureRetrySchedulerForTests,
  installResumeRetrySchedulerForTests,
  activeStops,
  cancelPendingUserIntents,
  markStopping,
  beginStop,
  endStop,
  armShutdownDispatchGate,
  resumeStopFence,
  resumeStopBaseline,
  resumeFencedForSend,
  endResumeSwap,
  resumeSwapTargetFor,
  cancelResumeSwapTarget,
} = resumeStop;
const {
  retryBlockedBySnapshot,
  retryBlockedForTarget,
  retryBlockedMutation,
  editQueuedMutation,
  removeQueuedMutation,
  installQueuedMutationProjection,
  captureRecoveryStopBarrier,
  readRecoveryWithStopEpoch,
  updateRecoveryMutation,
  preserveRecoveryMutation,
  discardRecoveryMutation,
  resendRecoveryMutation,
  retryUnansweredClear,
} = recovery;
const {
  installResumeOnlyProjection,
  setPendingProjectionLoaded,
  hasBlockedUnknown,
  hasQueuedNonSend,
  retryPendingInputNow,
  beginSharedSubmission,
  endSharedSubmission,
  resumeOnlyModel,
  sendResumesModel,
  sendDrivenModel,
  resumeOnlyDispatchable,
  noteSaveWaits,
  dispatchReplayGateOpen,
  subscribeDirectSendAdmission,
  sendMutationIntent,
  enqueueMutationIntent,
  enqueueCommittedMutation,
  enqueueMutation,
} = enqueue;

export {
  captureRecoveryStopBarrier,
  discardRecoveryMutation,
  editQueuedMutation,
  hasBlockedUnknown,
  hasQueuedNonSend,
  installBackpressureRetrySchedulerForTests,
  installHydrationRetrySchedulerForTests,
  installQueuedMutationProjection,
  installResumeOnlyProjection,
  installResumeRetrySchedulerForTests,
  latestReadSequence,
  noteSaveWaits,
  notifyReadyForMutationDispatch,
  preserveRecoveryMutation,
  readMutationPersistence,
  readRecoveryWithStopEpoch,
  removeQueuedMutation,
  resendRecoveryMutation,
  resumeOnlyDispatchable,
  resumeOnlyModel,
  resumeStopBaseline,
  resumeStopFence,
  retryBlockedBySnapshot,
  retryBlockedForTarget,
  retryBlockedMutation,
  retryUnansweredClear,
  sendDrivenModel,
  sendResumesModel,
  setPendingProjectionLoaded,
  subscribeDirectSendAdmission,
  subscribeMutationPersistence,
  subscribeRecordedElsewhere,
  subscribeUnsentMessages,
  transientRefusalRetryPending,
  updateRecoveryMutation,
};

const consumedQueue = createConsumedQueue({
  threadReadSequence: (ref) => threadReadSequences.get(ref) ?? 0,
  clearAcceptedCopyReplayKey: (ref) => acceptedCopyReplayKeys.delete(ref),
  notifyMutationPersistence,
  announceRecorded,
  refreshMutationPins,
});

const threadsCache = createThreadsCache({
  store: threadsStore,
  previewEntries,
  cacheLifetimeHeld,
  watchRefCounts,
  watchIncludeTurns,
  threadsIndex,
  pendingThreadHydrations,
  pendingWatchedHydrations,
  clearHydrationDemands,
  getResidency: () => residencyIfCreated,
  setResidency: (residency) => {
    residencyIfCreated = residency;
  },
  outlineWritesSuppressed,
  putThreadModel,
  putThreadModels,
  hydrationOwnerActive,
  hydrationOwnerGeneration,
  retirePendingHydration: (ref, pending, map) => retirePendingHydration(ref, pending, map),
  requireReadyClient,
  retryTrackedHydration,
  retryWatchedHydration,
  refreshTrackedThread,
  refreshTrackedThreadNow,
  refreshWatchedThread,
});

const threadsNotifications = createThreadsNotifications({
  store: threadsStore,
  activeStops,
  invalidateResumeOnlyForReconnect,
  modelCatalogUpdatedHost,
  modelListsByHost,
  currentRefsByThreadId,
  currentAppliedSequences,
  trackedThreadModel,
  pendingThreadHydrations,
  pendingWatchedHydrations,
  threadsIndex,
  watchedThreadsIndex,
  heldBackgroundOverlays,
  watchIncludeTurns,
  reserveResidencyPending: (ref, bytes) => reserveResidencyPending(ref, bytes),
  scheduleOwnedHydrationRetry,
  invalidateGoalResponseFallback,
  invalidateNotesResponseFallback,
  getMutationRuntime,
  consumeQueueRows: consumedQueue.consumeQueueRows,
  noteMutationStateChange,
  pendingConsumedSettlements: consumedQueue.pendingConsumedSettlements,
  consumedQueueRows: consumedQueue.consumedQueueRows,
  pruneConsumedQueueRows: consumedQueue.pruneConsumedQueueRows,
  settleConsumedFromModel: consumedQueue.settleConsumedFromModel,
  publishRecordedElsewhere,
  announceRecorded,
  refreshMutationPins,
  handleReady,
  refreshTrackedThread,
  refreshWatchedThread,
  hydrationIntentFor,
});

const hydrationRead = createThreadsHydrationRead({
  store: threadsStore,
  watchRefCounts,
  pendingThreadHydrations,
  pendingWatchedHydrations,
  heldBackgroundOverlays,
  previewEntries,
  threadReadSequences,
  clearHydrationDemands,
  resolvedEscalationsByRef,
  threadReadsByRef,
  putThreadModel,
  putWatchedThreadModel,
  hydrationOwnerGeneration,
  openOwnedHydration,
  settleOwnedHydration,
  scheduleOwnedHydrationRetry,
  releaseResidencyPending: (ref, bytes) => releaseResidencyPending(ref, bytes),
  markCacheSessionsDeleted: threadsCache.markCacheSessionsDeleted,
  getMutationRuntime,
  isCurrentMutationRuntime,
  noteMutationStateChange,
  noteHandledMutation,
  notifyMutationPersistence,
  refreshMutationPins,
});

const hydrationPublish = createThreadsHydrationPublish({
  store: threadsStore,
  getResidency: () => residencyIfCreated,
  transcriptResidency: threadsCache.transcriptResidency,
  resolvedEscalationsByRef,
  threadReadsByRef,
  pendingThreadHydrations,
  pendingWatchedHydrations,
  trackedHydrationAttempts,
  threadReadSequences,
  mutationStateGenerations,
  discoveryReadGenerations,
  pendingMutationReconciliations,
  dispatchableMutationRefs,
  daemonlessResends,
  currentAdmissions,
  currentAppliedSequences,
  putThreadModel,
  putWatchedThreadModel,
  setCurrentThreadId,
  storeWatchedModel,
  settleOwnedHydration,
  foldNotificationForStore: threadsNotifications.foldNotificationForStore,
  hydrationIntentFor,
  invalidateGoalResponseFallback,
  invalidateNotesResponseFallback,
  outlineWritesSuppressed,
  refreshTrackedThread,
  refreshWatchedThread,
  getMutationRuntime,
  isCurrentMutationRuntime,
  notifyMutationPersistence,
  announceRecorded,
  refreshMutationPins,
  discardSupersededInstanceCanceled,
  outboxWriteDeps,
  pruneConsumedQueueRows: consumedQueue.pruneConsumedQueueRows,
  retireUnlistedQueueRows: consumedQueue.retireUnlistedQueueRows,
  tellsSessionState,
  publishRecordedElsewhere,
  settleConsumedFromModel: consumedQueue.settleConsumedFromModel,
});

const {
  acceptedCopyReplayKeys,
  releaseResidencyPending,
  reserveResidencyPending,
  retirePendingHydration,
  beginThreadHydration,
  beginWatchedHydration,
  publishWatchedHydration,
  publishAndReconcileThreadHydration,
} = hydrationPublish;
const { readThreadHydration, discardCanceledMutations, cancelUnattemptedMutations } = hydrationRead;
const { conversationSnapshots, changedThreadRefs, handleNotification } = threadsNotifications;
const { consumedQueueEntriesFor, forgetConsumedQueueRows, acceptedCopyReplayRefs, consumedQueueRows } = consumedQueue;
const {
  previewCachedThread,
  releaseCachedThreadPreview,
  markCacheSessionsDeleted,
  deleteCachedRefs,
  clearCachedSessions,
  countCachedSessions,
  subscribeCacheWrites,
  syncTranscriptResidencyOwners,
  transcriptResidency,
  installOutlineCacheHooks,
} = threadsCache;

export {
  changedThreadRefs,
  clearCachedSessions,
  consumedQueueEntriesFor,
  countCachedSessions,
  markCacheSessionsDeleted,
  previewCachedThread,
  releaseCachedThreadPreview,
  subscribeCacheWrites,
};

// The single reactive trigger for rewireClient: every connectionStore
// change is checked for a (possibly new) client, and rewireClient itself
// no-ops unless the reference actually changed — so this fires harmlessly
// on state-only changes (e.g. a client's own onStateChange mirroring) too.
// Registered once, at module load, same lifetime as this module's other
// singleton bookkeeping (the thread owners, wiredClient, ...).
// Module-load side effects (exact original order):
connectionStore.subscribe((state) => {
  if (state.client?.state !== "ready") consumedQueue.replayAcceptedCopiesOnReady = true;
  const current = threadsStore.getState();
  if (
    state.client?.state !== "ready" &&
    (current.mutationAuthorityRefs.size > 0 || current.mutationSnapshotRefs.size > 0)
  ) {
    threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
  }
  if (state.client) rewireClient(state.client);
  else if (getWiredClient() !== null) detachClient();
});

installEntryRouteHost({ store: threadsStore });
attachCacheChannel(threadsCache.onCacheChannelMessage);

export async function settleBackgroundTranscriptsForTests(): Promise<void> {
  // The reduced residency owns no disk work (its settled() is a no-op). The
  // outline cache writes are drained separately. Like the residency, this must
  // not await an issued network hydration: a caller's read may legitimately
  // never settle.
  await residencyIfCreated?.settled();
  await settleOutlineWritesForTests();
}

/** @internal Observe actual store hydration before the entry commit, without issuing a read. */
export async function settleEntryTranscriptForTests(ref: string): Promise<void> {
  await trackedHydrationCompletions.get(ref);
  await settleOutlineWritesForTests();
}

export function backgroundTranscriptSnapshotForTests(): TranscriptResidencySnapshot {
  return (
    residencyIfCreated?.snapshot() ?? {
      residentBytes: 0,
      pendingBytes: 0,
      workerBytes: 0,
      diskWorkers: 0,
      networkHydrations: 0,
      queuedHydrationRefs: [],
      committedWrites: 0,
      refs: new Map(),
    }
  );
}

export function pendingThreadHydrationUpdatesForTests(): readonly ReceivedTranscriptUpdate[] {
  return [...pendingThreadHydrations.values()].flatMap((pending) => pending.notifications);
}

export function pendingThreadHydrationBaseModelsForTests(): readonly ThreadModel[] {
  return [...pendingThreadHydrations.values()].flatMap((pending) => (pending.baseModel ? [pending.baseModel] : []));
}

export function acquireBackgroundThread(ref: string): BackgroundThreadLease {
  beginCanonicalThreadClaim(ref);
  holdBackground(ref);
  syncTranscriptResidencyOwners(ref);
  nextBackgroundLeaseSequence(ref);
  const ownerGenerationAtAcquire = ownerGeneration(ref);
  syncThreadSubscription(ref, watchRefCounts);

  let settleRetired: (() => void) | undefined;
  let stopWatchingReadyGeneration: (() => void) | undefined;
  const retired = new Promise<void>((resolve) => {
    settleRetired = resolve;
  });
  const acquisition = (async () => {
    if (threadsStore.getState().deletedRefs.has(ref) || displayConfirmedLive(threadsStore.getState().threads.get(ref)))
      return;
    try {
      const client = await requireReadyClient();
      const epoch = getReadyEpoch();
      if (client !== getWiredClient()) return;
      stopWatchingReadyGeneration = watchReadyGenerationRetirement(epoch, () => settleRetired?.());
      if (ownerGeneration(ref) !== ownerGenerationAtAcquire || !canonicalThreadOwnerActive(ref)) return;
      const completion = trackedHydrationCompletions.get(ref);
      if (completion) {
        await completion;
        return;
      }
      const inflight = inflightHydrates.get(ref);
      if (inflight) {
        await inflight.catch(() => null);
        return;
      }
      // Subscription membership alone says nothing about the cached history.
      if (displayConfirmedLive(threadsStore.getState().threads.get(ref))) return;
      await refreshTrackedThread(client, epoch, ref, false, { intent: "background" });
    } catch {
      // `ready` settles after its first bounded attempt, not as a currentness
      // certificate. The existing owner-scoped retry scheduler owns recovery.
    }
  })();
  const ready = Promise.race([acquisition, retired]).finally(() => stopWatchingReadyGeneration?.());

  let releasePromise: Promise<void> | undefined;
  return {
    ready,
    release(): Promise<void> {
      if (releasePromise) return releasePromise;
      settleRetired?.();
      const remaining = releaseBackground(ref);
      syncTranscriptResidencyOwners(ref);
      if (remaining > 0) {
        releasePromise = Promise.resolve();
        return releasePromise;
      }
      const releaseGeneration = nextBackgroundLeaseSequence(ref);
      setFinalReleaseOwner(ref, releaseGeneration);
      if (!canonicalThreadOwnerActive(ref)) {
        // A held attempt cannot certify a released owner's final state. Retire
        // it synchronously so its late response cannot publish into a new life.
        retireCanonicalThreadIfUnowned(
          ref,
          previewEntries,
          retireCanonicalHydrationOwnership,
          clearThreadRepairingIfUnowned,
        );
        const pending = pendingThreadHydrations.get(ref);
        if (pending) retirePendingHydration(ref, pending, pendingThreadHydrations);
        inflightHydrates.delete(ref);
        trackedHydrationCompletions.delete(ref);
      }
      releasePromise = (async () => {
        // Yield once so a publication routed in the same turn is observed
        // before the owner census decides whether to drop the model.
        await Promise.resolve();
        if (isFinalReleaseOwner(ref, releaseGeneration)) clearFinalReleaseOwner(ref);
        if (backgroundLeaseSequence(ref) !== releaseGeneration || canonicalThreadOwnerActive(ref)) return;
        dropUnpinnedModel(ref);
        syncThreadSubscription(ref, watchRefCounts);
      })();
      return releasePromise;
    },
  };
}

// React reads the live store on every render. Only its wakeups share a deadline;
// ref-specific listeners compare against the state before the whole burst.
const presentationListeners = new Set<Parameters<typeof threadsStore.subscribe>[0]>();
let pendingPresentation: { previous: ThreadsStoreState; timer: ReturnType<typeof setTimeout> } | undefined;

function cancelPresentation(): void {
  if (!pendingPresentation) return;
  clearTimeout(pendingPresentation.timer);
  pendingPresentation = undefined;
}

function presentThreads(previous: ThreadsStoreState): void {
  cancelPresentation();
  for (const listener of presentationListeners) listener(threadsStore.getState(), previous);
}

threadsStore.subscribe((_state, previous) => {
  if (presentationListeners.size === 0) return;
  if (previous === threadsNotifications.beforeStreamDelta) {
    pendingPresentation ??= { previous, timer: setTimeout(() => presentThreads(previous), 60) };
  } else {
    presentThreads(pendingPresentation?.previous ?? previous);
  }
});

export const subscribeThreadPresentation: typeof threadsStore.subscribe = (listener) => {
  presentationListeners.add(listener);
  return () => {
    presentationListeners.delete(listener);
    if (presentationListeners.size === 0) cancelPresentation();
  };
};

const threadPresentation = { ...threadsStore, subscribe: subscribeThreadPresentation };

export function useThreadsStore(): ThreadsStoreState;
export function useThreadsStore<T>(selector: (state: ThreadsStoreState) => T): T;
export function useThreadsStore<T>(selector?: (state: ThreadsStoreState) => T): T | ThreadsStoreState {
  // Not a real conditional hook call - see stores/connection.ts's own
  // useConnectionStore for the full explanation (zustand's useStore has a
  // `selector = identity` JS default param, so both arms run identically).
  // biome-ignore lint/correctness/useHookAtTopLevel: same hook both arms, JS default param not a real conditional - see stores/connection.ts
  return selector ? useStore(threadPresentation, selector) : useStore(threadPresentation);
}

// Activity and liveness consumers subscribe directly to the current thread.
export function useConversationModel(ref: string): ThreadModel | undefined {
  return useThreadsStore((state) => {
    const model = state.threads.get(ref);
    return model && (conversationSnapshots.get(model) ?? model);
  });
}

// Transcript updates must not disturb a draft. Press handlers independently
// check the live thread before dispatching a command or submitting input.
export function useComposerModel(ref: string) {
  return useThreadsStore(
    useShallow((state) => {
      const thread = state.threads.get(ref);
      if (!thread) return undefined;
      return {
        harness: thread.harness,
        parentRef: thread.parentRef,
        status: thread.status,
        capabilities: thread.capabilities,
        capabilitySource: thread.capabilitySource,
        resumeRequired: thread.resumeRequired,
        resumeOnlyFoldable: thread.resumeOnlyFoldable,
        queue: thread.queue,
        diagnostics: thread.diagnostics,
        skills: thread.skills,
        tasks: thread.tasks,
        goal: thread.goal,
        activeTurnId: thread.activeTurnId,
      };
    }),
  );
}

/**
 * The body hydrator a session renders with. Hydration creates it, so the
 * hydration counter is part of the snapshot: the first cached or network
 * publish makes it appear without a separate subscription.
 */
export function useOutlineHydrator(ref: string): BodyHydrator | undefined {
  // Re-render on live hydration bumps as well as pre-ready cache preview paint
  // and teardown transitions.
  useThreadsStore((state) => (state.hydrations.get(ref) ?? 0) * 2 + (state.threads.has(ref) ? 1 : 0));
  return outlineHydratorFor(ref);
}

// resetThreadsStoreForTests resets every module-private/store field to its
// initial state. threads.ts is a singleton store (one Map, one refcount
// table, one wired-client marker) shared by the whole app, so
// threads.test.ts must reset it between tests to keep them isolated — no
// production code should ever call this. Calls the previous wiring's own
// unwire functions (rather than just dropping the references) so the next
// test's first rewireClient() call never fires a stale unwire closure from
// an unrelated, already-discarded FakeClient.
export function resetThreadsStoreForTests(): void {
  resolvedEscalationsByRef.clear();
  threadReadsByRef.clear();
  resetEntryTranscriptRoutesForTests();
  residencyIfCreated?.dispose();
  residencyIfCreated = undefined;
  currentAdmissions.clear();
  currentAppliedSequences.clear();
  currentThreadIds.clear();
  currentRefsByThreadId.clear();
  resumeStop.reset();
  resetHumanNoteDrafts();
  notesLatestIntentSequences.clear();
  resetTasksPanelStoreForTests();
  if (mutationRuntime) {
    mutationRuntime.active = false;
    void mutationRuntime.outbox.stop();
    mutationRuntime.storage.close();
    mutationRuntime = null;
  }
  mutationStorageForTests = null;
  createMutationBroadcastChannelForTests = () => {
    const channel = new EventTarget();
    return Object.assign(channel, {
      postMessage() {},
      close() {},
    });
  };
  retireAllOwnedHydrations();
  inflightDurableEnqueues.clear();
  undeliveredMutationIds.clear();
  mutationStateGenerations.clear();
  discoveryReadGenerations.clear();
  dispatchableMutationRefs.clear();
  outboxRuntime.reset();
  dispatchReadyClient = null;
  dispatchReadyEpoch = -1;
  consumedQueue.reset();
  failedAcceptedCopyReplays.clear();
  resetThreadOwnersForTests();
  cacheLifetimeHeld.clear();
  // A pre-reset ensure may still await the cache. Do not reuse its generation
  // when the next test claims the same ref, or that old client can re-enter.
  for (const [ref, generation] of ensureGenerations) ensureGenerations.set(ref, generation + 1);
  previewEntries.clear();
  goalUpdateGenerations.clear();
  notesUpdateGenerations.clear();
  inflightHydrates.clear();
  resetCacheLifetimeForTests();
  trackedHydrationCompletions.clear();
  pendingThreadHydrations.clear();
  pendingMutationReconciliations.clear();
  watchRefCounts.clear();
  inflightWatchHydrates.clear();
  pendingWatchedHydrations.clear();
  clearHydrationDemands.clear();
  watchGenerations.clear();
  watchIncludeTurns.clear();
  watchHydratedIncludeTurns.clear();
  releaseThreadSubscriptions();
  threadsIndex.clear();
  watchedThreadsIndex.clear();
  modelListsByHost.clear();
  unwireNotification?.();
  unwireReady?.();
  unwireNotification = null;
  unwireReady = null;
  resetWiredClientForTests();
  // replace:true, rebuilt from getInitialState() rather than a partial merge
  // onto whatever threadsStore currently holds: Zustand's default setState
  // does Object.assign({}, state, partial), which copies every OTHER
  // current property - including any action method a test has vi.spyOn'd,
  // like send/queue/steer - forward into the new state object unchanged. A
  // spy installed before any later setState call (e.g. this file's own
  // focusSession helper, called after vi.spyOn(threadsStore.getState(),
  // "send") in CommandPalette.test.tsx) therefore survives vi.restoreAllMocks()
  // forever: restoreAllMocks() only restores the ORIGINAL object it patched,
  // not the merged object that has since superseded it as threadsStore's
  // current state. getInitialState() returns Zustand's own pristine,
  // closure-captured-once state object, untouched by any setState call ever
  // made, so rebuilding from it guarantees no stale spy on any action method
  // can outlive this reset (kata ycet).
  threadsStore.setState(
    {
      ...threadsStore.getInitialState(),
      threads: ShardedMap.empty(),
      frameTimes: new Map(),
      hydrations: new Map(),
      watchedThreads: ShardedMap.empty(),
      deletedRefs: new Set(),
      repairingRefs: new Set(),
      cacheLifetimes: new Map(),
      clearInFlight: undefined,
    },
    true,
  );
  resetOutlineTranscriptSyncForTests();
  installOutlineCacheHooks();
}

// The outline cache module never imports the store. The store installs the
// state it needs to gate writes and to ask for an authoritative repair.
installOutlineCacheHooks();
