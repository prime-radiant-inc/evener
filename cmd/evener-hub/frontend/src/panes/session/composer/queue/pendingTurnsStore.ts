import {
  type ComposerMention,
  type ImageMarkerRange,
  pendingProjectionKey,
  type ThreadModel,
} from "@evener/appwire-client";
import {
  awaitingFirstFrameSend,
  blockedEntriesIncludingDisplayed,
  type ConsumedQueueEntry,
  canceledEntries,
  createMutationProjectionFence,
  createPendingTurnsStore,
  createSubmissionRunner,
  deliveredSourceIds,
  type MutationPersistencePort,
  type MutationPersistenceSnapshot,
  type MutationProjectionRefresh,
  outboxEntriesByState,
  ownPendingTurnInput,
  type PendingMessage,
  type PendingTurnsDraftPort,
  type PendingTurnsThreadsPort,
  projectPendingMessages,
  recoveryEntries,
  transcriptMutationIds,
  wireMutationCommitFeed,
} from "@evener/appwire-client/state/mutation";
import { useCallback, useEffect, useMemo, useRef, useSyncExternalStore } from "react";
import { useStore } from "zustand";
import { attachmentPreviewUrls } from "../../../../stores/attachmentHydration";
import { isOwnMutationRecord } from "../../../../stores/mutationClientIdentity";
import type {
  MutationAttachment,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecoveryRecord,
  MutationStopCapture,
} from "../../../../stores/mutationOutbox";
import type {
  DisplayedRecoveryStopCapture,
  MutationRecoveryResendResult,
} from "../../../../stores/mutationOutboxIndexedDB";
import { clearProjectionWorkForTests, trackProjectionWork } from "../../../../stores/projectionWork";
import {
  type ComposerMutationRoute,
  changedThreadRefs,
  consumedQueueEntriesFor,
  discardRecoveryMutation,
  editQueuedMutation,
  type InputAttachment,
  installQueuedMutationProjection,
  installResumeOnlyProjection,
  latestReadSequence,
  notifyReadyForMutationDispatch,
  preserveRecoveryMutation,
  readMutationPersistence,
  removeQueuedMutation,
  resendRecoveryMutation,
  retryBlockedMutation,
  retryUnansweredClear,
  setPendingProjectionLoaded,
  subscribeDirectSendAdmission,
  subscribeMutationPersistence,
  subscribeRecordedElsewhere,
  subscribeThreadPresentation,
  threadsStore,
  transientRefusalRetryPending,
  updateRecoveryMutation,
  useConversationModel,
  useEditableQueuedMutationEntries,
  useThreadsStore,
} from "../../../../stores/threads";
import { clearDraft, readComposerDraft, readDraftRevision } from "../draft";
import type { PendingMethod, PendingTurnEntry } from "./pendingReconcile";
import { createRecordedElsewhere, sameConversation } from "./recordedElsewhere";

export type { PendingMethod, PendingTurnEntry } from "./pendingReconcile";

// Presentation ownership only. The durable selector includes Remove-only
// promotion and empty drain commands, not just messages with editable input.
// Do not filter the underlying pending projection used by submission routing.
export function useEditablePendingMutationIds(ref: string): ReadonlySet<string> {
  const records = useEditableQueuedMutationEntries(ref);
  return useMemo(() => new Set(records.map((record) => record.clientMutationId)), [records]);
}

// The client-swap safety, reconciliation and submission bookkeeping now live
// in the package's pending-turns projection store
// (`@evener/appwire-client/state/mutation`); this module is the web's one
// instance, bound to the browser's thread store, composer-draft storage and
// client identity through the three ports the core takes. Every durable-read
// op below (the generation fencing and IndexedDB reads) stays here: it is
// genuinely web-specific, not part of what moved. The work they start is
// counted by the stores' projection work tracker (stores/projectionWork.ts).
const threadsPort: PendingTurnsThreadsPort = {
  getThreadModel: (ref) => threadsStore.getState().threads.get(ref),
};
const draftPort: PendingTurnsDraftPort = {
  readDraftRevision,
  readComposerDraft,
  clearDraft,
};
const pendingTurnsStore = createPendingTurnsStore<MutationAttachment>({
  threads: threadsPort,
  draft: draftPort,
  identity: { isOwnMutationRecord },
  // A consumed queue row stays a pending entry until an authoritative
  // replacement retires it, so the hydration window never vanishes the
  // message (consumedQueueEntriesFor's own registry contract).
  consumedQueueEntries: consumedQueueEntriesFor,
});

function liveAttachmentPresentationIds(): ReadonlySet<string> {
  const ids = new Set<string>();
  const { outbox, optimistic, recovery } = pendingTurnsStore.getState();
  for (const records of [outbox, optimistic, recovery]) {
    for (const record of records.values()) {
      for (const attachment of record.attachments ?? []) ids.add(attachment.presentationId);
      // A delivery-uncertain recovery displays its frozen wire attachments
      // (retainedDisplaySource), not the edited ones in `attachments`. Those
      // presentation ids stay live for as long as the row can be resent or
      // dismissed, or their preview URL would be revoked under a rendered tile.
      const frozen = (record as { originalWireAttachments?: readonly MutationAttachment[] }).originalWireAttachments;
      for (const attachment of frozen ?? []) ids.add(attachment.presentationId);
    }
  }
  return ids;
}

