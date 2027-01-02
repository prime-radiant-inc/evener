// Blocked-mutation retry, queued mutation edit/remove, and durable recovery CRUD/resend actions for the threads store.

import type { AppwireClientLike, ThreadModel } from "@evener/appwire-client";
import {
  buildDehydratedComposerInput,
  type ComposerMention,
  canWriteSharedNotes,
  type ImageMarkerRange,
  type InputAttachment,
} from "@evener/appwire-client";
import type { MutationDiscoveryReason } from "@evener/appwire-client/state/mutation";
import { canEditQueuedMessage, canRemoveQueuedMessage } from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import {
  isUnansweredClear,
  type MutationCommit,
  type MutationOutboxRecord,
  type MutationRecoveryRecord,
  type MutationStopBarrier,
  type MutationStopCapture,
} from "./mutationOutbox";
import type { DisplayedRecoveryStopCapture, MutationRecoveryResendResult } from "./mutationOutboxIndexedDB";
import { pinMutationRef } from "./threadsClaims";
import type { PendingThreadHydration } from "./threadsHydration";
import { threadInstanceID } from "./threadsPublication";
import {
  composerMutationIntent,
  dehydratedAttachmentRefs,
  durableAttachments,
  durableComposerMentions,
  type MutationRuntime,
  type OutboxWriteDeps,
  trackOutboxWrite,
} from "./threadsSend";
import type { ComposerMutationRoute, ThreadsStoreState } from "./threadsTypes";

export interface ThreadsRecoveryDeps {
  threadsStore: StoreApi<ThreadsStoreState>;
  dispatchReadyEpoch(): number;
  pendingMutationReconciliations: Map<string, Promise<void>>;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  watchRefCounts: Map<string, number>;
  currentDispatchClient(
    targetRef?: string,
    method?: string,
    requireArmed?: boolean,
    options?: { storageBlockedAdmissible?: boolean },
  ): AppwireClientLike | null;
  handleDiscoveredMutations(
    runtime: MutationRuntime,
    targetRefs: string[],
    reason: MutationDiscoveryReason,
    idleKeys?: ReadonlyMap<string, string>,
  ): void;
  handleReady(
    client: AppwireClientLike,
    epoch: number,
    ref?: string,
    opts?: {
      replayAcceptedCopies?: boolean;
      deferReplay?: boolean;
      suppressTargetDispatch?: () => boolean;
      reopenOnlyClientMutationId?: string;
      paced?: boolean;
    },
  ): Promise<void>;
  isCurrentMutationRuntime(runtime: MutationRuntime | null): runtime is MutationRuntime;
  noteHandledMutation(clientMutationId: string): void;
  noteMutationStateChange(ref: string): void;
  noteUnsentMessage(record: MutationOutboxRecord, requeuedAs?: string): void;
  notifyMutationPersistence(targetRefs: Iterable<string>, committed?: MutationCommit): void;
  outboxWriteDeps(): OutboxWriteDeps;
  requireMutationRuntime(): MutationRuntime;
  resumeFencedForSend(
    ref: string,
    automatic?: boolean,
    inherited?: { stopEpoch?: number; stopGeneration?: number; userIntentStopGeneration?: number },
  ): Promise<void>;
  sendResumesModel(ref: string): boolean;
  syncTranscriptResidencyOwners(ref: string): void;
  trackedThreadModel(ref: string): ThreadModel | undefined;
}

