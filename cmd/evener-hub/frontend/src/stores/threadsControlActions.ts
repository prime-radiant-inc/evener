// Turn submission, queue control, session settings, compaction, clear, fork, shutdown, job/task/model RPC, and escalation actions for the threads store.

import type {
  AnyNotification,
  AppwireClientLike,
  MethodName,
  MethodTypes,
  ModelListResponse,
  UnansweredForks,
} from "@evener/appwire-client";
import {
  attachmentMarkerKey,
  buildDehydratedInput,
  buildInput,
  canWriteSharedNotes,
  hostRequest,
  hydrateThread,
  type InputAttachment,
  isTurnError,
  needsHarnessReconnect,
  RequestTimeoutError,
  resolvePendingEscalation,
  retryEligibility,
  StoreMessageError,
  type ThreadModel,
  TURN_CONTINUATION_TEXT,
} from "@evener/appwire-client";
import type { PendingTurnEntry } from "@evener/appwire-client/state/mutation";
import { COMPOSER_METHODS, type PendingMessageFile } from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import { attachmentPreviewUrls } from "./attachmentHydration";
import type {
  MutationAttachment,
  MutationIntent,
  MutationOutboxRecord,
  MutationRecoveryRecord,
} from "./mutationOutbox";
import { takenBackMessageId } from "./mutationOutbox";
import { createSecureUUID } from "./secureUUID";
import { canonicalThreadOwnerActive } from "./threadOwners";
import { captureCompactionBaseline, compactionObservedSince } from "./threadsCompaction";
import { mapConflict } from "./threadsErrors";
import { threadInstanceID } from "./threadsPublication";
import type { MutationRuntime } from "./threadsSend";
import {
  captureComposerStopBarrier,
  clearMutationIntent,
  composerMutationIntent,
  dehydratedAttachmentRefs,
  expectedInstanceID,
  markInputSubmission,
  previewImageRef,
} from "./threadsSend";
import type { ThreadsStoreState } from "./threadsTypes";
import { getReadyEpoch } from "./wiredClient";

export interface ThreadsControlActionDeps {
  getStore(): StoreApi<ThreadsStoreState>;
  dispatchableMutationRefs: Set<string>;
  goalUpdateGenerations: Map<string, number>;
  modelListsByHost: Map<string, { cached?: ModelListResponse; pending?: Promise<ModelListResponse> }>;
  notesLatestIntentSequences: Map<string, number>;
  notesUpdateGenerations: Map<string, number>;
  resolvedEscalationsFor(ref: string): Set<string>;
  unansweredForks: UnansweredForks;
  watchRefCounts: Map<string, number>;
  armShutdownDispatchGate(ref: string): () => void;
  beginSharedSubmission(ref: string): boolean;
  beginStop(ref: string): void;
  cancelPendingUserIntents(ref: string): void;
  cancelResumeSwapTarget(toRef: string | undefined): Promise<void>;
  cancelUnattemptedMutations(ref: string): Promise<void>;
  discardCanceledMutations(targetRef: string): Promise<void>;
  endSharedSubmission(ref: string): void;
  endStop(ref: string, signalled: boolean): void;
  enqueueCommittedMutation(
    intent: MutationIntent,
    onCommitted?: (record: MutationOutboxRecord) => void,
    durableWrite?: "enqueue" | "interruptAndCancel",
    takenBack?: MutationIntent,
  ): Promise<MutationOutboxRecord>;
  enqueueMutation(
    ref: string,
    method: MutationIntent["method"],
    payload: Record<string, unknown>,
    optimisticDisplay: unknown,
    attachments?: readonly MutationAttachment[],
    durableWrite?: "enqueue" | "interruptAndCancel",
    onCommitted?: (record: MutationOutboxRecord) => void,
  ): Promise<void>;
  enqueueMutationIntent(
    intent: MutationIntent,
    onCommitted?: (record: MutationOutboxRecord) => void,
    durableWrite?: "enqueue" | "interruptAndCancel",
    capturedStopBarrier?: Promise<number>,
    takenBack?: MutationIntent,
  ): Promise<MutationOutboxRecord | undefined>;
  getMutationRuntime(): MutationRuntime | null;
  handleNotification(n: AnyNotification): void;
  markStopping(ref: string, stopping: boolean): void;
  noteMutationStateChange(ref: string): void;
  noteUnsentMessage(record: MutationOutboxRecord, requeuedAs?: string): void;
  notifyMutationPersistence(targetRefs: Iterable<string>): void;
  putThreadModels(ref: string, thread: ThreadModel | undefined, watched: ThreadModel | undefined): void;
  refreshMutationPinAfterRemoval(runtime: MutationRuntime, targetRef: string): Promise<void>;
  refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void>;
  refreshWatchedThread(client: AppwireClientLike, epoch: number, ref: string, force?: boolean): Promise<void>;
  replaceThread(
    models: ReadonlyMap<string, ThreadModel>,
    ref: string,
    update: (model: ThreadModel) => ThreadModel,
  ): ReadonlyMap<string, ThreadModel>;
  requestMappingConflict<M extends MethodName>(
    method: M,
    params: MethodTypes[M]["params"],
  ): Promise<MethodTypes[M]["result"]>;
  requireClient(): AppwireClientLike;
  requireMutationRuntime(): MutationRuntime;
  requireReadyClient(timeoutMs?: number): Promise<AppwireClientLike>;
  resumeFencedForSend(
    ref: string,
    automatic?: boolean,
    inherited?: { stopEpoch?: number; stopGeneration?: number; userIntentStopGeneration?: number },
  ): Promise<void>;
  resumeSwapTargetFor(ref: string): string | undefined;
  retryPendingInputNow(ref: string): {
    pendingMutations: readonly PendingTurnEntry[] | null;
    pendingMutationsReady: boolean;
  };
  scheduleMutationDispatch(runtime: MutationRuntime, targetRefs: Iterable<string>): void;
  sendMutationIntent(intent: MutationIntent, stopBarrier?: Promise<number>): Promise<string | undefined>;
  syncTranscriptResidencyOwners(ref: string): void;
  takenBackMessage(ref: string, messageId: string): Promise<MutationRecoveryRecord | undefined>;
  trackedThreadModel(ref: string): ThreadModel | undefined;
}