pendingTurnsStore.subscribe(() => {
  if (attachmentPreviewUrls.size === 0) return;
  attachmentPreviewUrls.retainOnly(liveAttachmentPresentationIds());
});

// The direct fallback's provenance seam: see pendingTurns' recordDirectSend.
subscribeDirectSendAdmission(({ clientMutationId, createdAt }) => {
  pendingTurnsStore.recordDirectSend(clientMutationId, createdAt);
});

installQueuedMutationProjection({
  subscribe: pendingTurnsStore.subscribe,
  getOutbox: () => pendingTurnsStore.getState().outbox,
  refresh: refreshPendingTurnsProjection,
});

// The refs whose durable outbox this projection has actually read and
// published. The resume-only predicate (threads.ts's hasBlockedUnknown /
// hasQueuedNonSend) reads this through the registered isLoaded below to fail
// closed until a ref's own durable read resolves: before that the outbox map is
// empty for the ref whether or not durable rows exist, so "no uncertainty"
// there is not yet evidence. A ref is un-loaded when a refresh that could
// replace its rows starts, and re-loaded only once that refresh still owns it
// when it resolves (markProjectionLoaded): a ref read once is not "loaded"
// while a newer durable read that may publish blocked or queued rows is in
// flight, so the stale projection cannot answer for it. Cleared by the test
// reset hook too.
const loadedRefs = new Set<string>();

// Identities this page has already seen as recorded transcript items. A later
// bounded read can drop the item from the model; the delivered fact must not
// resurrect the pending row. Page-lifetime only, like submittedHere.
const deliveredHere = new Set<string>();

// What this page still has to show of rows that other tabs removed from the
// shared outbox. In memory only: a reloaded page reads the session anew.
const recordedElsewhere = createRecordedElsewhere();

function shownRows(): (MutationOutboxRecord | MutationOptimisticRecord)[] {
  const { outbox, optimistic } = pendingTurnsStore.getState();
  return [...outbox.values(), ...optimistic.values()];
}

function dropKeptRows(keys: readonly string[]): void {
  if (keys.length === 0) return;
  pendingTurnsStore.setState((state) => {
    const optimistic = new Map(state.optimistic);
    for (const key of keys) optimistic.delete(key);
    return { optimistic };
  });
}

// A kept row ends when this page's own model names the message, and with its
// conversation: another one took its place, or the page left it.
function endKeptRows(): void {
  if (recordedElsewhere.size() === 0) return;
  const { threads } = threadsStore.getState();
  dropKeptRows(
    recordedElsewhere.endWhere((ref, wireId, record) => {
      const model = threads.get(ref);
      return !model || !sameConversation(record, model) || deliveredHere.has(wireId) || sourceIdsFor(model).has(wireId);
    }),
  );
}

function sessionLeft(threads: ReadonlyMap<string, ThreadModel>, previous: ReadonlyMap<string, ThreadModel>): boolean {
  if (threads === previous || recordedElsewhere.size() === 0) return false;
  for (const ref of previous.keys()) if (!threads.has(ref)) return true;
  return false;
}

subscribeRecordedElsewhere((change) => {
  if (change.kind === "read") {
    dropKeptRows(recordedElsewhere.endCovered(change.ref, change.readSequence));
    return;
  }
  recordedElsewhere.noteRecorded(change.ref, change.clientMutationIds, shownRows(), latestReadSequence(change.ref));
  endKeptRows();
  // Its row is gone from storage: the refresh puts the kept one in its place.
  if (threadsStore.getState().threads.has(change.ref)) void refreshPendingTurnsProjection(change.ref);
});

// The ref's standing delivery-uncertain rows in one pass, unsorted: the fence
// predicate needs only WHETHER any stand, so this never pays the sorted
// projection's sort.
function blockedUnknownRowsFor(ref: string): MutationOutboxRecord[] {
  const rows: MutationOutboxRecord[] = [];
  for (const record of pendingTurnsStore.getState().outbox.values()) {
    if (record.targetRef === ref && record.state === "blockedUnknown") rows.push(record);
  }
  return rows;
}

// Publish this projection's synchronous delivery-uncertain read into the
// threads store's shared resume-only predicate (installResumeOnlyProjection):
// the predicate the press, enqueue and dispatch paths share cannot import this
// module (it imports threads.ts), so it reaches the blockedUnknown rows through
// this registered read instead. Reading the live store state on every call
// keeps the predicate current with the last durable read this projection
// published, exactly as the composer's own useBlockedMutationEntries does.
installResumeOnlyProjection({
  isLoaded: (ref) => loadedRefs.has(ref),
  hasBlockedUnknown: (ref) => blockedUnknownRowsFor(ref).length > 0,
  // A queued non-turn/start row (still "submitting") parks at the target's
  // FIFO: a turn/start queued behind it never dispatches, so a ref holding one
  // is not the foldable shape. An ATTEMPTED row counts too: the method-aware
  // dispatcher parks any non-turn/start head of a resume-only ref before
  // markAttempted, and a Stop keeps attempted rows, so a row can be attempted
  // and still "submitting" - a new send enqueued behind it would never
  // dispatch while the resume-only session already has no Resume affordance. A
  // turn/start row is the send itself and does not block the carve-out; a row
  // that has left "submitting" (blockedUnknown, canceled) is settled, not
  // queued.
  hasQueuedNonSend: (ref) =>
    outboxEntriesByState(pendingTurnsStore.getState().outbox, ref, "submitting").some(
      (record) => record.method !== "turn/start",
    ),
  // Retry's shared eligibility decision applies ownPendingTurnInput itself;
  // the seam hands it the same projected entries a render reads.
  pendingTurnEntries: (ref) => pendingTurnsStore.pendingTurnEntries(ref),
  beginSubmission: (ref) => pendingTurnsStore.beginSubmission(ref),
  endSubmission: (ref) => pendingTurnsStore.endSubmission(ref),
});

