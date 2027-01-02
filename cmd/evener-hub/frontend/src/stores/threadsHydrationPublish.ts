// Hydration lifecycle begin/retire/publish and post-publication mutation
// reconciliation for the threads store. Owns acceptedCopyReplayKeys; all other
// shared maps and callbacks are supplied by the store.

import {
  type AnyNotification,
  type AppwireClientLike,
  type CurrentTranscriptAdmission,
  historyFallback,
  servedWithoutDaemon,
  type ThreadModel,
  type ThreadReadResponse,
} from "@evener/appwire-client";
import { isUnansweredStop, settledSourceIds } from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import { isEntryTranscriptBackgroundOnly } from "./entryTranscriptRoutes";
import { effectiveWireId, type MutationRecord } from "./mutationOutbox";
import {
  captureOutlineHistory,
  commitOutlineRead,
  hydrateOmittedAskUser,
  outlineProtocolEnabled,
} from "./outlineTranscriptSync";
import { canonicalThreadOwnerActive, isMutationPinned } from "./threadOwners";
import { ensureCacheLease, needsClearLifetimeReconciliation, settleCacheLifetimeAfterHydration } from "./threadsClaims";
import { appendFrameTime, isStorageFailure } from "./threadsErrors";
import {
  adoptThreadSourceBootGeneration,
  type HydrationOwnerKind,
  hydrationAttemptOwnsRef,
  issuedGenerationFor,
  type PendingThreadHydration,
  pendingHydrationRouting,
  retirePendingHydration as retirePendingHydrationInPeer,
  shownWithHeldBackRows,
  type ThreadHydration,
} from "./threadsHydration";
import {
  authoritativeMutationIds,
  cacheReplayedHistory,
  heldTranscriptMutationIds,
  normalizeBackgroundHistoryBodies,
  preserveLiveActiveTurn,
  replayHydrationNotifications,
  threadInstanceID,
} from "./threadsPublication";
import { type MutationRuntime, noteCommittedOutboxRows, type OutboxWriteDeps } from "./threadsSend";
import type { HydrationIntent, RecordedElsewhereChange, ThreadsStoreState } from "./threadsTypes";
import type { TranscriptResidency } from "./transcriptResidency";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export interface ThreadsHydrationPublishDeps {
  store: StoreApi<ThreadsStoreState>;
  getResidency(): TranscriptResidency | undefined;
  transcriptResidency(): TranscriptResidency;
  resolvedEscalationsByRef: Map<string, Set<string>>;
  threadReadsByRef: Map<string, { inFlight: number; confirmed: Set<string> }>;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  pendingWatchedHydrations: Map<string, PendingThreadHydration>;
  trackedHydrationAttempts: Map<string, number>;
  threadReadSequences: Map<string, number>;
  mutationStateGenerations: Map<string, number>;
  discoveryReadGenerations: Map<string, number>;
  pendingMutationReconciliations: Map<string, Promise<void>>;
  dispatchableMutationRefs: Set<string>;
  daemonlessResends: Map<string, { pauseMs: number; dueAt: number }>;
  currentAdmissions: Map<string, CurrentTranscriptAdmission>;
  currentAppliedSequences: Map<string, number>;
  putThreadModel(ref: string, model: ThreadModel): void;
  putWatchedThreadModel(ref: string, model: ThreadModel): void;
  setCurrentThreadId(ref: string, threadId: string): void;
  storeWatchedModel(ref: string, model: ThreadModel, includeTurns: boolean, generation: number): void;
  settleOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel): void;
  foldNotificationForStore(
    model: ThreadModel,
    notification: AnyNotification,
    now: number,
    previous?: ThreadModel,
  ): { model: ThreadModel; endedResumeOnly: boolean };
  hydrationIntentFor(ref: string): HydrationIntent;
  invalidateGoalResponseFallback(ref: string): void;
  invalidateNotesResponseFallback(ref: string): void;
  outlineWritesSuppressed(ref: string, access?: "display" | "storage"): boolean;
  refreshTrackedThread(
    client: AppwireClientLike,
    epoch: number,
    ref: string,
    force?: boolean,
    opts?: { intent?: HydrationIntent },
  ): Promise<unknown>;
  refreshWatchedThread(client: AppwireClientLike, epoch: number, ref: string, force?: boolean): Promise<void>;
  getMutationRuntime(): MutationRuntime | null;
  isCurrentMutationRuntime(runtime: MutationRuntime | null): runtime is MutationRuntime;
  notifyMutationPersistence(targetRefs: Iterable<string>): void;
  announceRecorded(runtime: MutationRuntime, removed: readonly MutationRecord[]): void;
  refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void>;
  discardSupersededInstanceCanceled(targetRef: string, supersededThreadId: string): void;
  outboxWriteDeps(): OutboxWriteDeps;
  pruneConsumedQueueRows(ref: string, model: ThreadModel | undefined): void;
  retireUnlistedQueueRows(
    ref: string,
    read: PendingThreadHydration,
    response: ThreadReadResponse,
    published: ThreadModel,
  ): void;
  tellsSessionState(response: ThreadReadResponse, published: ThreadModel): boolean;
  publishRecordedElsewhere(change: RecordedElsewhereChange): void;
  settleConsumedFromModel(runtime: MutationRuntime, ref: string, model: ThreadModel): void;
}