export function createThreadControlActions(
  deps: ThreadsControlActionDeps,
): Pick<
  ThreadsStoreState,
  | "resumeSession"
  | "reconnectHarness"
  | "send"
  | "continueTurn"
  | "steer"
  | "queue"
  | "interrupt"
  | "drainAsSteer"
  | "promoteQueuedAsSteer"
  | "cancelQueued"
  | "editQueued"
  | "setModel"
  | "setReasoningEffort"
  | "setVisionModel"
  | "setGoal"
  | "setHumanNote"
  | "rename"
  | "compact"
  | "clearThread"
  | "forceStop"
  | "shutdown"
  | "forkFromTurn"
  | "listModels"
  | "listTasks"
  | "listJobs"
  | "jobOutput"
  | "jobGet"
  | "resolveEscalation"
> {
  return {
    resumeSession(ref) {
      return deps.resumeFencedForSend(ref);
    },
    async reconnectHarness(ref) {
      const model = deps.getStore().getState().threads.get(ref);
      if (!model || !needsHarnessReconnect(model)) return;
      // Loading saved history must leave queued prompts for an explicit retry.
      await deps.cancelUnattemptedMutations(ref);
      const client = await deps.requireReadyClient();
      await client.resumeThread(ref);
      await deps.getStore().getState().refreshThread(ref);
    },
    async send(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId, onEnqueued) {
      const stopBarrier = captureComposerStopBarrier(ref, deps.getMutationRuntime);
      const clientMutationId = await deps.sendMutationIntent(
        await composerMutationIntent(
          deps.getStore(),
          ref,
          "send",
          { text, attachments, skillNames, commandNames, mentions },
          threadInstanceID,
          compositionOwnerId,
        ),
        stopBarrier,
      );
      if (clientMutationId !== undefined) onEnqueued?.(clientMutationId);
    },
    async continueTurn(ref, expectedTurnId) {
      // The one shared decision is re-read here, synchronously, at activation:
      // the render's captured button state is not authority. The canonical
      // latest turn, the clicked turn's current failure, the pending owner and
      // its readiness all enter the same gate the end-cap renders.
      const model = deps.getStore().getState().threads.get(ref);
      if (!model) return;
      // Identity alone is not a failure. An authoritative refresh can keep the
      // same latest turn id and drop its error (or replace the turn), so the
      // activation resolves the current turn by that id and requires it to still
      // carry the failure the captured action belonged to.
      const currentTurn = model.turns.find((turn) => turn.id === expectedTurnId);
      const pending = deps.retryPendingInputNow(ref);
      const decision = retryEligibility({
        clickedTurnId: expectedTurnId,
        thread: model,
        clickedTurnFailed: currentTurn !== undefined && isTurnError(currentTurn.error),
        pendingMutations: pending.pendingMutations,
        pendingMutationsReady: pending.pendingMutationsReady,
        // Browser Retry is durably routed: the enqueue funnel owns the live
        // client requirement and surfaces its refusal to the press. Moving that
        // check into eligibility would turn a reported failure into a silent
        // no-op, so the browser offers the action and the funnel answers.
        serviceReady: true,
      });
      if (!decision.allowed) return;
      // An ordinary Send/press marks the composer's shared submission guard
      // before its durable row is visible in the projection. Retry must join that
      // guard, not only its own read, or a press in that window would admit a
      // continuation that dispatches after the new message. The same guard
      // refuses a second Retry press while this one's enqueue is in flight.
      if (!deps.beginSharedSubmission(ref)) return;
      const stopBarrier = captureComposerStopBarrier(ref, deps.getMutationRuntime);
      try {
        await deps.sendMutationIntent(
          {
            ...(await composerMutationIntent(
              deps.getStore(),
              ref,
              "send",
              { text: TURN_CONTINUATION_TEXT },
              threadInstanceID,
            )),
            preserveComposer: true,
          },
          stopBarrier,
        );
      } finally {
        deps.endSharedSubmission(ref);
      }
    },
    async steer(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId) {
      const stopBarrier = captureComposerStopBarrier(ref, deps.getMutationRuntime);
      await deps.enqueueMutationIntent(
        await composerMutationIntent(
          deps.getStore(),
          ref,
          "steer",
          { text, attachments, skillNames, commandNames, mentions },
          threadInstanceID,
          compositionOwnerId,
        ),
        undefined,
        "enqueue",
        stopBarrier,
      );
    },
    async queue(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId) {
      // A queue is composer input too: mark the shared guard for the enqueue's
      // window so Retry cannot enqueue a continuation ahead of the queued row
      // becoming visible in the projection.
      const release = markInputSubmission(ref, deps.beginSharedSubmission, deps.endSharedSubmission);
      const stopBarrier = captureComposerStopBarrier(ref, deps.getMutationRuntime);
      try {
        await deps.sendMutationIntent(
          await composerMutationIntent(
            deps.getStore(),
            ref,
            "queue",
            { text, attachments, skillNames, commandNames, mentions },
            threadInstanceID,
            compositionOwnerId,
          ),
          stopBarrier,
        );
      } finally {
        release();
      }
    },
    async interrupt(ref) {
      const runningTurnId = deps.trackedThreadModel(ref)?.runningTurnId;
      deps.cancelPendingUserIntents(ref);
      // Same mid-swap reach as forceStop's cancel above: a Stop pressed on the
      // old ref while a resume is moving its rows to the resumed ref must cancel
      // the moved rows too, or the message delivers under a Stop.
      await deps.cancelResumeSwapTarget(deps.resumeSwapTargetFor(ref));
      // Stop is session-scoped, always. Naming a turn here could only ever make
      // Stop fail: the id is missing in the windows Stop matters most -- a turn
      // the session started for itself, a boundary between two turns of one
      // drain, a cold client -- and stale in the race where a turn rolls over
      // between the click and the request. Neither refusal is what the button
      // means. "Stop" means stop what you are doing. The page keeps the turn for
      // itself: a Stop that got no answer must not go again to a later one.
      await deps.enqueueMutation(
        ref,
        "turn/interrupt",
        { ref, expectedInstanceId: expectedInstanceID(deps.getStore(), threadInstanceID, ref) },
        { method: "turn/interrupt" },
        undefined,
        // The click is the cancel moment (stop-cancellation-outbox §4): the
        // ref's non-attempted rows turn "canceled" in the same transaction that
        // enqueues the interrupt, so both are durable or neither is.
        "interruptAndCancel",
        (record) => deps.getMutationRuntime()?.dispatcher.noteStoppedTurn(record, runningTurnId),
      );
    },
    async drainAsSteer(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId) {
      const stopBarrier = captureComposerStopBarrier(ref, deps.getMutationRuntime);
      await deps.enqueueMutationIntent(
        await composerMutationIntent(
          deps.getStore(),
          ref,
          "drain",
          { text, attachments, skillNames, commandNames, mentions },
          threadInstanceID,
          compositionOwnerId,
        ),
        undefined,
        "enqueue",
        stopBarrier,
      );
    },
    async promoteQueuedAsSteer(ref, index, expectedEntryId, display, sourceMutationId) {
      // The entry id is the precondition that matters: it names the message being
      // promoted, so a queue that shifted underneath is caught without needing a
      // turn id that would only add a second way to fail. The optimistic input
      // carries the row's images too: the projection's steering arm reads this
      // input while the promotion is in flight (and after a refusal), and a
      // text-only input would zero the merged row's image count for exactly the
      // window in which the entry's Edit must stay refused.
      // The optimistic input previews the composition the promoted message
      // becomes. Locally staged attachments are dehydrated exactly like a
      // composer send's: the bytes stay in the record's attachments, and only the
      // markers and identity ride the payload. A queue row staged on another
      // client has no outbox Blob here, so the daemon's own preview is the only
      // copy of its bytes this client holds: an inline data URL's bytes ride the
      // input itself, because the projection renders the promoted row from this
      // input through every in-flight and refused state. A preview this page
      // served from an attachment is staged beside the item, so the row resolves
      // its thumbnail again after a reload; without either, the row keeps its
      // counts but loses its thumbnails until the daemon publishes the turn.
      // A daemon-supplied file instead keeps the attachment reference and
      // content hash the projection named, so the promoted row can fetch its
      // bytes on demand.
      const durable = (display.attachments ?? []).map((attachment) => ({
        ...attachment,
        kind: attachment.kind ?? "image",
      }));
      const projectedFiles = new Map<string, PendingMessageFile>();
      for (const file of display.files ?? []) {
        if (file.marker !== undefined) projectedFiles.set(attachmentMarkerKey("file", file.marker), file);
      }
      const refs: InputAttachment[] = dehydratedAttachmentRefs(durable, durable).map((ref) => {
        const projected =
          ref.kind === "file" ? projectedFiles.get(attachmentMarkerKey(ref.kind, ref.marker)) : undefined;
        return {
          ...ref,
          ...(projected?.path === undefined ? {} : { path: projected.path }),
          ...(projected?.sha === undefined ? {} : { sha: projected.sha }),
        };
      });
      let nextMarker = refs.length + 1;
      const previewRefs: InputAttachment[] = [];
      if (!durable.some((attachment) => (attachment.kind ?? "image") === "image")) {
        for (const image of display.images ?? []) {
          const preview = previewImageRef(image, nextMarker);
          // The bytes the queue row's preview was served from, when this page
          // still holds them: staged like a picked attachment, so the promoted
          // row restores its own thumbnail after the reload that empties the
          // preview cache. The cache is the one place a promotion can ask for
          // them.
          const served =
            image.attachmentRefId === undefined ? undefined : attachmentPreviewUrls.blob(image.attachmentRefId);
          if (served !== undefined && image.attachmentRefId !== undefined) {
            durable.push({
              presentationId: image.attachmentRefId,
              marker: nextMarker,
              kind: "image",
              name: image.name ?? "image",
              mediaType: served.type || preview.mediaType,
              size: served.size,
              ...(image.contentSha === undefined ? {} : { contentSha: image.contentSha }),
              blob: served,
            });
            // The bytes carry their own type: the composer re-encodes most
            // images to JPEG.
            previewRefs.push({ ...preview, mediaType: served.type || preview.mediaType });
          } else {
            previewRefs.push(preview);
          }
          nextMarker += 1;
        }
      }
      const fileRefs: InputAttachment[] = [];
      if (!durable.some((attachment) => attachment.kind === "file")) {
        for (const file of display.files ?? []) {
          fileRefs.push({
            marker: nextMarker,
            kind: "file",
            mediaType: file.mediaType ?? "application/octet-stream",
            name: file.name,
            ...(file.size === undefined ? {} : { size: file.size }),
            ...(file.path === undefined ? {} : { path: file.path }),
            ...(file.sha === undefined ? {} : { sha: file.sha }),
          });
          nextMarker += 1;
        }
      }
      await deps.enqueueMutation(
        ref,
        COMPOSER_METHODS.promote,
        {
          ref,
          index,
          expectedInstanceId: expectedInstanceID(deps.getStore(), threadInstanceID, ref),
          expectedEntryId,
        },
        {
          method: COMPOSER_METHODS.promote,
          // The promoted row's own identity: the queue entry's source
          // mutation when one exists. A refused promote's recovery row
          // suppresses through this id after the entry's consumer settles
          // (the recorded lineage speaks in it), where expectedEntryId's
          // ownership mapping no longer exists.
          ...(sourceMutationId !== undefined ? { sourceMutationId } : {}),
          // display.text is already wire-translated; only the composer's own text
          // needs the marker translator. Local attachments stay dehydrated; a
          // daemon-supplied preview's inline bytes ride their own items, and one
          // with no bytes rides the attachment identity the dehydrated builder
          // already writes into an item's metadata.
          input: [
            ...buildDehydratedInput(display.text, refs),
            ...previewRefs.flatMap((preview) =>
              preview.data === undefined && preview.attachmentRefId !== undefined
                ? buildDehydratedInput("", [preview])
                : buildInput("", [preview]),
            ),
            ...buildDehydratedInput("", fileRefs, display.skillNames, display.commandNames),
          ],
        },
        durable,
      );
    },
    async cancelQueued(ref, index, expectedEntryId) {
      await deps.enqueueMutation(
        ref,
        "turn/cancelQueued",
        {
          ref,
          index,
          expectedInstanceId: expectedInstanceID(deps.getStore(), threadInstanceID, ref),
          expectedEntryId,
        },
        { method: "turn/cancelQueued", index, expectedEntryId },
      );
    },
    async editQueued(ref, index, expectedEntryId, message) {
      const takenBack = await composerMutationIntent(deps.getStore(), ref, "queue", message, threadInstanceID);
      const cancel = await deps.enqueueCommittedMutation(
        {
          targetRef: ref,
          threadId: takenBack.threadId,
          instanceId: takenBack.instanceId,
          method: "turn/cancelQueued",
          payload: {
            ref,
            index,
            expectedInstanceId: expectedInstanceID(deps.getStore(), threadInstanceID, ref),
            expectedEntryId,
          },
          attachments: [],
          optimisticDisplay: { method: "turn/cancelQueued", index, expectedEntryId },
        },
        undefined,
        "enqueue",
        takenBack,
      );
      return deps.takenBackMessage(ref, takenBackMessageId(cancel.clientMutationId));
    },
    async setModel(ref, modelProvider, model) {
      await deps.requestMappingConflict("thread/model/set", { ref, modelProvider, model });
    },
    async setReasoningEffort(ref, level) {
      await deps.requestMappingConflict("thread/reasoning-effort/set", { ref, reasoningEffort: level });
    },
    async setVisionModel(ref, visionModel) {
      await deps.requestMappingConflict("thread/vision-model/set", { ref, visionModel });
    },
    async setGoal(ref, objective) {
      const client = deps.requireClient();
      const generation = (deps.goalUpdateGenerations.get(ref) ?? 0) + 1;
      deps.goalUpdateGenerations.set(ref, generation);
      try {
        const response = await client.request("goal/set", { ref, objective });
        if (deps.goalUpdateGenerations.get(ref) !== generation) return response;
        const goal = objective === "" ? null : { objective, status: "active", iterations: 0 };
        deps.getStore().setState((state) => {
          const threads = deps.replaceThread(state.threads, ref, (model) => ({ ...model, goal }));
          const watchedThreads = deps.replaceThread(state.watchedThreads, ref, (model) => ({ ...model, goal }));
          if (threads === state.threads && watchedThreads === state.watchedThreads) return state;
          return { threads, watchedThreads };
        });
        return response;
      } catch (err) {
        throw mapConflict(err);
      }
    },
    async setHumanNote(ref, note, expectedInstanceId, onCommitted) {
      const model = deps.trackedThreadModel(ref);
      if (!canWriteSharedNotes(model)) throw new StoreMessageError("Session cannot accept notes");
      const instanceId = threadInstanceID(model) ?? "";
      if (expectedInstanceId !== undefined && expectedInstanceId !== instanceId)
        throw new Error("Session instance changed");
      const generation = (deps.notesUpdateGenerations.get(ref) ?? 0) + 1;
      deps.notesUpdateGenerations.set(ref, generation);
      const queued = await deps.enqueueCommittedMutation(
        {
          targetRef: ref,
          threadId: model?.threadId,
          instanceId: model?.instanceId,
          method: "notes/human/set",
          payload: { ref, expectedInstanceId: expectedInstanceId ?? instanceId, note },
          attachments: [],
          optimisticDisplay: null,
        },
        (record) => {
          deps.notesLatestIntentSequences.set(
            ref,
            Math.max(deps.notesLatestIntentSequences.get(ref) ?? 0, record.intentSequence),
          );
          onCommitted?.(record);
        },
      );
      return queued;
    },
    async rename(ref, name) {
      await deps.requestMappingConflict("evener/thread/name/set", { ref, name });
    },
    async compact(ref) {
      const baseline = captureCompactionBaseline(
        deps.getStore().getState().threads.get(ref) ?? deps.getStore().getState().watchedThreads.get(ref),
      );
      try {
        await deps.requestMappingConflict("thread/compact/start", { ref });
      } catch (error) {
        if (!(error instanceof RequestTimeoutError)) throw error;
        // An older daemon answers only when compaction ends, while a dead link or
        // lost request leaves the session untouched. Reconcile against a fresh
        // read so a real compaction succeeds and an unconfirmed timeout surfaces.
        let after: ThreadModel | undefined;
        try {
          if (canonicalThreadOwnerActive(ref)) {
            await deps.getStore().getState().refreshThread(ref);
            after = deps.getStore().getState().threads.get(ref);
          } else {
            const response = await deps.requestMappingConflict("thread/read", { ref, includeTurns: true });
            after = hydrateThread(response, ref, Date.now());
            if ((deps.watchRefCounts.get(ref) ?? 0) > 0) {
              void deps.refreshWatchedThread(deps.requireClient(), getReadyEpoch(), ref, true);
            }
          }
        } catch {
          throw error;
        }
        if (!compactionObservedSince(baseline, after)) throw error;
      }
    },
    async clearThread(ref) {
      const createdAt = Date.now();
      const runtime = deps.requireMutationRuntime();
      await runtime.start;
      await deps.enqueueCommittedMutation({
        ...clearMutationIntent(deps.getStore(), threadInstanceID, ref),
        createdAt,
      });
      // A clear is fenced by the model's instance id, so it can dispatch while
      // an older resync read is in flight. applyClearResponse retires that read
      // and issues a fresh one.
      deps.dispatchableMutationRefs.add(ref);
      await runtime.dispatcher.dispatchTargets([ref]);
      await deps.refreshMutationPins(runtime, [ref]);
    },
    async forceStop(ref) {
      deps.cancelPendingUserIntents(ref);
      // Arm the stopping fence and the recovery obligation synchronously with the
      // drain, BEFORE the first await: the hub holds Stopping > 0 for the whole
      // window and refuses even turn/start there (cmd/evener-hub's
      // sessionActionRecoveryError), so the store's own admission -
      // currentDispatchClient, enqueueMutationIntent, and every control surface
      // that reads this obligation - must fence that window too, not only the
      // restartRequired state the drain leaves behind. The in-flight Stop is not
      // itself a fence, so arming after the cancellation write's await would leave
      // that write's window unfenced. beginStop arms the group's shared fence and
      // captures the pre-group obligation on the 0 -> 1 transition; endStop
      // settles both when the last overlapping stop returns.
      deps.beginStop(ref);
      // Capture the mid-swap target before the first await: the pane's follow
      // effect can clear the registration while the cancellation write below is
      // in flight, and this Stop was pressed while the pane still showed `ref`.
      const swapTarget = deps.resumeSwapTargetFor(ref);
      // Whether this stop reached a daemon signal. A Stop that proceeds keeps the
      // fence; only a group in which no stop ever signalled restores the captured
      // obligation, on its last return.
      let signalled = false;
      try {
        // Write-first (stop-cancellation-outbox §4): the cancellation lands
        // durably before the stop RPC, so a storage failure aborts the stop here
        // with the daemon untouched and the user free to retry.
        await deps.cancelUnattemptedMutations(ref);
        // A Stop pressed on the old ref while a resume is mid-swap must also
        // cancel the rows the drive already moved to the resumed ref.
        await deps.cancelResumeSwapTarget(swapTarget);
        // Resolve the client in its own step, so a lookup failure is
        // distinguishable by construction from a signal failure: no client
        // means no signal reached any daemon, so - exactly like the
        // cancellation-storage abort above - the obligation is restored on the
        // group's last return, and refreshThread must NOT be kicked (while
        // offline it cannot clear the fence and only leaves a live session's
        // recovery fenced).
        const client = deps.requireClient();
        // Reaching the call counts as signalling even if it rejects below: the
        // signal may have reached the daemon despite failed exit confirmation.
        signalled = true;
        await client.forceStop(ref);
      } catch (error) {
        if (signalled) {
          // The signal may have succeeded despite failed exit confirmation.
          // The fence armed by beginStop is retained until a fresh snapshot
          // proves it can clear. Reconcile the hub's recovery requirement without
          // delaying this error.
          void deps
            .getStore()
            .getState()
            .refreshThread(ref)
            .catch(() => {});
        }
        throw error;
      } finally {
        deps.endStop(ref, signalled);
      }
    },
    async shutdown(ref) {
      deps.cancelPendingUserIntents(ref);
      // Captured before the await, for forceStop's reason above.
      const swapTarget = deps.resumeSwapTargetFor(ref);
      // The dispatch-only gate (#4552, Jesse's ruling): forceStop closes its
      // cancellation write's window with stoppingRefs, but a graceful shutdown
      // must not, because that fence also refuses a Send the user makes during the
      // window. This gate covers exactly the refs the Stop's cancellation writes
      // reach and is read by currentDispatchClient alone. Armed synchronously,
      // before the first await, so the whole write window is fenced.
      const releaseRef = deps.armShutdownDispatchGate(ref);
      const releaseSwapTarget = swapTarget === undefined ? undefined : deps.armShutdownDispatchGate(swapTarget);
      try {
        await deps.cancelUnattemptedMutations(ref);
        if (swapTarget !== undefined) {
          // The swap target's own cancellation write is the only thing its arm
          // covers, so release it here rather than gating a live resumed ref for
          // the whole shutdown RPC.
          try {
            // Same mid-swap reach as forceStop's cancel above.
            await deps.cancelResumeSwapTarget(swapTarget);
          } finally {
            releaseSwapTarget?.();
          }
        }
        await deps.requestMappingConflict("thread/shutdown", { ref });
      } finally {
        releaseSwapTarget?.();
        releaseRef();
      }
    },
    async forkFromTurn(ref, opts) {
      const client = deps.requireClient();
      try {
        return await deps.unansweredForks.send(
          client,
          { ...opts, ref },
          deps.trackedThreadModel(ref),
          createSecureUUID,
        );
      } catch (err) {
        throw mapConflict(err);
      }
    },
    async listModels(host, refresh) {
      const slot = deps.modelListsByHost.get(host) ?? {};
      // Join a refresh ahead of the cached listing it replaces. Neither kind
      // of hit needs to wait for a reconnect.
      if (!refresh && slot.pending) return slot.pending;
      if (!refresh && slot.cached) return slot.cached;
      const request = deps
        .requireReadyClient()
        .then((client) => hostRequest(client, host, "model/list", refresh ? { refresh: true } : {}));
      slot.pending = request;
      deps.modelListsByHost.set(host, slot);
      try {
        const resp = await request;
        if (slot.pending === request) slot.cached = resp;
        return resp;
      } finally {
        if (slot.pending === request) delete slot.pending;
      }
    },
    async listTasks(ref) {
      // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
      // failing with AppwireClient's synchronous "cannot call ... while
      // reconnecting" rejection - see requireReadyClient's own comment.
      const client = await deps.requireReadyClient();
      const resp = await client.request("evener/tasks/list", { ref });
      return resp.data;
    },
    async listJobs(ref, continuation) {
      // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
      // failing with AppwireClient's synchronous "cannot call ... while
      // reconnecting" rejection - see requireReadyClient's own comment.
      const client = await deps.requireReadyClient();
      // No mapConflict here either, same reasoning as listModels/listTasks above.
      const resp = await client.request("evener/jobs/list", { ref, ...(continuation ? { continuation } : {}) });
      return resp.data;
    },
    async jobOutput(ref, jobId, beforeBytes, maxBytes, isCurrent) {
      // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
      // failing with AppwireClient's synchronous "cannot call ... while
      // reconnecting" rejection - see requireReadyClient's own comment.
      const client = await deps.requireReadyClient();
      if (isCurrent !== undefined && !isCurrent()) throw new Error("job read is no longer current");
      const resp = await client.request("evener/jobs/output", {
        ref,
        jobId,
        ...(beforeBytes !== undefined ? { beforeBytes } : {}),
        ...(maxBytes !== undefined && maxBytes > 0 ? { maxBytes } : {}),
      });
      return resp.data;
    },
    async jobGet(ref, jobId, isCurrent) {
      // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
      // failing with AppwireClient's synchronous "cannot call ... while
      // reconnecting" rejection - see requireReadyClient's own comment.
      const client = await deps.requireReadyClient();
      if (isCurrent !== undefined && !isCurrent()) throw new Error("job read is no longer current");
      const resp = await client.request("evener/jobs/get", { ref, jobId });
      return resp.data;
    },
    async resolveEscalation(ref, escalationId, approve) {
      const client = deps.requireClient();
      // Map a daemon Conflict to ConflictError, same as every other mutating
      // action: the daemon surfaces a stale/double/raced resolve as
      // appwire.Conflict() (server/appwire_turn_handlers.go's
      // handleAppSandboxEscalationResolve) precisely so the client drops the card
      // instead of retrying. mapConflict passes any non-conflict rejection
      // through unchanged, and the local clear below runs only on a resolve that
      // actually landed.
      try {
        await client.request("evener/sandbox/escalation/resolve", { ref, escalationId, approve });
      } catch (err) {
        throw mapConflict(err);
      }
      // One setState for both maps (putThreadModels), same as clearThread:
      // two sequential puts would let a synchronous subscriber see the
      // escalation cleared in threads but not yet in watchedThreads. Both
      // resolutions are computed first, then filed together; each is dropped
      // when the resolver made no change (same-reference no-op), matching the
      // old single-setState patch shape exactly.
      const stateBefore = deps.getStore().getState();
      const model = stateBefore.threads.get(ref);
      const resolvedModel = model ? resolvePendingEscalation(model, escalationId) : undefined;
      const watchedModel = stateBefore.watchedThreads.get(ref);
      const resolvedWatched = watchedModel ? resolvePendingEscalation(watchedModel, escalationId) : undefined;
      deps.putThreadModels(
        ref,
        resolvedModel !== undefined && resolvedModel !== model ? resolvedModel : undefined,
        resolvedWatched !== undefined && resolvedWatched !== watchedModel ? resolvedWatched : undefined,
      );
      // The daemon broadcasts the resolved notification to every other client, so
      // this one records the resolve itself (see resolvedEscalationsByRef), then
      // folds it through the same routing a broadcast takes for the models and
      // hydrations that are live now.
      deps.resolvedEscalationsFor(ref).add(escalationId);
      const resolvedAnywhere =
        (model !== undefined && resolvedModel !== model) ||
        (watchedModel !== undefined && resolvedWatched !== watchedModel);
      const threadId = (model ?? watchedModel)?.threadId;
      if (resolvedAnywhere && threadId !== undefined) {
        deps.handleNotification({
          method: "evener/sandbox/escalation/resolved",
          params: { threadId, ref, escalationId },
        });
      }
    },
  };
}