// The durable-read fence a refresh's targets are decided through, and the
// port it reads them from: readMutationPersistence is already shaped to
// MutationPersistencePort, so no adapter object is needed beyond naming it.
const projectionFence = createMutationProjectionFence<MutationAttachment>();
const persistencePort: MutationPersistencePort<MutationAttachment> = { read: readMutationPersistence };

// The refs whose projection refresh an in-flight press already owns. A durable
// action notifies persistence before it resolves (#4816), and the commit feed
// turns that notice into a fire-and-forget refresh of the same ref - a second
// full read of the same rows, which the fence then discards because the
// press's own later read out-ranks it.
//
// The mark covers the mutation only, not the refresh that follows it. Anything
// notified while the mutation runs committed before it resolved, so the press's
// own read - which starts after that - sees it too. Once that read is in flight
// the mark is gone, because a write notified from then on may land after the
// read's snapshot and would need its own refresh to be published.
const pressOwnedRefreshes = new Set<string>();

// The fire-and-forget refresh port both the commit feed and the submission
// runner take, bound once here rather than written inline at each site.
const refreshTarget: (ref?: string) => void = (ref) => {
  if (ref !== undefined && pressOwnedRefreshes.has(ref)) return;
  void refreshPendingTurnsProjection(ref);
};

export function refreshPendingTurnsProjection(ref?: string): Promise<boolean> {
  return trackProjectionWork(readProjectionIntoStore(ref));
}

// Un-loads the readiness of every ref a refresh will cover, BEFORE its read
// starts: while the read is in flight its rows are not published yet, so
// trusting the previous projection through that window is exactly the stale
// "loaded, no uncertainty" answer that can fold a resume ahead of a newly
// written blockedUnknown or queued non-send row. A specific refresh covers
// exactly its ref. An all-targets refresh covers every ref this page currently
// tracks - the same refs markProjectionLoaded marks, and every ref the
// resume-only predicate can be asked about (a ref with no tracked model answers
// false regardless of readiness). The resolved read re-establishes readiness
// for the refs it still owns.
function invalidateProjectionLoaded(ref?: string): void {
  if (ref !== undefined) {
    loadedRefs.delete(ref);
    setPendingProjectionLoaded(ref, false);
    return;
  }
  for (const target of threadsStore.getState().threads.keys()) {
    loadedRefs.delete(target);
    setPendingProjectionLoaded(target, false);
  }
}

async function readProjectionIntoStore(ref?: string): Promise<boolean> {
  invalidateProjectionLoaded(ref);
  const accepted = await projectionFence.refresh(persistencePort, ref);
  if (!accepted) return false;
  // Provenance is monotonic knowledge about ids rather than a view of the
  // records currently in storage, so it is published from every read the
  // fence accepted and in its own setState: a read a newer generation has
  // already superseded still saw a record of this client's, and the newer
  // read - taken later - may be looking at storage that record has since
  // been settled out of. Skipping it there would leave the id known to
  // nobody.
  pendingTurnsStore.recordSubmittedHere(accepted.snapshot);
  // apply() re-decides the accepted targets right here, not at refresh()'s
  // resolution: a live commit's advance() for one of them can land in
  // between, and it must still out-rank this snapshot for that target.
  const targets = accepted.apply();
  const snapshot = recordedElsewhere.complete(targets, accepted.snapshot, shownRows(), latestReadSequence);
  pendingTurnsStore.projectSnapshot(targets, snapshot);
  // Readiness follows the fence's own ownership check, at the same moment the
  // snapshot is projected: a read a newer read or a live commit has already
  // superseded is not this ref's current word, so it must not mark the ref
  // loaded - the still-outstanding winning read is the one that will publish
  // the rows, and marks it loaded when it does. Otherwise the predicate would
  // read "loaded, no uncertainty" from a projection the winner has not filled
  // in yet and fold a resume ahead of blocked or queued rows.
  const loaded = markProjectionLoaded(accepted, ref, targets, snapshot);
  // A read that just established readiness may be exactly what a parked
  // dispatch was waiting for: a resume-only ref's head send parks while its
  // ref's durable outbox read is in flight (the fail-closed readiness the
  // predicate reads), and nothing else re-attempts it once the read resolves.
  // Hand the refs that (re)gained readiness to the store's own dispatch
  // scheduler - the same explicit hand-off publishAndReconcileThreadHydration
  // makes when its reconciliation opens the gate. A ref with no dispatchable
  // mutation is a no-op there.
  if (loaded.length > 0) {
    // #4342: a ref whose paced-retry timer is live has that timer owning
    // its refused row's re-drive - its fire schedules the same dispatch
    // this hand-off would - so the hand-off skips it rather than redeliver
    // the refused row immediately after its refusal (a reopened row's
    // refresh does run, making this gate live). The timer's fire consumes
    // its own handle, so the gate never outlives what backs it.
    const handoff = loaded.filter((ref) => !transientRefusalRetryPending(ref));
    if (handoff.length > 0) notifyReadyForMutationDispatch(handoff);
  }
  return true;
}