export function createThreadsHydrationPublish(deps: ThreadsHydrationPublishDeps) {
  const {
    store,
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
  } = deps;

  // The identity set each ref last replayed with. A repository read that proves
  // the same set again has nothing new to ask the journal until the ref's outbox
  // state changes (noteMutationStateChange), and these reads are
  // frequent (every end/final/repair read), each costing a full optimistic-store
  // scan when it runs.
  const acceptedCopyReplayKeys = new Map<string, string>();

  function releaseResidencyPending(ref: string, bytes: number): void {
    deps.getResidency()?.releasePending(ref, bytes);
  }

  function reserveResidencyPending(ref: string, bytes: number): boolean {
    return deps.transcriptResidency().reservePending(ref, bytes);
  }

  function retirePendingHydration(
    ref: string,
    pending: PendingThreadHydration,
    pendingHydrations: Map<string, PendingThreadHydration>,
  ): void {
    retirePendingHydrationInPeer(
      ref,
      pending,
      pendingHydrations,
      releaseResidencyPending,
      resolvedEscalationsByRef,
      threadReadsByRef,
      pendingThreadHydrations,
      pendingWatchedHydrations,
    );
  }

  function beginThreadHydration(
    ref: string,
    client: AppwireClientLike,
    model: ThreadModel | undefined,
    epoch: number,
  ): PendingThreadHydration {
    // Restored mutations hydrate pinned refs without an ensureThread claim.
    // Capture their lifetime before any base publishes or read starts, so a
    // clear during hydration suppresses them through their final release too.
    ensureCacheLease(store, ref);
    const attempt = (trackedHydrationAttempts.get(ref) ?? 0) + 1;
    trackedHydrationAttempts.set(ref, attempt);
    const previousPending = pendingThreadHydrations.get(ref);
    const held =
      model && previousPending
        ? shownWithHeldBackRows(model, ref, previousPending, normalizeBackgroundHistoryBodies)
        : model;
    if (previousPending) retirePendingHydration(ref, previousPending, pendingThreadHydrations);
    const readSequence = (threadReadSequences.get(ref) ?? 0) + 1;
    threadReadSequences.set(ref, readSequence);
    const { baseModel, requestGeneration } = issuedGenerationFor(held);
    if (baseModel && baseModel !== model) deps.putThreadModel(ref, baseModel);
    const pending = {
      client,
      epoch,
      mutationGeneration: mutationStateGenerations.get(ref) ?? 0,
      notifications: [],
      backgroundBytes: 0,
      routing: pendingHydrationRouting(ref, baseModel ?? model),
      attempt,
      baseModel,
      requestGeneration,
      readSequence,
    };
    pendingThreadHydrations.set(ref, pending);
    return pending;
  }

  function beginWatchedHydration(
    ref: string,
    client: AppwireClientLike,
    model: ThreadModel | undefined,
    epoch: number,
    includeTurns: boolean,
  ): PendingThreadHydration {
    const previousPending = pendingWatchedHydrations.get(ref);
    const held =
      model && previousPending
        ? shownWithHeldBackRows(model, ref, previousPending, normalizeBackgroundHistoryBodies)
        : model;
    if (previousPending) retirePendingHydration(ref, previousPending, pendingWatchedHydrations);
    // Only a history-requesting read orders the repair-status sequence: a
    // lean watch the hub can answer without touching the transcript index
    // must not advance the shared counter out from under a tracked read's
    // still-pending publication — the fence would drop the tracked read's
    // own verdict. The lean read carries the current value instead, which
    // satisfies the fence for the one verdict it did observe itself: its
    // catch-path rebuilding answer.
    let readSequence: number;
    if (includeTurns) {
      readSequence = (threadReadSequences.get(ref) ?? 0) + 1;
      threadReadSequences.set(ref, readSequence);
    } else {
      readSequence = threadReadSequences.get(ref) ?? 0;
    }
    const { baseModel, requestGeneration } = issuedGenerationFor(held);
    if (baseModel && baseModel !== model) deps.putWatchedThreadModel(ref, baseModel);
    const pending = {
      client,
      epoch,
      mutationGeneration: mutationStateGenerations.get(ref) ?? 0,
      notifications: [],
      backgroundBytes: 0,
      routing: pendingHydrationRouting(ref, baseModel ?? model),
      baseModel,
      requestGeneration,
      readSequence,
    };
    pendingWatchedHydrations.set(ref, pending);
    return pending;
  }

  // A snapshot may publish only for the client and ready generation that own
  // its hydration. Retired connections cannot overwrite replacement state.
  function publishThreadHydration(
    ref: string,
    pending: PendingThreadHydration,
    model: ThreadModel,
    sourceBootGeneration: string | undefined,
  ): ThreadModel | null {
    if (pendingThreadHydrations.get(ref) !== pending) return null;
    if (getReadyEpoch() !== pending.epoch || getWiredClient() !== pending.client) return null;
    if (pending.backgroundInvalidated) {
      retirePendingHydration(ref, pending, pendingThreadHydrations);
      return null;
    }
    if (!canonicalThreadOwnerActive(ref)) {
      retirePendingHydration(ref, pending, pendingThreadHydrations);
      return null;
    }
    // A deletion that landed while this read was on the wire is terminal: the
    // response may not republish the ref or its cache rows.
    if (store.getState().deletedRefs.has(ref)) {
      retirePendingHydration(ref, pending, pendingThreadHydrations);
      return null;
    }
    // The attempt that owns the ref is the only one whose read may name the
    // source serving it. Adopted HERE, past every ownership check above and
    // before the model this read built is published, so a replaced daemon's
    // held rows leave in the same step the replacement's history lands - and a
    // superseded read's late response, which returned null above, adopts
    // nothing and retires nothing.
    if (
      hydrationAttemptOwnsRef(
        ref,
        pending,
        true,
        pendingThreadHydrations,
        pendingWatchedHydrations,
        threadReadSequences,
      )
    ) {
      adoptThreadSourceBootGeneration(
        pending.client,
        ref,
        sourceBootGeneration,
        pending.baseModel?.history?.bootGeneration,
      );
    }

    const live = store.getState().threads.get(ref);
    const read = preserveLiveActiveTurn(model, live);
    const {
      model: hydrated,
      appliedAt,
      waitUnread,
    } = replayHydrationNotifications(read, pending.notifications, deps.foldNotificationForStore);
    cacheReplayedHistory(ref, read, hydrated);
    // Normalize recorded items into outline rows and remember resident bodies
    // before background pruning strips them, matching the live-frame path so
    // captureOutlineHistory never composes display rows from a pruned model.
    const captured = captureOutlineHistory(ref, hydrated);
    const outlineModel = isEntryTranscriptBackgroundOnly(ref)
      ? normalizeBackgroundHistoryBodies(ref, captured)
      : captured;
    // A frame buffered across this read's cut can invalidate the history it
    // replayed onto. The store's ordinary fold does not see a pending ref's
    // frames, so this publish is the one place that reacts: publish the
    // invalidated display, then issue the replacement read.
    const replayInvalidated =
      hydrated.history?.invalidatedAtGeneration !== undefined &&
      hydrated.history.invalidatedAtGeneration !== live?.history?.invalidatedAtGeneration;
    retirePendingHydration(ref, pending, pendingThreadHydrations);
    if (replayInvalidated) {
      deps.putThreadModel(ref, outlineModel);
      void deps
        .refreshTrackedThread(pending.client, pending.epoch, ref, true, { intent: deps.hydrationIntentFor(ref) })
        .catch(() => {});
      return null;
    }
    currentAdmissions.set(ref, {
      capabilities: hydrated.capabilities,
      capabilitySource: hydrated.capabilitySource,
      instanceId: hydrated.instanceId,
      ...(hydrated.harness === undefined ? {} : { harness: hydrated.harness }),
      resumeRequired: hydrated.resumeRequired,
      resumeOnlyFoldable: hydrated.resumeOnlyFoldable,
    });
    currentAppliedSequences.set(ref, currentAppliedSequences.get(ref) ?? 0);
    deps.putThreadModel(ref, outlineModel);
    deps.setCurrentThreadId(ref, outlineModel.threadId);
    hydrateOmittedAskUser(ref, outlineModel);
    // The first authoritative publish ends the cached-shell window: the flag
    // and the gap rule's anchor live only from the shell's arming until this
    // read's publish (spec, "The load seam"); the lease outlives
    // the window — until the ref's final release — for the clear's suppression
    // (Task 10).
    settleCacheLifetimeAfterHydration(store, ref);
    deps.invalidateGoalResponseFallback(ref);
    deps.invalidateNotesResponseFallback(ref);
    store.setState((s) => {
      const hydrations = new Map(s.hydrations);
      hydrations.set(ref, (hydrations.get(ref) ?? 0) + 1);
      if (appliedAt.length === 0) return { hydrations };
      const nextFrameTimes = new Map(s.frameTimes);
      let times = nextFrameTimes.get(ref) ?? [];
      for (const now of appliedAt) times = appendFrameTime(times, now);
      nextFrameTimes.set(ref, times);
      return { frameTimes: nextFrameTimes, hydrations };
    });
    deps.settleOwnedHydration("thread", ref, outlineModel);
    // The live fold sees none of the frames replayed here, so their read starts
    // from this publication.
    if (waitUnread)
      void deps
        .refreshTrackedThread(pending.client, pending.epoch, ref, true, { intent: deps.hydrationIntentFor(ref) })
        .catch(() => {});
    return outlineModel;
  }

  function publishWatchedHydration(
    ref: string,
    pending: PendingThreadHydration,
    model: ThreadModel,
    includeTurns: boolean,
    generation: number,
    sourceBootGeneration: string | undefined,
  ): ThreadModel | null {
    // Same ready-generation gate as publishThreadHydration, for the same reason.
    // No owner check beside it: unlike a pinned thread ref, a watched ref cannot
    // outlive its claim while holding a pending entry — releaseWatchedThread is
    // the only decrementer and deletes the pending entry in the same block, and
    // the generation only advances while the count is zero, i.e. while no pending
    // entry exists. storeWatchedModel re-decides both a call later regardless.
    if (pendingWatchedHydrations.get(ref) !== pending) return null;
    if (getReadyEpoch() !== pending.epoch) return null;
    // Same gate on the adoption, for the same reason as publishThreadHydration:
    // a watched read superseded by a newer one may not name the source.
    //
    // A watched attempt and a tracked attempt hold separate pending entries, so
    // the entry check above does not prove this read is the ref's newest. A late
    // watched read from the daemon a tracked read has already replaced would
    // otherwise adopt that older generation back and retire the replacement's
    // hold - which nothing corrects, because an unchanged hold emits no update of
    // its own. `hydrationAttemptOwnsRef` spans both maps through `readSequence`,
    // so a tracked read issued since does retire this attempt's say.
    if (
      hydrationAttemptOwnsRef(
        ref,
        pending,
        false,
        pendingThreadHydrations,
        pendingWatchedHydrations,
        threadReadSequences,
      )
    ) {
      adoptThreadSourceBootGeneration(
        pending.client,
        ref,
        sourceBootGeneration,
        pending.baseModel?.history?.bootGeneration,
      );
    }

    const live = store.getState().watchedThreads.get(ref);
    const read = preserveLiveActiveTurn(model, live);
    const replayed = replayHydrationNotifications(read, pending.notifications, deps.foldNotificationForStore);
    cacheReplayedHistory(ref, read, replayed.model);
    retirePendingHydration(ref, pending, pendingWatchedHydrations);
    deps.storeWatchedModel(ref, replayed.model, includeTurns, generation);
    deps.settleOwnedHydration("watched", ref, replayed.model);
    if (replayed.waitUnread && getWiredClient() === pending.client) {
      void deps.refreshWatchedThread(pending.client, pending.epoch, ref, true).catch(() => {});
    }
    return replayed.model;
  }

  // A page without any row says nothing about delivery: the session may not have
  // loaded its history yet. A page of rows does, also when it names no input,
  // because one long turn's tool rows can fill it.
  function shouldReplayAcceptedCopies(ref: string, response: ThreadReadResponse, model: ThreadModel): boolean {
    if (!model.turns.some((turn) => turn.items.length > 0)) return false;
    const ids = [...authoritativeMutationIds(response, model)].sort();
    const key = ids.join("\u0000");
    if (acceptedCopyReplayKeys.get(ref) === key) return false;
    acceptedCopyReplayKeys.set(ref, key);
    return true;
  }

  // Admission comes from a fresh accepted server read, not generic model publication.
  // Clearing an obligation still requires tracked mutation reconciliation below;
  // a repository end/final read cannot prove uncertain outbox rows absent.
  function reconcileAcceptedReadRecovery(ref: string, response: ThreadReadResponse, model: ThreadModel): void {
    const authoritative = response.thread.evener.mutationStateAuthoritative === true;
    store.setState((state) => {
      // Every repository read would otherwise mint a new set and wake every
      // pending subscription on this ref; only a membership change matters.
      if (state.mutationAuthorityRefs.has(ref) === authoritative) return state;
      const mutationAuthorityRefs = new Set(state.mutationAuthorityRefs);
      if (authoritative) mutationAuthorityRefs.add(ref);
      else mutationAuthorityRefs.delete(ref);
      // Snapshot freshness stays owned by the generation-checked publication
      // path: a repository read cannot prove no queue frame landed after it.
      return { mutationAuthorityRefs };
    });
    const runtime = deps.getMutationRuntime();
    // Repository-owned refs publish through their own repository rather than
    // through publishThreadHydration, so this is their prune boundary. It needs
    // no storage runtime: the registry is in-memory.
    if (authoritative) deps.pruneConsumedQueueRows(ref, model);
    if (runtime && authoritative && shouldReplayAcceptedCopies(ref, response, model)) {
      // An older daemon can omit consumed ids for a promotion. These reads are
      // accepted history, so they are the same boundary as a tracked hydration:
      // ask the journal whether an absent retained source was delivered. An
      // overlapping tracked publication re-asks for the same ref; the
      // dispatcher coalesces that.
      void runtime.dispatcher.reconcileAcceptedCopies(ref, authoritativeMutationIds(response, model)).catch(() => {
        // A replay that failed (transient backpressure on the journal ask)
        // resolved nothing: a later read with the SAME identities must ask
        // again, not skip on the memo this pass already claimed.
        acceptedCopyReplayKeys.delete(ref);
      });
    }
    if (runtime && authoritative) {
      // A copy accepted before another client replaced this session cannot be
      // proven by replay: the replacement's identity fence rejects the old
      // payload before the journal is ever asked, and that rejection is
      // retryable by default, so the copy would wait forever. An authoritative
      // read that presents the replacement instance is itself the proof the old
      // session is gone — retire the copy rather than keep a Delivering row no
      // action can clear.
      const currentInstance = threadInstanceID(model);
      if (currentInstance !== undefined) {
        void runtime.dispatcher
          .retireReplacedInstanceAcceptedCopies(ref, currentInstance)
          .then(() => deps.refreshMutationPins(runtime, [ref]))
          .catch(() => {
            // A later authoritative read runs the same retirement.
          });
      }
    }
    // The same delivery-evidence settle a tracked hydration runs: a repository
    // read is accepted history too, and its bounded window can hold the
    // delivered entry's lineage while the refused promote's recovery is what
    // a reload would resurrect. Repository-owned refs bypass the tracked
    // hydration's sweep, so this is their boundary.
    if (runtime && authoritative) {
      const evidence = settledSourceIds(model);
      void runtime.storage
        .retireDeliveredPromoteRecoveries(ref, evidence)
        .then((retired) => {
          if (retired.length > 0) {
            deps.notifyMutationPersistence([ref]);
            runtime.outbox.announceCrossTabWork(ref);
          }
        })
        .catch(() => {
          // A later authoritative read runs the same retirement.
        });
    }
    if (model.status.type === "restartRequired" || response.thread.evener.resumeRequired === true) {
      store.setState((state) => ({
        restartBlockingObligations: new Map(state.restartBlockingObligations).set(ref, Symbol()),
      }));
    }
  }

  async function publishAndReconcileThreadHydration(
    ref: string,
    pending: PendingThreadHydration,
    hydration: ThreadHydration,
    // A background note retry proves absence only for the record it carries and
    // must not reopen an unrelated blocked row of the same ref (#1716); every
    // other caller leaves this undefined for the ordinary target-wide reopen.
    reopenOnlyClientMutationId?: string,
    intent: HydrationIntent = "foreground",
    onAuthoritativePublished?: (model: ThreadModel) => void,
    mutationStateGeneration?: number,
  ): Promise<ThreadModel | null> {
    if (pendingThreadHydrations.get(ref) !== pending || !canonicalThreadOwnerActive(ref)) return null;
    const clearingSuppression = needsClearLifetimeReconciliation(store, ref);
    const published = publishThreadHydration(ref, pending, hydration.model, hydration.sourceBootGeneration);
    if (!published) return null;
    // A fresh explicit foreground open after Settings Clear lifts suppression
    // inside publishThreadHydration; re-seed the durable outline under a fresh
    // post-Clear fence so subsequent live updates persist again.
    if (
      clearingSuppression &&
      outlineProtocolEnabled(pending.client) &&
      !deps.outlineWritesSuppressed(ref) &&
      !store.getState().deletedRefs.has(ref)
    ) {
      void commitOutlineRead({
        client: pending.client,
        ref,
        model: published,
        response: hydration.response,
        heldSnapshotLength: hydration.heldSnapshotLength,
        readFreshFence: true,
        stillValid: () =>
          canonicalThreadOwnerActive(ref) &&
          !store.getState().deletedRefs.has(ref) &&
          !deps.outlineWritesSuppressed(ref),
      });
    }
    deps.pruneConsumedQueueRows(ref, published);
    deps.retireUnlistedQueueRows(ref, pending, hydration.response, published);
    if (deps.tellsSessionState(hydration.response, published)) {
      deps.publishRecordedElsewhere({ kind: "read", ref, readSequence: pending.readSequence });
    }
    const snapshotCurrent =
      mutationStateGeneration === undefined || (mutationStateGenerations.get(ref) ?? 0) === mutationStateGeneration;
    store.setState((state) => {
      const current = state.mutationSnapshotRefs.has(ref);
      const nextCurrent = snapshotCurrent && hydration.response.thread.evener.mutationStateAuthoritative === true;
      if (current === nextCurrent) return state;
      const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
      if (nextCurrent) mutationSnapshotRefs.add(ref);
      else mutationSnapshotRefs.delete(ref);
      return { mutationSnapshotRefs };
    });
    if (snapshotCurrent && hydration.response.thread.evener.mutationStateAuthoritative === true) {
      onAuthoritativePublished?.(published);
    }
    if (hydration.response.thread.evener.mutationStateAuthoritative === true) {
      const runtime = deps.getMutationRuntime();
      if (runtime && snapshotCurrent) deps.settleConsumedFromModel(runtime, ref, published);
    }
    reconcileAcceptedReadRecovery(ref, hydration.response, published);
    // The ref's authoritative snapshot is current only until the next durable
    // outbox change. Capture the generation this read was issued under; a
    // change during the read leaves the gate open for the next discovery pass.
    if (hydration.response.thread.evener.mutationStateAuthoritative === true) {
      if ((mutationStateGenerations.get(ref) ?? 0) === pending.mutationGeneration)
        discoveryReadGenerations.set(ref, pending.mutationGeneration);
      else discoveryReadGenerations.delete(ref);
    } else {
      discoveryReadGenerations.delete(ref);
    }
    const blockingObligation = store.getState().restartBlockingObligations.get(ref);
    if (intent === "background" || intent === "final") return published;
    // The authoritative read has succeeded, so the replay gate opens HERE — in
    // the same synchronous step publishThreadHydration deleted the ref's
    // pending-hydration entry — not after the storage hygiene below. Between
    // that delete and the end of these awaits, a lifecycle discovery scan sees
    // "no hydration in flight, not dispatchable" and mints a redundant targeted
    // resync; opening the gate first routes that scan to dispatch instead
    // (a no-op drain when nothing is dispatchable). The add in
    // refreshTrackedThread stays as the gate for its own await-completion path.
    if (isMutationPinned(ref)) dispatchableMutationRefs.add(ref);
    const runtime = deps.getMutationRuntime();
    if (runtime) {
      // A newer snapshot may publish while an older storage transaction is in
      // flight. Serialize reconciliation and keep dispatch closed until the
      // latest snapshot has reconciled; older writes then cannot undo recovery.
      const previous = pendingMutationReconciliations.get(ref) ?? Promise.resolve();
      const reconciliation: Promise<void> = previous
        .catch(() => undefined)
        .then(async () => {
          // A published incompatibility remains a blocking obligation across
          // later saved snapshots and reconnects. Process it in order; only a
          // compatible snapshot afterward can prove that dispatch may resume.
          const current = () =>
            deps.isCurrentMutationRuntime(runtime) &&
            (published.status.type === "restartRequired" ||
              (pending.epoch === getReadyEpoch() && pending.client === getWiredClient()));
          if (!current()) return;
          const mutationStateAuthoritative = hydration.response.thread.evener.mutationStateAuthoritative === true;
          const authoritativeIds = authoritativeMutationIds(
            hydration.response,
            published ?? store.getState().threads.get(ref),
          );
          const responseTranscriptIds = new Set<string>();
          for (const turn of hydration.response.thread.turns ?? []) {
            for (const item of turn.items ?? []) {
              if (item.clientMutationId) responseTranscriptIds.add(item.clientMutationId);
            }
          }
          if (hydration.response.deltaOnly === true) {
            for (const id of heldTranscriptMutationIds(published)) responseTranscriptIds.add(id);
          }
          const responsePendingIds = new Set(
            (hydration.response.thread.evener.pendingMutations ?? []).map((entry) => entry.clientMutationId),
          );
          const responseQueueIds = new Set(hydration.response.thread.evener.queue?.clientMutationIds ?? []);
          const queueEntryIdsById = new Map<string, readonly string[]>();
          for (const pendingMutation of hydration.response.thread.evener.pendingMutations ?? []) {
            if (pendingMutation.queueEntryIds && pendingMutation.queueEntryIds.length > 0) {
              queueEntryIdsById.set(pendingMutation.clientMutationId, pendingMutation.queueEntryIds);
            }
          }
          const responseQueue = hydration.response.thread.evener.queue;
          for (let index = 0; index < (responseQueue?.clientMutationIds?.length ?? 0); index += 1) {
            const id = responseQueue?.clientMutationIds?.[index];
            const entryId = responseQueue?.ids?.[index];
            if (!id || !entryId) continue;
            const known = queueEntryIdsById.get(id) ?? [];
            if (!known.includes(entryId)) queueEntryIdsById.set(id, [...known, entryId]);
          }
          deps.announceRecorded(
            runtime,
            await runtime.dispatcher.reconcileIdentities(
              [...authoritativeIds].filter((id) => responseTranscriptIds.has(id)),
            ),
          );
          await runtime.dispatcher.reconcileIdentities(
            [...authoritativeIds].filter(
              (id) => !responseTranscriptIds.has(id) && (responsePendingIds.has(id) || responseQueueIds.has(id)),
            ),
            { retainDisplayCopy: true, queueEntryIdsById },
          );
          // A refused promote whose queue entry this response proves delivered
          // is a duplicate the projection suppresses while the proof is visible
          // - but the transcript window is bounded, so the proof can age out on
          // a later read. Settle the unedited recovery durably now (an edited
          // composition is the user's own unsent work and survives): the
          // delivered source speaks as a recorded item's own id (normal
          // consumption) or as a lineage id (inherited input) - never as the
          // queue's own id, which means still queued, not delivered.
          if (mutationStateAuthoritative) {
            const evidence = settledSourceIds(published);
            const retired = await runtime.storage.retireDeliveredPromoteRecoveries(ref, evidence);
            if (retired.length > 0) {
              deps.notifyMutationPersistence([ref]);
              runtime.outbox.announceCrossTabWork(ref);
            }
          }
          if (!current()) return;
          // A bounded transcript or a clear can omit an accepted mutation from
          // the live projection. Retry unresolved records with their original
          // mutation ID and payload: the daemon journal replays accepted work,
          // and the original instance fence rejects a retry after a clear.
          // Saved snapshots contain no authoritative daemon receipt history, even
          // after an incompatible daemon has been stopped. Persist uncertainty so
          // reopening that saved snapshot cannot release an already accepted send.
          // Where the hub establishes that no daemon runs the session, no later
          // read can tell either: only a request starts one, so the originals go
          // out again. A Stop does not: there is no turn to end, and it must not
          // start a daemon. A session that waits to be resumed keeps them all.
          const live =
            mutationStateAuthoritative &&
            published.status.type !== "restartRequired" &&
            published.status.type !== "notLoaded";
          const resends =
            !live &&
            servedWithoutDaemon(hydration.response) &&
            hydration.response.thread.evener.resumeRequired !== true &&
            performance.now() >= (daemonlessResends.get(ref)?.dueAt ?? 0);
          if (live) {
            daemonlessResends.delete(ref);
            await runtime.dispatcher.settleUnansweredStops(hydration.response, true, () =>
              runtime.storage.listOutbox(ref),
            );
            // The daemon of a conversation that replaced another cannot answer for
            // that one's queue. Nothing waits there any more, but whether a message
            // that an open cancel asked for ran is not known.
            const instance = threadInstanceID(published);
            const asked = (await runtime.storage.listOutbox(ref))
              .filter((record) => record.method === "turn/cancelQueued" && record.state === "blockedUnknown")
              .map((record) => record.instanceId ?? record.threadId);
            for (const ended of new Set(asked))
              if (ended !== undefined && ended !== instance) deps.discardSupersededInstanceCanceled(ref, ended);
          } else {
            await runtime.dispatcher.settleUnansweredStops(hydration.response, false, () =>
              runtime.storage.listOutbox(ref),
            );
            for (const record of await runtime.storage.listOutbox(ref)) {
              if (!current()) return;
              if (record.state !== "submitting") continue;
              if (isUnansweredStop(record))
                await runtime.storage.markUnknown(record.clientMutationId, "blockedUnknown");
              else if (!resends || record.method === "thread/clear")
                await runtime.storage.markUnknown(record.clientMutationId, "blockedUnknown", { onlyAttempted: true });
            }
            // Only a message behind a parked Clear can start a stopped session,
            // so there the Clear must not hold it: it becomes a row that the
            // person retries or dismisses. Saved history that stands in for a
            // failed live read says nothing of a stop.
            if (published.status.type === "notLoaded" && !historyFallback(hydration.response)) {
              for (const record of await runtime.storage.listOutbox(ref)) {
                if (!current()) return;
                if (record.method !== "thread/clear" || record.state !== "blockedUnknown") continue;
                await runtime.storage.moveMessagesBehindClear(effectiveWireId(record), {
                  threadId: published.threadId,
                  instanceId: published.instanceId,
                });
                await runtime.storage.transferToRecovery(record.clientMutationId, "rejected", undefined, {
                  wireDeliveryUncertain: true,
                });
              }
            }
            deps.notifyMutationPersistence([ref]);
          }
          if (live || resends) {
            // restoreProvenAbsent reopens EVERY blockedUnknown row of the ref
            // that this read did not name. A scoped caller must reopen only its
            // own record: every other blocked row joins the set this reopen
            // excludes, so it stays blockedUnknown for a later target-wide
            // reconciliation. An unscoped caller keeps that whole-target reopen.
            let reopenExcludedIds = authoritativeIds;
            if (resends || reopenOnlyClientMutationId !== undefined) {
              reopenExcludedIds = new Set(authoritativeIds);
              for (const record of await runtime.storage.listOutbox(ref)) {
                if (record.state !== "blockedUnknown") continue;
                if (
                  (resends && record.method === "turn/interrupt") ||
                  (reopenOnlyClientMutationId !== undefined && record.clientMutationId !== reopenOnlyClientMutationId)
                )
                  reopenExcludedIds.add(record.clientMutationId);
              }
              if (!current()) return;
            }
            // Round-12: the automatic mint registers the rows it re-queued,
            // exactly like the explicit Retry wrapper - the fresh row is
            // undelivered work this tab owes, and a fallback send must see it
            // before the pin refresh's background read (which failing storage
            // can starve forever). The predecessor's and the swept siblings'
            // registrations resolve through the storage write's own retiredIds
            // publication. Round-13 (the CI red on round-12): this registers
            // WITHOUT the in-flight durable-enqueue count. That count guards
            // USER enqueues a fallback send must not jump, but a background
            // reconcile wedged inside its own write would hold it forever, and
            // the pinned contract is that a wedged reconcile must not strand a
            // send. The pending-reconciliation fence owns this window: while
            // the reconcile is in flight the ref refuses the fallback unless
            // the fallback's own storage failure waives it - exactly the
            // storage-blocked waiver.
            const requeued = await runtime.dispatcher.restoreProvenAbsent(ref, reopenExcludedIds);
            if (resends && requeued.length > 0) {
              const pauseMs = Math.min(60_000, 2 * (daemonlessResends.get(ref)?.pauseMs ?? 1_000));
              daemonlessResends.set(ref, { pauseMs, dueAt: performance.now() + pauseMs });
            }
            noteCommittedOutboxRows(
              ref,
              requeued.map((row) => ({
                clientMutationId: row.clientMutationId,
                undelivered: row.state !== "canceled",
              })),
              deps.outboxWriteDeps(),
            );
          }
          if (!current()) return;
          await deps.refreshMutationPins(runtime, [ref]);
          // Descendant reads cannot prove an uncertain mutation absent. Explicitly
          // never-attempted intents need no receipt authority before first delivery.
          const mutationsReconciled =
            mutationStateAuthoritative ||
            (await runtime.storage.listOutbox(ref)).every((record) => record.attempted === false);
          // A newer incompatible snapshot owns a different obligation. An older
          // successful reconciliation cannot clear that newer restriction.
          if (
            current() &&
            mutationsReconciled &&
            published.status.type !== "restartRequired" &&
            hydration.response.thread.evener.resumeRequired !== true &&
            published.status.type !== "notLoaded" &&
            store.getState().restartBlockingObligations.get(ref) === blockingObligation
          ) {
            store.setState((state) => {
              const restartBlockingObligations = new Map(state.restartBlockingObligations);
              restartBlockingObligations.delete(ref);
              return { restartBlockingObligations };
            });
          }
        });
      pendingMutationReconciliations.set(ref, reconciliation);
      try {
        await reconciliation;
        if (
          pendingMutationReconciliations.get(ref) === reconciliation &&
          deps.isCurrentMutationRuntime(runtime) &&
          pending.epoch === getReadyEpoch() &&
          pending.client === getWiredClient()
        ) {
          store.setState((state) => {
            // Returning the same reference skips the merge and the listener
            // pass (zustand/vanilla drops identical states), and a healthy ref
            // settles neither fence on most reconciles.
            if (!state.mutationReconciliationFailures.has(ref) && !state.mutationReconciliationStorageBlocked.has(ref))
              return state;
            const mutationReconciliationFailures = new Set(state.mutationReconciliationFailures);
            mutationReconciliationFailures.delete(ref);
            const mutationReconciliationStorageBlocked = new Set(state.mutationReconciliationStorageBlocked);
            mutationReconciliationStorageBlocked.delete(ref);
            return { mutationReconciliationFailures, mutationReconciliationStorageBlocked };
          });
        }
      } catch (error) {
        if (
          pendingMutationReconciliations.get(ref) === reconciliation &&
          deps.isCurrentMutationRuntime(runtime) &&
          pending.epoch === getReadyEpoch() &&
          pending.client === getWiredClient()
        ) {
          // A storage failure is not a mutation-state fact: the same storage
          // that fails the durable write failed this read, so record
          // the ref aside as storage-blocked - the slice the send fallback may
          // admit - and let discovery retry the read on every pass. A genuine
          // failure recorded earlier (a real reconcile conflict, a blocked
          // shared record) must survive it: erasing it would unfence the
          // fallback through the waivable slice, so a storage failure only adds
          // the storage-blocked record. Any other failure keeps its old
          // meaning and supersedes the storage-blocked state, being the
          // stricter fence: record it in failures and clear the storage-blocked
          // record. A successful reconcile clears both.
          const storageBlocked = isStorageFailure(error);
          store.setState((state) => {
            const mutationReconciliationFailures = new Set(state.mutationReconciliationFailures);
            const mutationReconciliationStorageBlocked = new Set(state.mutationReconciliationStorageBlocked);
            if (storageBlocked) {
              mutationReconciliationStorageBlocked.add(ref);
            } else {
              mutationReconciliationFailures.add(ref);
              mutationReconciliationStorageBlocked.delete(ref);
            }
            return { mutationReconciliationFailures, mutationReconciliationStorageBlocked };
          });
        }
        throw error;
      } finally {
        if (pendingMutationReconciliations.get(ref) === reconciliation) pendingMutationReconciliations.delete(ref);
      }
      if (snapshotCurrent && hydration.response.thread.evener.mutationStateAuthoritative === true) {
        const recorded =
          hydration.response.deltaOnly === true ? heldTranscriptMutationIds(published) : new Set<string>();
        for (const turn of hydration.response.thread.turns ?? []) {
          for (const item of turn.items ?? []) if (item.clientMutationId) recorded.add(item.clientMutationId);
        }
        // An older daemon can omit consumed ids. A complete snapshot that
        // already records a user item is the point to ask the journal whether
        // an absent retained source was delivered, so storage and routing
        // retire alongside the projection. A page of rows that names no input
        // asks once per set of identities. The ask that reconcileAcceptedReadRecovery
        // makes finds no client while this reconciliation runs, and frees its claim.
        if (recorded.size > 0 || shouldReplayAcceptedCopies(ref, hydration.response, published)) {
          void runtime.dispatcher
            .reconcileAcceptedCopies(ref, authoritativeMutationIds(hydration.response, published))
            .catch(() => acceptedCopyReplayKeys.delete(ref));
        }
      }
    }
    return published;
  }

  return {
    acceptedCopyReplayKeys,
    releaseResidencyPending,
    reserveResidencyPending,
    retirePendingHydration,
    beginThreadHydration,
    beginWatchedHydration,
    publishThreadHydration,
    publishWatchedHydration,
    publishAndReconcileThreadHydration,
  };
}