export function createThreadsRecovery(deps: ThreadsRecoveryDeps) {
  // The snapshot-level refusals of retryBlockedMutation: a target the store
  // cannot act on regardless of what the retry would find -- no live status, a
  // restartRequired or notLoaded snapshot, no mutation authority, or a
  // restart-blocking obligation. Shared with the pending rows' Retry button, which
  // disables on exactly these so a fenced row never offers a Retry that always
  // fails; the remaining refusals (an in-flight reconciliation or hydration, a
  // reconciliation failure, a missing dispatch client) stay retry-time checks.
  function retryBlockedBySnapshot(
    statusType: string | undefined,
    hasMutationAuthority: boolean,
    restartObligated: boolean,
  ): boolean {
    return (
      statusType === undefined ||
      statusType === "restartRequired" ||
      statusType === "notLoaded" ||
      !hasMutationAuthority ||
      restartObligated
    );
  }

  // The per-target form of the snapshot refusals: a durable row's Retry is a
  // verdict on its OWN destination, which for a retargeted row is not the pane
  // that renders it. Reads exactly the inputs the press itself consults, so a
  // row's disabled state and retryBlockedMutation's refusal cannot drift. A
  // target whose model is absent or notLoaded keeps Retry disabled - the press
  // would refuse on that snapshot too.
  function retryBlockedForTarget(targetRef: string): boolean {
    const state = deps.threadsStore.getState();
    return (
      retryBlockedBySnapshot(
        state.threads.get(targetRef)?.status.type,
        state.mutationAuthorityRefs.has(targetRef),
        state.restartBlockingObligations.has(targetRef),
      ) || state.mutationReconciliationStorageBlocked.has(targetRef)
    );
  }
  async function retryBlockedMutation(
    clientMutationId: string,
    mode: "user" | "backgroundNote" = "user",
  ): Promise<boolean> {
    const runtime = deps.requireMutationRuntime();
    // §4's stop barrier on the Retry path, the click-time capture: REQUESTED
    // here, inside the click's own synchronous prefix, before `await
    // runtime.start` and every other wait in the retry chain — the enqueue
    // barrier's own rule. The ref is unknown until the row is read, so the
    // capture rides that read: one readonly transaction carries the row AND
    // both stop epochs it crosses, making it the click's first storage
    // observation (on a cold connection the request itself issues the open).
    // A Stop whose cancel transaction commits after that snapshot bumps an
    // epoch past its capture half, and the mint below answers it the way the
    // enqueue barrier does — the fresh row commits born-canceled, never
    // dispatching past the newer Stop. A Stop committed before the capture
    // read's transaction can exist is the bounded residual §4 states for the
    // enqueue, and for the same reason: the deliberate post-Stop Retry §9 item
    // 7 protects is indistinguishable from it in the database.
    const captureRead = runtime.storage.getOutboxWithStopEpoch(clientMutationId);
    await runtime.start;
    // The capture is the click's PAIR: the row's destination epoch and, for a
    // retargeted resend, the still-displayed ref's. A Stop on either ref that
    // commits after this snapshot and before the release write below compares
    // newer against its half and the release refuses - the same commit-order
    // comparison the enqueue barrier carries, now on both refs the row crosses.
    const { record, stopEpoch, displayedStopEpoch } = await captureRead;
    if (record?.state !== "blockedUnknown" && record?.state !== "canceled") return false;
    // Only an explicit user Retry releases a canceled row (the one reversal the
    // design allows); background retry modes exist for delivery-uncertain rows
    // and must never resurrect a user's Stop.
    if (record.state === "canceled" && mode !== "user") return false;
    // A background note save keeps its blocked draft when Stop wins; it must
    // neither resume a session nor retry another kind of mutation.
    if (mode === "backgroundNote" && record.method !== "notes/human/set") return false;
    if (record.method === "notes/human/set" && !canWriteSharedNotes(deps.trackedThreadModel(record.targetRef)))
      return false;
    const state = deps.threadsStore.getState();
    // A Retry is a press-time verdict on a ref this tab can still vouch for.
    // The hub's deletion fence (deletedRefs) and a clear's replacement model are
    // the two states that say the world the row knew is gone: the discard that
    // should have removed the row is best-effort and may have failed, so the
    // press itself must refuse rather than release a row whose instance the
    // daemon would fence as stale anyway.
    if (state.deletedRefs.has(record.targetRef)) return false;
    const pressModel = state.threads.get(record.targetRef) ?? state.watchedThreads.get(record.targetRef);
    // The same fused identity check replacement detection uses (instanceId ??
    // threadId): the row's enqueue-time instance against the press model's.
    // A replacement that rotated the instance while retaining the thread id
    // must refuse here too — the daemon would fence the stale send anyway.
    const rowInstance = record.instanceId ?? record.threadId;
    if (rowInstance !== undefined && threadInstanceID(pressModel) !== rowInstance) return false;
    // The snapshot refusals and the storage-blocked fence are per-TARGET (the
    // row's own destination), shared with the pending rows' per-row button via
    // retryBlockedForTarget.
    if (retryBlockedForTarget(record.targetRef)) return false;
    if (
      deps.pendingMutationReconciliations.has(record.targetRef) ||
      deps.pendingThreadHydrations.has(record.targetRef) ||
      state.mutationReconciliationFailures.has(record.targetRef)
    )
      return false;
    const client = deps.currentDispatchClient();
    if (!client) return false;
    const epoch = deps.dispatchReadyEpoch();
    if (record.state === "canceled") {
      // The mint is durable before any dispatch. A canceled row provably
      // never reached the daemon, so it needs no reconciliation to prove
      // absence — mint, then let the same fenced resync-and-dispatch tail
      // every user retry uses carry the fresh row out. The mint never reopens
      // the old row: it removes it (§6's removal on explicit Retry, so its
      // chip leaves the canceled strip and a second press cannot mint the
      // same send twice) and queues a FRESH row at the ref's tail, fenced at
      // birth — a Stop that landed between the capture and this mint
      // outranks the Retry and the fresh row commits born-canceled for it.
      // The identity check is the capture's: a row whose durable destination
      // or instance no longer matches the press refuses, and the mint
      // returning undefined is this press's refusal.
      // Registered around the write: the minted row is undelivered work, and a
      // fallback send must see it before the async refresh can.
      const minted = await trackOutboxWrite(
        record.targetRef,
        () => runtime.storage.mintRetryFromRow(clientMutationId, { record, stopEpoch, displayedStopEpoch }),
        (fresh) =>
          fresh ? { clientMutationId: fresh.clientMutationId, undelivered: fresh.state !== "canceled" } : undefined,
        deps.outboxWriteDeps(),
      );
      if (!minted) return false;
      if (minted.method === "turn/interrupt") runtime.dispatcher.noteStoppedTurn(minted, pressModel?.runningTurnId);
      // The mint removed the predecessor row, so its in-memory delivery
      // registration resolves here, synchronously - the same shape the resend
      // path gives the recovery row it consumes. The fresh row keeps the
      // registration trackOutboxWrite just took, so unreadable storage cannot
      // strand the guard on a row that no longer exists.
      deps.noteHandledMutation(clientMutationId);
      deps.noteUnsentMessage(record, minted.clientMutationId);
      deps.notifyMutationPersistence([record.targetRef]);
    } else if (record.method === "turn/interrupt") {
      runtime.dispatcher.noteStopPressedAgain(record, pressModel?.runningTurnId);
    }
    // Shared storage can become blocked after this tab's authoritative snapshot.
    // Only fresh reconciliation may settle it or restore it for dispatch.
    await deps.handleReady(
      client,
      epoch,
      record.targetRef,
      // A background note save never dispatches (its own resend belongs to the
      // outbox's lifecycle scan) and reopens only the record it retries; a user
      // retry dispatches and reconciles the whole target.
      mode === "backgroundNote"
        ? { suppressTargetDispatch: () => false, reopenOnlyClientMutationId: clientMutationId }
        : undefined,
    );
    if (
      !deps.isCurrentMutationRuntime(runtime) ||
      deps.currentDispatchClient() !== client ||
      deps.dispatchReadyEpoch() !== epoch
    )
      return false;
    // A blockedUnknown row that is STILL parked after the reconciliation above is
    // one the crossed-Stop fence held - no automatic path may re-queue it, and
    // the user's Retry click is the one authorization that can. It runs after
    // the resync deliberately: an innocent parked row is re-queued by that
    // fresh authoritative read itself (the reconcile mints it a fresh row,
    // barrier-free like §4's recovery resends), and the crossed row's own
    // read may still settle it by receipt. Only the still-parked row mints:
    // the old row settles terminal "superseded" - never dispatched again, its
    // id and attempt evidence kept so a receipt or in-band refusal from the
    // real in-flight attempt still settles it exactly as before - and the
    // FRESH row inherits the predecessor's wire id (the daemon journals this
    // composition under it; a re-submission replays the first attempt's
    // receipt instead of double-applying), queues at the ref's tail, and is
    // fenced at birth: a Stop that landed inside the capture-to-mint window
    // makes it born-canceled rather than absorbed. A refused mint (the row's
    // durable destination or instance no longer matches the press) falls
    // through to the decision read below - the row it left parked reports
    // itself. Background retry modes never take this branch. A Stop stays parked
    // when the read found no daemon that could take it: it must not start one.
    const stopHasNoDaemon = record.method === "turn/interrupt" && retryBlockedForTarget(record.targetRef);
    if (record.state === "blockedUnknown" && mode === "user" && !stopHasNoDaemon) {
      const stillParked = await runtime.storage.getOutbox(clientMutationId);
      if (stillParked?.state === "blockedUnknown") {
        const minted = await trackOutboxWrite(
          record.targetRef,
          () => runtime.storage.mintRetryFromRow(clientMutationId, { record, stopEpoch, displayedStopEpoch }),
          (fresh) =>
            fresh ? { clientMutationId: fresh.clientMutationId, undelivered: fresh.state !== "canceled" } : undefined,
          deps.outboxWriteDeps(),
        );
        if (minted) {
          // The predecessor settled terminal superseded - its delivery is now
          // owed by the fresh row - so its in-memory registration resolves
          // here, synchronously; the fresh row keeps the registration
          // trackOutboxWrite just took. Unreadable storage cannot strand the
          // guard on the predecessor's id after the pair settles.
          deps.noteHandledMutation(clientMutationId);
          deps.notifyMutationPersistence([record.targetRef]);
          // The resync-and-dispatch tail above already ran its dispatch pass, so
          // the fresh row drives its own - the same kick a resend gives it.
          deps.handleDiscoveredMutations(runtime, [record.targetRef], "enqueue");
        }
      }
    }
    const current = await runtime.storage.getOutbox(clientMutationId);
    return current?.state !== "blockedUnknown" && current?.state !== "canceled";
  }

  function localMutationIdentityMatches(record: MutationOutboxRecord, targetRef: string): boolean {
    const state = deps.threadsStore.getState();
    const model = state.threads.get(targetRef) ?? state.watchedThreads.get(targetRef);
    return (
      record.targetRef === targetRef &&
      !state.deletedRefs.has(targetRef) &&
      model !== undefined &&
      (record.instanceId ?? record.threadId) === threadInstanceID(model)
    );
  }

  async function editQueuedMutation(
    clientMutationId: string,
    targetRef: string,
  ): Promise<MutationRecoveryRecord | undefined> {
    const runtime = deps.requireMutationRuntime();
    const capture = runtime.storage.getOutboxWithStopEpoch(clientMutationId);
    await runtime.start;
    const { record, stopEpoch } = await capture;
    if (!record || !canEditQueuedMessage(record) || !localMutationIdentityMatches(record, targetRef)) return undefined;
    const recovery = await runtime.storage.editQueuedMessage(record, { stopEpoch });
    if (recovery) {
      deps.noteHandledMutation(clientMutationId);
      deps.noteUnsentMessage(record);
      // The message waits no longer, so the other tabs drop its row too.
      runtime.outbox.announceCrossTabWork(targetRef);
    }
    deps.noteMutationStateChange(targetRef);
    deps.notifyMutationPersistence([targetRef]);
    return recovery;
  }

  async function removeQueuedMutation(clientMutationId: string, targetRef: string): Promise<boolean> {
    const runtime = deps.requireMutationRuntime();
    const capture = runtime.storage.getOutboxWithStopEpoch(clientMutationId);
    await runtime.start;
    const { record, stopEpoch } = await capture;
    if (!record || !canRemoveQueuedMessage(record) || !localMutationIdentityMatches(record, targetRef)) return false;
    const removed = await runtime.storage.removeQueuedMessage(record, { stopEpoch });
    if (removed) {
      deps.noteHandledMutation(clientMutationId);
      deps.noteUnsentMessage(record);
      // The person took the message back, so the other tabs drop it too.
      runtime.outbox.announceCrossTabWork(targetRef);
    }
    deps.noteMutationStateChange(targetRef);
    deps.notifyMutationPersistence([targetRef]);
    return removed;
  }

  interface QueuedMutationProjection {
    subscribe(listener: () => void): () => void;
    getOutbox(): ReadonlyMap<string, MutationOutboxRecord>;
    refresh(ref: string): Promise<boolean>;
  }
  let queuedMutationProjection: QueuedMutationProjection | undefined;

  // The browser projection owns the snapshot. Register its read port rather
  // than creating a second asynchronously refreshed copy in this selector.
  function installQueuedMutationProjection(projection: QueuedMutationProjection): void {
    queuedMutationProjection = projection;
  }
  function captureRecoveryStopBarrier(targetRef: string): Promise<MutationStopBarrier> {
    const barrier = deps
      .requireMutationRuntime()
      .storage.readStopEpoch(targetRef)
      .then((stopEpoch) => ({ stopEpoch }));
    // The capture can fail while Composer is still awaiting its recovery write.
    // Keep that rejection for the sender without an unhandled interim promise.
    void barrier.catch(() => undefined);
    return barrier;
  }

  /** A recovery row and its durable destination's Stop epoch, from ONE readonly
   * storage snapshot. The recovery Send press requests this in its own
   * synchronous prefix - the Retry path's own capture discipline
   * (getOutboxWithStopEpoch): the snapshot is the press's first storage
   * observation, so a Stop pressed while the Send waits on persistence or
   * destination hydration stays in the fence's future, and a peer retarget that
   * lands inside those waits cannot move the destination under the press. */
  function readRecoveryWithStopEpoch(
    clientMutationId: string,
    displayedRef?: string,
  ): Promise<{ record: MutationRecoveryRecord | undefined; stopEpoch: number; displayedStopEpoch: number }> {
    const capture = deps.requireMutationRuntime().storage.getRecoveryWithStopEpoch(clientMutationId, displayedRef);
    // The capture can fail while the Send is still awaiting its recovery write.
    // Keep that rejection for the sender without an unhandled interim promise.
    void capture.catch(() => undefined);
    return capture;
  }

  async function updateRecoveryMutation(
    clientMutationId: string,
    targetRef: string,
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
  ): Promise<MutationRecoveryRecord | undefined> {
    const runtime = deps.requireMutationRuntime();
    await runtime.start;
    const durable = await durableAttachments(attachments);
    const record = await runtime.storage.updateRecoveryInput(
      clientMutationId,
      buildDehydratedComposerInput(
        text,
        dehydratedAttachmentRefs(durable, attachments),
        skillNames,
        commandNames,
        mentions,
      ),
      durable,
      composerText ?? text,
      durableComposerMentions(mentions),
      consumeRecoveryIds,
      localDraftRevisionId,
      expectedCompositionRevision,
      expectedRecoveryRevisions,
      compositionOwnerId,
      adoptedImageMarkers,
      adoptedImageRanges,
    );
    if (!record) return undefined;
    deps.notifyMutationPersistence([targetRef]);
    return record;
  }

  // Preserve a stale pane's complete composition under a fresh recovery owner.
  // The staled row is never written: the fresh owner reuses its method and
  // target, and carries the local text, selections and attachment bytes.
  async function preserveRecoveryMutation(
    base: MutationRecoveryRecord,
    targetRef: string,
    text: string,
    attachments: InputAttachment[],
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    compositionOwnerId?: string,
    localDraftRevisionId?: string,
    adoptedImageMarkers?: readonly number[],
    adoptedImageRanges?: readonly ImageMarkerRange[],
  ): Promise<MutationRecoveryRecord | undefined> {
    const runtime = deps.requireMutationRuntime();
    await runtime.start;
    const durable = await durableAttachments(attachments);
    const record = await runtime.storage.preserveRecoveryComposition(
      base,
      buildDehydratedComposerInput(
        text,
        dehydratedAttachmentRefs(durable, attachments),
        skillNames,
        commandNames,
        mentions,
      ),
      durable,
      text,
      durableComposerMentions(mentions),
      compositionOwnerId,
      localDraftRevisionId,
      adoptedImageMarkers,
      adoptedImageRanges,
    );
    if (!record) return undefined;
    deps.notifyMutationPersistence([targetRef]);
    return record;
  }

  async function discardRecoveryMutation(
    clientMutationId: string,
    targetRef: string,
    shouldDiscard?: () => boolean,
    expectedCompositionRevision?: number,
  ): Promise<boolean> {
    const runtime = deps.requireMutationRuntime();
    await runtime.start;
    const discarded = await runtime.storage.discardRecovery(
      clientMutationId,
      shouldDiscard,
      expectedCompositionRevision,
    );
    if (discarded) {
      // A row left the outbox: in-flight reads for the ref are stale.
      deps.noteMutationStateChange(targetRef);
      // The removed row's id is resolved: a later settle of a replacement, or
      // unreadable storage, must not keep blocking fallback sends behind it.
      deps.noteHandledMutation(clientMutationId);
      // The deleted row was shared: sibling tabs cache it with no local
      // discard to clear, so they get the same wake a retire sends.
      runtime.outbox.announceCrossTabWork(targetRef);
      deps.notifyMutationPersistence([targetRef]);
    }
    return discarded;
  }

  async function resendRecoveryMutation(
    clientMutationId: string,
    targetRef: string,
    route: ComposerMutationRoute,
    text: string,
    attachments: InputAttachment[],
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    barrierRead: MutationStopCapture | Promise<MutationStopCapture> = captureRecoveryStopBarrier(targetRef),
    expectedRecoveryRevisions?: Readonly<Record<string, number>>,
    compositionOwnerId?: string,
    displayedBarrierRead?: DisplayedRecoveryStopCapture | Promise<DisplayedRecoveryStopCapture>,
  ): Promise<MutationRecoveryResendResult> {
    const runtime = deps.requireMutationRuntime();
    await runtime.start;
    // The resend is this pane's own send: its intent carries the same seat, so
    // a row a later refusal bounces from it restores into its authoring pane
    // instead of landing ownerless.
    const intent = await composerMutationIntent(
      deps.threadsStore,
      targetRef,
      route,
      { text, attachments, skillNames, commandNames, mentions },
      threadInstanceID,
      compositionOwnerId,
    );
    const barrier = await barrierRead;
    // The displayed ref's fence, captured at the same press: a Stop on the
    // still-displayed session cancels this resend exactly like one on the
    // destination.
    const displayedBarrier = displayedBarrierRead === undefined ? undefined : await displayedBarrierRead;
    return dispatchRecoveryResend(runtime, clientMutationId, targetRef, () =>
      runtime.storage.resendRecoveryResult(
        clientMutationId,
        intent,
        barrier,
        expectedRecoveryRevisions,
        compositionOwnerId,
        displayedBarrier,
      ),
    );
  }

  // The person's Retry of a Clear that got no answer. It goes out under its own
  // wire id, so the daemon's journal replays it if the first request landed.
  async function retryUnansweredClear(clientMutationId: string, targetRef: string): Promise<boolean> {
    const runtime = deps.requireMutationRuntime();
    await runtime.start;
    const source = await runtime.storage.getRecovery(clientMutationId);
    if (!source || !isUnansweredClear(source)) return false;
    const { threadId, instanceId, method, payload, attachments, optimisticDisplay } = source;
    const intent = { targetRef, threadId, instanceId, method, payload, attachments, optimisticDisplay };
    const result = await dispatchRecoveryResend(runtime, clientMutationId, targetRef, () =>
      runtime.storage.resendRecoveryResult(clientMutationId, intent),
    );
    return result.status === "sent";
  }

  async function dispatchRecoveryResend(
    runtime: MutationRuntime,
    clientMutationId: string,
    targetRef: string,
    resend: () => Promise<MutationRecoveryResendResult>,
  ): Promise<MutationRecoveryResendResult> {
    // Registered around the write: the resent row is undelivered work, and a
    // fallback send must see it before the async refresh can.
    const result = await trackOutboxWrite(
      targetRef,
      resend,
      (outcome) =>
        outcome.status !== "sent"
          ? undefined
          : {
              clientMutationId: outcome.record.clientMutationId,
              undelivered: outcome.record.state !== "canceled",
            },
      deps.outboxWriteDeps(),
    );
    if (result.status !== "sent") return result;
    const { record } = result;
    // The resend mints a new row and removes the recovery row it came from, so
    // the old id is resolved: keep the new one (trackOutboxWrite registered it)
    // and drop the old, so a later settle of the new row or unreadable storage
    // does not strand the guard on a row that no longer exists. The siblings
    // the consumption retired went with it - a row deleted from storage has no
    // delivery left to owe.
    deps.noteHandledMutation(clientMutationId);
    for (const retired of result.retiredIds) deps.noteHandledMutation(retired);
    pinMutationRef(targetRef, deps.watchRefCounts, deps.syncTranscriptResidencyOwners);
    deps.notifyMutationPersistence([targetRef], { record, recoveryId: clientMutationId });
    deps.handleDiscoveredMutations(runtime, [targetRef], "enqueue");
    // A resent row on the Send-resumes face parks like an ordinary send: drive the
    // resume it needs. Read after the write, which cannot have changed the face.
    if (deps.sendResumesModel(targetRef)) void deps.resumeFencedForSend(targetRef);
    return result;
  }

  return {
    get queuedMutationProjection() {
      return queuedMutationProjection;
    },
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
  };
}