// Marks the refs a resolved durable read covered as loaded, but only the refs
// this read's generation still owns: a ref a newer in-flight read or a live
// commit's advance superseded stays unloaded so the winner marks it. A specific
// read names its ref. A global read covers every ref this page tracks (a
// tracked ref with no durable rows was read and found empty) plus every ref the
// snapshot named, each gated the same way. Returns the refs this call newly
// marked, so the caller can hand exactly those to the dispatch scheduler.
function markProjectionLoaded(
  refresh: MutationProjectionRefresh<MutationAttachment>,
  ref: string | undefined,
  targets: ReadonlySet<string>,
  snapshot: MutationPersistenceSnapshot<MutationAttachment>,
): string[] {
  const loaded: string[] = [];
  const mark = (target: string): void => {
    if (!refresh.stillOwns(target) || loadedRefs.has(target)) return;
    loadedRefs.add(target);
    setPendingProjectionLoaded(target, true);
    loaded.push(target);
  };
  if (ref !== undefined) {
    mark(ref);
    return loaded;
  }
  for (const target of targets) {
    mark(target);
  }
  for (const target of threadsStore.getState().threads.keys()) {
    mark(target);
  }
  for (const record of [...snapshot.outbox, ...snapshot.optimistic, ...snapshot.recovery]) {
    mark(record.targetRef);
  }
  return loaded;
}

// The commit feed's fast path (advancing the fence and landing the record
// straight into the store, with no durable read at all) and the refresh it
// triggers for every other changed target both live in the package; this
// binds them to the browser's own durable-mutation feed and the refresh
// declared below.
wireMutationCommitFeed(pendingTurnsStore, projectionFence, { subscribe: subscribeMutationPersistence }, refreshTarget);

// The submission lifecycle's four singletons (store, fence, tracker, refresh),
// bound once here rather than repeated at every submitWithPendingTracking call.
const runSubmission = createSubmissionRunner(pendingTurnsStore, projectionFence, trackProjectionWork, refreshTarget);

export interface SubmitWithPendingTrackingOptions {
  ref: string;
  text: string;
  attachments?: InputAttachment[];
  // The canonical skill selections submitted with this text, for the
  // submitted snapshot: the stored draft clears only when both its text and
  // its selections still match what was sent.
  skillNames?: readonly string[];
  commandNames?: readonly string[];
  recoveryId?: string;
  onFailure: (error: unknown) => void;
}

interface RecoverySubmissionCommit {
  clientMutationId: string;
  draftUnchanged: boolean;
  attachments: InputAttachment[];
}

type SubmissionCommittedListener = (
  ref: string,
  text: string,
  skillNames: readonly string[],
  recovery?: RecoverySubmissionCommit,
  commandNames?: readonly string[],
) => void;
const submissionCommittedListeners = new Set<SubmissionCommittedListener>();

export function subscribeComposerSubmissionCommitted(listener: SubmissionCommittedListener): () => void {
  submissionCommittedListeners.add(listener);
  return () => submissionCommittedListeners.delete(listener);
}

export function useComposerSubmitting(ref: string): boolean {
  return useStore(pendingTurnsStore, (state) => state.submittingRefs.has(ref));
}

// The action resolves at the local IndexedDB commit boundary. Durable state,
// not a component timer or text echo, is the only optimistic lifecycle. The
// begin/epoch-guard/settle-draft/end/refresh sequencing lives in the
// package's submission lifecycle (state/mutation/submission.ts); this binds
// it to the browser's projection tracker and fence, and turns what it
// decided into this file's own composer-submission notification (the
// recovery tray, the draft UI) - neither of which the package names.
export function submitWithPendingTracking(
  opts: SubmitWithPendingTrackingOptions,
  perform: () => Promise<void>,
): Promise<void> {
  const skillNames = [...(opts.skillNames ?? [])];
  return runSubmission(
    {
      ref: opts.ref,
      draftRevisionAtStart: readDraftRevision(opts.ref),
      text: opts.text,
      skillNames,
      commandNames: opts.commandNames,
      onFailure: opts.onFailure,
    },
    perform,
    ({ cleared, draftUnchanged }) => {
      if (!cleared && !opts.recoveryId) return;
      for (const listener of submissionCommittedListeners) {
        try {
          listener(
            opts.ref,
            opts.text,
            skillNames,
            opts.recoveryId
              ? { clientMutationId: opts.recoveryId, draftUnchanged, attachments: opts.attachments ?? [] }
              : undefined,
            opts.commandNames,
          );
        } catch (error) {
          console.error("Composer submission listener failed", error);
        }
      }
    },
  );
}

const NO_ENTRIES: PendingTurnEntry[] = [];
const NO_RECOVERY: MutationRecoveryRecord[] = [];
const NO_BLOCKED: MutationOutboxRecord[] = [];
const NO_PENDING_MESSAGES: PendingMessage<MutationAttachment>[] = [];
const NO_TRANSCRIPT_IDS: ReadonlySet<string> = new Set();
const transcriptIdsByProjection = new WeakMap<object, Set<string>>();
const sourceIdsByProjection = new WeakMap<object, ReadonlySet<string>>();

type ThreadsPortModel = ReturnType<typeof threadsPort.getThreadModel>;

function transcriptIdsFor(model: ThreadsPortModel): ReadonlySet<string> {
  if (!model) return NO_TRANSCRIPT_IDS;
  const key = pendingProjectionKey(model);
  let ids = transcriptIdsByProjection.get(key);
  if (ids === undefined) {
    ids = transcriptMutationIds(model);
    transcriptIdsByProjection.set(key, ids);
  }
  return ids;
}

// The messages `model` shows as recorded, also the ones it shows as part of the
// message that steered or drained them.
function sourceIdsFor(model: ThreadModel): ReadonlySet<string> {
  const key = pendingProjectionKey(model);
  let ids = sourceIdsByProjection.get(key);
  if (ids === undefined) {
    ids = deliveredSourceIds(model);
    sourceIdsByProjection.set(key, ids);
  }
  return ids;
}

// Both pending projections read the same two stores.
function subscribePendingInputs(ref: string, onStoreChange: () => void): () => void {
  const unsubscribePending = pendingTurnsStore.subscribe(() => onStoreChange());
  const unsubscribeThreads = subscribeThreadPresentation((state, previous) => {
    if (
      state.threads.get(ref) !== previous.threads.get(ref) ||
      state.mutationAuthorityRefs !== previous.mutationAuthorityRefs ||
      state.mutationSnapshotRefs !== previous.mutationSnapshotRefs
    )
      onStoreChange();
  });
  return () => {
    unsubscribePending();
    unsubscribeThreads();
  };
}

// pendingTurnEntries() reads both pendingTurnsStore's own state and, through
// the threads port, the live thread model - a turn moving from queued to
// started arrives over the wire into threadsStore, not into an outbox
// record, so a subscription to pendingTurnsStore alone would leave a
// component showing a turn as still pending after the hub already started
// it. useSyncExternalStore only re-runs getSnapshot on a subscribe
// notification (or a render for an unrelated reason), so it has to hear from
// both stores; and since pendingTurnEntries() builds a fresh array on every
// call, getSnapshot caches the last one and only replaces it when the
// inputs it actually reads - outbox, optimistic, submittedHere, consumed rows,
// the thread's pending projection, and the requested ref/method - have changed
// (never the whole pendingTurnsStore state object, which also changes on
// writes this read does not depend on, like beginSubmission/endSubmission's
// submittingRefs or the recovery map), which is what keeps this from
// tearing into an infinite render loop without over-invalidating on those
// unrelated writes.
export function usePendingTurnEntries(ref: string, method?: PendingMethod): PendingTurnEntry[] {
  useEffect(() => {
    // The end-cap passes "" when its caller has no session ref. There is no
    // durable outbox for an empty ref, and refreshing it would send
    // listOutbox("")/listOptimistic("")/listRecovery("") to storage for nothing.
    if (ref === "") return;
    void refreshPendingTurnsProjection(ref);
  }, [ref]);

  const subscribe = useCallback((onStoreChange: () => void) => subscribePendingInputs(ref, onStoreChange), [ref]);

  const cacheRef = useRef<{
    outbox: ReturnType<typeof pendingTurnsStore.getState>["outbox"];
    optimistic: ReturnType<typeof pendingTurnsStore.getState>["optimistic"];
    submittedHere: ReturnType<typeof pendingTurnsStore.getState>["submittedHere"];
    projection: object | undefined;
    consumed: readonly ConsumedQueueEntry[];
    ref: string;
    method: PendingMethod | undefined;
    entries: PendingTurnEntry[];
  } | null>(null);
  const getSnapshot = useCallback((): PendingTurnEntry[] => {
    const { outbox, optimistic, submittedHere } = pendingTurnsStore.getState();
    const model = threadsPort.getThreadModel(ref);
    const projection = model && pendingProjectionKey(model);
    const consumed = consumedQueueEntriesFor(ref);
    const cached = cacheRef.current;
    if (
      cached &&
      cached.outbox === outbox &&
      cached.optimistic === optimistic &&
      cached.submittedHere === submittedHere &&
      cached.projection === projection &&
      cached.consumed === consumed &&
      cached.ref === ref &&
      cached.method === method
    ) {
      return cached.entries;
    }
    const entries = pendingTurnsStore.pendingTurnEntries(ref, method);
    const result = entries.length > 0 ? entries : NO_ENTRIES;
    cacheRef.current = { outbox, optimistic, submittedHere, projection, consumed, ref, method, entries: result };
    return result;
  }, [ref, method]);

  return useSyncExternalStore(subscribe, getSnapshot);
}

// Retry's reactive pending inputs for the shared decision: the projected
// entries and whether the ref's durable read has answered. One subscription
// serves both questions. `loaded` is published by the projection when the
// ref's durable read resolves (and drops when a newer read invalidates it), so
// the action re-renders across the transition; an unloaded read is unknown,
// not empty, so the decision stays closed.
export function useRetryPendingProjection(ref: string): { loaded: boolean; entries: PendingTurnEntry[] } {
  const entries = usePendingTurnEntries(ref);
  const loaded = useThreadsStore((state) => state.pendingProjectionLoadedRefs.has(ref));
  return { loaded, entries };
}

// Retry's reactive outbox answer as a boolean. The shared decision reads the
// entries through useRetryPendingProjection; this keeps the narrower
// loaded/unresolved answer for callers that only ask whether this client has
// unresolved input.
export function useRetryPendingState(ref: string): { loaded: boolean; unresolved: boolean } {
  const { loaded, entries } = useRetryPendingProjection(ref);
  return { loaded, unresolved: ownPendingTurnInput(entries) };
}

// The session's one pending-message stack: every undelivered user message,
// keyed by clientMutationId, with queue rows and pending executions merged into
// the same row. Recorded delivery retires the row even after the item leaves
// the live window. Queue consumption alone never retires it. A carried queue row
// also ends by a later authoritative read that lists it as neither queued nor
// pending.
export function usePendingMessages(ref: string): PendingMessage[] {
  const mutationStateAuthoritative = useThreadsStore((state) => state.mutationAuthorityRefs.has(ref));
  const mutationSnapshotCurrent = useThreadsStore((state) => state.mutationSnapshotRefs.has(ref));

  const subscribe = useCallback((onStoreChange: () => void) => subscribePendingInputs(ref, onStoreChange), [ref]);

  const cacheRef = useRef<{
    outbox: ReturnType<typeof pendingTurnsStore.getState>["outbox"];
    optimistic: ReturnType<typeof pendingTurnsStore.getState>["optimistic"];
    recovery: ReturnType<typeof pendingTurnsStore.getState>["recovery"];
    submittedHere: ReturnType<typeof pendingTurnsStore.getState>["submittedHere"];
    projection: object | undefined;
    // Delivery proof only grows and a row's target ref can differ from its display ref.
    deliveredCount: number;
    ref: string;
    mutationStateAuthoritative: boolean;
    mutationSnapshotCurrent: boolean;
    consumedQueueEntries: readonly ConsumedQueueEntry[];
    rows: PendingMessage<MutationAttachment>[];
  } | null>(null);
  const getSnapshot = useCallback((): PendingMessage[] => {
    const { outbox, optimistic, recovery, submittedHere } = pendingTurnsStore.getState();
    const model = threadsPort.getThreadModel(ref);
    const projection = model && pendingProjectionKey(model);
    const consumedQueueEntries = consumedQueueEntriesFor(ref);
    const cached = cacheRef.current;
    if (
      cached &&
      cached.outbox === outbox &&
      cached.optimistic === optimistic &&
      cached.recovery === recovery &&
      cached.submittedHere === submittedHere &&
      cached.projection === projection &&
      cached.deliveredCount === deliveredHere.size &&
      cached.ref === ref &&
      cached.mutationStateAuthoritative === mutationStateAuthoritative &&
      cached.mutationSnapshotCurrent === mutationSnapshotCurrent &&
      cached.consumedQueueEntries === consumedQueueEntries
    ) {
      return cached.rows;
    }
    const transcriptIds = transcriptIdsFor(model);
    const rows = projectPendingMessages<MutationAttachment>({
      ref,
      outbox: [...outbox.values()],
      optimistic: [...optimistic.values()],
      recovery: [...recovery.values()],
      previousMessages: cached?.rows,
      consumedQueueEntries,
      model,
      deliveredHere,
      transcriptIds,
      mutationStateAuthoritative,
      mutationSnapshotCurrent,
      submittedHere,
      isOwnMutationRecord,
      resolveAttachmentPreviewUrl: (attachment) => attachmentPreviewUrls.resolve(attachment),
    });
    const result = rows.length > 0 ? rows : NO_PENDING_MESSAGES;
    cacheRef.current = {
      outbox,
      optimistic,
      recovery,
      submittedHere,
      projection,
      deliveredCount: deliveredHere.size,
      ref,
      mutationStateAuthoritative,
      mutationSnapshotCurrent,
      consumedQueueEntries,
      rows: result,
    };
    return result;
  }, [ref, mutationStateAuthoritative, mutationSnapshotCurrent]);

  return useSyncExternalStore(subscribe, getSnapshot);
}

// The same projection read from the stores as they are now, not as a component
// rendered them: for the press handlers that re-derive their verdict at the
// press (stores/liveControls.ts is the rule; this is its pending-send input).
export function pendingTurnEntries(ref: string, method?: PendingMethod): PendingTurnEntry[] {
  const entries = pendingTurnsStore.pendingTurnEntries(ref, method);
  return entries.length > 0 ? entries : NO_ENTRIES;
}

export function useAwaitingFirstFrameSend(ref: string): boolean {
  const model = useConversationModel(ref);
  return useMemo(() => awaitingFirstFrameSend(model), [model]);
}

export function useRecoveryEntries(ref: string): MutationRecoveryRecord[] {
  const recovery = useStore(pendingTurnsStore, (state) => state.recovery);
  useEffect(() => {
    void refreshPendingTurnsProjection(ref);
  }, [ref]);
  return useMemo(() => {
    const records = recoveryEntries(recovery, ref);
    return records.length > 0 ? records : NO_RECOVERY;
  }, [recovery, ref]);
}

// The shared body of the two outbox-state selectors below: one stable snapshot
// per state, sorted by intent sequence the way the durable rows render.
function useOutboxRecordsByState(ref: string, state: "blockedUnknown" | "canceled"): MutationOutboxRecord[] {
  const outbox = useStore(pendingTurnsStore, (state) => state.outbox);
  useEffect(() => {
    void refreshPendingTurnsProjection(ref);
  }, [ref]);
  return useMemo(() => {
    const records = state === "canceled" ? canceledEntries(outbox, ref) : outboxEntriesByState(outbox, ref, state);
    return records.length > 0 ? records : NO_BLOCKED;
  }, [outbox, ref, state]);
}

// Delivery-uncertain rows only. Session's restart notice reads exactly this
// selector: a canceled row is a settled fact (provably never sent), not a
// recovery obligation, so it must stay out of that notice.
export function useBlockedMutationEntries(ref: string): MutationOutboxRecord[] {
  return useOutboxRecordsByState(ref, "blockedUnknown");
}

// Stop-canceled rows (stop-cancellation-outbox §6): the pending rows surface them
// in the same durable-rows slot as blocked ones, where their explicit Retry
// affordance lives. The canceled state is the one projected by displayedRef
// too (canceledEntries): a retargeted resend's born-canceled row is the
// composition's only durable copy, and the session the user is looking at
// must still show it.
export function useCanceledMutationEntries(ref: string): MutationOutboxRecord[] {
  return useOutboxRecordsByState(ref, "canceled");
}

// The notes panel's own writes never count as undelivered user messages:
// a notes/human/set row is panel state with its own failure surface
// (TopNotesPanel), not a message the transcript's pending rows render. The
// message-row variants below bake the exclusion in; the unfiltered
// selectors above stay for the consumers that read the whole families (the
// announcements region, the composer's fences and notices).
function isMessageRowRecord(record: { method: string }): boolean {
  return record.method !== "notes/human/set";
}

export function useBlockedMessageEntries(ref: string): MutationOutboxRecord[] {
  const outbox = useStore(pendingTurnsStore, (state) => state.outbox);
  useEffect(() => {
    void refreshPendingTurnsProjection(ref);
  }, [ref]);
  // Displayed-ref aware by design (blockedEntriesIncludingDisplayed's own
  // comment): a retargeted resend's blocked row stays visible in the pane it
  // was authored in. The routing tiers keep the targetRef-only read.
  return useMemo(() => blockedEntriesIncludingDisplayed(outbox, ref).filter(isMessageRowRecord), [outbox, ref]);
}

export function useCanceledMessageEntries(ref: string): MutationOutboxRecord[] {
  const canceled = useCanceledMutationEntries(ref);
  return useMemo(() => canceled.filter(isMessageRowRecord), [canceled]);
}

export function useRecoveryMessageEntries(ref: string): MutationRecoveryRecord[] {
  const recovery = useRecoveryEntries(ref);
  return useMemo(() => recovery.filter(isMessageRowRecord), [recovery]);
}

// A durable mutation and the projection refresh that publishes it are one
// operation: nothing has observed the mutation until the refresh has run.
function mutateThenRefresh<T>(ref: string, mutate: () => Promise<T>): Promise<T> {
  return trackProjectionWork(
    (async () => {
      pressOwnedRefreshes.add(ref);
      let result: T;
      try {
        result = await mutate();
      } finally {
        pressOwnedRefreshes.delete(ref);
      }
      await refreshPendingTurnsProjection(ref);
      return result;
    })(),
  );
}

export type BlockedRetryOutcome = { released: true } | { released: false; current: MutationOutboxRecord | undefined };

// A retry that did not release the row reports the record as it stands after
// the refresh (undefined once it left the outbox), so the caller decides on
// the state that refresh observed rather than a pre-refresh snapshot another
// tab may have made moot. The decision read belongs to the same tracked
// operation: nothing about the press is settled until it has run.
export function retryBlockedPendingTurn(clientMutationId: string, ref: string): Promise<BlockedRetryOutcome> {
  return trackProjectionWork(
    (async (): Promise<BlockedRetryOutcome> => {
      if (await mutateThenRefresh(ref, () => retryBlockedMutation(clientMutationId))) return { released: true };
      const { outbox } = await readMutationPersistence(ref);
      const current = outbox.find((entry) => entry.clientMutationId === clientMutationId);
      return { released: false, current };
    })(),
  );
}

export function updateRecoveryPendingTurn(
  clientMutationId: string,
  ref: string,
  text: string,
  attachments: InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
  consumeRecoveryIds?: readonly string[],
  localDraftRevisionId?: string,
  expectedCompositionRevision?: number,
  expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  compositionOwnerId?: string,
  composerText?: string,
  adoptedImageMarkers?: readonly number[],
  adoptedImageRanges?: readonly ImageMarkerRange[],
): ReturnType<typeof updateRecoveryMutation> {
  // Composer serializes edits before resending. A committed edit must release
  // that chain even when the recovery tray cannot refresh yet.
  return trackProjectionWork(
    (async () => {
      const updated = await updateRecoveryMutation(
        clientMutationId,
        ref,
        text,
        attachments,
        skillNames,
        commandNames,
        mentions,
        consumeRecoveryIds,
        localDraftRevisionId,
        expectedCompositionRevision,
        expectedRecoveryRevisions,
        compositionOwnerId,
        composerText,
        adoptedImageMarkers,
        adoptedImageRanges,
      );
      void refreshPendingTurnsProjection(ref);
      return updated;
    })(),
  );
}

export function preserveRecoveryPendingTurn(
  base: MutationRecoveryRecord,
  ref: string,
  text: string,
  attachments: InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
  compositionOwnerId?: string,
  localDraftRevisionId?: string,
  adoptedImageMarkers?: readonly number[],
  adoptedImageRanges?: readonly ImageMarkerRange[],
): ReturnType<typeof preserveRecoveryMutation> {
  return trackProjectionWork(
    (async () => {
      const preserved = await preserveRecoveryMutation(
        base,
        ref,
        text,
        attachments,
        skillNames,
        commandNames,
        mentions,
        compositionOwnerId,
        localDraftRevisionId,
        adoptedImageMarkers,
        adoptedImageRanges,
      );
      void refreshPendingTurnsProjection(ref);
      return preserved;
    })(),
  );
}

export function discardRecoveryPendingTurn(
  clientMutationId: string,
  ref: string,
  shouldDiscard?: () => boolean,
  expectedCompositionRevision?: number,
): Promise<boolean> {
  return mutateThenRefresh(ref, () =>
    discardRecoveryMutation(clientMutationId, ref, shouldDiscard, expectedCompositionRevision),
  );
}

export function retryUnansweredClearPendingTurn(clientMutationId: string, ref: string): Promise<boolean> {
  return mutateThenRefresh(ref, () => retryUnansweredClear(clientMutationId, ref));
}

export function editQueuedPendingTurn(
  clientMutationId: string,
  ref: string,
): Promise<MutationRecoveryRecord | undefined> {
  return mutateThenRefresh(ref, () => editQueuedMutation(clientMutationId, ref));
}

export function removeQueuedPendingTurn(clientMutationId: string, ref: string): Promise<boolean> {
  return mutateThenRefresh(ref, () => removeQueuedMutation(clientMutationId, ref));
}

export function resendRecoveryPendingTurn(
  clientMutationId: string,
  ref: string,
  route: ComposerMutationRoute,
  text: string,
  attachments: InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
  barrierRead?: MutationStopCapture | Promise<MutationStopCapture>,
  expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  compositionOwnerId?: string,
  displayedBarrierRead?: DisplayedRecoveryStopCapture | Promise<DisplayedRecoveryStopCapture>,
): Promise<MutationRecoveryResendResult> {
  // Resend publishes its committed handoff directly. Reading the recovery
  // tray again cannot hold up a submission that already has a durable owner.
  return trackProjectionWork(
    (async () => {
      const result = await resendRecoveryMutation(
        clientMutationId,
        ref,
        route,
        text,
        attachments,
        skillNames,
        commandNames,
        mentions,
        barrierRead,
        expectedRecoveryRevisions,
        compositionOwnerId,
        displayedBarrierRead,
      );
      void refreshPendingTurnsProjection(ref);
      return result;
    })(),
  );
}

export function resetPendingTurnsStoreForTests(): void {
  projectionFence.reset();
  attachmentPreviewUrls.clear();
  // The epoch bump already voids anything still running against the previous
  // test's storage, so it is not this test's projection work to wait for.
  clearProjectionWorkForTests();
  for (const ref of loadedRefs) setPendingProjectionLoaded(ref, false);
  loadedRefs.clear();
  deliveredHere.clear();
  recordedElsewhere.clear();
  pendingTurnsStore.setState({
    outbox: new Map(),
    optimistic: new Map(),
    recovery: new Map(),
    submittingRefs: new Set(),
    submittedHere: new Map(),
  });
}

// Test-only: publish an already-durable outbox record into this projection
// store synchronously, in the same task as a press, so a test can stage the
// window between a render and a press - the render-time read a component holds
// cannot have caught up, while the live hasBlockedUnknown/readMutationPersistence
// reads have. Mirrors resetPendingTurnsStoreForTests.
export function publishOutboxRecordForTests(record: MutationOutboxRecord): void {
  pendingTurnsStore.setState((state) => ({
    outbox: new Map(state.outbox).set(record.clientMutationId, record),
  }));
}

// Delivery and dispatch both follow the live thread, even without a mounted composer.
threadsStore.subscribe((state, previous) => {
  if (state.threads === previous.threads && state.mutationAuthorityRefs === previous.mutationAuthorityRefs) return;
  let keptRowsMayEnd = false;
  // A notification names the refs its own publication rewrote, so a reply
  // chunk costs the sessions it touched rather than every tracked session.
  // Authority can change on its own write, with no notification transition to
  // name it, so that path keeps the map-wide snapshot comparison.
  for (const ref of changedThreadRefs(state, previous) ?? state.threads.keys()) {
    const thread = state.threads.get(ref);
    if (!thread) continue;
    const before = previous.threads.get(ref);
    // A committed outline can trim the delivery before the pane reopens.
    // Reply deltas change the display but leave recorded turns alone.
    const recordedChanged = (thread.history?.turns ?? thread.turns) !== (before?.history?.turns ?? before?.turns);
    if (recordedChanged) {
      for (const id of transcriptIdsFor(thread)) deliveredHere.add(id);
    }
    if (recordedChanged || thread.instanceId !== before?.instanceId || thread.threadId !== before?.threadId)
      keptRowsMayEnd = true;
    if (
      !before ||
      thread.instanceId !== before.instanceId ||
      thread.threadId !== before.threadId ||
      thread.queue?.revision !== before.queue?.revision ||
      // A parked mutation can dispatch once its resume-only fence lifts.
      thread.resumeOnlyFoldable !== before.resumeOnlyFoldable ||
      state.mutationAuthorityRefs.has(ref) !== previous.mutationAuthorityRefs.has(ref)
    ) {
      void refreshPendingTurnsProjection(ref);
    }
  }
  // Ending kept rows reads every turn of their sessions, so a frame that can end
  // none, such as an output delta, must not ask for it.
  if (keptRowsMayEnd || sessionLeft(state.threads, previous.threads)) endKeptRows();
});
